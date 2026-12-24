// Package scheduler はマシン全体の検証ジョブの同時実行を決める純粋なロジック。
// 時刻・メモリ状況は引数で受け取り、プロセスの起動は行わない（daemon が行う）。
//
// 組み合わせるアルゴリズム:
//   - Weighted Semaphore: 必要メモリ（MB）を重みとして予算内に収める
//   - Priority Queue + Aging: 基本優先度に待ち時間に応じた加点
//   - Latest Wins: 同じ LatestKey の未実行ジョブは新しい方に置換（superseded）
//   - Singleflight: 同じ FlightKey の要求は 1 回の実行にまとめる
//   - Backpressure: 予算を超える要求は理由と必要メモリを付けて拒否・待機
//   - 専有モード: 通常予算を超えるジョブは、他の管理対象を止めた上で単独実行
//   - 排他規則: 種別・タグの組み合わせ（例: e2e と typecheck-full）を同時に動かさない
//   - ロック: Sandbox やブラウザなど容量付きの資源を全か無かで同時に確保（取得順序のデッドロックを防ぐ）
//
// この API（型名・既存フィールド・メソッドのシグネチャ）は daemon が依存するため変更しない。
// フィールドやメソッドの追加は可。
package scheduler

import (
	"time"

	"github.com/SuguruOoki/devpool/internal/capacity"
	"github.com/SuguruOoki/devpool/internal/core"
)

// Request は daemon からの実行要求。
type Request struct {
	Project       string
	Worktree      string // Worktree のルート（絶対パス）
	Kind          core.JobKind
	Scope         string // 検証範囲（例: 正規化した引数）。異なる Scope の要求は置換しない
	Command       string // 表示・照合用に連結したコマンド
	SnapshotID    string // sandbox モードのスナップショット ID（inplace では空）
	Mode          core.ExecMode
	Cold          bool
	Priority      int   // 基本優先度（大きいほど優先）。0 なら core.DefaultPriority(Kind)
	EstimateMB    int64 // 予測ピークメモリ
	CPUs          int   // 予約する物理コア相当の枠数。未指定は 1
	Heavy         bool  // 重い処理か（heavy_job_concurrency の対象）
	Exclusive     bool  // 専有モードを明示的に要求
	Force         bool  // 受付時の見積もり判定を緩和。実機の資源判定は常に適用
	Tags          []string
	Locks         []string // 必要なロック（例: "sandbox:sample-api", "browser"）
	FlightKey     string   // 空なら Singleflight しない
	LatestKey     string   // 空なら Latest Wins しない
	NoQueue       bool     // 今すぐ開始できなければ拒否する
	DeferCapacity bool     // 次の新しい計測値で単体の上限超過を判定
	ExplicitTags  bool     // 公開 API では内部の種別名を暗黙のタグにしない
	ParentJob     int64    // 親ジョブ（親の資源を引き継ぐ。キューに入れない）
	LongLived     bool     // preview や MCP セッションなど、明示的に解放されるまで動き続けるもの
	Pinned        bool     // 人間が pin した preview（自動停止の対象外）
	Verification  bool     // 厳密な検証は不明・警告・回復中の起動を保留する
	ManagedServer bool     // 自動で管理する開発サーバー。メモリの回復を待ち、予備を保つ

	// 以下は追加フィールド（既存フィールドの意味は変えない）。

	// ID は呼び出し側（daemon の state.db）が割り当てたジョブ ID。0 なら scheduler が採番する。
	// 0 以外なら Job.ID・Outcome.JobID・Decision の ID にこの値をそのまま使う（daemon の記録と突き合わせるため）。
	// 既存のジョブ（終了済みで Prune されていないものを含む）と重複する場合、Submit は Rejected を返す。
	ID int64
}

// Job はスケジューラが管理するジョブ。
type Job struct {
	ID           int64
	Req          Request
	State        core.JobState
	EnqueuedAt   time.Time
	StartedAt    time.Time
	FinishedAt   time.Time
	WaitReason   string // 待機中の理由（人間向け）
	WaitCode     string // 機械判定用の安定した識別子
	NeedCPUs     int
	MeasuredCPUs int
	NeedMB       int64 // 待機中に不足しているメモリ（不明なら 0）
	SupersededBy int64
	Attached     int   // Singleflight で相乗りした依頼数
	ReservedMB   int64 // 予約量（開始時の EstimateMB）
	MeasuredMB   int64 // 実測の現在値（UpdateMeasured で更新）
	PeakMB       int64
	Exclusive    bool // 実際に専有モードで動いているか
	EffPriority  float64

	// 以下は追加フィールド（既存フィールドの意味は変えない）。

	// Heavy は重い処理として HeavyConcurrency の対象に数えるか（Submit 時に決まる）。
	Heavy bool
	// NeedsExclusive は専有モードで実行する必要があるか（明示の要求、または EstimateMB が通常予算を超える）。
	// 待機中のジョブにも設定する。実際に専有モードで動いているかは Exclusive を見る。
	NeedsExclusive bool
	// UnderParent は親ジョブの資源で動いている子ジョブか（資源の計上・排他の対象外）。
	UnderParent bool
}

// Outcome は Submit の結果。
type Outcome struct {
	Code       string
	Kind       OutcomeKind
	JobID      int64   // 新規または相乗り先のジョブ
	Superseded []int64 // この要求によって置換された古いジョブ
	Reason     string  // Rejected の理由（必要メモリと予算を含める）
	NeedMB     int64
}

// OutcomeKind は Submit の結果の種類。
type OutcomeKind string

const (
	Enqueued OutcomeKind = "enqueued"
	Attached OutcomeKind = "attached" // Singleflight で既存ジョブに相乗り
	Rejected OutcomeKind = "rejected" // backpressure: 予算超過・キュー満杯など
	Child    OutcomeKind = "child"    // 親ジョブの資源で即時実行（キューに入れない）
)

// Resources は Schedule 時点の資源状況。
type Resources struct {
	// Limits is supplied by the public API and daemon. A non-nil snapshot
	// distinguishes a calculated zero from the legacy unspecified budget.
	Limits             *capacity.Limits
	ExternalMemoryMB   int64 // 外部管理の予約のうちマシン実測に未反映の分
	ExternalReservedMB int64 // 予算に計上する外部管理の総量
	ExternalCPUs       int
	ExternalHeavy      int  // heavy slots held by out-of-band leases
	ExternalExclusive  bool // an out-of-band lease needs the exclusive budget
	Now                time.Time
	Pressure           core.Pressure
	PhysicalMB         int64
	BudgetMB           int64 // 通常予算
	ExclusiveBudgetMB  int64 // 専有モードの予算
	UsedMB             int64 // マシン全体の使用量（app + wired + compressed）
	EmergencyReserveMB int64
	VerificationState  string // normal / warning / critical / recovery / unknown
	VerificationMB     int64  // 予備控除前
	VerificationHold   string // 管理外の競合など
	// ReclaimableMB は、要求すれば停止できる管理対象のアイドル資源（アイドルのブラウザ、
	// pin されていないアイドル preview）の合計。
	ReclaimableMB int64
	// ExternalHolds は devpool 外の要因で使えないロック（キー → 理由）。
	// 例: "heavy-task-lock" → "管理対象外の BE typecheck（pid 123）が保持"
	ExternalHolds map[string]string
	// ExternalKinds はジョブ以外で実行中の種別・タグ（キー → 理由）。排他規則の判定に使う。
	// 例: "browser" → "MCP セッション mcp-1（client）がブラウザで検証中"
	ExternalKinds map[string]string
}

// Decision は Schedule の結果。
type Decision struct {
	Start   []int64  // 今すぐ開始するジョブ（状態は running に更新済み）
	Reclaim []string // daemon に求める回収（"browser-idle", "preview-idle", "exclusive"）
	// Preempt は Critical 時に安全に中断してよい管理対象ジョブ（LongLived かつ非 Pinned など）。
	Preempt []int64
	// Rejected はこの Schedule で拒否に変わったジョブ（NoQueue で開始できない、専有予算超過など）。
	// 理由は Get(id).WaitReason に入る。（追加フィールド）
	Rejected []int64
}

// Config はスケジューラの設定。
type Config struct {
	HeavyConcurrency int
	KindConcurrency  map[core.JobKind]int // 種別ごとの同時実行数（未設定は無制限）
	LockCapacity     map[string]int       // ロックの容量（未設定は 1）。キーは接頭辞一致（"sandbox:" など）
	Conflicts        [][2]string          // 同時に動かさないタグの組（種別名もタグとして扱う）
	AgingInterval    time.Duration
	AgingStep        float64
	StarvationAfter  time.Duration
	MaxQueue         int
	HeavyThresholdMB int64 // EstimateMB がこれ以上なら Heavy とみなす

	// 以下は追加フィールド。Submit は Resources を受け取らないため、専有予算の超過による拒否には
	// 直近の Schedule の Resources（なければこの値）を使う。0 なら未設定。
	BudgetMB          int64
	ExclusiveBudgetMB int64
}
