// Package browser は devpool が所有する管理ブラウザ（1 インスタンス）を扱う。
//
// 役割:
//   - ブラウザを 1 つだけ起動し（max_instances = 1）、ジョブ・セッションごとに新しい BrowserContext を貸し出す（Lease）。
//   - ブラウザ本体と全子孫（renderer・gpu-process・utility など）の phys_footprint を監視し、
//     閾値（Warning / Recycle / Emergency）に応じて貸し出しの停止・再起動・緊急停止を行う。
//   - 貸し出しの返却時にページとコンテキストを必ず閉じ、閉じ残し（ページ・コンテキストのリーク）と
//     settled メモリ（リーク検知器への入力）を確かめる。
//   - アイドル時はブラウザプロセスを停止する（一時停止ではない）。
//
// 安全のための原則:
//   - 停止してよいのは devpool が起動し所有権を確認できたプロセスだけ（procmgr）。管理外の Chrome / Chrome Beta には触れない。
//   - プロファイルは毎回新しい一時ディレクトリ（dataDir/profile-<random>）で、停止後に削除する。利用者の既定プロファイルは使わない。
//   - TCP のデバッグポートは開かない（--remote-debugging-pipe）。サンドボックスやサイト分離を弱めるフラグは付けない。
//
// メモリについての注意: macOS ではここで設定するハードなメモリ上限は無い。監視は一定間隔のサンプリングなので、
// サンプルの間に一時的に閾値を超えることがある。Emergency は「超えたのを観測した時点」で止める仕組みである。
package browser

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/SuguruOoki/devpool/internal/cdp"
	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/leak"
)

// 用途（LeaseRequest.Purpose）。
const (
	PurposeJob = "job" // 自動検証ジョブ（max_concurrent_jobs の対象。緊急時は resource_exhausted で中断）
	PurposeMCP = "mcp" // エージェントの MCP セッション（警告のみ。緊急時は閉じる）
)

// 状態（Status.State）。
const (
	StateIdle      = "idle"
	StateRunning   = "running"
	StateWarning   = "warning"
	StateRecycling = "recycling"
	StateEmergency = "emergency"
	StateCooldown  = "cooldown"
	StateStopped   = "stopped"
)

// 時系列サンプルのフェーズ。
const (
	PhaseLaunch            = "launch"
	PhaseBeforeJob         = "before-job"
	PhaseAfterLoad         = "after-load"
	PhaseAfterAction       = "after-action"
	PhaseAfterPageClose    = "after-page-close"
	PhaseAfterContextClose = "after-context-close"
	PhaseSettled           = "settled"
	PhaseMonitor           = "monitor"
)

var (
	// ErrDisabled は設定でブラウザが無効（browser.enabled=false）。待たずにすぐ返す。
	ErrDisabled = errors.New("browser: disabled by config (browser.enabled=false)")
	// ErrClosed は Manager が閉じられた。
	ErrClosed = errors.New("browser: manager closed")
	// ErrResourceExhausted はメモリの緊急停止で貸し出しが中断された。daemon はジョブを resource_exhausted として報告し、成功として数えない。
	ErrResourceExhausted = errors.New("browser: resource exhausted (browser memory emergency stop)")
	// ErrLeaseExpired は貸し出しが lease_timeout_seconds を過ぎて回収された。
	ErrLeaseExpired = errors.New("browser: lease expired")
	// ErrBrowserCrashed はブラウザ本体が異常終了した（パイプの切断を含む）。
	ErrBrowserCrashed = errors.New("browser: browser process crashed or exited unexpectedly")
	// ErrLeaseEnded は終了した貸し出しを使おうとした。
	ErrLeaseEnded = errors.New("browser: lease already ended")
	// ErrTargetCrashed はページの renderer がクラッシュした。
	ErrTargetCrashed = errors.New("browser: page renderer crashed")
	// ErrBusy は貸し出し中のため停止できない。
	ErrBusy = errors.New("browser: active leases exist")
	// ErrUnreleased indicates a prior managed instance may still be running.
	ErrUnreleased = errors.New("browser: managed process exit not confirmed")
	// ErrStopped は利用者の指示（devpool browser stop --force）で貸し出しが中断された。
	ErrStopped = errors.New("browser: stopped by user request")
)

// Options は Manager の動作の差し替えと調整。0 の項目は既定値になる。
type Options struct {
	// BeforeAcquire is called without Manager.mu, including after queue waits.
	BeforeAcquire func() error
	// Clock は現在時刻（貸し出しの期限・アイドル・寿命・クールダウンの判定に使う）。テストで差し替える。
	Clock func() time.Time
	// Sampler はブラウザ本体（rootPID）と子孫のメモリを測る。既定は sysinfo を使う。
	Sampler func(rootPID int) ([]ProcessSample, error)
	// OnEvent はイベントの通知先（ログ・通知用）。単一のゴルーチンから順に呼ばれる。
	// 通知が詰まった場合は捨てる（Events() には残る）。
	OnEvent func(Event)
	// Launcher はブラウザの起動方法。既定は DefaultLauncher（procmgr）。
	Launcher Launcher
	// AllowChrome は engine "chrome"（利用者の Google Chrome）を明示的に許可する。既定は拒否。
	AllowChrome bool
	// ExtraArgs はブラウザに追加するフラグ（禁止フラグは拒否する）。
	ExtraArgs []string
	// Env はブラウザの環境変数に追加・上書きする KEY=VALUE（例: テストでの HOME）。
	Env []string
	// ManualMonitor が true なら内部の監視ループを動かさない（テストが Tick を呼ぶ）。
	ManualMonitor bool

	LaunchTimeout     time.Duration // 起動から Browser.getVersion 応答まで（既定 30 秒）
	CloseTimeout      time.Duration // Browser.close の応答と終了を待つ時間（既定 5 秒）
	TerminateGrace    time.Duration // SIGTERM から SIGKILL までの猶予（既定 3 秒）
	ResponsiveTimeout time.Duration // 応答確認の Browser.getVersion の期限（既定 5 秒）
	NavigateTimeout   time.Duration // Navigate の既定の期限（既定 30 秒）
	CleanupTimeout    time.Duration // 返却時の CDP 操作全体の期限（既定 15 秒）
	PollInterval      time.Duration // Acquire が待機中に条件を見直す間隔（既定 250ms）
}

// LeaseRequest は貸し出しの要求。
type LeaseRequest struct {
	JobID    int64
	Worktree string
	Agent    string
	Session  string
	// Engine が空なら設定の browser.engine と browser.headless を使う（Headless は無視する）。
	// Engine を指定した場合は Headless もそのまま使う。
	Engine   string
	Headless bool
	// Pages は最初に開くページ数（既定 1、上限 max_pages_per_context）。
	Pages int
	// Downloads が true ならダウンロードを貸し出しごとの成果物ディレクトリへ保存する。既定は拒否。
	Downloads bool
	// Purpose は "job"（既定）か "mcp"。
	Purpose string
	// Pinned は人間が使っている貸し出し（警告のみで自動では中断しない。緊急時は閉じる）。
	Pinned bool
	// Bare が true ならコンテキストもページも作らない（MCP 用。コンテキストは cdpproxy が
	// セッションごとに作る）。ブラウザの起動・維持と、利用状況・同時数の管理だけを受け持つ。
	Bare bool
}

// LeaseResult は返却時の結果。
type LeaseResult struct {
	Success       bool
	NonIdempotent bool // 再実行すると副作用が重なる操作をしたか（daemon の再試行判断用。ここでは記録のみ）
}

// Page は貸し出し中のページ。
type Page struct {
	TargetID  string `json:"target_id"`
	SessionID string `json:"session_id"`
}

// Event はログ・通知用のイベント。
type Event struct {
	At         time.Time      `json:"at"`
	Kind       string         `json:"kind"`
	Level      string         `json:"level"` // info / warn / error
	Message    string         `json:"message"`
	InstanceID int64          `json:"instance_id,omitempty"`
	LeaseID    int64          `json:"lease_id,omitempty"`
	JobID      int64          `json:"job_id,omitempty"`
	Data       map[string]any `json:"data,omitempty"`
}

// LeaseInfo は貸し出しの表示用情報。
type LeaseInfo struct {
	ID        int64     `json:"id"`
	JobID     int64     `json:"job_id"`
	Worktree  string    `json:"worktree,omitempty"`
	Agent     string    `json:"agent,omitempty"`
	Session   string    `json:"session,omitempty"`
	Purpose   string    `json:"purpose"`
	Pinned    bool      `json:"pinned,omitempty"`
	ContextID string    `json:"context_id,omitempty"`
	Pages     int       `json:"pages"`
	State     string    `json:"state"` // starting / active / releasing
	GrantedAt time.Time `json:"granted_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

// WaitInfo は貸し出しを待っている要求。
type WaitInfo struct {
	JobID   int64     `json:"job_id"`
	Purpose string    `json:"purpose"`
	Reason  string    `json:"reason"`
	Since   time.Time `json:"since"`
}

// Status は現在の状態。
type Status struct {
	Engine          string          `json:"engine,omitempty"`
	Mode            string          `json:"mode,omitempty"` // headless / headed
	Instances       int             `json:"instances"`
	Contexts        int             `json:"contexts"`
	Pages           int             `json:"pages"`
	MemoryMB        float64         `json:"memory_mb"`
	MemoryAt        time.Time       `json:"-"` // time of the measurement, not the status read
	PeakMB          float64         `json:"peak_mb"`
	TrendMBPerMin   float64         `json:"trend_mb_per_min"`
	ReuseCount      int             `json:"reuse_count"`
	MaxReuse        int             `json:"max_reuse"`
	Uptime          time.Duration   `json:"uptime"`
	LeakSuspected   bool            `json:"leak_suspected"`
	LeakReasons     []string        `json:"leak_reasons,omitempty"`
	RecycleReasons  []string        `json:"recycle_reasons,omitempty"`
	CurrentJob      int64           `json:"current_job,omitempty"`
	CurrentWorktree string          `json:"current_worktree,omitempty"`
	Processes       []ProcessSample `json:"processes,omitempty"`
	State           string          `json:"state"`
	Leases          []LeaseInfo     `json:"leases,omitempty"`
	Waiting         []WaitInfo      `json:"waiting,omitempty"`
	CooldownUntil   time.Time       `json:"cooldown_until,omitempty"`
	Ownership       *core.Ownership `json:"ownership,omitempty"` // 所有権トークンは空にする（永続化用は Manager.Ownership）
}

// SettledRecord はジョブ後の settled メモリ。
type SettledRecord struct {
	JobID int64     `json:"job_id"`
	MB    float64   `json:"mb"`
	At    time.Time `json:"at"`
}

// Diagnostics は Recycle 閾値に達したときの最小限の診断（ヒープスナップショットは取らない）。
type Diagnostics struct {
	At        time.Time       `json:"at"`
	TotalMB   float64         `json:"total_mb"`
	Processes []ProcessSample `json:"processes"`
	Pages     []PageMetrics   `json:"pages"`
	Path      string          `json:"path,omitempty"` // 書き出したファイル
}

// InstanceRecord はブラウザインスタンス 1 つ分の履歴。
type InstanceRecord struct {
	ID            int64            `json:"id"`
	Engine        string           `json:"engine"`
	Headless      bool             `json:"headless"`
	Executable    string           `json:"executable"`
	Version       string           `json:"version,omitempty"`
	PID           int              `json:"pid"`
	LaunchedAt    time.Time        `json:"launched_at"`
	StoppedAt     time.Time        `json:"stopped_at,omitempty"`
	LaunchReason  string           `json:"launch_reason"`
	StopReason    string           `json:"stop_reason,omitempty"`
	ReuseCount    int              `json:"reuse_count"`
	PeakMB        float64          `json:"peak_mb"`
	LastMB        float64          `json:"last_mb"`
	Settled       []SettledRecord  `json:"settled,omitempty"`
	Released      bool             `json:"released"` // 停止後にプロセスが残っていないことを確認できた
	RemainingPIDs []int            `json:"remaining_pids,omitempty"`
	Leak          *leak.Assessment `json:"leak,omitempty"`
	Diagnostics   *Diagnostics     `json:"diagnostics,omitempty"`
	Running       bool             `json:"running"`
}

// TimeSample は時系列の記録。不明な値は -1。
type TimeSample struct {
	At           time.Time       `json:"at"`
	Phase        string          `json:"phase"`
	InstanceID   int64           `json:"instance_id"`
	JobID        int64           `json:"job_id,omitempty"`
	Worktree     string          `json:"worktree,omitempty"`
	TotalMB      float64         `json:"total_mb"`
	Renderers    []ProcessSample `json:"renderers,omitempty"`
	JSHeapUsedMB float64         `json:"js_heap_used_mb"`
	DOMNodes     int64           `json:"dom_nodes"`
	Listeners    int64           `json:"listeners"`
	Documents    int64           `json:"documents"`
	Pages        int             `json:"pages"`
	Contexts     int             `json:"contexts"`
	WebSockets   int             `json:"websockets"` // Network を有効にした貸し出しがなければ -1（unknown）
	CPUPercent   float64         `json:"cpu_percent"`
}

// StopResult は StopIdleNow の結果。
type StopResult struct {
	Stopped       bool    `json:"stopped"`
	Reason        string  `json:"reason"`
	FreedMB       float64 `json:"freed_mb"` // 停止直前に観測した合計（解放された見込み量）
	Released      bool    `json:"released"` // プロセスが残っていないことを確認できた
	RemainingPIDs []int   `json:"remaining_pids,omitempty"`
}

// RecoverReport は RecoverStale の結果。
type RecoverReport struct {
	Terminated      []int    `json:"terminated"` // 停止した所有ブラウザの PID
	Gone            int      `json:"gone"`       // 既に存在しなかった記録の数
	Skipped         []string `json:"skipped,omitempty"`
	Remaining       []int    `json:"remaining,omitempty"`
	RemovedProfiles []string `json:"removed_profiles,omitempty"`
}

type identity struct {
	engine   string
	headless bool
}

func (i identity) String() string {
	if i.headless {
		return i.engine + "/headless"
	}
	return i.engine + "/headed"
}

type memState int

const (
	memNormal memState = iota
	memWarning
	memRecycle
	memEmergency
)

// instance は起動中のブラウザ。可変の項目は Manager.mu で保護する。
type instance struct {
	id         int64
	ident      identity
	exe        string
	proc       Process
	conn       *cdp.Conn
	profileDir string
	launchedAt time.Time
	version    string
	baseline   map[string]bool // 起動時からあるターゲット（about:blank）
	unsub      func()
	stopCh     chan struct{}
	stopOnce   sync.Once

	reuse          int
	recycle        bool
	recycleReasons []string
	stopping       bool
	lastSamples    []ProcessSample
	lastTotal      float64
	lastSampleAt   time.Time
	peak           float64
	memState       memState
	diagSaved      bool
	leakNotified   bool
	sessions       map[string]*Lease // sessionId → lease
	targets        map[string]*Lease // targetId → lease
	record         *InstanceRecord
}

// Manager は管理ブラウザ。並行に使ってよい。
type Manager struct {
	cfg          config.BrowserConfig
	dataDir      string
	artifactsDir string
	opts         Options
	clock        func() time.Time
	sampler      func(int) ([]ProcessSample, error)
	launcher     Launcher
	detector     *leak.Detector

	mu             sync.Mutex
	changed        chan struct{}
	closed         bool
	inst           *instance
	launching      bool
	unreleased     *instance
	stopping       int
	reaping        int // 監視ループから非同期に後始末中の期限切れの貸し出しの数（Close が待つ）
	leases         map[int64]*Lease
	nextLeaseID    int64
	nextInstID     int64
	emergency      bool
	cooldownUntil  time.Time
	lastActivity   time.Time
	identWaiters   map[identity]int
	waiters        map[*waitEntry]struct{}
	liveProfiles   map[string]bool // 起動中・停止前のプロファイル（RecoverStale で消さない）
	lastAssessment leak.Assessment
	history        []InstanceRecord
	samples        []TimeSample
	events         []Event

	evCh     chan Event
	evClosed bool
	evDone   chan struct{}
	stopLoop chan struct{}
	loopDone chan struct{}
}

type waitEntry struct {
	info WaitInfo
}

const (
	maxHistory    = 32
	maxSamples    = 512
	maxEvents     = 256
	maxSettledRec = 64
)

// NewManager は Manager を作る。dataDir は一時プロファイルの置き場（paths.Browser）、
// artifactsDir は成果物（スクリーンショット・ダウンロード・診断）の置き場（paths.Artifacts）。
// ブラウザは最初の Acquire まで起動しない。
func NewManager(cfg config.BrowserConfig, dataDir string, artifactsDir string, opts Options) *Manager {
	cfg = normalizeConfig(cfg)
	if opts.Clock == nil {
		opts.Clock = time.Now
	}
	if opts.Launcher == nil {
		opts.Launcher = DefaultLauncher()
	}
	if opts.Sampler == nil {
		ps := newProcSampler()
		opts.Sampler = ps.Sample
	}
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&opts.LaunchTimeout, 30*time.Second)
	def(&opts.CloseTimeout, 5*time.Second)
	def(&opts.TerminateGrace, 3*time.Second)
	def(&opts.ResponsiveTimeout, 5*time.Second)
	def(&opts.NavigateTimeout, 30*time.Second)
	def(&opts.CleanupTimeout, 15*time.Second)
	def(&opts.PollInterval, 250*time.Millisecond)
	m := &Manager{
		cfg:          cfg,
		dataDir:      dataDir,
		artifactsDir: artifactsDir,
		opts:         opts,
		clock:        opts.Clock,
		sampler:      opts.Sampler,
		launcher:     opts.Launcher,
		detector:     leak.New(cfg.Leak),
		changed:      make(chan struct{}),
		leases:       map[int64]*Lease{},
		identWaiters: map[identity]int{},
		waiters:      map[*waitEntry]struct{}{},
		liveProfiles: map[string]bool{},
		evCh:         make(chan Event, 256),
		evDone:       make(chan struct{}),
		stopLoop:     make(chan struct{}),
		loopDone:     make(chan struct{}),
	}
	m.lastActivity = m.clock()
	go m.eventLoop()
	if opts.ManualMonitor {
		close(m.loopDone)
	} else {
		go m.monitorLoop()
	}
	return m
}

// normalizeConfig は意味を持たない 0 の値を既定値に置き換える。
func normalizeConfig(c config.BrowserConfig) config.BrowserConfig {
	d := config.Default().Browser
	if c.Engine == "" {
		c.Engine = d.Engine
	}
	if c.MaxConcurrentJobs <= 0 {
		c.MaxConcurrentJobs = d.MaxConcurrentJobs
	}
	if c.MaxContexts <= 0 {
		c.MaxContexts = d.MaxContexts
	}
	if c.MaxPagesPerContext <= 0 {
		c.MaxPagesPerContext = d.MaxPagesPerContext
	}
	if c.IdleTimeoutSeconds <= 0 {
		c.IdleTimeoutSeconds = d.IdleTimeoutSeconds
	}
	if c.LeaseTimeoutSecond <= 0 {
		c.LeaseTimeoutSecond = d.LeaseTimeoutSecond
	}
	if c.MaxReuseCount <= 0 {
		c.MaxReuseCount = d.MaxReuseCount
	}
	if c.MaxLifetimeSeconds <= 0 {
		c.MaxLifetimeSeconds = d.MaxLifetimeSeconds
	}
	if c.CooldownSeconds < 0 {
		c.CooldownSeconds = 0
	}
	if c.Memory.WarningMB <= 0 {
		c.Memory.WarningMB = d.Memory.WarningMB
	}
	if c.Memory.RecycleMB <= 0 {
		c.Memory.RecycleMB = d.Memory.RecycleMB
	}
	if c.Memory.EmergencyMB <= 0 {
		c.Memory.EmergencyMB = d.Memory.EmergencyMB
	}
	if c.Memory.MonitorIntervalSeconds <= 0 {
		c.Memory.MonitorIntervalSeconds = d.Memory.MonitorIntervalSeconds
	}
	if c.Artifacts.ConsoleLogLimit <= 0 {
		c.Artifacts.ConsoleLogLimit = d.Artifacts.ConsoleLogLimit
	}
	if c.Artifacts.Screenshot == "" {
		c.Artifacts.Screenshot = d.Artifacts.Screenshot
	}
	if c.Leak.SettleSeconds < 0 {
		c.Leak.SettleSeconds = 0
	}
	return c
}

// ---- 通知と共通の補助 ----

// broadcastLocked は状態の変化を待機中の Acquire へ伝える。m.mu を保持して呼ぶ。
func (m *Manager) broadcastLocked() {
	close(m.changed)
	m.changed = make(chan struct{})
}

func (m *Manager) broadcast() {
	m.mu.Lock()
	m.broadcastLocked()
	m.mu.Unlock()
}

// emit はイベントを記録して通知する（m.mu を保持せずに呼ぶ。保持している場合は emitLocked）。
// OnEvent への通知は上限付きのチャネル経由で、詰まった場合は捨てる（呼び出し側を止めない）。
func (m *Manager) emit(ev Event) {
	m.mu.Lock()
	m.emitLocked(ev)
	m.mu.Unlock()
}

func (m *Manager) emitLocked(ev Event) {
	if ev.At.IsZero() {
		ev.At = m.clock()
	}
	if ev.Level == "" {
		ev.Level = "info"
	}
	m.events = append(m.events, ev)
	if len(m.events) > maxEvents {
		m.events = append([]Event(nil), m.events[len(m.events)-maxEvents:]...)
	}
	if m.opts.OnEvent != nil && !m.evClosed {
		select {
		case m.evCh <- ev:
		default:
		}
	}
}

func (m *Manager) eventLoop() {
	defer close(m.evDone)
	for ev := range m.evCh {
		if m.opts.OnEvent != nil {
			func() {
				defer func() { _ = recover() }()
				m.opts.OnEvent(ev)
			}()
		}
	}
}

// Events は最近のイベント（上限付き）を返す。
func (m *Manager) Events() []Event {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Event(nil), m.events...)
}

// History は過去と現在のインスタンスの履歴（上限付き）を返す。
func (m *Manager) History() []InstanceRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]InstanceRecord, 0, len(m.history)+1)
	for _, r := range m.history {
		out = append(out, copyRecord(r))
	}
	if m.inst != nil && m.inst.record != nil {
		r := copyRecord(*m.inst.record)
		r.ReuseCount = m.inst.reuse
		r.PeakMB = m.inst.peak
		r.LastMB = m.inst.lastTotal
		r.Running = true
		out = append(out, r)
	}
	return out
}

func copyRecord(r InstanceRecord) InstanceRecord {
	r.Settled = append([]SettledRecord(nil), r.Settled...)
	r.RemainingPIDs = append([]int(nil), r.RemainingPIDs...)
	return r
}

// Samples は時系列の記録（上限付き）を返す。
func (m *Manager) Samples() []TimeSample {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]TimeSample, len(m.samples))
	copy(out, m.samples)
	return out
}

// Ownership は現在のブラウザの所有権の記録（daemon が永続化する）。起動していなければ false。
func (m *Manager) Ownership() (core.Ownership, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.inst == nil {
		return core.Ownership{}, false
	}
	return m.inst.proc.Ownership(), true
}

// LeakAssessment は直近のリーク判定。
func (m *Manager) LeakAssessment() leak.Assessment {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastAssessment
}

// Status は現在の状態を返す。
func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.clock()
	s := Status{MaxReuse: m.cfg.MaxReuseCount, State: m.stateLocked(now), CooldownUntil: m.cooldownUntil}
	if !now.Before(m.cooldownUntil) {
		s.CooldownUntil = time.Time{}
	}
	if inst := m.inst; inst != nil {
		s.Engine = inst.ident.engine
		s.Mode = "headed"
		if inst.ident.headless {
			s.Mode = "headless"
		}
		s.Instances = 1
		s.ReuseCount = inst.reuse
		s.Uptime = now.Sub(inst.launchedAt)
		s.MemoryMB = inst.lastTotal
		s.MemoryAt = inst.lastSampleAt
		s.PeakMB = inst.peak
		s.RecycleReasons = append([]string(nil), inst.recycleReasons...)
		for _, p := range inst.lastSamples {
			s.Processes = append(s.Processes, p)
		}
		// 表示用なので所有権トークンは載せない。トークンを知った別のプロセスが同じ環境変数を持つと
		// 所有物とみなされて停止対象に入りうるため、表示・ログへ出さない（永続化には Ownership() を使う）。
		o := inst.proc.Ownership()
		o.Token = ""
		s.Ownership = &o
	}
	s.Instances += m.stopping
	a := m.lastAssessment
	s.TrendMBPerMin = a.SlopeMBPerMin
	s.LeakSuspected = a.Suspected
	for _, sig := range a.Signals {
		s.LeakReasons = append(s.LeakReasons, sig.Name+": "+sig.Detail)
	}
	var latest *Lease
	for _, l := range m.leases {
		info := l.infoLocked()
		s.Leases = append(s.Leases, info)
		if l.ContextID != "" {
			s.Contexts++
		}
		s.Pages += info.Pages
		if l.state == leaseActive && (latest == nil || l.grantedAt.After(latest.grantedAt)) {
			latest = l
		}
	}
	sortLeaseInfos(s.Leases)
	if latest != nil {
		s.CurrentJob = latest.req.JobID
		s.CurrentWorktree = latest.req.Worktree
	}
	for w := range m.waiters {
		s.Waiting = append(s.Waiting, w.info)
	}
	return s
}

func (m *Manager) stateLocked(now time.Time) string {
	switch {
	case m.emergency:
		return StateEmergency
	case now.Before(m.cooldownUntil):
		return StateCooldown
	case m.stopping > 0:
		return StateRecycling
	case m.inst == nil && m.launching:
		return StateRunning
	case m.inst == nil:
		return StateStopped
	case m.inst.recycle:
		return StateRecycling
	case m.inst.memState >= memWarning:
		return StateWarning
	case m.leasesOnLocked(m.inst) > 0:
		return StateRunning
	}
	return StateIdle
}

// leasesOnLocked は inst 上の貸し出し（準備中・返却中を含む）の数。
func (m *Manager) leasesOnLocked(inst *instance) int {
	n := 0
	for _, l := range m.leases {
		if l.inst == inst || (l.inst == nil && inst == nil) {
			n++
		}
	}
	return n
}

// markRecycleLocked はインスタンスを再起動対象にする（新しい貸し出しを止める）。
func (m *Manager) markRecycleLocked(inst *instance, reason string) {
	if inst == nil {
		return
	}
	for _, r := range inst.recycleReasons {
		if r == reason {
			return
		}
	}
	first := !inst.recycle
	inst.recycle = true
	inst.recycleReasons = append(inst.recycleReasons, reason)
	m.emitLocked(Event{Kind: "recycle-marked", Level: "warn", InstanceID: inst.id, Message: "browser marked for recycle: " + reason, Data: map[string]any{"first": first}})
	m.broadcastLocked()
}

// Close は監視を止め、すべての貸し出しを終了し、ブラウザを停止してプロファイルを削除する。
// 他のゴルーチンが進めている起動・停止・期限切れの回収の完了も待つ（上限あり。超えた場合はエラーを返す）。
func (m *Manager) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	var victims []*Lease
	for _, l := range m.leases {
		if m.claimEndLocked(l, ErrClosed) {
			victims = append(victims, l)
		}
	}
	inst := m.inst
	if inst != nil {
		m.beginStopLocked(inst)
	}
	m.broadcastLocked()
	m.mu.Unlock()

	close(m.stopLoop)
	<-m.loopDone
	if inst != nil {
		m.finishStop(inst, "manager closed", true)
	}
	m.mu.Lock()
	for _, l := range victims {
		m.finishLeaseLocked(l)
	}
	m.broadcastLocked()
	m.mu.Unlock()
	// 他のゴルーチンが進めている起動・停止（Release 後の再起動・クラッシュの後始末・緊急停止・
	// Close と競合した起動）と期限切れの回収が終わるまで待つ。待たずに戻ると、daemon が終了した後に
	// 所有ブラウザやプロファイルが残りうる。各処理は内部の期限で必ず終わるため、上限付きで待つ。
	var closeErr error
	limit := m.opts.LaunchTimeout + 2*m.opts.CloseTimeout + m.opts.TerminateGrace + m.opts.CleanupTimeout + 10*time.Second
	if !m.waitInflight(limit) {
		closeErr = fmt.Errorf("browser: close: in-flight browser start/stop did not finish within %s", limit)
	}
	m.mu.Lock()
	m.evClosed = true
	close(m.evCh)
	m.mu.Unlock()
	<-m.evDone
	return closeErr
}

// waitInflight は進行中の起動・停止・回収が無くなるまで（最大 limit）待つ。終わったら true。
func (m *Manager) waitInflight(limit time.Duration) bool {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	m.mu.Lock()
	defer m.mu.Unlock()
	for m.launching || m.stopping > 0 || m.reaping > 0 {
		ch := m.changed
		m.mu.Unlock()
		select {
		case <-ch:
		case <-timer.C:
			m.mu.Lock()
			return false
		}
		m.mu.Lock()
	}
	return true
}
