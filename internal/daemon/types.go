package daemon

import (
	"encoding/json"
	"time"

	"github.com/SuguruOoki/devpool/internal/capacity"
	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/scan"
	"github.com/SuguruOoki/devpool/internal/store"
)

// StatusReport は devpool status の応答。
type StatusReport struct {
	Version   string        `json:"version"`
	PID       int           `json:"pid"`
	StartedAt time.Time     `json:"started_at"`
	Machine   MachineView   `json:"machine"`
	Agents    []AgentView   `json:"agents"`
	Running   []JobView     `json:"running"`
	Queued    []JobView     `json:"queued"`
	Recent    []JobView     `json:"recent"`
	Env       EnvView       `json:"environments"`
	Unmanaged UnmanagedView `json:"unmanaged"`
	Notices   []string      `json:"notices,omitempty"`
}

// MachineView はマシン全体のメモリと devpool の予算。
type MachineView struct {
	CPU                capacity.CPU        `json:"cpu"`
	Limits             *capacity.Limits    `json:"limits,omitempty"`
	Admission          string              `json:"admission,omitempty"`
	ReservedCPUs       int                 `json:"reserved_cpus"`
	Memory             core.MemorySnapshot `json:"memory"`
	PhysicalMB         int64               `json:"physical_mb"`
	BudgetMB           int64               `json:"budget_mb"`
	ExclusiveBudgetMB  int64               `json:"exclusive_budget_mb"`
	EmergencyReserveMB *int64              `json:"emergency_reserve_mb,omitempty"` // nil は旧 daemon
	ReservedMB         int64               `json:"reserved_mb"`                    // 実行中ジョブの予約の合計
	MeasuredMB         int64               `json:"measured_mb"`                    // 実行中ジョブの実測の合計
	PressureSince      time.Time           `json:"pressure_since"`
	SampledAt          time.Time           `json:"sampled_at"`
}

// JobView はジョブの表示用の値。
type JobView struct {
	CPUs         int           `json:"cpus,omitempty"`
	MeasuredCPUs int           `json:"measured_cpus,omitempty"`
	NeedCPUs     int           `json:"need_cpus,omitempty"`
	WaitCode     string        `json:"wait_code,omitempty"`
	ID           int64         `json:"id"`
	Project      string        `json:"project,omitempty"`
	Worktree     string        `json:"worktree,omitempty"`
	WorktreeName string        `json:"worktree_name,omitempty"`
	Kind         core.JobKind  `json:"kind"`
	Mode         core.ExecMode `json:"mode"`
	Cold         bool          `json:"cold,omitempty"`
	State        core.JobState `json:"state"`
	Command      string        `json:"command"`
	Agent        string        `json:"agent,omitempty"`
	Session      string        `json:"session,omitempty"`
	Priority     int           `json:"priority"`
	EffPriority  float64       `json:"eff_priority,omitempty"`
	EstimateMB   int64         `json:"estimate_mb"`
	Basis        string        `json:"estimate_basis,omitempty"`
	ReservedMB   int64         `json:"reserved_mb,omitempty"`
	MeasuredMB   int64         `json:"measured_mb,omitempty"`
	PeakMB       int64         `json:"peak_mb,omitempty"`
	WaitSeconds  float64       `json:"wait_seconds"`
	RunSeconds   float64       `json:"run_seconds"`
	WaitReason   string        `json:"wait_reason,omitempty"`
	NeedMB       int64         `json:"need_mb,omitempty"`
	Exclusive    bool          `json:"exclusive,omitempty"`
	Attached     int           `json:"attached,omitempty"`
	SnapshotID   string        `json:"snapshot_id,omitempty"`
	ExitCode     int           `json:"exit_code"`
	Message      string        `json:"message,omitempty"`
	Clients      int           `json:"clients,omitempty"`
	Async        bool          `json:"async,omitempty"`
	Processes    int           `json:"processes,omitempty"`
	EnqueuedAt   time.Time     `json:"enqueued_at"`
	StartedAt    time.Time     `json:"started_at,omitempty"`
	FinishedAt   time.Time     `json:"finished_at,omitempty"`
}

// AgentView はエージェント（Codex / Claude などのセッション）ごとの集計。
type AgentView struct {
	Agent     string   `json:"agent"`
	Session   string   `json:"session,omitempty"`
	Worktrees []string `json:"worktrees,omitempty"`
	Processes int      `json:"processes"`
	MemoryMB  float64  `json:"memory_mb"`
	Jobs      []int64  `json:"jobs,omitempty"`
	Browsers  int      `json:"browsers,omitempty"`
}

// EnvView は devpool が管理する環境（sandbox・preview・ブラウザ）。
type EnvView struct {
	Servers   []ServerView    `json:"servers,omitempty"`
	Sandboxes json.RawMessage `json:"sandboxes,omitempty"`
	Previews  json.RawMessage `json:"previews,omitempty"`
	Browser   json.RawMessage `json:"browser,omitempty"`
	MCP       json.RawMessage `json:"mcp,omitempty"`
}

// UnmanagedView は管理対象外の重いプロセス（監視・レポートのみ。停止しない）。
type UnmanagedView struct {
	At        time.Time      `json:"at"`
	Processes []scan.Proc    `json:"processes"`
	Browsers  []scan.Browser `json:"browsers"`
	RSSSumMB  float64        `json:"rss_sum_mb"`
	FootSumMB float64        `json:"footprint_sum_mb"`
}

// ProcView は devpool status の ps に出す所有プロセス。
type ProcView struct {
	Owner     string  `json:"owner"` // job:12 / browser / preview:...
	PID       int     `json:"pid"`
	PPID      int     `json:"ppid"`
	PGID      int     `json:"pgid"`
	Name      string  `json:"name"`
	Command   string  `json:"command"`
	MemoryMB  float64 `json:"memory_mb"`
	CPU       float64 `json:"cpu_percent"`
	ElapsedS  float64 `json:"elapsed_seconds"`
	Verified  bool    `json:"verified"`
	Worktree  string  `json:"worktree,omitempty"`
	Category  string  `json:"category,omitempty"`
	JobKind   string  `json:"job_kind,omitempty"`
	JobState  string  `json:"job_state,omitempty"`
	Unmanaged bool    `json:"unmanaged,omitempty"`
}

// MemoryReport は devpool memory の応答。
type MemoryReport struct {
	Machine     MachineView        `json:"machine"`
	ByCategory  map[string]float64 `json:"by_category_mb"`   // 観測した重いプロセスのフットプリント合計
	ByWorktree  map[string]float64 `json:"by_worktree_mb"`   //
	RSSSumMB    float64            `json:"rss_sum_mb"`       // 単純合計（共有ページの重複を含む）
	FootSumMB   float64            `json:"footprint_sum_mb"` // phys_footprint の合計（圧縮・スワップ分を含む）
	ManagedMB   float64            `json:"managed_mb"`
	UnmanagedMB float64            `json:"unmanaged_mb"`
	Top         []scan.Proc        `json:"top"`
	Notes       []string           `json:"notes"`
}

func jobViewFromRecord(r store.JobRecord) JobView {
	return JobView{
		ID: r.ID, Project: r.Project, Worktree: r.Worktree, WorktreeName: r.WorktreeName, Kind: r.Kind, Mode: r.Mode,
		Cold: r.Cold, State: r.State, Command: r.Command, Agent: r.Agent, Session: r.Session, Priority: r.Priority,
		EstimateMB: r.EstimateMB, Basis: r.EstimateBasis, PeakMB: r.PeakMB,
		WaitSeconds: r.WaitDuration().Seconds(), RunSeconds: r.RunDuration().Seconds(), Exclusive: r.Exclusive,
		Attached: r.Attached, SnapshotID: r.SnapshotID, ExitCode: r.ExitCode, Message: r.Message,
		EnqueuedAt: r.EnqueuedAt, StartedAt: r.StartedAt, FinishedAt: r.FinishedAt,
	}
}
