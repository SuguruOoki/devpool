// Package core は devpool 全体で共有する型と定数を定義する。
// 他の internal パッケージはここだけに依存し、相互依存を避ける。
package core

import (
	"fmt"
	"time"
)

// ExitCode は CLI の終了コード。元コマンドの終了コード以外に devpool 固有の値を持つ。
const (
	ExitOK                = 0
	ExitUsage             = 64  // EX_USAGE
	ExitUnavailable       = 69  // EX_UNAVAILABLE: 機能が無効・未対応
	ExitInternal          = 70  // EX_SOFTWARE
	ExitTempFail          = 75  // EX_TEMPFAIL: backpressure / 予算不足
	ExitSuperseded        = 76  // 新しいスナップショットの要求に置換された
	ExitResourceExhausted = 77  // ブラウザ等の緊急停止
	ExitTimeout           = 124 // timeout(1) と同じ
	ExitCanceled          = 130 // 128+SIGINT
)

// MemorySnapshot はマシン全体のメモリ状況（MB 単位）。
type MemorySnapshot struct {
	At             time.Time   `json:"at"`
	PhysicalMB     int64       `json:"physical_mb"`
	UsedMB         int64       `json:"used_mb"`          // app(anonymous - purgeable) + wired + compressed
	AppMB          int64       `json:"app_mb"`           // anonymous - purgeable
	WiredMB        int64       `json:"wired_mb"`         //
	CompressedMB   int64       `json:"compressed_mb"`    // compressor が占有している物理メモリ
	CachedMB       int64       `json:"cached_mb"`        // file-backed + purgeable（回収可能）
	FreeMB         int64       `json:"free_mb"`          //
	AvailableMB    int64       `json:"available_mb"`     // physical - used
	VerificationMB int64       `json:"verification_mb"`  // 安全側の検証予算。予備控除前
	SwapUsedMB     int64       `json:"swap_used_mb"`     // 参考値
	SwapTotalMB    int64       `json:"swap_total_mb"`    //
	SwapOutsPerSec float64     `json:"swapouts_per_sec"` // 直近サンプル間のスワップアウト速度（pages/s）
	Swap           *SwapReport `json:"swap,omitempty"`   // 旧 daemon は未対応
	KernelLevel    int         `json:"kernel_level"`     // kern.memorystatus_vm_pressure_level (1,2,4)
	Pressure       Pressure    `json:"pressure"`         // ヒステリシス適用後
}

// ProcInfo はプロセスの観測値。
type ProcInfo struct {
	PID         int       `json:"pid"`
	PPID        int       `json:"ppid"`
	PGID        int       `json:"pgid"`
	UID         int       `json:"uid"`
	Name        string    `json:"name"`
	Path        string    `json:"path,omitempty"`
	Args        []string  `json:"args,omitempty"` // マスク前。外部出力時は redact を通す
	Cwd         string    `json:"cwd,omitempty"`
	StartTime   time.Time `json:"start_time"`
	RSSMB       float64   `json:"rss_mb"`
	FootprintMB float64   `json:"footprint_mb"` // phys_footprint（取得できない場合は -1）
	CPUPercent  float64   `json:"cpu_percent"`
	CPUTimeSec  float64   `json:"cpu_time_sec"`
}

// Ownership は devpool が起動したプロセスの所有権の記録。
// PID 再利用を避けるため、PID・開始時刻・PGID・トークンを照合する。
type Ownership struct {
	PID       int       `json:"pid"`
	PGID      int       `json:"pgid"`
	StartTime time.Time `json:"start_time"`
	Token     string    `json:"token"` // 子プロセスの環境変数 DEVPOOL_OWNER_TOKEN に入れる
	Role      string    `json:"role"`  // job / browser / preview / db
	RefID     string    `json:"ref_id"`
}

// 環境変数名。
const (
	EnvOwnerToken   = "DEVPOOL_OWNER_TOKEN"
	EnvJobID        = "DEVPOOL_JOB_ID"
	EnvActive       = "DEVPOOL_ACTIVE"     // ジョブ内部で 1。シムの再入防止に使う
	EnvAgent        = "DEVPOOL_AGENT"      // codex / claude
	EnvSession      = "DEVPOOL_SESSION"    // devpool agent が割り当てるセッション ID
	EnvHome         = "DEVPOOL_HOME"       // 設定・実行ファイル・状態を置く専用ディレクトリ
	EnvShimDir      = "DEVPOOL_SHIM_DIR"   // devpool agent が PATH に足したシムのディレクトリ
	EnvDisable      = "DEVPOOL_DISABLE"    // 1 でシムを素通りにする
	EnvSkipCheck    = "DEVPOOL_SKIP_CHECK" // git commit のフック内で省略する検査の種別
	EnvSandboxRoot  = "DEVPOOL_SANDBOX_ROOT"
	EnvWorktreeRoot = "DEVPOOL_WORKTREE_ROOT"
)

// FormatMB は MB を人間向けに整形する。
func FormatMB(mb float64) string {
	if mb < 0 {
		return "unknown"
	}
	if mb >= 1024 {
		return fmt.Sprintf("%.2fGB", mb/1024)
	}
	return fmt.Sprintf("%.0fMB", mb)
}
