// Types shared by the scheduler and its local callers.
package core

import (
	"fmt"
	"strings"
)

// JobKind はジョブ種別。メモリ予測・優先度・排他規則の単位になる。
type JobKind string

const (
	KindLightweight   JobKind = "lightweight"
	KindLint          JobKind = "lint"
	KindTypecheckSrc  JobKind = "typecheck-src"
	KindTypecheckFull JobKind = "typecheck-full"
	KindUnitTest      JobKind = "unit-test"
	KindSQLTest       JobKind = "sql-test"
	KindBuild         JobKind = "build"
	KindPreview       JobKind = "preview"
	KindE2E           JobKind = "e2e"
	KindBrowser       JobKind = "browser" // 管理ブラウザでの自動検証（browser check / MCP セッション）
	KindCustom        JobKind = "custom"
)

// AllKinds は既知のジョブ種別の一覧（表示・設定検証用）。
var AllKinds = []JobKind{
	KindLightweight, KindLint, KindTypecheckSrc, KindTypecheckFull, KindUnitTest,
	KindSQLTest, KindBuild, KindPreview, KindE2E, KindBrowser, KindCustom,
}

// ParseKind は文字列からジョブ種別を得る。
func ParseKind(s string) (JobKind, error) {
	for _, k := range AllKinds {
		if string(k) == s {
			return k, nil
		}
	}
	return "", fmt.Errorf("unknown job kind %q", s)
}

// IsHeavy は「重い処理」として同時実行を絞る対象か。
func (k JobKind) IsHeavy() bool {
	switch k {
	case KindTypecheckFull, KindTypecheckSrc, KindBuild, KindE2E, KindSQLTest, KindUnitTest, KindBrowser:
		return true
	}
	return false
}

// Skippable は、利用者の判断で省略できる静的検査か。
func (k JobKind) Skippable() bool {
	return k == KindLint || k == KindTypecheckSrc || k == KindTypecheckFull
}

// UsesBrowser はブラウザを起動しうる種別か。
func (k JobKind) UsesBrowser() bool { return k == KindE2E || k == KindBrowser }

// JobState はジョブの状態。
type JobState string

const (
	StateQueued            JobState = "queued"
	StatePreparing         JobState = "preparing" // snapshot / sandbox 同期 / 依存関係
	StateRunning           JobState = "running"
	StateSucceeded         JobState = "succeeded"
	StatePlanned           JobState = "planned" // 計画の準備だけが完了。検証の合格数に含めない
	StateFailed            JobState = "failed"
	StateCanceled          JobState = "canceled"
	StateSuperseded        JobState = "superseded"
	StateSkipped           JobState = "skipped" // 利用者の判断で検査を省略した。合格ではない
	StateTimedOut          JobState = "timed_out"
	StateResourceExhausted JobState = "resource_exhausted"
	StateInterrupted       JobState = "interrupted" // daemon 再起動などで中断
	StateRejected          JobState = "rejected"    // どの予算でも実行できない（backpressure）
	StateError             JobState = "error"       // devpool 側の失敗（sandbox 準備失敗など）
)

// Terminal は終了状態か。
func (s JobState) Terminal() bool {
	switch s {
	case StateQueued, StatePreparing, StateRunning:
		return false
	}
	return true
}

// ExecMode はジョブをどこで実行するか。
type ExecMode string

const (
	ModeInPlace ExecMode = "inplace" // 依頼元 Worktree でそのまま実行（排他制御のみ）
	ModeSandbox ExecMode = "sandbox" // スナップショットを検証専用 Sandbox に同期して実行
)

// Pressure はメモリプレッシャーの段階。
type Pressure int

const (
	PressureNormal Pressure = iota
	PressureWarning
	PressureCritical
)

func (p Pressure) String() string {
	switch p {
	case PressureNormal:
		return "NORMAL"
	case PressureWarning:
		return "WARNING"
	case PressureCritical:
		return "CRITICAL"
	}
	return "UNKNOWN"
}

// ParsePressure は表示文字列から段階を得る。
func ParsePressure(s string) Pressure {
	switch strings.ToUpper(s) {
	case "WARNING", "WARN":
		return PressureWarning
	case "CRITICAL":
		return PressureCritical
	}
	return PressureNormal
}

// Priority の基準値（大きいほど優先）。
const (
	PriorityHuman      = 100 // 人間が明示的に要求した動作確認
	PriorityQuickTest  = 80  // 実行時間の短い差分テスト
	PriorityUnitTest   = 70
	PriorityLint       = 60
	PrioritySQLTest    = 50
	PriorityTypecheck  = 40
	PriorityBuild      = 30
	PriorityBackground = 10
)

// DefaultPriority は種別ごとの基本優先度。
func DefaultPriority(k JobKind) int {
	switch k {
	case KindPreview:
		return PriorityHuman
	case KindLightweight:
		return PriorityQuickTest
	case KindUnitTest:
		return PriorityUnitTest
	case KindLint:
		return PriorityLint
	case KindSQLTest:
		return PrioritySQLTest
	case KindTypecheckSrc, KindTypecheckFull:
		return PriorityTypecheck
	case KindBuild:
		return PriorityBuild
	case KindE2E, KindBrowser:
		return PriorityUnitTest
	}
	return PriorityBackground + 20
}
