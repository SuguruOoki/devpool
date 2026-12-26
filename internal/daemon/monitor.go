package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/ipc"
	"github.com/SuguruOoki/devpool/internal/memlog"
	"github.com/SuguruOoki/devpool/internal/procmgr"
	"github.com/SuguruOoki/devpool/internal/scan"
	"github.com/SuguruOoki/devpool/internal/scheduler"
	"github.com/SuguruOoki/devpool/internal/store"
	"github.com/SuguruOoki/devpool/internal/sysinfo"
)

// monitorLoop はメモリの監視・実測・スケジューリング・タイムアウト・回収を行う。
func (d *Daemon) monitorLoop() {
	defer d.wg.Done()
	d.mu.Lock()
	interval := time.Duration(min(2, d.cfg.Resources.MonitorIntervalSeconds)) * time.Second
	d.mu.Unlock()
	if interval <= 0 {
		interval = 2 * time.Second
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	d.sampleMemory(interval)
	d.measure()
	d.scheduleOnce()
	lastPrune := time.Now()
	d.expireOutputs(lastPrune)
	lastScan := time.Time{}
	for {
		select {
		case <-d.ctx.Done():
			return
		case <-tick.C:
			d.sampleMemory(interval)
			d.measure()
			d.checkDeadlines()
			d.scheduleOnce()
			if time.Since(lastScan) > 30*time.Second {
				d.refreshScan(false)
				lastScan = time.Now()
			}
			d.recordMemory(time.Now())
			if time.Since(lastPrune) > 5*time.Minute {
				d.mu.Lock()
				d.sched.Prune(time.Now().Add(-10 * time.Minute))
				d.mu.Unlock()
				_ = d.store.PruneMemorySamples(time.Now().Add(-memlog.Retention))
				d.expireOutputs(time.Now())
				lastPrune = time.Now()
			}
			d.ext.tick(d)
		case <-d.kick:
			d.scheduleOnce()
		}
	}
}

// sampleMemory はマシン全体のメモリを測り、プレッシャーの段階を更新する。
func (d *Daemon) sampleMemory(interval time.Duration) {
	cpu := d.cpuSampler.Sample()
	s, raw, err := sysinfo.MemorySnapshot()
	report := d.swap.Observe(raw, d.press.Config(), interval)
	report.Source = "daemon"
	d.mu.Lock()
	prev := d.mem
	d.mu.Unlock()
	if err != nil {
		// RAM の古い値を新たな観測として扱わない。容量は別に取得できる場合がある。
		d.logger.Printf("memory sample: %v", err)
		s = prev
		s.SwapOutsPerSec = 0
		if report.Usage != nil {
			s.SwapUsedMB = int64(report.Usage.UsedMiB)
			s.SwapTotalMB = int64(report.Usage.TotalMiB)
		} else {
			s.SwapUsedMB, s.SwapTotalMB = 0, 0
		}
	}
	s.Swap = &report
	if report.Rates != nil {
		s.SwapOutsPerSec = report.Rates.OutPagesPerSec
	}
	if err == nil {
		s.Pressure = d.press.Observe(s)
	}
	d.mu.Lock()
	d.mem = s
	d.cpu = cpu
	d.recordSwapOut(report)
	pc := d.press.Config()
	known := err == nil && s.PhysicalMB > 0 && (!pc.UseKernelLevel || s.KernelLevel == 1 || s.KernelLevel == 2 || s.KernelLevel == 4)
	d.gate.Sample(time.Now(), known, d.press.LastCandidate(), pc.RecoveryStable)
	d.mu.Unlock()
	for _, e := range swapEvents(prev.Swap, report) {
		d.logger.Printf("%s: %s", e.Kind, e.Message)
		_ = d.store.AddEvent(e.Level, e.Kind, e.Message)
	}
	if s.Pressure != prev.Pressure {
		usage := "unknown"
		if report.Usage != nil {
			usage = core.FormatMB(report.Usage.UsedMiB)
		}
		msg := fmt.Sprintf("memory pressure %s -> %s (used %s / avail %s / swap %s / kernel level %d)",
			prev.Pressure, s.Pressure, core.FormatMB(float64(s.UsedMB)), core.FormatMB(float64(s.AvailableMB)), usage, s.KernelLevel)
		d.logger.Print(msg)
		_ = d.store.AddEvent(levelFor(s.Pressure), "pressure", msg)
	}
}

// swapEvents は状態が変わったときだけ記録する。各サンプルはディスクに残さない。
func swapEvents(prev *core.SwapReport, r core.SwapReport) []store.Event {
	if prev == nil {
		prev = &core.SwapReport{}
	}
	var events []store.Event
	if prev.OutWarning != r.OutWarning && r.Rates != nil && r.WarnOutMiBPerSec > 0 {
		level, kind, label := "info", "swap.out.recovered", "スワップアウトが落ち着きました"
		if r.OutWarning {
			level, kind, label = "warn", "swap.out.warning", "スワップアウトが続いています"
		}
		events = append(events, store.Event{Level: level, Kind: kind, Message: fmt.Sprintf("%s（OUT %.2f MiB/s、IN %.2f MiB/s、基準 %.2f MiB/s）", label, r.Rates.OutMiBPerSec, r.Rates.InMiBPerSec, r.WarnOutMiBPerSec)})
	}
	if prev.UsageHigh != r.UsageHigh && r.Usage != nil && r.WarnUsedMiB > 0 {
		kind, label := "swap.usage.recovered", "スワップ使用量が基準を下回りました"
		if r.UsageHigh {
			kind, label = "swap.usage.high", "スワップ使用量が基準に達しました"
		}
		events = append(events, store.Event{Level: "info", Kind: kind, Message: fmt.Sprintf("%s（使用 %.1f MiB、基準 %.1f MiB）", label, r.Usage.UsedMiB, r.WarnUsedMiB)})
	}
	return events
}

func levelFor(p core.Pressure) string {
	switch p {
	case core.PressureCritical:
		return "error"
	case core.PressureWarning:
		return "warn"
	}
	return "info"
}

// processTable はプロセス表を取る（Sampler は CPU 使用率の前回値を持つため直列化する）。
func (d *Daemon) processTable(withArgs bool) []core.ProcInfo {
	d.sampleMu.Lock()
	defer d.sampleMu.Unlock()
	t, err := d.sampler.ProcessTable(sysinfo.Options{WithArgs: withArgs, OnlyUID: os.Getuid()})
	if err != nil {
		d.logger.Printf("process table: %v", err)
	}
	return t
}

// measure は実行中ジョブのプロセス群の物理フットプリントを測り、スケジューラに反映する。
func (d *Daemon) measure() {
	d.mu.Lock()
	runs := make([]*run, 0, len(d.runs))
	for _, r := range d.runs {
		runs = append(runs, r)
	}
	d.mu.Unlock()
	var tree *procmgr.ProcessTree
	for _, r := range runs {
		r.mu.Lock()
		proc := r.proc
		r.mu.Unlock()
		if proc == nil {
			continue
		}
		if tree == nil {
			tree = procmgr.NewProcessTree(d.processTable(false))
		}
		ms := tree.Members(proc.Owner, proc.Tracker)
		fresh := newMembers(proc.Tracker, ms)
		proc.Tracker.Add(ms)
		r.mu.Lock()
		if r.trackingClosed || r.finished || r.proc != proc {
			r.mu.Unlock()
			continue
		}
		for _, m := range fresh {
			if m.PID == proc.Owner.PID {
				continue
			}
			// daemon が異常終了しても次回起動時に回収できるよう、子孫も所有記録に残す
			_ = d.store.PutOwned(fmt.Sprintf("job:%d:pid:%d", r.id, m.PID), core.Ownership{
				PID: m.PID, PGID: m.PGID, StartTime: m.StartTime, Token: proc.Owner.Token, Role: "job-child", RefID: fmt.Sprint(r.id),
			})
		}
		r.mu.Unlock()
		var mb, busy float64
		for _, m := range ms {
			mb += memOf(m)
			if m.CPUPercent > 0 {
				busy += m.CPUPercent
			}
		}
		cur := int64(mb + 0.5)
		r.mu.Lock()
		if cur > r.peakMB {
			r.peakMB = cur
		}
		peak := r.peakMB
		r.mu.Unlock()
		d.mu.Lock()
		d.sched.UpdateMeasured(r.id, cur)
		d.sched.UpdateCPU(r.id, int(busy/100))
		d.mu.Unlock()
		_ = peak
	}
	for _, r := range runs {
		d.ext.measureRun(d, r)
	}
}

func memOf(p core.ProcInfo) float64 {
	if p.FootprintMB > 0 {
		return p.FootprintMB
	}
	if p.RSSMB > 0 {
		return p.RSSMB
	}
	return 0
}

func newMembers(t *procmgr.Tracker, ms []core.ProcInfo) []core.ProcInfo {
	known := map[int]time.Time{}
	for _, k := range t.Known() {
		known[k.PID] = k.Start
	}
	var out []core.ProcInfo
	for _, m := range ms {
		if st, ok := known[m.PID]; ok && st.Equal(m.StartTime) {
			continue
		}
		out = append(out, m)
	}
	return out
}

// checkDeadlines はタイムアウトと、依頼元が切断したジョブの猶予切れを処理する。
func (d *Daemon) checkDeadlines() {
	now := time.Now()
	d.mu.Lock()
	grace := time.Duration(d.cfg.Scheduler.DetachGraceSeconds) * time.Second
	runs := make([]*run, 0, len(d.runs))
	for _, r := range d.runs {
		runs = append(runs, r)
	}
	d.mu.Unlock()
	for _, r := range runs {
		if r.server != nil {
			d.monitorServer(r, now)
			continue
		}
		r.mu.Lock()
		deadline, detachedAt, async, finished, started := r.deadline, r.detachedAt, r.async, r.finished, !r.rec.StartedAt.IsZero()
		longLived := r.longLived
		r.mu.Unlock()
		if finished {
			continue
		}
		if !deadline.IsZero() && now.After(deadline) && started {
			d.stopRun(r, core.StateTimedOut, fmt.Sprintf("タイムアウトしました（%s）", deadline.Sub(r.rec.StartedAt).Round(time.Second)))
			continue
		}
		if !deadline.IsZero() && now.After(deadline) && !started {
			d.stopRun(r, core.StateTimedOut, "待機中にタイムアウトしました（--timeout を延ばすか devpool queue で混雑を確認してください）")
			continue
		}
		if !async && !longLived && !detachedAt.IsZero() && grace > 0 && now.Sub(detachedAt) > grace {
			d.stopRun(r, core.StateCanceled, fmt.Sprintf("依頼元が切断して %s 経ったため取り消しました（結果だけ欲しい場合は --async）", grace))
		}
	}
}

// runTags はジョブの種別とタグ（排他規則の判定に使うもの）。
func runTags(r *run) []string {
	tags := append([]string{string(r.rec.Kind)}, r.kindCfg.Tags...)
	if r.rec.Kind == core.KindPreview && (r.req.Extra["watch"] == "1" || r.server != nil && r.server.inputs.Watch) {
		tags = append(tags, "preview:watch")
	}
	if r.req.Headed {
		tags = append(tags, string(r.rec.Kind)+":headed")
	}
	return tags
}

// conflictsWith は tag と排他規則で組になるジョブを探す。running が true なら実行中、false なら待機中のもの。
// 戻り値は人間向けの説明（例: "job 12（typecheck-full）"）。
func (d *Daemon) conflictsWith(tag string, running bool) []string {
	pairs := map[string]bool{}
	d.mu.Lock()
	conflicts := d.cfg.Conflicts
	d.mu.Unlock()
	for _, c := range conflicts {
		if len(c) != 2 {
			continue
		}
		if c[0] == tag {
			pairs[c[1]] = true
		}
		if c[1] == tag {
			pairs[c[0]] = true
		}
	}
	if len(pairs) == 0 {
		return nil
	}
	// The scheduler publishes immutable copies of state and tags. In
	// particular, a reserved job owns its resources before startRun runs.
	jobs := d.sched.Queued()
	if running {
		jobs = d.sched.Running()
	}
	var out []string
	for _, j := range jobs {
		for _, t := range j.Req.Tags {
			if pairs[t] {
				out = append(out, fmt.Sprintf("job %d（%s）", j.ID, j.Req.Kind))
				break
			}
		}
	}
	sort.Strings(out)
	return out
}

// externalResources は d.mu の外で拡張機能と外部ロックの状態を集める。
func (d *Daemon) externalResources() scheduler.Resources {
	return scheduler.Resources{
		ReclaimableMB: d.ext.reclaimableMB(),
		ExternalHolds: d.externalHolds(),
	}
}

// withMemoryLocked は予備の変更と開始判定の間に古い予算が入らないように、
// d.mu を保持したまま最新のメモリと予算を取り込む。
func (d *Daemon) withMemoryLocked(res scheduler.Resources) scheduler.Resources {
	res.Now = time.Now()
	d.direct.charge(&res)
	res.Pressure = d.mem.Pressure
	res.UsedMB = d.mem.UsedMB
	cpu := d.cpu
	if cpu.At.IsZero() || res.Now.Before(cpu.At) || res.Now.Sub(cpu.At) > 6*time.Second {
		cpu.Measured = false
	}
	l := d.cfg.Limits(d.mem.PhysicalMB, cpu)
	res.Limits = &l
	res.PhysicalMB = l.PhysicalMiB
	res.BudgetMB = l.NormalMiB
	res.ExclusiveBudgetMB = l.ExclusiveMiB
	res.EmergencyReserveMB = l.ReserveMiB
	res.VerificationState = d.gate.Current(res.Now, 6*time.Second)
	if d.mem.At.IsZero() || res.Now.Before(d.mem.At) || res.Now.Sub(d.mem.At) > 6*time.Second {
		res.VerificationState = "unknown"
	}
	res.VerificationMB = d.mem.VerificationMB
	if time.Since(d.lastScanAt) > 6*time.Second {
		res.VerificationHold = "管理外の処理を再確認中"
	} else {
		res.VerificationHold = externalHold(d.lastScan)
	}
	return res
}

func (d *Daemon) resources() scheduler.Resources {
	res := d.externalResources()
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.withMemoryLocked(res)
}

// scheduleOnce はスケジューラに開始・回収・中断を決めさせて実行する。
func (d *Daemon) scheduleOnce() {
	d.refreshBeforeAdmission()
	res := d.externalResources()
	d.mu.Lock()
	dec := d.sched.Schedule(d.withMemoryLocked(res))
	var start []*run
	for _, id := range dec.Start {
		if r, ok := d.runs[id]; ok {
			start = append(start, r)
		}
	}
	type rej struct {
		r   *run
		why string
	}
	var rejected []rej
	for _, id := range dec.Rejected {
		if r, ok := d.runs[id]; ok {
			j, _ := d.sched.Get(id)
			rejected = append(rejected, rej{r, j.WaitReason})
		}
	}
	var preempt []*run
	for _, id := range dec.Preempt {
		if r, ok := d.runs[id]; ok {
			preempt = append(preempt, r)
		}
	}
	queued := d.sched.Queued()
	d.mu.Unlock()
	for _, x := range rejected {
		d.finishRun(x.r, core.StateRejected, core.ExitTempFail, x.why, 0)
	}
	for _, r := range preempt {
		d.stopRun(r, core.StateResourceExhausted, "メモリが Critical のため、管理下の処理を中断しました")
	}
	for _, kind := range dec.Reclaim {
		d.ext.reclaim(d, kind)
	}
	for _, r := range start {
		d.startRun(r)
	}
	// 待機理由が変わったら依頼元に知らせる
	for _, j := range queued {
		d.mu.Lock()
		r, ok := d.runs[j.ID]
		d.mu.Unlock()
		if !ok {
			continue
		}
		r.mu.Lock()
		changed := r.lastWait != j.WaitReason
		r.lastWait = j.WaitReason
		r.mu.Unlock()
		if changed && j.WaitReason != "" {
			msg := j.WaitReason
			if j.NeedMB > 0 {
				msg += fmt.Sprintf("（あと %s 必要）", core.FormatMB(float64(j.NeedMB)))
			}
			if j.NeedMB > 0 {
				// メモリ待ちは長引きやすいので、最初に選べる対応を知らせる
				choices := r.skipChoices()
				r.mu.Lock()
				first := !r.offered
				r.offered = true
				r.mu.Unlock()
				if first && len(choices) > 0 {
					msg += "\n  " + strings.Join(choices, "\n  ")
				}
			}
			r.broadcast(ipc.Event{Type: ipc.EvQueued, JobID: r.id, Message: msg})
		}
	}
}

// externalHolds は devpool 外のロック保持を調べる。
// ロックファイルは既存のものだけを読み取り専用で開き、非ブロッキングで確かめてすぐ解放する。
func (d *Daemon) externalHolds() map[string]string {
	out := map[string]string{}
	d.mu.Lock()
	projects := d.projects
	d.mu.Unlock()
	for _, p := range projects {
		lb := p.HeavyTaskLock
		if lb.Dir == "" {
			continue
		}
		dir := lb.Dir
		slots := lb.Slots
		if slots <= 0 {
			continue
		}
		held := 0
		for i := 0; i < slots; i++ {
			if lockHeld(filepath.Join(dir, fmt.Sprintf("slot-%d.lock", i))) {
				held++
			}
		}
		if held >= slots && !d.ownsHeavyLock(p.Name) {
			out["heavy:"+p.Name] = fmt.Sprintf("%s の heavy-task-lock が devpool 外で保持されています（%s）", p.Name, dir)
		}
	}
	return out
}

// ownsHeavyLock は devpool が実行中のジョブがそのプロジェクトの heavy-task-lock を持っている可能性があるか。
func (d *Daemon) ownsHeavyLock(project string) bool {
	for _, j := range d.sched.Running() {
		if j.Req.Project == project && j.Req.Kind.IsHeavy() {
			return true
		}
	}
	return false
}

func lockHeld(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return true
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}

// refreshScan は管理対象外を含む重いプロセスの観測を更新する。
func (d *Daemon) refreshScan(withPorts bool) scan.Report {
	managed := d.managedPIDs()
	d.mu.Lock()
	unmanaged := d.cfg.Unmanaged
	d.mu.Unlock()
	d.sampleMu.Lock()
	rep, err := scan.Scan(d.sampler, scan.Options{
		Watch: unmanaged.Watch, ThresholdMB: float64(unmanaged.HeavyThresholdMB),
		ManagedPIDs: managed, WithPorts: withPorts,
	})
	d.sampleMu.Unlock()
	if err != nil {
		d.logger.Printf("scan: %v", err)
		return rep
	}
	d.mu.Lock()
	d.lastScan = rep
	d.lastScanAt = time.Now()
	d.mu.Unlock()
	return rep
}

// managedPIDs は devpool が所有するプロセスの PID → 管理者。
func (d *Daemon) managedPIDs() map[int]string {
	out := map[int]string{}
	d.mu.Lock()
	runs := make([]*run, 0, len(d.runs))
	for _, r := range d.runs {
		runs = append(runs, r)
	}
	d.mu.Unlock()
	for _, r := range runs {
		r.mu.Lock()
		proc := r.proc
		r.mu.Unlock()
		if proc == nil {
			continue
		}
		if procmgr.Verify(proc.Owner) {
			out[proc.Owner.PID] = fmt.Sprintf("job:%d", r.id)
		}
		for _, k := range proc.Tracker.Known() {
			if b, err := sysinfo.GetBasic(k.PID); err == nil && b.UID == os.Getuid() && b.StartTime.Equal(k.Start) {
				out[k.PID] = fmt.Sprintf("job:%d", r.id)
			}
		}
	}
	for pid, who := range d.ext.managedPIDs() {
		out[pid] = who
	}
	return out
}

func externalHold(rep scan.Report) string {
	for _, p := range rep.Processes {
		if p.Managed {
			continue
		}
		switch p.Category {
		case "typescript", "esbuild", "vitest", "turbo", "playwright", "vite":
			return fmt.Sprintf("管理外の重い処理を観測中（%s pid=%d、%.0f MiB）", p.Category, p.PID, p.MemoryMB)
		}
	}
	return ""
}

// Recheck external work before starting a strict job and while it waits.
// Never signal, attach to or connect a debugger to an unmanaged process.
func (d *Daemon) refreshBeforeAdmission() {
	d.mu.Lock()
	queued := false
	for _, j := range d.sched.Queued() {
		if j.Req.Verification {
			queued = true
			break
		}
	}
	stale := time.Since(d.lastScanAt) > 2*time.Second
	d.mu.Unlock()
	if queued && stale {
		d.refreshScan(false)
	}
}

func (d *Daemon) recordSwapOut(r core.SwapReport) {
	if r.Rates != nil {
		d.swapOutKnown = true
		d.swapOutMiB += r.Rates.OutMiBPerSec * r.Rates.Seconds
	}
}
