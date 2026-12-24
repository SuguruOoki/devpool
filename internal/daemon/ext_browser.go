package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/SuguruOoki/devpool/internal/browser"
	"github.com/SuguruOoki/devpool/internal/cdp"
	"github.com/SuguruOoki/devpool/internal/cdpproxy"
	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/ipc"
	"github.com/SuguruOoki/devpool/internal/leak"
	"github.com/SuguruOoki/devpool/internal/redact"
)

// browserExt は Browser Manager（管理ブラウザの起動・貸し出し・監視・再生成）と、
// MCP 用の CDP プロキシ（エージェントごとのセッションとコンテキストの分離）を daemon に組み込む。
//
// 共有の方式:
//   - 管理ブラウザは最大 1 個（browser.max_instances）。自動検証ジョブ（devpool browser check）は
//     スケジューラの kind=browser・ロック "browser" で順番に実行し、ジョブごとに新しいコンテキストを使う。
//   - MCP（chrome-devtools-mcp）は devpool mcp chrome-devtools で起動し、セッションごとに
//     127.0.0.1 のトークン付き WebSocket を渡す。ブラウザはエージェントが最初に操作したときに起動し、
//     セッションのコンテキストは cdpproxy がセッションごとに作る（他のセッションからは見えない）。
//   - MCP のクライアント（ラッパー）が切断したらセッションを閉じ、コンテキストと貸し出しを回収する。
type browserExt struct {
	d   *Daemon
	cfg config.BrowserConfig
	mgr *browser.Manager

	hubMu   sync.Mutex
	hub     *cdpproxy.Hub
	hubConn *cdp.Conn // Hub がつながっているブラウザの接続

	mu     sync.Mutex
	mcp    map[string]*mcpSession
	nextID int64
	jobs   map[int64]*browser.Lease // 実行中の browser check の貸し出し
	closed bool
}

// mcpSession は MCP サーバー 1 つ分（エージェントのセッション 1 つ分）のプロキシと貸し出し。
type mcpSession struct {
	id         string
	agent      string
	session    string
	worktree   string
	name       string
	engine     string // 空なら設定の browser.engine / headless
	headless   bool
	proxy      *cdpproxy.Session
	configPath string
	created    time.Time

	acq sync.Mutex // 貸し出しの取得を直列にする

	mu            sync.Mutex
	lease         *browser.Lease
	lastActive    time.Time
	acquiring     bool
	cancelAcquire context.CancelFunc
	lastErr       string
	closed        bool
	cl            *client
}

func (ms *mcpSession) getLease() *browser.Lease {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	return ms.lease
}

// pipeUpstream は管理ブラウザのパイプ接続を cdpproxy の上流にする。
// daemon 自身（Manager）は 1<<30 未満の id、Hub は 1<<30 以上の id を使う。
type pipeUpstream struct{ c *cdp.Conn }

func (u pipeUpstream) Send(msg []byte) error                        { return u.c.SendRaw(msg) }
func (u pipeUpstream) Subscribe(f func(msg []byte)) (cancel func()) { return u.c.OnRaw(f) }
func (u pipeUpstream) Done() <-chan struct{}                        { return u.c.Done() }

const builtinBrowserCheck = "devpool-builtin:browser-check"

// initBrowser は Browser Manager を初期化する。browser.enabled=false なら理由付きで無効にする。
func (d *Daemon) initBrowser() error {
	cfg := d.cfg.Browser
	if !cfg.Enabled {
		return errors.New("設定 browser.enabled=false")
	}
	for _, dir := range []string{d.paths.Browser, d.paths.Artifacts} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	b := &browserExt{d: d, cfg: cfg, mcp: map[string]*mcpSession{}, jobs: map[int64]*browser.Lease{}}
	b.mgr = browser.NewManager(cfg, d.paths.Browser, d.paths.Artifacts, browser.Options{
		OnEvent: b.onEvent, BeforeAcquire: d.beforeBrowser,
	})
	// 前回の daemon の所有ブラウザは recover() が停止済み。使われていない一時プロファイルを片付ける。
	if rep := b.mgr.RecoverStale(nil); len(rep.RemovedProfiles) > 0 || len(rep.Terminated) > 0 {
		d.logger.Printf("browser: recovered stale state: terminated=%v removed_profiles=%d", rep.Terminated, len(rep.RemovedProfiles))
	}
	d.ext.browser = b
	return nil
}

// onEvent は Manager のイベントを記録する（単一のゴルーチンから順に呼ばれる）。
func (b *browserExt) onEvent(ev browser.Event) {
	d := b.d
	switch ev.Kind {
	case "launch":
		if own, ok := b.mgr.Ownership(); ok {
			_ = d.store.PutOwned(fmt.Sprintf("browser:instance-%d", ev.InstanceID), own)
		}
	case "stop", "crash":
		_ = d.store.DeleteOwned(fmt.Sprintf("browser:instance-%d", ev.InstanceID))
	}
	level := ev.Level
	if level == "" {
		level = "info"
	}
	if level != "info" || ev.Kind == "launch" || ev.Kind == "stop" || ev.Kind == "idle-stop" {
		_ = d.store.AddEvent(level, "browser."+ev.Kind, redact.String(ev.Message))
		d.logger.Printf("browser: %s: %s", ev.Kind, redact.String(ev.Message))
	}
}

// ---- 監視・回収 ----

func (b *browserExt) tick(d *Daemon) {
	now := time.Now()
	idle := time.Duration(b.cfg.MCPSessionIdleSeconds) * time.Second
	if idle <= 0 {
		idle = 10 * time.Minute
	}
	d.mu.Lock()
	press := d.mem.Pressure
	d.mu.Unlock()
	if press >= core.PressureWarning && idle > time.Minute {
		// マシン全体のメモリが逼迫している間は、使われていない MCP の貸し出しを早めに返す
		idle = time.Minute
	}
	// 他の検証が貸し出しを待っているか、ブラウザと排他の重いジョブ（Full Typecheck など）が待機している
	status := b.mgr.Status()
	d.recordBrowserMemory(int64(status.MemoryMB), status.MemoryAt)
	waiting := len(status.Waiting) > 0 || len(d.conflictsWith(string(core.KindBrowser), false)) > 0
	for _, ms := range b.sessions() {
		ms.mu.Lock()
		l := ms.lease
		inactive := now.Sub(ms.lastActive)
		ms.mu.Unlock()
		if l == nil {
			continue
		}
		limit := idle
		if waiting && limit > 90*time.Second {
			// 他の検証・セッションが貸し出しを待っている間は、使われていない MCP の貸し出しを早めに返す
			limit = 90 * time.Second
		}
		if inactive < limit {
			continue
		}
		ms.proxy.DisposeContexts("idle lease release")
		b.releaseMCPLease(ms, l, fmt.Sprintf("MCP セッション %s が %s 使われていません", ms.id, inactive.Round(time.Second)))
	}
}

func (b *browserExt) measureRun(d *Daemon, r *run) {}

func (b *browserExt) reclaimableMB() int64 {
	if !b.mgr.Idle() {
		return 0
	}
	return int64(b.mgr.Status().MemoryMB)
}

// reclaimIdle は貸し出しの無いアイドルのブラウザを停止する（実行中の検証は止めない）。
func (b *browserExt) reclaimIdle(d *Daemon) {
	if !b.mgr.Idle() {
		return
	}
	res, err := b.mgr.StopIdleNow()
	if err == nil && res.Stopped {
		d.logger.Printf("browser: idle browser stopped for reclaim (freed ~%.0fMB, released=%v)", res.FreedMB, res.Released)
	}
}

// stopIdleForHeavy は重い型チェック・ビルドの前に、再利用待ちのアイドルブラウザを止めて
// メモリの解放（プロセスが残っていないこと）を確かめる。
func (b *browserExt) stopIdleForHeavy(r *run) error {
	res, err := b.mgr.DrainIdle(r.ctx)
	// An active lease may coexist with non-conflicting work. The scheduler
	// enforces project exclusions. Never interrupt another active caller.
	if errors.Is(err, browser.ErrBusy) && r.rec.Kind != core.KindTypecheckFull && r.rec.Kind != core.KindBuild {
		return nil
	}
	if err != nil || !res.Stopped {
		return err
	}
	msg := fmt.Sprintf("[devpool] 重いジョブの前にアイドルの管理ブラウザを停止しました（約 %s を解放、プロセス残留なし=%v）\n", core.FormatMB(res.FreedMB), res.Released)
	r.write("stderr", []byte(msg))
	return nil
}

func (b *browserExt) managedPIDs() map[int]string {
	out := map[int]string{}
	for _, p := range b.mgr.Status().Processes {
		out[p.PID] = "browser"
	}
	if own, ok := b.mgr.Ownership(); ok && own.PID > 0 {
		out[own.PID] = "browser"
	}
	return out
}

func (b *browserExt) sessions() []*mcpSession {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]*mcpSession, 0, len(b.mcp))
	for _, ms := range b.mcp {
		out = append(out, ms)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].created.Before(out[j].created) })
	return out
}

// ---- 表示 ----

// BrowserView はステータス画面の Browser 節。取得できない値は null / unknown のまま返す。
type BrowserView struct {
	Enabled         bool                   `json:"enabled"`
	State           string                 `json:"state"`
	Engine          string                 `json:"engine"`
	Mode            string                 `json:"mode"`
	Instances       int                    `json:"instances"`
	MaxInstances    int                    `json:"max_instances"`
	Contexts        int                    `json:"contexts"` // ジョブと MCP セッションの合計
	MaxContexts     int                    `json:"max_contexts"`
	Pages           int                    `json:"pages"`        // ジョブと MCP セッションの合計
	MCPContexts     int                    `json:"mcp_contexts"` // うち MCP セッションのもの（CDP プロキシで数える）
	MCPPages        int                    `json:"mcp_pages"`
	MemoryMB        float64                `json:"memory_mb"`
	PeakMB          float64                `json:"peak_mb"`
	TrendMBPerMin   *float64               `json:"trend_mb_per_min"` // サンプル不足なら null
	TrendBasis      string                 `json:"trend_basis"`
	ReuseCount      int                    `json:"reuse_count"`
	MaxReuse        int                    `json:"max_reuse"`
	UptimeSec       float64                `json:"uptime_sec"`
	LeakSuspected   bool                   `json:"leak_suspected"`
	LeakReasons     []string               `json:"leak_reasons,omitempty"`
	RecycleReasons  []string               `json:"recycle_reasons,omitempty"`
	CurrentWorktree string                 `json:"current_worktree,omitempty"`
	CurrentJob      int64                  `json:"current_job,omitempty"`
	ByType          map[string]TypeUsage   `json:"by_type"`
	Leases          []browser.LeaseInfo    `json:"leases,omitempty"`
	Waiting         []browser.WaitInfo     `json:"waiting,omitempty"`
	CooldownUntil   *time.Time             `json:"cooldown_until,omitempty"`
	Thresholds      map[string]int64       `json:"thresholds_mb"`
	Unmanaged       []UnmanagedBrowserView `json:"unmanaged"`
	UnmanagedMB     float64                `json:"unmanaged_mb"`
	UnmanagedAt     *time.Time             `json:"unmanaged_at,omitempty"`
	MCPSessions     int                    `json:"mcp_sessions"`
	Notes           []string               `json:"notes,omitempty"`
}

// TypeUsage はプロセス種別ごとの数とメモリ。
type TypeUsage struct {
	Count int     `json:"count"`
	MB    float64 `json:"mb"`
}

// UnmanagedBrowserView は devpool が起動していないブラウザ（監視とレポートのみ。停止しない）。
type UnmanagedBrowserView struct {
	Product   string  `json:"product"`
	RootPID   int     `json:"root_pid"`
	Headless  bool    `json:"headless"`
	Debugging string  `json:"debugging,omitempty"`
	Launcher  string  `json:"launcher,omitempty"`
	Agent     string  `json:"agent,omitempty"`
	Processes int     `json:"processes"`
	MB        float64 `json:"mb"`
	Elapsed   float64 `json:"elapsed_sec"`
}

func (b *browserExt) status() any { return b.view() }

func (b *browserExt) view() BrowserView {
	cfg := b.cfg
	st := b.mgr.Status()
	v := BrowserView{
		Enabled: cfg.Enabled, State: st.State, Engine: st.Engine, Mode: st.Mode,
		Instances: st.Instances, MaxInstances: cfg.MaxInstances, Contexts: st.Contexts, MaxContexts: cfg.MaxContexts,
		Pages: st.Pages, MemoryMB: st.MemoryMB, PeakMB: st.PeakMB, ReuseCount: st.ReuseCount, MaxReuse: st.MaxReuse,
		UptimeSec: st.Uptime.Seconds(), LeakSuspected: st.LeakSuspected, LeakReasons: st.LeakReasons,
		RecycleReasons: st.RecycleReasons, CurrentWorktree: st.CurrentWorktree, CurrentJob: st.CurrentJob,
		ByType: map[string]TypeUsage{}, Leases: st.Leases, Waiting: st.Waiting,
		Thresholds: map[string]int64{"target": cfg.Memory.TargetMB, "warning": cfg.Memory.WarningMB, "recycle": cfg.Memory.RecycleMB, "emergency": cfg.Memory.EmergencyMB},
	}
	// MCP セッションの context・ページはプロキシ経由で作られ、貸し出し（Bare）には数えられないため足す
	for _, ms := range b.sessions() {
		if ms.proxy == nil {
			continue
		}
		ps := ms.proxy.Stats()
		v.MCPContexts += ps.Contexts
		v.MCPPages += ps.Pages
	}
	v.Contexts += v.MCPContexts
	v.Pages += v.MCPPages
	if v.Engine == "" {
		v.Engine = cfg.Engine
		if cfg.Headless {
			v.Mode = "headless"
		} else {
			v.Mode = "headed"
		}
	}
	a := b.mgr.LeakAssessment()
	if trend, basis, ok := trendOf(a, st); ok {
		v.TrendMBPerMin = &trend
		v.TrendBasis = basis
	} else {
		v.TrendBasis = basis
	}
	if !st.CooldownUntil.IsZero() && time.Now().Before(st.CooldownUntil) {
		t := st.CooldownUntil
		v.CooldownUntil = &t
	}
	for _, p := range st.Processes {
		t := p.Type
		if t == "" {
			t = "browser"
		}
		u := v.ByType[t]
		u.Count++
		u.MB += p.FootprintMB
		v.ByType[t] = u
	}
	b.d.mu.Lock()
	rep := b.d.lastScan
	at := b.d.lastScanAt
	b.d.mu.Unlock()
	if !at.IsZero() {
		v.UnmanagedAt = &at
		for _, ub := range rep.Browsers {
			if ub.Managed {
				continue
			}
			v.Unmanaged = append(v.Unmanaged, UnmanagedBrowserView{
				Product: ub.Product, RootPID: ub.RootPID, Headless: ub.Headless, Debugging: ub.Debugging,
				Launcher: redact.String(ub.Launcher), Agent: ub.Agent, Processes: len(ub.Processes), MB: ub.TotalMB, Elapsed: ub.Elapsed.Seconds(),
			})
			v.UnmanagedMB += ub.TotalMB
		}
	}
	b.mu.Lock()
	v.MCPSessions = len(b.mcp)
	b.mu.Unlock()
	v.Notes = append(v.Notes, "メモリは本体・Renderer・GPU・Utility の phys_footprint の合計。macOS ではハードリミットをかけられないため、監視の間隔の間に一時的に閾値を超えることがあります")
	return v
}

// trendOf は増加傾向（MB/分）。リーク検知の分単位の傾きが計算できない（サンプル不足）なら ok=false。
func trendOf(a leak.Assessment, st browser.Status) (float64, string, bool) {
	if a.SampleCount < 5 {
		return 0, fmt.Sprintf("サンプル %d 件。5 件以上・60 秒以上で計算", a.SampleCount), false
	}
	return a.SlopeMBPerMin, fmt.Sprintf("回帰（サンプル %d 件）", a.SampleCount), true
}

// MCPView は MCP セッションの表示用情報。
type MCPView struct {
	ID        string  `json:"id"`
	Agent     string  `json:"agent,omitempty"`
	Session   string  `json:"session,omitempty"`
	Worktree  string  `json:"worktree,omitempty"`
	Clients   int     `json:"clients"`
	Contexts  int     `json:"contexts"`
	Pages     int     `json:"pages"`
	Lease     string  `json:"lease"` // none / acquiring / active
	IdleSec   float64 `json:"idle_sec"`
	AgeSec    float64 `json:"age_sec"`
	LastError string  `json:"last_error,omitempty"`
}

func (b *browserExt) mcpStatus() any {
	var out []MCPView
	now := time.Now()
	for _, ms := range b.sessions() {
		st := ms.proxy.Stats()
		ms.mu.Lock()
		lease := "none"
		if ms.acquiring {
			lease = "acquiring"
		} else if ms.lease != nil {
			lease = "active"
		}
		out = append(out, MCPView{ID: ms.id, Agent: ms.agent, Session: redact.Session(ms.session), Worktree: ms.worktree,
			Clients: st.Clients, Contexts: st.Contexts, Pages: st.Pages, Lease: lease,
			IdleSec: now.Sub(ms.lastActive).Seconds(), AgeSec: now.Sub(ms.created).Seconds(), LastError: ms.lastErr})
		ms.mu.Unlock()
	}
	return out
}

// ---- 要求の処理 ----

func (b *browserExt) handle(d *Daemon, cl *client, req ipc.Request) bool {
	switch req.Op {
	case "browser.status":
		cl.send(ipc.Result(map[string]any{"browser": b.view(), "mcp": b.mcpStatus(), "raw": b.mgr.Status()}))
	case "browser.history":
		limit := paramInt(req.Params, "limit", 50)
		// daemon の再起動をまたぐ記録（起動・停止・クラッシュ・警告）はストアから読む
		stored, _ := d.store.Events("browser.", limit)
		cl.send(ipc.Result(map[string]any{"instances": b.mgr.History(), "events": tail(b.mgr.Events(), limit), "stored": stored}))
	case "browser.samples":
		cl.send(ipc.Result(map[string]any{"samples": tail(b.mgr.Samples(), paramInt(req.Params, "limit", 120)), "leak": b.mgr.LeakAssessment()}))
	case "browser.recycle":
		res, err := b.mgr.RequestRecycle("devpool browser recycle")
		if errors.Is(err, browser.ErrBusy) {
			cl.send(ipc.Result(map[string]any{"scheduled": true, "reason": res.Reason}))
		} else {
			cl.send(ipc.Result(map[string]any{"result": res}))
		}
	case "browser.stop":
		if paramBool(req.Params, "force") {
			// 管理対象のブラウザだけを止める。MCP セッションは開いたまま（次の操作で新しいブラウザにつなぐ）
			res := b.mgr.ForceStop("devpool browser stop --force")
			cl.send(ipc.Result(map[string]any{"result": res}))
			return true
		}
		res, err := b.mgr.StopIdleNow()
		if errors.Is(err, browser.ErrBusy) {
			cl.send(errEvent(core.ExitTempFail, "貸し出し中のため停止しません（%d 件）。中断して止めるには --force（管理対象のブラウザだけを停止します）", len(b.mgr.Status().Leases)))
			return true
		}
		cl.send(ipc.Result(map[string]any{"result": res}))
	case "browser.diagnose":
		path, err := b.diagnose()
		if err != nil {
			cl.send(errEvent(core.ExitInternal, "診断の保存に失敗しました: %v", err))
			return true
		}
		cl.send(ipc.Result(map[string]any{"path": path, "browser": b.view(), "leak": b.mgr.LeakAssessment()}))
	case "browser.cleanup":
		dry := paramBool(req.Params, "dry_run")
		items := b.cleanup(d, dry, time.Time{})
		var lines []string
		var total int64
		for _, it := range items {
			lines = append(lines, it.String())
			total += it.Bytes
		}
		cl.send(ipc.Result(map[string]any{"items": lines, "total": core.FormatMB(float64(total) / 1024 / 1024), "dry_run": dry,
			"notes": []string{"devpool が起動したブラウザの成果物と一時プロファイルだけを対象にします。管理対象外のブラウザ・通常のプロファイルには触れません"}}))
	case "mcp.open":
		b.openMCP(d, cl, req)
	case "mcp.close":
		id := paramString(req.Params, "id")
		b.mu.Lock()
		ms := b.mcp[id]
		b.mu.Unlock()
		if ms == nil {
			cl.send(errEvent(core.ExitUsage, "MCP セッション %s はありません", id))
			return true
		}
		b.closeMCP(ms, "クライアントの要求")
		cl.send(ipc.Result(map[string]any{"closed": id}))
	default:
		return false
	}
	return true
}

func tail[T any](xs []T, n int) []T {
	if n > 0 && len(xs) > n {
		return xs[len(xs)-n:]
	}
	return xs
}

// diagnose は現在の状態・時系列・リーク判定・イベントを 1 ファイルに保存する（ヒープスナップショットは取らない）。
func (b *browserExt) diagnose() (string, error) {
	dir := filepath.Join(b.d.paths.Artifacts, "browser", "diagnostics")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	doc := map[string]any{
		"at":       time.Now(),
		"status":   b.mgr.Status(),
		"view":     b.view(),
		"leak":     b.mgr.LeakAssessment(),
		"samples":  tail(b.mgr.Samples(), 300),
		"history":  b.mgr.History(),
		"events":   tail(b.mgr.Events(), 200),
		"mcp":      b.mcpStatus(),
		"config":   b.cfg,
		"comments": "メモリは phys_footprint（MB）。値が -1 の項目は取得できなかったもの（推測で埋めていない）",
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "diagnose-"+time.Now().Format("20060102-150405")+".json")
	return path, os.WriteFile(path, []byte(redact.String(string(raw))), 0o600)
}

// ---- MCP セッション ----

type mcpOpenParams struct {
	ConfigFile bool   `json:"config_file,omitempty"`
	Agent      string `json:"agent"`
	Session    string `json:"session"`
	Worktree   string `json:"worktree"`
	Name       string `json:"name"`
	// Engine・Headless は元の MCP 設定で明示されたブラウザ（例: --executable-path の Chrome Beta）。
	// 空なら設定の browser.engine を使う。明示されたものが無い場合でも別のブラウザには切り替えない。
	Engine   string `json:"engine,omitempty"`
	Headless bool   `json:"headless,omitempty"`
}

func (b *browserExt) openMCP(d *Daemon, cl *client, req ipc.Request) {
	var p mcpOpenParams
	if len(req.Params) > 0 {
		if err := json.Unmarshal(req.Params, &p); err != nil {
			cl.send(errEvent(core.ExitUsage, "mcp.open の引数が不正です: %v", err))
			return
		}
	}
	hub, err := b.ensureHub()
	if err != nil {
		cl.send(errEvent(core.ExitUnavailable, "CDP プロキシを用意できません: %v", err))
		return
	}
	cfg := b.cfg
	idle := time.Duration(cfg.MCPSessionIdleSeconds) * time.Second
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		cl.send(errEvent(core.ExitUnavailable, "daemon を停止中です"))
		return
	}
	b.nextID++
	id := fmt.Sprintf("mcp-%d", b.nextID)
	b.mu.Unlock()
	if p.Engine != "" {
		if _, err := browser.ResolveExecutableWith(p.Engine, p.Headless, browser.ResolveOptions{Overrides: cfg.Executables}); err != nil {
			cl.send(errEvent(core.ExitUnavailable, "指定されたブラウザ %s を管理ブラウザとして起動できません（別のブラウザには切り替えません）: %v", p.Engine, err))
			return
		}
	}
	ms := &mcpSession{id: id, agent: p.Agent, session: p.Session, worktree: p.Worktree, name: p.Name, engine: p.Engine, headless: p.Headless, created: time.Now(), lastActive: time.Now(), cl: cl}
	name := p.Name
	if name == "" {
		name = id
	}
	sess, err := hub.NewSession(cdpproxy.SessionOptions{
		Name: name, Agent: p.Agent,
		MaxContexts: cfg.MaxContexts, MaxPagesPerContext: cfg.MaxPagesPerContext,
		Idle:                 idle,
		OnActivity:           func() { b.onActivity(ms) },
		OnContextCreate:      func() error { return b.ensureLease(ms) },
		DisableHTTPDiscovery: true,
	})
	if err != nil {
		cl.send(errEvent(core.ExitUnavailable, "MCP セッションを作れません: %v", err))
		return
	}
	ms.proxy = sess
	ep := sess.Endpoint()
	reply := map[string]any{"id": id, "port": ep.Port}
	if p.ConfigFile {
		name, err := ipc.WriteMCPConfig(d.paths.Run, ep.WSURL)
		if err != nil {
			sess.Close()
			cl.send(errEvent(core.ExitUnavailable, "MCP の接続設定を保存できません: %v", err))
			return
		}
		ms.configPath = filepath.Join(d.paths.Run, name)
		reply["config_name"] = name
	} else {
		// 更新前のラッパーとの互換性。
		reply["ws_url"] = ep.WSURL
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		b.closeMCP(ms, "daemon の停止")
		cl.send(errEvent(core.ExitUnavailable, "daemon を停止中です"))
		return
	}
	b.mcp[id] = ms
	b.mu.Unlock()
	d.logger.Printf("browser: MCP session %s opened (agent=%s worktree=%s port=%d)", id, p.Agent, p.Worktree, ep.Port)
	_ = d.store.AddEvent("info", "mcp.open", fmt.Sprintf("%s agent=%s worktree=%s", id, p.Agent, p.Worktree))
	// エンドポイント（トークンを含む）はラッパーにだけ返す。ログ・イベントには書かない。
	cl.send(ipc.Result(reply))
	go func() {
		select {
		case <-cl.closed:
			b.closeMCP(ms, "MCP ラッパーとの接続が切れました")
		case <-sess.Done():
			b.closeMCP(ms, "プロキシのセッションが終了しました")
		}
	}()
}

func (b *browserExt) ensureHub() (*cdpproxy.Hub, error) {
	b.hubMu.Lock()
	defer b.hubMu.Unlock()
	if b.hub != nil {
		return b.hub, nil
	}
	h, err := cdpproxy.NewHub(nil, cdpproxy.HubOptions{Logger: slog.New(slog.NewTextHandler(logWriter{b.d}, &slog.HandlerOptions{Level: slog.LevelWarn}))})
	if err != nil {
		return nil, err
	}
	b.hub = h
	return h, nil
}

// logWriter は slog の出力を daemon のログに流す。
type logWriter struct{ d *Daemon }

func (w logWriter) Write(p []byte) (int, error) {
	w.d.logger.Print(strings.TrimRight(redact.String(string(p)), "\n"))
	return len(p), nil
}

// onActivity はクライアントのメッセージで呼ばれる（すぐ戻ること）。最初の操作でブラウザの起動を始める。
func (b *browserExt) onActivity(ms *mcpSession) {
	ms.mu.Lock()
	ms.lastActive = time.Now()
	l := ms.lease
	start := l == nil && !ms.acquiring && !ms.closed
	if start {
		ms.acquiring = true
	}
	ms.mu.Unlock()
	if l != nil {
		b.mgr.Renew(l)
		return
	}
	if start {
		go func() {
			err := b.ensureLease(ms)
			ms.mu.Lock()
			ms.acquiring = false
			if err != nil {
				ms.lastErr = err.Error()
			}
			ms.mu.Unlock()
			if err != nil {
				b.d.logger.Printf("browser: MCP session %s: %v", ms.id, err)
			}
		}()
	}
}

// ensureLease は MCP セッションの貸し出し（コンテキストを作らない Bare）を取り、Hub をそのブラウザにつなぐ。
// OnContextCreate から呼ばれる（許可が出るまでブロックしてよい）。
func (b *browserExt) ensureLease(ms *mcpSession) error {
	ms.acq.Lock()
	defer ms.acq.Unlock()
	if l := ms.getLease(); l != nil {
		select {
		case <-l.Done():
		default:
			b.mgr.Renew(l)
			return b.bind(l)
		}
	}
	ctx, cancel := context.WithTimeout(b.d.ctx, 2*time.Minute)
	ms.mu.Lock()
	if ms.closed {
		ms.mu.Unlock()
		cancel()
		return errors.New("MCP セッションは閉じています")
	}
	ms.cancelAcquire = cancel
	ms.mu.Unlock()
	defer func() { cancel(); ms.mu.Lock(); ms.cancelAcquire = nil; ms.mu.Unlock() }()
	var release func()
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		next, reason, stop := b.d.reserveBrowser()
		if next != nil {
			release = next
			break
		}
		if stop {
			return fmt.Errorf("ブラウザを開始できません: %s", reason)
		}
		ms.mu.Lock()
		ms.lastErr = reason
		ms.mu.Unlock()
		select {
		case <-ctx.Done():
			return fmt.Errorf("ブラウザの資源待ち: %s: %w", reason, ctx.Err())
		case <-time.After(time.Second):
		}
	}
	l, err := b.mgr.Acquire(ctx, browser.LeaseRequest{Purpose: browser.PurposeMCP, Bare: true, Agent: ms.agent, Session: redact.Session(ms.session), Worktree: ms.worktree, Engine: ms.engine, Headless: ms.headless})
	if err != nil {
		release()
		return fmt.Errorf("管理ブラウザを貸し出せません: %w", err)
	}
	go func() { <-l.Done(); release() }()
	ms.mu.Lock()
	if ms.closed {
		ms.mu.Unlock()
		go b.mgr.Release(context.Background(), l, browser.LeaseResult{Success: true})
		return errors.New("MCP セッションは閉じています")
	}
	ms.lease = l
	ms.lastErr = ""
	ms.mu.Unlock()
	go b.watchLease(ms, l)
	if err := b.bind(l); err != nil {
		b.releaseMCPLease(ms, l, "接続を確立できません")
		return err
	}
	return nil
}

func (b *browserExt) bind(l *browser.Lease) error {
	conn := l.Conn()
	if conn == nil {
		return errors.New("ブラウザの接続がありません")
	}
	b.hubMu.Lock()
	defer b.hubMu.Unlock()
	if b.hub == nil {
		return errors.New("CDP プロキシがありません")
	}
	if b.hubConn == conn && conn.Err() == nil {
		return nil
	}
	if err := b.hub.Rebind(pipeUpstream{conn}); err != nil {
		return err
	}
	b.hubConn = conn
	return nil
}

// watchLease は貸し出しの終了（返却・期限切れ・緊急停止・クラッシュ）を見て、セッションから外す。
// セッション自体は開いたままにし、次の操作で新しい貸し出しを取る。
func (b *browserExt) watchLease(ms *mcpSession, l *browser.Lease) {
	<-l.Done()
	ms.mu.Lock()
	if ms.lease == l {
		ms.lease = nil
	}
	cl := ms.cl
	ms.mu.Unlock()
	if out := l.Outcome(); out != "" {
		msg := fmt.Sprintf("管理ブラウザの貸し出しが終了しました（%s: %v）。次の操作で新しいブラウザにつなぎます", out, l.Err())
		b.d.logger.Printf("browser: MCP session %s: %s", ms.id, msg)
		if cl != nil {
			cl.send(ipc.Event{Type: ipc.EvNotice, Message: msg})
		}
	}
}

func (b *browserExt) releaseMCPLease(ms *mcpSession, l *browser.Lease, why string) {
	ms.mu.Lock()
	if ms.lease != l {
		ms.mu.Unlock()
		return
	}
	ms.lease = nil
	ms.mu.Unlock()
	b.d.logger.Printf("browser: releasing MCP lease: %s", why)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = b.mgr.Release(ctx, l, browser.LeaseResult{Success: true})
	}()
}

// closeMCP はセッションを閉じ、セッションのコンテキストを破棄し、貸し出しを返す。
func (b *browserExt) closeMCP(ms *mcpSession, why string) {
	ms.mu.Lock()
	if ms.closed {
		ms.mu.Unlock()
		return
	}
	ms.closed = true
	if ms.cancelAcquire != nil {
		ms.cancelAcquire()
	}
	l := ms.lease
	ms.lease = nil
	ms.mu.Unlock()
	b.mu.Lock()
	delete(b.mcp, ms.id)
	b.mu.Unlock()
	if ms.configPath != "" {
		if err := os.Remove(ms.configPath); err != nil && !os.IsNotExist(err) {
			b.d.logger.Printf("browser: MCP session %s: 設定の削除に失敗: %v", ms.id, err)
		}
	}
	ms.proxy.Close()
	if l != nil {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_ = b.mgr.Release(ctx, l, browser.LeaseResult{Success: true})
		}()
	}
	b.d.logger.Printf("browser: MCP session %s closed: %s", ms.id, why)
	_ = b.d.store.AddEvent("info", "mcp.close", fmt.Sprintf("%s: %s", ms.id, why))
}

func (b *browserExt) close() {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	for _, ms := range b.sessions() {
		b.closeMCP(ms, "daemon の停止")
	}
	b.hubMu.Lock()
	if b.hub != nil {
		b.hub.Close()
	}
	b.hubMu.Unlock()
	if err := b.mgr.Close(); err != nil {
		b.d.logger.Printf("browser: close: %v", err)
	}
}

// ---- 組み込みジョブ: devpool browser check ----

// defaultWaitTextTimeout は --timeout を指定しないときの --wait-text の待機の上限。
const defaultWaitTextTimeout = 60 * time.Second

// BrowserCheckParams は devpool browser check の指定。
type BrowserCheckParams struct {
	URL                string `json:"url,omitempty"`
	Engine             string `json:"engine,omitempty"`
	Headed             bool   `json:"headed,omitempty"`
	WaitText           string `json:"wait_text,omitempty"`
	Eval               string `json:"eval,omitempty"`
	Expect             string `json:"expect,omitempty"`
	Screenshot         bool   `json:"screenshot,omitempty"`
	FailOnConsoleError bool   `json:"fail_on_console_error,omitempty"`
	Metrics            bool   `json:"metrics,omitempty"`
	TimeoutSec         int    `json:"timeout_sec,omitempty"`
}

// runBrowserCheck は管理ブラウザの新しいコンテキストでページを検証する。終了コードとメッセージを返す。
func (b *browserExt) runBrowserCheck(r *run, raw string) (int, string) {
	var p BrowserCheckParams
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return core.ExitUsage, "browser check の引数が不正です: " + err.Error()
	}
	out := func(format string, a ...any) { r.write("stdout", []byte(fmt.Sprintf(format, a...)+"\n")) }
	errOut := func(format string, a ...any) { r.write("stderr", []byte(fmt.Sprintf(format, a...)+"\n")) }
	req := browser.LeaseRequest{JobID: r.id, Worktree: r.wt.Root, Agent: r.rec.Agent, Session: r.rec.Session, Purpose: browser.PurposeJob}
	if st := b.mgr.Status(); p.Engine == "" && !p.Headed && st.Instances > 0 && st.Engine != "" {
		// 種類の指定が無ければ、起動中の管理ブラウザをそのまま使う（切り替えのために止めない）。
		// 検証ごとに新しいコンテキストを使うので、Cookie などは引き継がれない。
		req.Engine, req.Headless = st.Engine, st.Mode != "headed"
	} else if p.Engine != "" || p.Headed {
		req.Engine = p.Engine
		if req.Engine == "" {
			req.Engine = b.cfg.Engine
		}
		req.Headless = !p.Headed
	}
	errOut("[devpool] browser: 管理ブラウザの貸し出しを待っています")
	l, err := b.mgr.Acquire(r.ctx, req)
	if err != nil {
		switch {
		case errors.Is(err, browser.ErrDisabled):
			return core.ExitUnavailable, err.Error()
		case r.ctx.Err() != nil:
			return core.ExitCanceled, "貸し出しを待つ間に取り消されました"
		case errors.Is(err, browser.ErrChromeNotAllowed):
			return core.ExitUsage, err.Error()
		default:
			return 1, "管理ブラウザを貸し出せません: " + err.Error()
		}
	}
	b.mu.Lock()
	b.jobs[r.id] = l
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(b.jobs, r.id)
		b.mu.Unlock()
	}()
	info := l.Info()
	st := b.mgr.Status()
	errOut("[devpool] browser: %s（%s）lease %d context %s", st.Engine, st.Mode, info.ID, shortID(info.ContextID))
	timeout := time.Duration(p.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = time.Duration(b.cfg.JobTimeoutSeconds) * time.Second
	}
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(r.ctx, timeout)
	defer cancel()
	ok := true
	var failMsg string
	fail := func(format string, a ...any) {
		ok = false
		failMsg = fmt.Sprintf(format, a...)
		errOut("[devpool] browser: 失敗: %s", failMsg)
	}
	pages := l.Pages()
	if len(pages) == 0 {
		fail("ページを開けませんでした")
	}
	var page browser.Page
	if ok {
		page = pages[0]
		if p.URL != "" {
			t0 := time.Now()
			if err := l.Navigate(ctx, page, p.URL); err != nil {
				fail("%s を開けません: %v", redact.String(p.URL), err)
			} else {
				out("loaded %s (%s)", redact.String(p.URL), time.Since(t0).Round(time.Millisecond))
			}
		}
	}
	if ok && p.WaitText != "" {
		expr := fmt.Sprintf("!!(document.body && document.body.innerText.includes(%s))", jsString(p.WaitText))
		found := false
		// --timeout を指定していなければ、文字の待機は既定 60 秒で打ち切る（ジョブ全体の上限より短く、失敗を早く返す）
		waitCtx := ctx
		if p.TimeoutSec <= 0 {
			var cancelWait context.CancelFunc
			waitCtx, cancelWait = context.WithTimeout(ctx, defaultWaitTextTimeout)
			defer cancelWait()
		}
		for waitCtx.Err() == nil {
			res, err := l.Evaluate(waitCtx, page, expr)
			if err == nil && string(res) == "true" {
				found = true
				break
			}
			select {
			case <-waitCtx.Done():
			case <-time.After(250 * time.Millisecond):
			}
		}
		if !found {
			if ctx.Err() == nil && p.TimeoutSec <= 0 {
				fail("テキスト %q が %s 以内に表示されませんでした（--timeout で延長できます）", p.WaitText, defaultWaitTextTimeout)
			} else {
				fail("テキスト %q が表示されませんでした", p.WaitText)
			}
		} else {
			out("found text %q", p.WaitText)
		}
	}
	if ok && p.Eval != "" {
		res, err := l.Evaluate(ctx, page, p.Eval)
		if err != nil {
			fail("eval に失敗しました: %v", err)
		} else {
			out("eval: %s", redact.String(string(res)))
		}
	}
	if ok && p.Expect != "" {
		res, err := l.Evaluate(ctx, page, "!!("+p.Expect+")")
		switch {
		case err != nil:
			fail("expect の評価に失敗しました: %v", err)
		case string(res) != "true":
			fail("expect が偽でした: %s", p.Expect)
		default:
			out("expect: ok")
		}
	}
	var consoleErrors []browser.ConsoleEntry
	for _, e := range l.ConsoleLog() {
		if e.Level == "error" {
			consoleErrors = append(consoleErrors, e)
		}
	}
	for _, e := range consoleErrors {
		errOut("[devpool] browser: console error: %s", redact.String(truncateText(e.Text, 300)))
	}
	if ok && p.FailOnConsoleError && len(consoleErrors) > 0 {
		fail("コンソールにエラーが %d 件あります", len(consoleErrors))
	}
	if p.Metrics && ctx.Err() == nil {
		if ms, err := l.Metrics(ctx); err == nil {
			for _, m := range ms {
				out("metrics: js_heap_used=%s dom_nodes=%s listeners=%s documents=%s", bytesOrUnknown(m.JSHeapUsedSize), intOrUnknown(m.Nodes), intOrUnknown(m.JSEventListeners), intOrUnknown(m.Documents))
			}
		}
	}
	if p.Screenshot && ctx.Err() == nil && len(pages) > 0 {
		if dir, err := l.ArtifactsDir(); err == nil {
			path := filepath.Join(dir, "screenshot.png")
			if err := l.Screenshot(ctx, page, path); err == nil {
				out("screenshot: %s", path)
			} else {
				errOut("[devpool] browser: スクリーンショットを保存できません: %v", err)
			}
		}
	}
	if ctx.Err() != nil && r.ctx.Err() == nil && ok {
		fail("browser check が %s 以内に終わりませんでした", timeout)
	}
	// 返却（コンテキストを閉じ、Page・Context の閉じ忘れを確かめ、settled メモリを測る）。
	// 依頼元の取り消しでも返却は必ず行う。
	rctx, rcancel := context.WithTimeout(context.Background(), 60*time.Second)
	_ = b.mgr.Release(rctx, l, browser.LeaseResult{Success: ok})
	rcancel()
	switch l.Outcome() {
	case core.StateResourceExhausted:
		return core.ExitResourceExhausted, "管理ブラウザのメモリが緊急閾値を超えたため中断しました（成功としては扱いません）"
	case core.StateInterrupted:
		return core.ExitCanceled, "管理ブラウザが停止されたため中断しました"
	case core.StateTimedOut:
		return core.ExitTimeout, "貸し出しの期限が切れました"
	case core.StateFailed:
		if ok {
			return 1, "管理ブラウザが異常終了しました: " + fmt.Sprint(l.Err())
		}
	}
	if r.ctx.Err() != nil {
		return core.ExitCanceled, "取り消されました"
	}
	if !ok {
		if ctx.Err() != nil {
			return core.ExitTimeout, failMsg
		}
		return 1, failMsg
	}
	return 0, ""
}

func jsString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func truncateText(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

func intOrUnknown(v int64) string {
	if v < 0 {
		return "unknown"
	}
	return fmt.Sprint(v)
}

func bytesOrUnknown(v int64) string {
	if v < 0 {
		return "unknown"
	}
	return core.FormatMB(float64(v) / 1024 / 1024)
}

// cleanup はブラウザの成果物（保存期間 artifacts.retention_hours を過ぎたもの・合計の上限を超えた古いもの）と、
// 使われていない一時プロファイルを片付ける。devpool 管理下のディレクトリだけが対象。
func (b *browserExt) cleanup(d *Daemon, dry bool, _ time.Time) []cleanupItem {
	cfg := b.cfg.Artifacts
	root := filepath.Join(d.paths.Artifacts, "browser")
	var items []cleanupItem
	type art struct {
		path  string
		bytes int64
		mod   time.Time
	}
	var arts []art
	active := map[string]bool{}
	b.mu.Lock()
	for _, l := range b.jobs {
		if dir, err := l.ArtifactsDir(); err == nil {
			active[dir] = true
		}
	}
	b.mu.Unlock()
	ents, _ := os.ReadDir(root)
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		p := filepath.Join(root, e.Name())
		if active[p] {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		arts = append(arts, art{p, dirSize(p), fi.ModTime()})
	}
	sort.Slice(arts, func(i, j int) bool { return arts[i].mod.Before(arts[j].mod) })
	retention := time.Duration(cfg.RetentionHours) * time.Hour
	var total int64
	for _, a := range arts {
		total += a.bytes
	}
	limit := cfg.MaximumTotalSize * 1024 * 1024
	for _, a := range arts {
		reason := ""
		switch {
		case retention > 0 && time.Since(a.mod) > retention:
			reason = fmt.Sprintf("保存期間 %d 時間を過ぎたブラウザの成果物", cfg.RetentionHours)
		case limit > 0 && total > limit:
			reason = fmt.Sprintf("成果物の合計が上限 %dMB を超えたため古いものから", cfg.MaximumTotalSize)
		default:
			continue
		}
		total -= a.bytes
		items = append(items, cleanupItem{Path: a.path, Bytes: a.bytes, Reason: reason})
		if !dry && within(a.path, root) {
			_ = os.RemoveAll(a.path)
		}
	}
	// 一時プロファイル: ブラウザが起動していないときだけ（起動中のプロファイルを消さないため）
	if !b.mgr.InstanceAlive() {
		pents, _ := os.ReadDir(d.paths.Browser)
		for _, e := range pents {
			if !e.IsDir() || !strings.HasPrefix(e.Name(), "profile-") {
				continue
			}
			p := filepath.Join(d.paths.Browser, e.Name())
			items = append(items, cleanupItem{Path: p, Bytes: dirSize(p), Reason: "使われていない管理ブラウザの一時プロファイル"})
		}
		if !dry {
			b.mgr.RecoverStale(nil)
		}
	}
	return items
}

func dirSize(root string) int64 {
	var n int64
	_ = filepath.WalkDir(root, func(_ string, de os.DirEntry, err error) error {
		if err == nil && !de.IsDir() {
			if fi, err := de.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

func within(p, root string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != "." && !strings.HasPrefix(rel, "..")
}
