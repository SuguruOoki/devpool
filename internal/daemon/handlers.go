package daemon

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"sort"
	"time"

	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/ipc"
	"github.com/SuguruOoki/devpool/internal/procmgr"
	"github.com/SuguruOoki/devpool/internal/redact"
	"github.com/SuguruOoki/devpool/internal/scan"
	"github.com/SuguruOoki/devpool/internal/scheduler"
	"github.com/SuguruOoki/devpool/internal/store"
)

// serve は 1 接続の要求を順に処理する。接続が切れたら、結び付いたジョブから外す。
func (d *Daemon) serve(c *ipc.Conn) {
	cl := newClient(c)
	attached := map[*run]bool{}
	defer func() {
		for r := range attached {
			r.detach(cl)
		}
		cl.flush(2 * time.Second)
		cl.close()
		c.Close()
	}()
	for {
		var req ipc.Request
		if err := c.Recv(&req); err != nil {
			return
		}
		if req.Version != "" && req.Version != ipc.ProtocolVersion {
			cl.send(ipc.Event{Type: ipc.EvError, Code: core.ExitUnavailable,
				Message: fmt.Sprintf("CLI（protocol %s）と daemon（protocol %s）の版が異なります。devpool down && devpool up で再起動してください", req.Version, ipc.ProtocolVersion)})
			continue
		}
		if r := d.handle(cl, req); r != nil {
			attached[r] = true
		}
	}
}

func errEvent(code int, format string, a ...any) ipc.Event {
	return ipc.Event{Type: ipc.EvError, Code: code, Message: fmt.Sprintf(format, a...)}
}

// handle は 1 要求を処理する。ジョブに結び付けた場合はその run を返す。
func (d *Daemon) handle(cl *client, req ipc.Request) *run {
	switch req.Op {
	case "service.start":
		return d.startServer(cl, req.Submit)
	case "service.list":
		cl.send(ipc.Result(d.serverViews()))
	case "service.audit":
		cl.send(ipc.Result(d.auditServers()))
	case "ping":
		cl.send(ipc.Result(map[string]any{"version": Version, "protocol": ipc.ProtocolVersion, "config_version": config.FileVersion, "database_version": store.SchemaVersion, "pid": os.Getpid(), "started_at": d.startedAt}))
	case "submit":
		if req.Submit == nil {
			cl.send(errEvent(core.ExitUsage, "submit がありません"))
			return nil
		}
		return d.submit(cl, *req.Submit)
	case "cancel":
		r := d.findRun(req.JobID)
		if r == nil {
			rec, ok, _ := d.store.GetJob(req.JobID)
			if ok {
				cl.send(errEvent(core.ExitUsage, "job %d は既に終了しています（%s）", req.JobID, rec.State))
			} else {
				cl.send(errEvent(core.ExitUsage, "job %d は見つかりません", req.JobID))
			}
			return nil
		}
		d.stopRun(r, core.StateCanceled, "devpool cancel により取り消しました")
		cl.send(ipc.Result(map[string]any{"canceled": req.JobID}))
	case "skip":
		d.handleSkip(cl, req)
	case "detach":
		// 依頼元が切断しても続行させる（--async 相当に切り替える）
		r := d.findRun(req.JobID)
		if r == nil {
			cl.send(errEvent(core.ExitUsage, "job %d は実行中・待機中ではありません", req.JobID))
			return nil
		}
		r.mu.Lock()
		r.async = true
		r.mu.Unlock()
		r.detach(cl)
		cl.send(ipc.Result(map[string]any{"detached": req.JobID}))
	case "result", "attach", "logs":
		return d.handleResult(cl, req)
	case "status":
		cl.send(ipc.Result(d.status(paramBool(req.Params, "fresh"))))
	case "ps":
		cl.send(ipc.Result(d.ps(paramBool(req.Params, "all"))))
	case "memory":
		cl.send(ipc.Result(d.memoryReport()))
	case "memory-report", "memory-samples":
		d.handleMemoryLog(cl, req)
	case "swap":
		d.mu.Lock()
		report := d.mem.Swap
		d.mu.Unlock()
		cl.send(ipc.Result(report))
	case "queue":
		cl.send(ipc.Result(d.queue()))
	case "history":
		var f store.HistoryFilter
		_ = json.Unmarshal(orEmpty(req.Params), &f)
		if req.Limit > 0 {
			f.Limit = req.Limit
		}
		if f.Limit == 0 {
			f.Limit = 30
		}
		recs, err := d.store.History(f)
		if err != nil {
			cl.send(errEvent(core.ExitInternal, "%v", err))
			return nil
		}
		views := make([]JobView, 0, len(recs))
		for _, r := range recs {
			views = append(views, jobViewFromRecord(r))
		}
		cl.send(ipc.Result(views))
	case "events":
		evs, err := d.store.Events(paramString(req.Params, "kind"), max(req.Limit, 50))
		if err != nil {
			cl.send(errEvent(core.ExitInternal, "%v", err))
			return nil
		}
		cl.send(ipc.Result(evs))
	case "config":
		d.mu.Lock()
		cfg, projects := d.cfg, d.projects
		d.mu.Unlock()
		cl.send(ipc.Result(map[string]any{"config": cfg, "projects": projects, "paths": d.paths}))
	case "reload":
		if err := d.reload(paramBool(req.Params, "reserve_only")); err != nil {
			cl.send(errEvent(core.ExitUsage, "設定の再読み込みに失敗しました: %v", err))
			return nil
		}
		d.mu.Lock()
		n := len(d.projects)
		d.mu.Unlock()
		cl.send(ipc.Result(map[string]any{"reloaded": true, "projects": n}))
	case "shutdown":
		cl.send(ipc.Result(map[string]any{"stopping": true}))
		cl.flush(time.Second)
		go d.Shutdown("devpool down")
	case "cleanup":
		cl.send(ipc.Result(d.cleanup(paramBool(req.Params, "dry_run"), paramInt(req.Params, "older_than_days", 7))))
	case "explain":
		res := d.resources()
		d.mu.Lock()
		msg := d.sched.Explain(req.JobID, res)
		d.mu.Unlock()
		out := map[string]any{"job_id": req.JobID, "explain": msg}
		if r := d.findRun(req.JobID); r != nil {
			if c := r.skipChoices(); len(c) > 0 {
				out["choices"] = c
			}
		}
		cl.send(ipc.Result(out))
	default:
		if handled := d.ext.handle(d, cl, req); handled {
			return nil
		}
		cl.send(errEvent(core.ExitUsage, "未対応の操作です: %s", req.Op))
	}
	return nil
}

func orEmpty(b json.RawMessage) []byte {
	if len(b) == 0 {
		return []byte("{}")
	}
	return b
}

func paramBool(p json.RawMessage, key string) bool {
	var m map[string]any
	if json.Unmarshal(orEmpty(p), &m) != nil {
		return false
	}
	v, _ := m[key].(bool)
	return v
}

func paramString(p json.RawMessage, key string) string {
	var m map[string]any
	if json.Unmarshal(orEmpty(p), &m) != nil {
		return ""
	}
	v, _ := m[key].(string)
	return v
}

func paramInt(p json.RawMessage, key string, def int) int {
	var m map[string]any
	if json.Unmarshal(orEmpty(p), &m) != nil {
		return def
	}
	if v, ok := m[key].(float64); ok {
		return int(v)
	}
	return def
}

// cleanupItem は cleanup の対象。
type cleanupItem struct {
	Path   string `json:"path"`
	Bytes  int64  `json:"bytes"`
	Reason string `json:"reason"`
}

func (c cleanupItem) String() string {
	return fmt.Sprintf("%s（%s, %s）", c.Path, core.FormatMB(float64(c.Bytes)/1024/1024), c.Reason)
}

// cleanup は古いログ・成果物・使われていない sandbox などを消す（devpool 管理下のディレクトリだけ）。
func (d *Daemon) cleanup(dry bool, days int) map[string]any {
	if days < 0 {
		days = 0
	}
	cutoff := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
	items := d.cleanupOutputs(dry, cutoff, days)
	items = append(items, d.ext.cleanup(d, dry, cutoff)...)
	var total int64
	var lines []string
	for _, it := range items {
		total += it.Bytes
		lines = append(lines, it.String())
	}
	if !dry {
		_ = d.store.AddEvent("info", "cleanup", fmt.Sprintf("items=%d bytes=%d", len(items), total))
	}
	notes := []string{"devpool 管理下（" + d.paths.Data + " と " + d.paths.Cache + "）だけを対象にします。管理対象外のプロセスや一時ファイルには触れません"}
	return map[string]any{"items": lines, "total": core.FormatMB(float64(total) / 1024 / 1024), "dry_run": dry, "notes": notes}
}

func (d *Daemon) findRun(id int64) *run {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.runs[id]
}

// handleResult は結果の取得・再接続・ログの表示。
func (d *Daemon) handleResult(cl *client, req ipc.Request) *run {
	if r := d.findRun(req.JobID); r != nil {
		if req.Op == "logs" && !req.Follow {
			r.mu.Lock()
			b := r.output.snapshot()
			r.mu.Unlock()
			replay(cl, req.JobID, b)
			cl.send(ipc.Result(jobViewFromRecord(r.snapshotRecord())))
			return nil
		}
		if req.Op == "result" && !req.Wait {
			cl.send(ipc.Result(jobViewFromRecord(r.snapshotRecord())))
			return nil
		}
		if req.Op == "result" && !req.Follow {
			// 出力の再生はせず、終了だけを待つ
			r.mu.Lock()
			if r.finished {
				ev := exitEvent(r.rec)
				r.mu.Unlock()
				cl.send(ev)
				return nil
			}
			if r.clients == nil {
				r.clients = map[*client]bool{}
			}
			r.clients[cl] = false
			r.detachedAt = time.Time{}
			r.mu.Unlock()
			cl.send(ipc.Event{Type: ipc.EvAttached, JobID: r.id, Message: fmt.Sprintf("job %d の終了を待っています", r.id)})
			return r
		}
		cl.send(ipc.Event{Type: ipc.EvAttached, JobID: r.id, Message: fmt.Sprintf("job %d に再接続しました", r.id)})
		r.attach(cl)
		return r
	}
	rec, ok, err := d.store.GetJob(req.JobID)
	if err != nil || !ok {
		cl.send(errEvent(core.ExitUsage, "job %d は見つかりません", req.JobID))
		return nil
	}
	if req.Op == "logs" || req.Follow {
		d.sendLog(cl, rec.LogPath, rec.ID)
	}
	if req.Op == "logs" {
		cl.send(ipc.Result(jobViewFromRecord(rec)))
		return nil
	}
	if req.Op == "result" && !req.Wait {
		cl.send(ipc.Result(jobViewFromRecord(rec)))
		return nil
	}
	// An ID identifies the exact input that was requested. A newer
	// snapshot can succeed even though this one never ran.
	cl.send(exitEvent(rec))
	return nil
}

func (r *run) snapshotRecord() store.JobRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec := r.rec
	if r.peakMB > rec.PeakMB {
		rec.PeakMB = r.peakMB
	}
	return rec
}

func (d *Daemon) sendLog(cl *client, path string, id int64) {
	replay(cl, id, d.retained(id, path))
}

func (d *Daemon) reload(reserveOnly bool) error {
	d.reloadMu.Lock()
	defer d.reloadMu.Unlock()
	cfg, err := config.Load(d.paths)
	if err != nil {
		return err
	}
	if reserveOnly {
		// 他の設定や編集中のプロジェクト定義を巻き込まない。
		d.mu.Lock()
		d.cfg.Resources.EmergencyReserveGB = cfg.Resources.EmergencyReserveGB
		res := d.withMemoryLocked(scheduler.Resources{})
		d.sched.UpdateBudgets(res.BudgetMB, res.ExclusiveBudgetMB)
		d.mu.Unlock()
		d.poke()
		_ = d.store.AddEvent("info", "config.reserve", fmt.Sprintf("reserve_mb=%d", res.EmergencyReserveMB))
		return nil
	}
	projects, err := config.LoadProjects(d.paths)
	if err != nil {
		return err
	}
	d.mu.Lock()
	// Browser manager holds a startup snapshot. Mixing new thresholds/slot
	// counts with its old limits could approve leases the manager cannot
	// grant. Keep the admission view and the manager in agreement.
	if !reflect.DeepEqual(d.cfg.Browser, cfg.Browser) {
		cfg.Warnings = append(cfg.Warnings, "browser: 設定変更は管理ジョブ終了後の daemon 再起動で反映されます")
		cfg.Browser = d.cfg.Browser
	}
	d.cfg = cfg
	d.projects = projects
	d.press.SetConfig(PressureConfig(cfg.Pressure))
	d.sched.SetConfig(schedulerConfig(cfg, projects))
	d.trimOutputs(time.Now(), cfg.Logs)
	d.mu.Unlock()
	d.poke()
	for _, w := range d.configWarnings() {
		d.logger.Printf("config warning: %s", w)
	}
	_ = d.store.AddEvent("info", "config.reload", fmt.Sprintf("projects=%d", len(projects)))
	return nil
}

// machineView は現在のメモリと予算。
func (d *Daemon) machineView() MachineView {
	d.mu.Lock()
	res := d.withMemoryLocked(scheduler.Resources{})
	mem := d.mem
	cpu := d.cpu
	if !res.Limits.LoadKnown {
		cpu.Measured = false
		cpu.BusyPermille = 0
	}
	running := d.sched.Running()
	d.mu.Unlock()
	mv := MachineView{Memory: mem, PhysicalMB: res.PhysicalMB, BudgetMB: res.BudgetMB, ExclusiveBudgetMB: res.ExclusiveBudgetMB,
		ReservedMB: res.ExternalReservedMB, ReservedCPUs: res.ExternalCPUs,
		CPU: cpu, Limits: res.Limits, Admission: res.VerificationState,
		EmergencyReserveMB: &res.EmergencyReserveMB, PressureSince: d.press.Since(), SampledAt: mem.At}
	for _, j := range running {
		if !j.UnderParent {
			mv.ReservedCPUs += max(1, j.Req.CPUs)
		}
		mv.ReservedMB += j.ReservedMB
		mv.MeasuredMB += j.MeasuredMB
	}
	return mv
}

func (d *Daemon) jobViews() (running, queued []JobView) {
	running, queued = []JobView{}, []JobView{}
	d.mu.Lock()
	jobs := d.sched.Jobs()
	runs := make(map[int64]*run, len(d.runs))
	for id, r := range d.runs {
		runs[id] = r
	}
	d.mu.Unlock()
	for _, j := range jobs {
		r, ok := runs[j.ID]
		if !ok {
			continue
		}
		rec := r.snapshotRecord()
		v := jobViewFromRecord(rec)
		v.EffPriority = j.EffPriority
		v.ReservedMB = j.ReservedMB
		v.MeasuredMB = j.MeasuredMB
		if j.PeakMB > v.PeakMB {
			v.PeakMB = j.PeakMB
		}
		v.WaitReason = j.WaitReason
		v.WaitCode = j.WaitCode
		v.CPUs = max(1, j.Req.CPUs)
		v.NeedCPUs = j.NeedCPUs
		v.MeasuredCPUs = j.MeasuredCPUs
		v.NeedMB = j.NeedMB
		v.Exclusive = j.Exclusive
		v.Attached = j.Attached
		r.mu.Lock()
		v.Clients = len(r.clients)
		v.Async = r.async
		if r.proc != nil {
			v.Processes = len(r.proc.Tracker.Known()) + 1
		}
		r.mu.Unlock()
		switch j.State {
		case core.StateRunning:
			running = append(running, v)
		case core.StateQueued:
			queued = append(queued, v)
		}
	}
	sort.Slice(running, func(a, b int) bool { return running[a].ID < running[b].ID })
	sort.Slice(queued, func(a, b int) bool {
		x, y := queued[a], queued[b]
		if x.EffPriority != y.EffPriority {
			return x.EffPriority > y.EffPriority
		}
		if !x.EnqueuedAt.Equal(y.EnqueuedAt) {
			return x.EnqueuedAt.Before(y.EnqueuedAt)
		}
		return x.ID < y.ID
	})
	return
}

// status は devpool status の内容をまとめる。
func (d *Daemon) status(fresh bool) StatusReport {
	d.mu.Lock()
	rep := d.lastScan
	at := d.lastScanAt
	d.mu.Unlock()
	if fresh || time.Since(at) > 10*time.Second {
		rep = d.refreshScan(fresh)
	}
	running, queued := d.jobViews()
	st := StatusReport{Version: Version, PID: os.Getpid(), StartedAt: d.startedAt, Machine: d.machineView(),
		Running: running, Queued: queued}
	if recs, err := d.store.History(store.HistoryFilter{Limit: 8}); err == nil {
		for _, r := range recs {
			if r.State.Terminal() {
				st.Recent = append(st.Recent, jobViewFromRecord(r))
			}
		}
	}
	st.Env = d.ext.status(d)
	st.Env.Servers = d.serverViews()
	st.Unmanaged = UnmanagedView{At: rep.At, RSSSumMB: rep.RSSSumMB, FootSumMB: rep.FootSumMB}
	for _, p := range rep.Processes {
		if !p.Managed {
			st.Unmanaged.Processes = append(st.Unmanaged.Processes, p)
		}
	}
	st.Unmanaged.Browsers = rep.Browsers
	st.Agents = agentViews(rep, append(append([]JobView{}, running...), queued...))
	st.Notices = d.notices(st)
	return st
}

// agentViews はエージェントのセッションごとにプロセスとジョブを集計する。
func agentViews(rep scan.Report, jobs []JobView) []AgentView {
	type key struct{ agent, session string }
	m := map[key]*AgentView{}
	get := func(agent, session string) *AgentView {
		if agent == "" {
			agent = "unknown"
		}
		k := key{agent, session}
		if v, ok := m[k]; ok {
			return v
		}
		v := &AgentView{Agent: agent, Session: session}
		m[k] = v
		return v
	}
	for _, p := range rep.Processes {
		if p.Agent == "" {
			continue
		}
		v := get(p.Agent, p.Session)
		v.Processes++
		v.MemoryMB += p.MemoryMB
		if p.Worktree != "" && !containsStr(v.Worktrees, p.Worktree) {
			v.Worktrees = append(v.Worktrees, p.Worktree)
		}
	}
	for _, b := range rep.Browsers {
		if b.Agent == "" {
			continue
		}
		v := get(b.Agent, b.Session)
		v.Browsers++
		v.MemoryMB += b.TotalMB
	}
	for _, j := range jobs {
		if j.Agent == "" {
			continue
		}
		v := get(j.Agent, j.Session)
		v.Jobs = append(v.Jobs, j.ID)
	}
	out := make([]AgentView, 0, len(m))
	for _, v := range m {
		out = append(out, *v)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].MemoryMB > out[b].MemoryMB })
	return out
}

func containsStr(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// notices は状況に応じた注意書き。
func (d *Daemon) notices(st StatusReport) []string {
	out := d.configWarnings()
	m := st.Machine.Memory
	if m.KernelLevel >= 2 {
		out = append(out, fmt.Sprintf("macOS のメモリプレッシャーが %s です（kern level %d）", map[int]string{2: "WARNING", 4: "CRITICAL"}[m.KernelLevel], m.KernelLevel))
	}
	if sw := m.Swap; sw != nil {
		if sw.OutWarning {
			out = append(out, "スワップアウトが続いたため警告中です。回復は安定後に判定します（devpool events --kind swap）")
		}
		if sw.UsageHigh && sw.Usage != nil {
			out = append(out, fmt.Sprintf("スワップ使用量の通知中（%.1f MiB）。使用量だけではジョブを停止しません", sw.Usage.UsedMiB))
		}
	}
	var orphan float64
	n := 0
	for _, p := range st.Unmanaged.Processes {
		if p.Orphan {
			orphan += p.MemoryMB
			n++
		}
	}
	if n > 0 {
		out = append(out, fmt.Sprintf("親プロセスが終了した管理対象外のプロセスが %d 個（%s）あります。devpool は停止しません。不要なら各自で終了してください（devpool ps --all）", n, core.FormatMB(orphan)))
	}
	unmanagedBrowsers := 0
	for _, b := range st.Unmanaged.Browsers {
		if !b.Managed {
			unmanagedBrowsers++
		}
	}
	if unmanagedBrowsers > 1 {
		out = append(out, fmt.Sprintf("devpool 管理外のブラウザが %d 個動いています（devpool browser ps）", unmanagedBrowsers))
	}
	return out
}

// ps は devpool が所有するプロセスと、必要なら管理対象外の重いプロセスを返す。
func (d *Daemon) ps(all bool) []ProcView {
	table := d.processTable(true)
	tree := procmgr.NewProcessTree(table)
	byPID := map[int]core.ProcInfo{}
	for _, p := range table {
		byPID[p.PID] = p
	}
	var out []ProcView
	seen := map[int]bool{}
	d.mu.Lock()
	runs := make([]*run, 0, len(d.runs))
	for _, r := range d.runs {
		runs = append(runs, r)
	}
	d.mu.Unlock()
	now := time.Now()
	for _, r := range runs {
		r.mu.Lock()
		proc := r.proc
		kind, state := r.rec.Kind, r.rec.State
		wt := r.rec.WorktreeName
		r.mu.Unlock()
		if proc == nil {
			continue
		}
		for _, m := range tree.Members(proc.Owner, proc.Tracker) {
			seen[m.PID] = true
			command := redact.CommandLine(m.Args, 160)
			if r.server != nil {
				command = "server " + r.server.inputs.Role
			}
			out = append(out, ProcView{Owner: fmt.Sprintf("job:%d", r.id), PID: m.PID, PPID: m.PPID, PGID: m.PGID, Name: m.Name,
				Command: command, MemoryMB: memOf(m), CPU: m.CPUPercent, ElapsedS: now.Sub(m.StartTime).Seconds(),
				Verified: true, Worktree: wt, JobKind: string(kind), JobState: string(state)})
		}
	}
	for pid, owner := range d.ext.managedPIDs() {
		if seen[pid] {
			continue
		}
		m, ok := byPID[pid]
		if !ok {
			continue
		}
		seen[pid] = true
		out = append(out, ProcView{Owner: owner, PID: m.PID, PPID: m.PPID, PGID: m.PGID, Name: m.Name,
			Command: redact.CommandLine(m.Args, 160), MemoryMB: memOf(m), CPU: m.CPUPercent, ElapsedS: now.Sub(m.StartTime).Seconds(), Verified: true})
	}
	if all {
		rep := d.refreshScan(false)
		for _, p := range rep.Processes {
			if seen[p.PID] || p.Managed {
				continue
			}
			out = append(out, ProcView{Owner: "unmanaged", PID: p.PID, PPID: p.PPID, PGID: p.PGID, Name: p.Name, Command: p.Command,
				MemoryMB: p.MemoryMB, CPU: p.CPUPercent, ElapsedS: now.Sub(p.StartTime).Seconds(), Worktree: p.Worktree,
				Category: p.Category, Unmanaged: true})
		}
	}
	sort.SliceStable(out, func(a, b int) bool {
		if out[a].Unmanaged != out[b].Unmanaged {
			return !out[a].Unmanaged
		}
		return out[a].MemoryMB > out[b].MemoryMB
	})
	return out
}

// memoryReport はメモリの内訳。RSS の単純合計と物理メモリの使用量を区別して示す。
func (d *Daemon) memoryReport() MemoryReport {
	rep := d.refreshScan(false)
	mr := MemoryReport{Machine: d.machineView(), ByCategory: usageByCategory(rep), ByWorktree: map[string]float64{},
		RSSSumMB: rep.RSSSumMB, FootSumMB: rep.FootSumMB}
	for _, p := range rep.Processes {
		if p.Worktree != "" {
			mr.ByWorktree[p.Worktree] += p.MemoryMB
		}
		if p.Managed {
			mr.ManagedMB += p.MemoryMB
		} else {
			mr.UnmanagedMB += p.MemoryMB
		}
	}
	for _, b := range rep.Browsers {
		if b.Managed {
			mr.ManagedMB += b.TotalMB
		} else {
			mr.UnmanagedMB += b.TotalMB
		}
	}
	top := append([]scan.Proc{}, rep.Processes...)
	sort.Slice(top, func(a, b int) bool { return top[a].MemoryMB > top[b].MemoryMB })
	if len(top) > 25 {
		top = top[:25]
	}
	mr.Top = top
	m := mr.Machine.Memory
	mr.Notes = []string{
		fmt.Sprintf("物理メモリの使用量（Activity Monitor の「使用済みメモリ」と同じ定義）: %s = アプリ %s + wired %s + 圧縮 %s",
			core.FormatMB(float64(m.UsedMB)), core.FormatMB(float64(m.AppMB)), core.FormatMB(float64(m.WiredMB)), core.FormatMB(float64(m.CompressedMB))),
		fmt.Sprintf("プロセスごとの値は phys_footprint（圧縮・スワップに退避された分を含む）です。合計 %s は物理メモリの使用量と一致しません", core.FormatMB(mr.FootSumMB)),
		fmt.Sprintf("RSS の単純合計 %s は共有ページを重複して数え、圧縮・スワップ分を含みません", core.FormatMB(mr.RSSSumMB)),
		"スワップの判定には書き出し速度を使います。使用量の増減は入出力の合計とは一致しません。",
	}
	return mr
}

// QueueReport は devpool queue の応答。
type QueueReport struct {
	Machine MachineView `json:"machine"`
	Running []JobView   `json:"running"`
	Queued  []JobView   `json:"queued"`
	Explain []string    `json:"explain"`
}

func (d *Daemon) queue() QueueReport {
	running, queued := d.jobViews()
	q := QueueReport{Machine: d.machineView(), Running: running, Queued: queued, Explain: []string{}}
	res := d.resources()
	for _, j := range queued {
		d.mu.Lock()
		msg := d.sched.Explain(j.ID, res)
		d.mu.Unlock()
		q.Explain = append(q.Explain, fmt.Sprintf("job %d: %s", j.ID, msg))
	}
	return q
}

// configWarnings は設定とプロジェクト定義の読み込み時の警告（未知のキーなど）。
func (d *Daemon) configWarnings() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := append([]string{}, d.cfg.Warnings...)
	for _, pr := range d.projects {
		for _, w := range pr.Warnings {
			out = append(out, fmt.Sprintf("プロジェクト %s: %s", pr.Name, w))
		}
	}
	return out
}
