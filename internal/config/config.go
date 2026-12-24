// Package config は ~/.devpool/config/config.yaml とプロジェクト設定を読む。
// ファイルが無い・項目が欠けている場合は既定値を使う。既定値は実測前の初期値である。
package config

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/paths"
	"github.com/SuguruOoki/devpool/internal/yamlite"
)

// FileVersion is independent of the executable, protocol and database.
const FileVersion = 1

// Config は全体設定。
type Config struct {
	FileVersion int       `json:"config_version"`
	Logs        LogConfig `json:"logs"`
	// Warnings は読み込み時の警告（未知のキーなど）。保存しない。
	Warnings  []string         `json:"-"`
	Resources Resources        `json:"resources"`
	Pressure  PressureConfig   `json:"pressure"`
	Scheduler SchedulerConfig  `json:"scheduler"`
	CPUs      map[string]int   `json:"cpu_slots,omitempty"`
	Estimates map[string]int64 `json:"estimates_mb"`
	Conflicts [][]string       `json:"conflicts"`
	Browser   BrowserConfig    `json:"browser"`
	Snapshot  SnapshotConfig   `json:"snapshot"`
	Sandbox   SandboxConfig    `json:"sandbox"`
	Unmanaged UnmanagedConfig  `json:"unmanaged"`
	Preview   PreviewGlobal    `json:"preview"`
	Agents    AgentsConfig     `json:"agents"`
	Extra     map[string]any   `json:"-"`
}

// LogConfig controls retained output, never the foreground command's stream.
type LogConfig struct {
	Mode           string `json:"mode"`
	MaxKiB         int    `json:"max_kib"`
	RetainJobs     int    `json:"retain_jobs"`
	RetentionHours int    `json:"retention_hours"`
}

// Resources はローカルのメモリ予算と同時実行数の設定。
type Resources struct {
	MaxCPUs                int     `json:"max_cpus"`
	PhysicalMemoryGB       Flex    `json:"physical_memory_gb"` // "auto" または数値
	EmergencyReserveGB     float64 `json:"emergency_reserve_gb"`
	DesktopBaselineGB      float64 `json:"desktop_baseline_gb"` // macOS・常駐アプリ・AI エージェント本体の想定量
	HeavyJobConcurrency    int     `json:"heavy_job_concurrency"`
	TypecheckConcurrency   int     `json:"typecheck_concurrency"`
	BuildConcurrency       int     `json:"build_concurrency"`
	PreviewConcurrency     int     `json:"preview_concurrency"`
	SQLTestWorkers         int     `json:"sql_test_workers"`
	UnitTestWorkers        int     `json:"unit_test_workers"`
	IdleTimeoutSeconds     int     `json:"idle_timeout_seconds"`
	MonitorIntervalSeconds int     `json:"monitor_interval_seconds"`
}

// PressureConfig はメモリプレッシャーの判定とヒステリシス。
type PressureConfig struct {
	RecoveryStableSeconds  int     `json:"recovery_stable_seconds"`    // 下げる前に安定を待つ秒数
	EscalateSamples        int     `json:"escalate_samples"`           // 上げる前に連続して観測するサンプル数
	SwapoutWarnPagesPerSec float64 `json:"swapout_warn_pages_per_sec"` // 継続的なスワップアウト速度（参考値として Warning 判定に使う）
	SwapoutWarnMiBPerSec   float64 `json:"swapout_warn_mib_per_sec"`   // 正のとき pages/s より優先
	SwapUsedWarnMiB        float64 `json:"swap_used_warn_mib"`         // 使用量の通知のみ。0 で無効
	AvailableWarnMB        int64   `json:"available_warn_mb"`          // 空き+回収可能がこれ未満で Warning 候補
	AvailableCriticalMB    int64   `json:"available_critical_mb"`
	UseKernelLevel         bool    `json:"use_kernel_level"`
}

// SchedulerConfig はキューの挙動。
type SchedulerConfig struct {
	AgingIntervalSeconds int     `json:"aging_interval_seconds"`
	AgingStep            int     `json:"aging_step"`
	StarvationSeconds    int     `json:"starvation_seconds"` // これ以上待った先頭ジョブがあれば後続の追い越しを止める
	MaxQueue             int     `json:"max_queue"`
	DetachGraceSeconds   int     `json:"detach_grace_seconds"` // クライアント切断後に再接続を待つ秒数
	SafetyFactor         float64 `json:"safety_factor"`        // P95 に掛ける係数
	MinSamples           int     `json:"min_samples"`          // 履歴予測に必要な最小件数
	DefaultTimeoutSecond int     `json:"default_timeout_seconds"`
}

// BrowserConfig は管理ブラウザの設定。
type BrowserConfig struct {
	Enabled               bool              `json:"enabled"`
	Engine                string            `json:"engine"` // chromium / chrome / chrome-beta / headless-shell
	MaxInstances          int               `json:"max_instances"`
	MaxConcurrentJobs     int               `json:"max_concurrent_jobs"`
	MaxContexts           int               `json:"max_contexts"`
	MaxPagesPerContext    int               `json:"max_pages_per_context"`
	Headless              bool              `json:"headless"`
	IdleTimeoutSeconds    int               `json:"idle_timeout_seconds"`
	JobTimeoutSeconds     int               `json:"job_timeout_seconds"`
	LeaseTimeoutSecond    int               `json:"lease_timeout_seconds"`
	MaxReuseCount         int               `json:"max_reuse_count"`
	MaxLifetimeSeconds    int               `json:"max_lifetime_seconds"`
	CooldownSeconds       int               `json:"cooldown_seconds"`
	Memory                BrowserMemory     `json:"memory"`
	Artifacts             BrowserArtifacts  `json:"artifacts"`
	Leak                  LeakConfig        `json:"leak"`
	Executables           map[string]string `json:"executables"` // engine → 実行ファイルの明示指定
	MCPSessionIdleSeconds int               `json:"mcp_session_idle_seconds"`
}

// BrowserMemory はブラウザ全体（本体・Renderer・GPU・Utility の合計）の閾値。
type BrowserMemory struct {
	TargetMB               int64 `json:"target_mb"`
	WarningMB              int64 `json:"warning_mb"`
	RecycleMB              int64 `json:"recycle_mb"`
	EmergencyMB            int64 `json:"emergency_mb"`
	MonitorIntervalSeconds int   `json:"monitor_interval_seconds"`
}

// BrowserArtifacts は成果物の保存方針。
type BrowserArtifacts struct {
	Screenshot       string `json:"screenshot"` // off / on-failure / always
	Video            string `json:"video"`
	Trace            string `json:"trace"`
	RetentionHours   int    `json:"retention_hours"`
	MaximumTotalSize int64  `json:"maximum_total_size_mb"`
	ConsoleLogLimit  int    `json:"console_log_limit"`
	NetworkLogLimit  int    `json:"network_log_limit"`
}

// LeakConfig はリーク検知の閾値。
type LeakConfig struct {
	ConsecutiveIncreases int   `json:"consecutive_increases"`
	PerJobGrowthMB       int64 `json:"per_job_growth_mb"`
	BaselineGrowthMB     int64 `json:"baseline_growth_mb"`
	PerMinuteGrowthMB    int64 `json:"per_minute_growth_mb"`
	SettleSeconds        int   `json:"settle_seconds"`
}

// SnapshotConfig はスナップショットから除外するパターン。
type SnapshotConfig struct {
	ExcludeUntracked []string `json:"exclude_untracked"` // 未追跡ファイルのうち除外するもの（秘密情報）
	ExcludeAlways    []string `json:"exclude_always"`
	MaxRetries       int      `json:"max_retries"`
	MaxFileMB        int64    `json:"max_file_mb"`
}

// SandboxConfig は検証専用環境。
type SandboxConfig struct {
	Enabled bool `json:"enabled"`
	Count   int  `json:"count_per_project"`
}

// UnmanagedConfig は管理対象外プロセスの表示。
type UnmanagedConfig struct {
	HeavyThresholdMB int64    `json:"heavy_threshold_mb"`
	Watch            []string `json:"watch"` // 表示対象のプロセス名
}

// PreviewGlobal は開発サーバー管理。
type PreviewGlobal struct {
	IdleTimeoutSeconds int `json:"idle_timeout_seconds"`
	StartTimeoutSecond int `json:"start_timeout_seconds"`
	StopGraceSeconds   int `json:"stop_grace_seconds"`
}

// AgentsConfig はエージェント統合。
type AgentsConfig struct {
	MCPFallback   string   `json:"mcp_fallback"`
	MCPOutside    string   `json:"mcp_outside"`
	InterceptPnpm bool     `json:"intercept_pnpm"`
	ShimCommands  []string `json:"shim_commands"`
}

// Default sizes unspecified values from the current Mac.
func Default() Config { return DefaultsFor(physicalMiB()) }

func baseConfig() Config {
	return Config{
		FileVersion: FileVersion,
		Logs:        LogConfig{Mode: "memory", MaxKiB: 64, RetainJobs: 32, RetentionHours: 12},
		Resources: Resources{
			PhysicalMemoryGB:    "auto",
			HeavyJobConcurrency: 1, TypecheckConcurrency: 1, BuildConcurrency: 1, PreviewConcurrency: 1,
			SQLTestWorkers: 1, UnitTestWorkers: 1, IdleTimeoutSeconds: 180, MonitorIntervalSeconds: 2,
		},
		Pressure: PressureConfig{
			RecoveryStableSeconds: 30, EscalateSamples: 2, SwapoutWarnMiBPerSec: 62.5, SwapUsedWarnMiB: 8192,
			AvailableWarnMB: 768, AvailableCriticalMB: 256, UseKernelLevel: true,
		},
		Scheduler: SchedulerConfig{
			AgingIntervalSeconds: 60, AgingStep: 10, StarvationSeconds: 300, MaxQueue: 64,
			DetachGraceSeconds: 60, SafetyFactor: 1.15, MinSamples: 5, DefaultTimeoutSecond: 3600,
		},
		Estimates: map[string]int64{
			string(core.KindLightweight):   300,
			string(core.KindLint):          1500,
			string(core.KindTypecheckSrc):  2048,
			string(core.KindTypecheckFull): 4096,
			string(core.KindUnitTest):      3000,
			string(core.KindSQLTest):       3000,
			string(core.KindBuild):         4096,
			string(core.KindPreview):       2500,
			string(core.KindE2E):           3500,
			string(core.KindBrowser):       1500,
			string(core.KindCustom):        2000,
		},
		Conflicts: [][]string{
			{"e2e", "typecheck-full"},
			{"e2e", "build"},
			{"e2e", "e2e"},
			{"typecheck-full", "typecheck-full"},
			{"typecheck-full", "preview:watch"},
			{"preview:headed", "preview:headed"},
			{"browser", "typecheck-full"},
		},
		Browser: BrowserConfig{
			Enabled: true, Engine: "chromium", MaxInstances: 1, MaxConcurrentJobs: 1, MaxContexts: 2, MaxPagesPerContext: 2,
			Headless: true, IdleTimeoutSeconds: 60, JobTimeoutSeconds: 300, LeaseTimeoutSecond: 360,
			MaxReuseCount: 10, MaxLifetimeSeconds: 900, CooldownSeconds: 30,

			Artifacts:             BrowserArtifacts{Screenshot: "on-failure", Video: "off", Trace: "on-failure", RetentionHours: 24, MaximumTotalSize: 500, ConsoleLogLimit: 200, NetworkLogLimit: 200},
			Leak:                  LeakConfig{ConsecutiveIncreases: 3, PerJobGrowthMB: 200, BaselineGrowthMB: 1024, PerMinuteGrowthMB: 500, SettleSeconds: 3},
			Executables:           map[string]string{},
			MCPSessionIdleSeconds: 600,
		},
		Snapshot: SnapshotConfig{
			ExcludeUntracked: []string{".env", ".env.*", "*.env", ".envrc", "*.pem", "*.key", "*.p12", "*.pfx", "id_rsa*", "*.sqlite", "*.db", ".npmrc.local", "credentials*.json", "*.secret*"},
			ExcludeAlways:    []string{".git", "node_modules", ".DS_Store"},
			MaxRetries:       3,
			MaxFileMB:        50,
		},
		Sandbox:   SandboxConfig{Enabled: true, Count: 1},
		Unmanaged: UnmanagedConfig{HeavyThresholdMB: 500, Watch: []string{"node", "esbuild", "pnpm", "turbo", "vitest", "playwright", "codex", "claude", "Google Chrome", "Google Chrome Beta", "Google Chrome Helper", "Google Chrome Beta Helper", "Chromium", "chrome-headless-shell", "OrbStack Helper", "com.docker", "vite", "tsc", "tsgo", "prisma"}},
		Preview:   PreviewGlobal{IdleTimeoutSeconds: 180, StartTimeoutSecond: 180, StopGraceSeconds: 10},
		Agents:    AgentsConfig{MCPFallback: "deny", MCPOutside: "passthrough", InterceptPnpm: true, ShimCommands: []string{"pnpm", "node"}},
	}
}

// Load は全体設定を読む。ファイルが無ければ既定値を返す。
func Load(p paths.Paths) (Config, error) {
	cfg, _, err := LoadSource(p)
	return cfg, err
}

// LoadSource は編集前のファイルと、同じ内容から読み取った設定を返す。
// ファイルが存在しない場合のみ元のバイト列が nil になる。
func LoadSource(p paths.Paths) (Config, []byte, error) {
	b, err := os.ReadFile(p.ConfigFile())
	if errors.Is(err, os.ErrNotExist) {
		return Default(), nil, nil
	}
	if err != nil {
		return Default(), nil, err
	}
	cfg, err := decodeFor(b, physicalMiB())
	if err != nil {
		return cfg, nil, fmt.Errorf("%s: %w", p.ConfigFile(), err)
	}
	if unknown, err := yamlite.UnknownKeys(b, &cfg); err == nil && len(unknown) > 0 {
		cfg.Warnings = append(cfg.Warnings, fmt.Sprintf("%s: 未知のキーを無視しました: %s", p.ConfigFile(), strings.Join(unknown, ", ")))
	}
	return cfg, b, cfg.Validate()
}

// Validate は値の範囲を確かめる。
func (c *Config) Validate() error {
	if c.FileVersion != FileVersion {
		return errors.New("config_version: unsupported configuration version")
	}
	if (c.Agents.MCPFallback != "deny" && c.Agents.MCPFallback != "direct") || (c.Agents.MCPOutside != "deny" && c.Agents.MCPOutside != "passthrough") {
		return errors.New("agents: mcp_fallback deny/direct, mcp_outside deny/passthrough")
	}
	l := c.Logs
	if (l.Mode != "memory" && l.Mode != "off" && l.Mode != "redacted") || l.MaxKiB < 1 || l.MaxKiB > 256 || l.RetainJobs < 1 || l.RetainJobs > 128 || l.RetentionHours < 1 || l.RetentionHours > 168 {
		return errors.New("logs: mode memory/off/redacted, max_kib 1..256, retain_jobs 1..128, retention_hours 1..168")
	}
	r := c.Resources
	if r.MaxCPUs < 0 || r.MaxCPUs > 1<<20 || r.UnitTestWorkers < 0 || r.SQLTestWorkers < 0 || r.UnitTestWorkers > 1<<20 || r.SQLTestWorkers > 1<<20 {
		return errors.New("resources: invalid CPU or worker count")
	}
	for k, n := range c.CPUs {
		if _, err := core.ParseKind(k); err != nil || n < 1 || n > 1<<20 {
			return errors.New("cpu_slots: expected a known job kind and positive CPU slots")
		}
	}
	if !(r.EmergencyReserveGB >= 0 && r.EmergencyReserveGB <= 1<<30 && r.DesktopBaselineGB >= 0 && r.DesktopBaselineGB <= 1<<30) {
		return errors.New("resources: reserve/baseline must be >= 0")
	}
	if r.HeavyJobConcurrency < 1 || r.TypecheckConcurrency < 1 || r.BuildConcurrency < 1 || r.PreviewConcurrency < 1 {
		return errors.New("resources: concurrency values must be >= 1")
	}
	if r.MonitorIntervalSeconds < 1 {
		return errors.New("resources: monitor_interval_seconds must be >= 1")
	}
	if c.Pressure.SwapoutWarnPagesPerSec < 0 || c.Pressure.SwapoutWarnMiBPerSec < 0 || c.Pressure.SwapUsedWarnMiB < 0 {
		return errors.New("pressure: swapout_warn_pages_per_sec / swapout_warn_mib_per_sec / swap_used_warn_mib must be >= 0")
	}
	if r.PhysicalMemoryGB != "auto" && r.PhysicalMemoryGB != "" {
		if v, err := strconv.ParseFloat(string(r.PhysicalMemoryGB), 64); err != nil || math.IsNaN(v) || v < (1.0/1024) || v > 1<<30 {
			return fmt.Errorf("resources: physical_memory_gb must be auto or a number: %q", r.PhysicalMemoryGB)
		}
	}
	m := c.Browser.Memory
	if !(m.TargetMB > 0 && m.TargetMB <= m.WarningMB && m.WarningMB <= m.RecycleMB && m.RecycleMB <= m.EmergencyMB && m.EmergencyMB <= 1<<40) {
		return errors.New("browser.memory: thresholds must satisfy target <= warning <= recycle <= emergency")
	}
	if c.Browser.MaxInstances != 1 {
		return errors.New("browser.max_instances: only 1 is supported in this version")
	}
	for k, n := range c.Estimates {
		if n < 0 || n > 1<<40 {
			return errors.New("estimates_mb: estimate outside supported range")
		}
		if _, err := core.ParseKind(k); err != nil {
			return fmt.Errorf("estimates_mb: %w", err)
		}
	}
	return nil
}

// EstimateMB は種別の初期予測値。
func (c *Config) EstimateMB(k core.JobKind) int64 {
	if v, ok := c.Estimates[string(k)]; ok && v > 0 {
		return v
	}
	return Default().Estimates[string(k)]
}

// WriteDefault は既定の設定ファイルを書き出す。既存のファイルはバックアップしてから置き換える。
// 戻り値はバックアップのパス（既存が無ければ空）。
func WriteDefault(p paths.Paths) (string, error) {
	path := p.ConfigFile()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	backup := ""
	if st, err := os.Lstat(path); err == nil {
		if !st.Mode().IsRegular() {
			return "", fmt.Errorf("%s は通常ファイルではありません", path)
		}
		bp, err := BackupFile(path)
		if err != nil {
			return "", err
		}
		backup = bp
	}
	b, err := defaultSource()
	if err != nil {
		return "", err
	}
	header := "# devpool の全体設定。省略した予備・常駐分・ブラウザ閾値はマシン容量から計算します。\n# devpool config capacity で設定値と自動値を比較できます。\n"
	return backup, writeConfig(path, append([]byte(header), b...), backup != "")
}

// Publish only complete, owner-only files. Linking a new file refuses any
// existing destination, including a dangling symlink.
func writeConfig(path string, data []byte, replace bool) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".config-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if replace {
		return os.Rename(f.Name(), path)
	}
	return os.Link(f.Name(), path)
}

// BackupFile は path を path.bak.<n> に複製し、複製先を返す。
func BackupFile(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	for i := 1; ; i++ {
		dst := fmt.Sprintf("%s.bak.%d", path, i)
		f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, st.Mode().Perm()&0o600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if _, err = f.Write(b); err == nil {
			err = f.Sync()
		}
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			_ = os.Remove(dst)
			return "", err
		}
		return dst, nil
	}
}

// SortedKinds は Estimates のキーを並べる（表示用）。
func (c *Config) SortedKinds() []string {
	var ks []string
	for k := range c.Estimates {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// ExpandHome は ~ を展開する。
func ExpandHome(s string) string {
	if strings.HasPrefix(s, "~/") {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, s[2:])
	}
	return s
}

// Flex は文字列と数値のどちらでも受け取る設定値（例: auto / 24）。
type Flex string

// UnmarshalJSON は数値も文字列として受け取る。
func (f *Flex) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "null" {
		*f = ""
		return nil
	}
	if strings.HasPrefix(s, "\"") {
		u, err := strconv.Unquote(s)
		if err != nil {
			return err
		}
		*f = Flex(u)
		return nil
	}
	*f = Flex(s)
	return nil
}
