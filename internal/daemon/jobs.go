package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/SuguruOoki/devpool/internal/cachekey"
	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/estimator"
	"github.com/SuguruOoki/devpool/internal/ipc"
	"github.com/SuguruOoki/devpool/internal/procmgr"
	"github.com/SuguruOoki/devpool/internal/redact"
	"github.com/SuguruOoki/devpool/internal/sandbox"
	"github.com/SuguruOoki/devpool/internal/scheduler"
	"github.com/SuguruOoki/devpool/internal/store"
	"github.com/SuguruOoki/devpool/internal/worktree"
)

// run は 1 つのジョブの実行時の状態（メモリ上のみ。環境変数を含むため永続化しない）。
type run struct {
	server         *serverRun
	trackingClosed bool
	mu             sync.Mutex
	id             int64
	rec            store.JobRecord
	req            ipc.SubmitRequest
	proj           *config.Project
	kindCfg        config.KindConfig
	wt             worktree.Info
	clients        map[*client]bool // true to receive live output, false for status only
	output         *outputBuffer
	proc           *procmgr.Proc
	cancelCtx      context.CancelFunc
	ctx            context.Context
	stopState      core.JobState // 停止を指示したときの最終状態
	stopMsg        string
	deadline       time.Time
	detachedAt     time.Time
	async          bool
	finished       bool
	done           chan struct{}
	peakMB         int64
	prepared       *prepared // sandbox モードの準備結果（拡張機能が埋める）
	longLived      bool
	pinned         bool
	onFinish       []func()
	lastWait       string       // 直近に通知した待機理由
	offered        bool         // 待機中に選べる対応を通知済みか
	skipKind       core.JobKind // git commit のフック内で省略する検査
}

// client は CLI の 1 接続（または daemon 内部の依頼元）。
type client struct {
	sink   func(ipc.Event) error
	out    chan ipc.Event
	closed chan struct{}
	once   sync.Once
	drops  atomic.Int64
}

func newClient(c *ipc.Conn) *client {
	return newSinkClient(func(ev ipc.Event) error { return c.Send(ev) })
}

// newSinkClient はイベントを関数に渡す依頼元を作る（preview の起動など daemon 内部の投入に使う）。
func newSinkClient(sink func(ipc.Event) error) *client {
	cl := &client{sink: sink, out: make(chan ipc.Event, 2048), closed: make(chan struct{})}
	go func() {
		for {
			select {
			case ev := <-cl.out:
				if err := cl.sink(ev); err != nil {
					cl.close()
					return
				}
			case <-cl.closed:
				return
			}
		}
	}()
	return cl
}

func (cl *client) close() { cl.once.Do(func() { close(cl.closed) }) }

// send はイベントを送る。出力イベントは詰まったら捨てる（再表示用の出力は設定で上限を設ける）。
// 終了などの重要なイベントは待ってでも送る。
func (cl *client) send(ev ipc.Event) {
	select {
	case <-cl.closed:
		return
	default:
	}
	if ev.Type == ipc.EvOutput {
		select {
		case cl.out <- ev:
		default:
			cl.drops.Add(1)
		}
		return
	}
	select {
	case cl.out <- ev:
	case <-cl.closed:
	case <-time.After(10 * time.Second):
	}
}

// flush は送信待ちのイベントを書き終えるまで待つ（最大 timeout）。
func (cl *client) flush(timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if len(cl.out) == 0 {
			time.Sleep(20 * time.Millisecond)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (r *run) broadcast(ev ipc.Event) {
	r.mu.Lock()
	cls := make([]*client, 0, len(r.clients))
	for c := range r.clients {
		cls = append(cls, c)
	}
	r.mu.Unlock()
	for _, c := range cls {
		c.send(ev)
	}
}

// attach はクライアントを結び付け、これまでの出力を再生する。
func (r *run) attach(cl *client) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.clients == nil {
		r.clients = map[*client]bool{}
	}
	replay(cl, r.id, r.output.snapshot())
	if r.finished {
		cl.send(exitEvent(r.rec))
		return
	}
	r.clients[cl] = true
	r.detachedAt = time.Time{}
}

func (r *run) detach(cl *client) (remaining int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.clients, cl)
	if r.server != nil {
		delete(r.server.leases, cl)
		if r.server.primary == cl {
			r.server.primary = nil
		}
	}
	if len(r.clients) == 0 && !r.finished {
		r.detachedAt = time.Now()
	}
	return len(r.clients)
}

// write は出力をログに書き、接続中のクライアントへ送る。
func (r *run) write(stream string, b []byte) {
	r.mu.Lock()
	r.output.write(stream, b)
	cls := make([]*client, 0, len(r.clients))
	for c, follow := range r.clients {
		if !follow || (r.server != nil && c != r.server.primary) {
			continue
		}
		cls = append(cls, c)
	}
	r.mu.Unlock()
	ev := ipc.Event{Type: ipc.EvOutput, JobID: r.id, Stream: stream, Data: append([]byte{}, b...)}
	for _, c := range cls {
		c.send(ev)
	}
}

type streamWriter struct {
	r      *run
	stream string
}

func (w *streamWriter) Write(b []byte) (int, error) {
	w.r.write(w.stream, b)
	return len(b), nil
}

// submit は投入要求を処理する。戻り値の run に cl が結び付けられる（nil なら応答済み）。
func (d *Daemon) submit(cl *client, req ipc.SubmitRequest) *run {
	return d.submitRun(cl, req, nil)
}

func (d *Daemon) submitRun(cl *client, req ipc.SubmitRequest, server *serverRun) *run {
	reject := func(code int, state core.JobState, msg string) *run {
		cl.send(ipc.Event{Type: ipc.EvRejected, Code: code, State: string(state), Message: msg})
		return nil
	}
	cwd := req.Cwd
	if cwd == "" || !filepath.IsAbs(cwd) {
		return reject(core.ExitUsage, core.StateRejected, "cwd は絶対パスで指定してください")
	}
	kind, err := core.ParseKind(req.Kind)
	if err != nil {
		return reject(core.ExitUsage, core.StateRejected, err.Error())
	}
	if len(req.Argv) > 0 && strings.HasPrefix(req.Argv[0], "devpool-builtin:") {
		if req.Argv[0] != builtinBrowserCheck || kind != core.KindBrowser {
			return reject(core.ExitUsage, core.StateRejected, "組み込みジョブの指定が不正です")
		}
		req.Mode = string(core.ModeInPlace)
	}
	var wt worktree.Info
	var proj *config.Project
	cfg, projects := d.configSnapshot()
	if server == nil && req.Source == "shim" && req.Mode == string(core.ModeInPlace) {
		// Re-check the checkout independently of the client. Server leases
		// still require the full HEAD check below.
		wt, proj, _ = worktree.Route(cwd, projects)
	} else if info, err := worktree.Detect(cwd); err == nil {
		wt = info
		if p, ok := worktree.MatchProject(info, projects); ok {
			proj = p
		}
	}
	if server != nil && (proj == nil || proj.ServerProfile != req.Extra["profile"] || wt.Root != server.root || wt.Head != server.head) {
		return reject(core.ExitTempFail, core.StateRejected, "Worktree またはプロジェクト設定が変わりました")
	}
	// 親ジョブの中からの要求は、親の資源で直接実行させる（デッドロック防止）
	if req.ParentJob != 0 {
		d.mu.Lock()
		parent, ok := d.runs[req.ParentJob]
		d.mu.Unlock()
		if ok {
			parent.mu.Lock()
			active := !parent.finished
			parent.mu.Unlock()
			if active {
				cl.send(ipc.Result(map[string]any{"child": true, "parent": req.ParentJob}))
				return nil
			}
		}
	}
	var kc config.KindConfig
	mode := core.ModeInPlace
	if proj != nil {
		kc, _ = proj.KindFor(kind)
		if kc.Disabled != "" {
			return reject(core.ExitUnavailable, core.StateRejected, fmt.Sprintf("%s の %s は無効です: %s", proj.Name, kind, kc.Disabled))
		}
		mode = proj.ModeFor(kind)
	}
	if req.Mode != "" {
		mode = core.ExecMode(req.Mode)
	}
	if mode != core.ModeInPlace && mode != core.ModeSandbox {
		return reject(core.ExitUsage, core.StateRejected, fmt.Sprintf("不明な実行モードです: %s（inplace / sandbox）", mode))
	}
	if kc.ShimOnly != "" && req.Source != "shim" {
		return reject(core.ExitUnavailable, core.StateRejected, fmt.Sprintf("%s の %s は devpool からは実行しません: %s", proj.Name, kind, kc.ShimOnly))
	}
	if kc.AgentDenied != "" && req.Agent != "" && !req.Human {
		return reject(core.ExitUnavailable, core.StateRejected, fmt.Sprintf("%s の %s は AI エージェントからは実行しません: %s", proj.Name, kind, kc.AgentDenied))
	}
	// E2E はプロジェクトの e2e 設定を使う
	if kind == core.KindE2E && len(req.Argv) == 0 && proj != nil && len(kc.Command) == 0 {
		e := proj.E2E
		if e.Enabled != "" {
			return reject(core.ExitUnavailable, core.StateRejected, fmt.Sprintf("%s の E2E は無効です: %s", proj.Name, e.Enabled))
		}
		if len(e.Command) == 0 {
			return reject(core.ExitUnavailable, core.StateRejected, fmt.Sprintf("%s には E2E の設定がありません", proj.Name))
		}
		kc.Command, kc.Dir = e.Command, e.Dir
		if kc.Env == nil {
			kc.Env = map[string]string{}
		}
		for k, v := range e.Env {
			kc.Env[k] = v
		}
		if e.EstimateMB > 0 {
			kc.EstimateMB = e.EstimateMB
		}
		if req.Headed {
			req.Args = append(req.Args, e.HeadedArgs...)
		}
		if req.Browser != "" {
			spec, ok := e.Browsers[req.Browser]
			if !ok {
				names := make([]string, 0, len(e.Browsers))
				for n := range e.Browsers {
					names = append(names, n)
				}
				return reject(core.ExitUnavailable, core.StateRejected, fmt.Sprintf("%s の E2E はブラウザ %q に対応していません（対応: %s）。別のブラウザには切り替えません", proj.Name, req.Browser, strings.Join(names, ", ")))
			}
			for _, kv := range strings.Fields(spec) {
				if k, v, ok := strings.Cut(kv, "="); ok {
					kc.Env[k] = v
				}
			}
		}
	}
	// コマンドの省略時はプロジェクト設定の既定コマンドを使う
	if len(req.Argv) == 0 {
		if proj == nil || len(kc.Command) == 0 {
			return reject(core.ExitUsage, core.StateRejected, fmt.Sprintf("%s の既定コマンドがありません（登録済みプロジェクトの Worktree で実行するか、devpool run -- <cmd> を使ってください）", kind))
		}
		req.Argv = append(append([]string{}, kc.Command...), req.Args...)
		if req.Cold {
			req.Argv = append(req.Argv, kc.ColdArgs...)
		}
		if wt.Root != "" {
			cwd = filepath.Join(wt.Root, kc.Dir)
			req.Cwd = cwd
		}
	} else if len(req.Args) > 0 {
		req.Argv = append(req.Argv, req.Args...)
	}
	if req.Cold && mode != core.ModeSandbox {
		return reject(core.ExitUsage, core.StateRejected, "--cold は sandbox モードでのみ使えます（既存の Worktree のキャッシュを消さないため）")
	}
	if mode == core.ModeSandbox {
		if proj == nil {
			return reject(core.ExitUnavailable, core.StateRejected, "sandbox モードは登録済みプロジェクトでのみ使えます（devpool project add）")
		}
		if !cfg.Sandbox.Enabled || !proj.Sandbox.Enabled {
			return reject(core.ExitUnavailable, core.StateRejected, "このプロジェクトでは sandbox が無効です（設定 sandbox.enabled）")
		}
		// macOS の /tmp と /private/tmp など、PWD と Git の実パス表記を合わせる。
		// キー生成と実行先の解決には同じ相対位置を使う。
		physical, err := filepath.EvalSymlinks(cwd)
		if err != nil || filepath.IsAbs(relOrAbs(wt.Root, physical)) {
			return reject(core.ExitUsage, core.StateRejected, fmt.Sprintf("作業ディレクトリ %s を Worktree 内で確認できません", cwd))
		}
		cwd, req.Cwd = physical, physical
		if d.ext.sandbox == nil {
			return reject(core.ExitUnavailable, core.StateRejected, "sandbox 機能を初期化できませんでした（devpool doctor を参照）")
		}
	}
	if req.DryRun {
		cl.send(ipc.Result(map[string]any{"dry_run": true, "kind": kind, "mode": mode, "project": projName(proj), "worktree": wt.Root,
			"command": redact.CommandLine(req.Argv, 300)}))
		return nil
	}
	now := time.Now()
	rec := store.JobRecord{
		Project: projName(proj), Worktree: wt.Root, WorktreeName: wt.Name, Kind: kind, Scope: req.Scope,
		Command: redact.Executable(req.Argv), Cwd: cwd, Mode: mode, Cold: req.Cold, State: core.StateQueued,
		EnqueuedAt: now, Agent: req.Agent, Session: req.Session, ParentJob: req.ParentJob, Source: req.Source,
	}
	if proj != nil && proj.Tuning.UnitTestWorkers > 0 {
		cfg.Resources.UnitTestWorkers = proj.Tuning.UnitTestWorkers
	}
	group := unitGroup(rec, cfg, kc, req.Argv)
	if group == "" {
		group = lintGroup(rec, req.Argv)
	}
	if rec.Scope == "" {
		rec.Scope = group + scopeOf(req.Argv)
	} else {
		rec.Scope = group + cachekey.BytesHash([]byte(req.Scope))
	}
	rec.Session = redact.Session(req.Session)
	rec.Agent = redact.Line(rec.Agent)
	rec.Source = redact.Line(rec.Source)
	if server != nil {
		rec.Command = fmt.Sprintf("server %s (port %d)", server.inputs.Role, server.inputs.Port)
		rec.Session = ""
	}
	r := &run{req: req, server: server, proj: proj, kindCfg: kc, wt: wt, async: req.Async, done: make(chan struct{}), clients: map[*client]bool{},
		longLived: kind == core.KindPreview, pinned: req.Pin}
	// sandbox モードは要求時点のソースを固定する
	if mode == core.ModeSandbox {
		cl.send(ipc.Event{Type: ipc.EvPreparing, Message: "スナップショットを取得しています"})
		snapID, err := d.ext.sandbox.capture(d.ctx, r)
		if err != nil {
			return reject(core.ExitInternal, core.StateError, "スナップショットの取得に失敗しました: "+err.Error())
		}
		rec.SnapshotID = snapID
	}
	est, basis := d.estimate(cfg, rec, kc, group)
	if server != nil {
		est, basis = serverEstimate(cfg, kc), "server"
	}
	rec.EstimateMB, rec.EstimateBasis = est, basis
	prio := req.Priority
	if prio == 0 {
		prio = kc.Priority
	}
	if prio == 0 {
		prio = core.DefaultPriority(kind)
	}
	if req.Human && prio < core.PriorityHuman {
		prio = core.PriorityHuman
	}
	rec.Priority = prio
	timeout := req.TimeoutSec
	if timeout == 0 {
		timeout = kc.TimeoutSec
	}
	if timeout == 0 && !r.longLived {
		timeout = cfg.Scheduler.DefaultTimeoutSecond
	}
	id, err := d.store.InsertJob(rec)
	if err != nil {
		return reject(core.ExitInternal, core.StateError, "state.db への記録に失敗しました: "+err.Error())
	}
	rec.ID = id
	r.id = id
	r.rec = rec
	if timeout > 0 {
		r.deadline = now.Add(time.Duration(timeout) * time.Second)
	}
	sreq := d.schedRequest(r)
	d.mu.Lock()
	out := d.sched.Submit(sreq, now)
	switch out.Kind {
	case scheduler.Attached:
		target := d.runs[out.JobID]
		d.mu.Unlock()
		rec.State = core.StateSuperseded
		rec.ExitCode = core.ExitSuperseded
		rec.Message = fmt.Sprintf("同一の検証要求のため job %d に相乗りしました（singleflight）", out.JobID)
		rec.SupersededBy = out.JobID
		rec.FinishedAt = time.Now()
		_ = d.store.UpdateJob(rec)
		if target == nil {
			return reject(core.ExitInternal, core.StateError, "相乗り先のジョブが見つかりません")
		}
		cl.send(ipc.Event{Type: ipc.EvAttached, JobID: target.id, Message: fmt.Sprintf("同一の要求を実行中・待機中の job %d に相乗りします", target.id)})
		if req.Async {
			// A background subscriber retains the work even if the
			// original foreground client later disconnects.
			target.mu.Lock()
			target.async = true
			target.mu.Unlock()
		}
		target.attach(cl)
		return target
	case scheduler.Rejected:
		d.mu.Unlock()
		rec.State = core.StateRejected
		rec.ExitCode = core.ExitTempFail
		rec.Message = out.Reason
		rec.FinishedAt = time.Now()
		_ = d.store.UpdateJob(rec)
		return reject(core.ExitTempFail, core.StateRejected, out.Reason)
	case scheduler.Child:
		d.mu.Unlock()
		_ = d.store.UpdateJob(rec)
		cl.send(ipc.Result(map[string]any{"child": true, "parent": req.ParentJob}))
		return nil
	}
	// Publish a fully initialized run. A monitor tick may start it as soon
	// as d.mu is released, even before the explicit kick below.
	if server == nil {
		r.output = newOutput(d.cfg.Logs)
	}
	cl.send(ipc.Event{Type: ipc.EvAccepted, JobID: id, Message: fmt.Sprintf("job %d を受け付けました（%s / %s / 予測 %s %s）", id, kind, mode, core.FormatMB(float64(est)), basis)})
	r.clients[cl] = true
	d.runs[id] = r
	superseded := make([]*run, 0, len(out.Superseded))
	for _, sid := range out.Superseded {
		if old, ok := d.runs[sid]; ok {
			superseded = append(superseded, old)
		}
	}
	d.mu.Unlock()
	for _, old := range superseded {
		d.finishRun(old, core.StateSuperseded, core.ExitSuperseded, fmt.Sprintf("新しいスナップショットの要求 job %d に置換されました。結果は devpool result %d --wait で受け取れます", id, id), id)
	}
	d.poke()
	return r
}

func projName(p *config.Project) string {
	if p == nil {
		return ""
	}
	return p.Name
}

func scopeOf(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	parts := append([]string{filepath.Base(argv[0])}, argv[1:]...)
	return cachekey.BytesHash([]byte(strings.Join(parts, "\x00")))
}

func (d *Daemon) schedRequest(r *run) scheduler.Request {
	rec := r.rec
	d.mu.Lock()
	cpus := d.cfg.CPURequest(rec.Kind)
	d.mu.Unlock()
	if rec.Kind == core.KindUnitTest && r.proj != nil {
		cpus = max(cpus, r.proj.Tuning.UnitTestWorkers)
	}
	if rec.Kind == core.KindUnitTest || rec.Kind == core.KindSQLTest {
		if workers, err := strconv.Atoi(r.kindCfg.Env["VITEST_MAX_WORKERS"]); err == nil && workers > 0 {
			cpus = max(cpus, workers)
		}
	}
	tags := runTags(r)
	var locks []string
	if rec.Mode == core.ModeSandbox {
		locks = append(locks, "sandbox:"+rec.Project)
	}
	if rec.Kind.UsesBrowser() {
		locks = append(locks, "browser")
	}
	if r.proj != nil && r.proj.HeavyTaskLock.Slots > 0 && rec.Kind.IsHeavy() {
		// 既存の heavy-task-lock と協調する（devpool 外の typecheck が保持中なら待つ）
		locks = append(locks, "heavy:"+rec.Project)
	}
	envFP := ""
	if r.proj != nil {
		envFP = cachekey.EnvFingerprint(r.req.Env, append([]string{"NODE_ENV", "CI"}, r.proj.Sandbox.EnvPassthrough...))
	}
	flight := cachekey.Key(
		cachekey.Part{Name: "project", Value: rec.Project},
		cachekey.Part{Name: "kind", Value: string(rec.Kind)},
		cachekey.Part{Name: "mode", Value: string(rec.Mode)},
		cachekey.Part{Name: "cold", Value: strconv.FormatBool(rec.Cold)},
		cachekey.Part{Name: "argv", Value: strings.Join(r.req.Argv, "\x00")},
		cachekey.Part{Name: "cwd-rel", Value: relOrAbs(r.wt.Root, rec.Cwd)},
		cachekey.Part{Name: "tree", Value: treeIdentity(rec)},
		cachekey.Part{Name: "env", Value: envFP},
	)
	latest := ""
	if rec.Mode == core.ModeSandbox {
		latest = cachekey.Key(
			cachekey.Part{Name: "project", Value: rec.Project},
			cachekey.Part{Name: "worktree", Value: rec.Worktree},
			cachekey.Part{Name: "kind", Value: string(rec.Kind)},
			cachekey.Part{Name: "scope", Value: rec.Scope},
			cachekey.Part{Name: "cwd-rel", Value: relOrAbs(r.wt.Root, rec.Cwd)},
			cachekey.Part{Name: "cold", Value: strconv.FormatBool(rec.Cold)},
		)
	}
	if r.longLived || rec.Kind == core.KindE2E || rec.Kind == core.KindBrowser || rec.Kind == core.KindCustom {
		// Arbitrary commands may write files or depend on the caller’s environment.
		flight, latest = "", ""
	}
	return scheduler.Request{
		CPUs: cpus,
		ID:   rec.ID, Project: rec.Project, Worktree: rec.Worktree, Kind: rec.Kind, Scope: rec.Scope,
		Command: rec.Command, SnapshotID: rec.SnapshotID, Mode: rec.Mode, Cold: rec.Cold, Priority: rec.Priority,
		EstimateMB: rec.EstimateMB, Exclusive: r.req.Exclusive, Force: r.req.Force, Tags: tags, Locks: locks,
		FlightKey: flight, LatestKey: latest, NoQueue: r.req.NoQueue, ParentJob: r.req.ParentJob,
		LongLived: r.longLived, Pinned: r.pinned, ManagedServer: r.server != nil,
	}
}

func treeIdentity(rec store.JobRecord) string {
	if rec.SnapshotID != "" {
		return "snapshot:" + rec.SnapshotID
	}
	return "inplace:" + rec.Worktree
}

func relOrAbs(root, p string) string {
	if root == "" {
		return p
	}
	if rel, err := filepath.Rel(root, p); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return rel
	}
	return p
}

// estimate は通常の P95 推定を基準に、対象を絞った単体テストだけ同じ実行条件の履歴も使う。
func (d *Daemon) estimate(cfg config.Config, rec store.JobRecord, kc config.KindConfig, group string) (int64, string) {
	initial := kc.EstimateMB
	if initial <= 0 {
		initial = cfg.EstimateMB(rec.Kind)
	}
	var samples []int64
	if rec.Project != "" {
		samples, _ = d.store.PeakSamples(rec.Project, rec.Kind, rec.Mode, rec.Cold, 50)
	}
	mb, basis := estimator.Estimate(samples, initial, cfg.Scheduler.MinSamples, cfg.Scheduler.SafetyFactor)
	if rec.Kind == core.KindLint && group != "" && basis != "initial" {
		if rows, match := d.lintEstimate(rec, group); match != nil {
			if scoped, why := groupEstimate("lint-files", rows, match, samples, cfg.Scheduler); scoped > 0 && scoped < mb {
				return scoped, why
			}
		}
		return mb, basis
	}
	if group != "" && basis != "initial" {
		suffix := strings.TrimPrefix(rec.Cwd, rec.Worktree)
		if rows, err := d.store.RecentUnitPeaks(rec.Project, suffix); err == nil {
			if scoped, why := unitFileEstimate(rows, group, samples, cfg.Scheduler); scoped > 0 && scoped < mb {
				return scoped, why
			}
		}
	}
	return mb, basis
}

// startRun はスケジューラが開始を決めたジョブを起動する。
func (d *Daemon) startRun(r *run) {
	r.mu.Lock()
	if r.finished || r.stopState != "" {
		r.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(d.ctx)
	r.ctx, r.cancelCtx = ctx, cancel
	r.rec.StartedAt = time.Now()
	if r.server != nil {
		r.deadline = r.rec.StartedAt.Add(r.server.startLimit)
		r.server.lastUse = r.rec.StartedAt
	}
	r.rec.State = core.StateRunning
	if j, ok := d.sched.Get(r.id); ok {
		r.rec.Exclusive = j.Exclusive
	}
	rec := r.rec
	r.mu.Unlock()
	_ = d.store.UpdateJob(rec)
	r.broadcast(ipc.Event{Type: ipc.EvStarted, JobID: r.id, Message: fmt.Sprintf("job %d を開始しました（待機 %s）", r.id, r.rec.StartedAt.Sub(r.rec.EnqueuedAt).Round(time.Second))})
	d.wg.Add(1)
	go func() { defer d.wg.Done(); d.execute(r) }()
}

// execute はジョブ本体を実行する。
func (d *Daemon) execute(r *run) {
	defer func() {
		if p := recover(); p != nil {
			d.logger.Printf("job %d panic: %v", r.id, p)
			d.finishRun(r, core.StateError, core.ExitInternal, fmt.Sprintf("devpool 内部エラー: %v", p), 0)
		}
	}()
	if d.ext.browser != nil && heavyForBrowser(r.rec.Kind) {
		if err := d.ext.browser.stopIdleForHeavy(r); err != nil {
			d.completeRun(r, core.ExitTempFail, "管理ブラウザの終了を確認できないため開始を見送りました: "+err.Error())
			return
		}
	}
	argv := r.req.Argv
	dir := r.rec.Cwd
	env := d.jobEnv(r)
	if r.server != nil {
		if err := d.revalidateServer(r); err != nil {
			d.finishRun(r, core.StateRejected, core.ExitTempFail, err.Error(), 0)
			return
		}
		if r.ctx.Err() != nil {
			d.completeRun(r, core.ExitCanceled, "サーバー起動の取り消し")
			return
		}
	}
	if len(argv) > 0 && argv[0] == builtinBrowserCheck {
		// 組み込みのブラウザ検証（daemon 内で管理ブラウザを貸し出して実行する）
		if d.ext.browser == nil {
			why := d.ext.errors["browser"]
			d.finishRun(r, core.StateFailed, core.ExitUnavailable, "ブラウザ管理が無効です: "+why, 0)
			return
		}
		params := ""
		if len(argv) > 1 {
			params = argv[1]
		}
		code, msg := d.ext.browser.runBrowserCheck(r, params)
		d.completeRun(r, code, msg)
		return
	}
	var stdout, stderr io.Writer = &streamWriter{r: r, stream: "stdout"}, &streamWriter{r: r, stream: "stderr"}
	var flush []func() error
	if r.rec.Mode == core.ModeSandbox {
		r.broadcast(ipc.Event{Type: ipc.EvPreparing, JobID: r.id, Message: "検証用 sandbox にスナップショットを同期しています"})
		p, err := d.ext.sandbox.prepare(r.ctx, d, r)
		if err != nil {
			state := core.StateError
			if errors.Is(err, context.Canceled) {
				state = r.stopStateOr(core.StateCanceled)
			}
			d.finishRun(r, state, core.ExitInternal, "sandbox の準備に失敗しました: "+err.Error(), 0)
			return
		}
		r.prepared = p
		dir = p.Dir
		env = p.Env
		if p.SrcDir != "" {
			ow := sandbox.NewRewriteWriter(stdout, p.SrcDir, p.WorktreeRoot)
			ew := sandbox.NewRewriteWriter(stderr, p.SrcDir, p.WorktreeRoot)
			stdout, stderr = ow, ew
			flush = append(flush, ow.Flush, ew.Flush)
		}
	}
	path, err := lookPath(argv[0], envValue(env, "PATH"), dir)
	if err != nil {
		d.finishRun(r, core.StateFailed, 127, fmt.Sprintf("コマンドが見つかりません: %s", argv[0]), 0)
		return
	}
	proc, err := procmgr.Start(procmgr.Spec{Argv: append([]string{path}, argv[1:]...), Dir: dir, Env: env, Stdout: stdout, Stderr: stderr, Role: "job", RefID: strconv.FormatInt(r.id, 10)})
	if err != nil {
		d.finishRun(r, core.StateFailed, 126, "起動に失敗しました: "+err.Error(), 0)
		return
	}
	r.mu.Lock()
	r.proc = proc
	stop := r.stopState
	r.mu.Unlock()
	_ = d.store.PutOwned(fmt.Sprintf("job:%d", r.id), proc.Owner)
	if stop != "" {
		// 起動直後に停止が指示されていた
		go procmgr.TerminateProc(proc, 5*time.Second)
	}
	code := proc.ExitCode()
	// リーダー終了後に残った子孫（watch など）を回収する
	res := procmgr.TerminateProc(proc, 3*time.Second)
	// 子孫が握っていた出力のパイプが閉じるのを待ってから、最後の出力を書き出す。
	if !proc.WaitOutput(2 * time.Second) {
		d.logger.Printf("job %d: output pipe still open after cleanup; stopped reading", r.id)
	}
	for _, f := range flush {
		_ = f()
	}
	// 監視の間隔より短く終わったジョブは、リーダーの最大常駐量を下限のピークとして記録する
	if st := proc.Cmd.ProcessState; st != nil {
		if ru, ok := st.SysUsage().(*syscall.Rusage); ok && ru != nil {
			mb := ru.Maxrss / 1024 / 1024 // macOS の ru_maxrss はバイト単位
			r.mu.Lock()
			if mb > r.peakMB {
				r.peakMB = mb
			}
			r.mu.Unlock()
		}
	}
	if len(res.Remaining) > 0 {
		d.logger.Printf("job %d: remaining processes after exit: %v", r.id, res.Remaining)
	}
	r.mu.Lock()
	r.trackingClosed = true
	r.mu.Unlock()
	if len(res.Remaining) == 0 {
		_ = d.store.ForgetJobTree(r.id)
	} else {
		_ = d.store.DeleteOwned(fmt.Sprintf("job:%d", r.id))
	}
	d.completeRun(r, code, "")
}

// heavyForBrowser は、開始前にアイドルの管理ブラウザを止める重いジョブか。
func heavyForBrowser(k core.JobKind) bool {
	switch k {
	case core.KindTypecheckFull, core.KindTypecheckSrc, core.KindBuild, core.KindLint:
		return true
	}
	return false
}

// completeRun は終了コードと停止の指示から最終状態を決めて記録する。
func (d *Daemon) completeRun(r *run, code int, msg string) {
	state := core.StateSucceeded
	if code != 0 {
		state = core.StateFailed
	}
	r.mu.Lock()
	if r.stopState != "" {
		state, msg = r.stopState, r.stopMsg
	}
	r.mu.Unlock()
	if state == core.StateFailed && code == core.ExitResourceExhausted {
		state = core.StateResourceExhausted
	}
	switch state {
	case core.StateCanceled:
		code = core.ExitCanceled
	case core.StateTimedOut:
		code = core.ExitTimeout
	case core.StateResourceExhausted:
		code = core.ExitResourceExhausted
	case core.StateInterrupted:
		if code == 0 {
			code = core.ExitCanceled
		}
	}
	d.finishRun(r, state, code, msg, 0)
}

func (r *run) stopStateOr(def core.JobState) core.JobState {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopState != "" {
		return r.stopState
	}
	return def
}

// jobEnv はジョブに渡す環境変数（依頼元の環境 + devpool の変数 + 種別ごとの変数）。
func (d *Daemon) jobEnv(r *run) []string {
	env := filterEnv(r.req.Env, func(k string) bool {
		return k != core.EnvOwnerToken && k != core.EnvJobID && k != core.EnvActive && k != core.EnvSkipCheck
	})
	env = append(env, core.EnvActive+"=1", core.EnvJobID+"="+strconv.FormatInt(r.id, 10))
	r.mu.Lock()
	skip := r.skipKind
	r.mu.Unlock()
	if skip != "" {
		env = append(env, core.EnvSkipCheck+"="+string(skip))
	}
	if r.server != nil {
		return env
	}
	for k, v := range d.kindEnv(r) {
		env = setEnv(env, k, v)
	}
	return env
}

// kindEnv は種別ごとの環境変数。テストのワーカー数をここで絞る（テスト内容は変えない）。
func (d *Daemon) kindEnv(r *run) map[string]string {
	out := map[string]string{}
	for k, v := range r.kindCfg.Env {
		out[k] = v
	}
	d.mu.Lock()
	workers := 0
	switch r.rec.Kind {
	case core.KindUnitTest:
		workers = d.cfg.Resources.UnitTestWorkers
		if r.proj != nil && r.proj.Tuning.UnitTestWorkers > 0 {
			workers = r.proj.Tuning.UnitTestWorkers
		}
	case core.KindSQLTest:
		workers = d.cfg.Resources.SQLTestWorkers
	}
	p := d.mem.Pressure
	d.mu.Unlock()
	if workers > 0 {
		if _, set := out["VITEST_MAX_WORKERS"]; !set {
			out["VITEST_MAX_WORKERS"] = strconv.Itoa(workers)
		}
		if p >= core.PressureWarning {
			// Warning 以上では新規テストのワーカー数を 1 に抑える
			out["VITEST_MAX_WORKERS"] = "1"
		}
	}
	return out
}

// finishRun はジョブを終了状態にして結果を通知する。何度呼ばれても 1 回だけ効く。
func (d *Daemon) finishRun(r *run, state core.JobState, code int, msg string, supersededBy int64) {
	r.mu.Lock()
	if r.finished {
		r.mu.Unlock()
		return
	}
	r.finished = true
	r.rec.State = state
	r.rec.ExitCode = code
	if msg != "" {
		r.rec.Message = redact.String(msg)
	}
	if supersededBy != 0 {
		r.rec.SupersededBy = supersededBy
	}
	r.rec.FinishedAt = time.Now()
	if r.peakMB > r.rec.PeakMB {
		r.rec.PeakMB = r.peakMB
	}
	r.output.finish()
	saved := r.output.snapshot()
	disk := r.output != nil && r.output.disk
	cancel := r.cancelCtx
	finishers := r.onFinish
	r.onFinish = nil
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	for _, f := range finishers {
		f()
	}
	record := r.snapshotRecord()
	d.mu.Lock()
	if j, ok := d.sched.Get(r.id); ok {
		record.Attached = j.Attached
	}
	d.sched.Finish(r.id, state, time.Now())
	d.keepOutput(r.id, time.Now(), saved)
	if disk {
		record.LogPath = d.persistOutput(r.id, saved)
	}
	_ = d.store.UpdateJob(record)
	delete(d.runs, r.id)
	d.mu.Unlock()
	if record.LogPath != "" {
		d.expireOutputs(time.Now())
	}
	r.broadcast(exitEvent(record))
	close(r.done)
	d.poke()
}

func exitEvent(record store.JobRecord) ipc.Event {
	evType := ipc.EvExit
	if record.State == core.StateSuperseded {
		evType = ipc.EvSuperseded
	}
	return ipc.Event{Type: evType, JobID: record.ID, Code: record.ExitCode, State: string(record.State), Message: record.Message}
}

// stopRun は実行中・待機中のジョブを止める。
func (d *Daemon) stopRun(r *run, state core.JobState, msg string) {
	r.mu.Lock()
	if r.finished {
		r.mu.Unlock()
		return
	}
	if r.stopState == "" {
		r.stopState, r.stopMsg = state, msg
	}
	proc := r.proc
	cancel := r.cancelCtx
	started := !r.rec.StartedAt.IsZero()
	r.mu.Unlock()
	if !started {
		d.mu.Lock()
		d.sched.Cancel(r.id, time.Now())
		d.mu.Unlock()
		code := core.ExitCanceled
		if state == core.StateTimedOut {
			code = core.ExitTimeout
		} else if state == core.StateResourceExhausted {
			code = core.ExitResourceExhausted
		}
		d.finishRun(r, state, code, msg, 0)
		return
	}
	if cancel != nil {
		cancel()
	}
	if proc != nil {
		d.mu.Lock()
		grace := time.Duration(d.cfg.Preview.StopGraceSeconds) * time.Second
		d.mu.Unlock()
		go procmgr.TerminateProc(proc, grace)
	}
}

// lookPath は依頼元の PATH で実行ファイルを探す（daemon 自身の PATH は使わない）。
func lookPath(name, pathEnv, dir string) (string, error) {
	if strings.Contains(name, "/") {
		p := name
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return p, nil
		}
		return "", exec.ErrNotFound
	}
	for _, d := range filepath.SplitList(pathEnv) {
		if d == "" {
			d = "."
		}
		p := filepath.Join(d, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", exec.ErrNotFound
}

func envValue(env []string, key string) string {
	prefix := key + "="
	for i := len(env) - 1; i >= 0; i-- {
		if strings.HasPrefix(env[i], prefix) {
			return env[i][len(prefix):]
		}
	}
	return ""
}

func setEnv(env []string, key, value string) []string {
	prefix := key + "="
	out := env[:0:0]
	for _, e := range env {
		if !strings.HasPrefix(e, prefix) {
			out = append(out, e)
		}
	}
	return append(out, prefix+value)
}

func filterEnv(env []string, keep func(string) bool) []string {
	out := make([]string, 0, len(env))
	for _, e := range env {
		k := e
		if i := strings.IndexByte(e, '='); i >= 0 {
			k = e[:i]
		}
		if keep(k) {
			out = append(out, e)
		}
	}
	return out
}

var _ io.Writer = (*streamWriter)(nil)
