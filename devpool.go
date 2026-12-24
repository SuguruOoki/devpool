// Package devpool decides which local jobs may start within a memory and CPU
// budget. A Pool is shared by callers in one process. The caller supplies
// time, host observations and estimates, and runs and reaps its own processes.
// Importing this package and creating a Pool perform no I/O.
package devpool

import (
	"errors"
	"time"

	"github.com/SuguruOoki/devpool/internal/scheduler"
)

// Config is copied by New. Zero selects the documented default for each
// scalar. The two pointers distinguish automatic sizing from an explicit 0.
type Config struct {
	ReserveMiB    *int64         `json:"reserve_mib,omitempty"`    // automatic: 1/8 of memory, bounded to 1–8 GiB
	DesktopMiB    *int64         `json:"desktop_mib,omitempty"`    // automatic: 1/4 of memory
	MaxMemoryMiB  int64          `json:"max_memory_mib,omitempty"` // optional cap, never increases physical RAM
	MaxCPUs       int            `json:"max_cpus,omitempty"`       // optional cap on CPU slots
	MaxConcurrent int            `json:"max_concurrent,omitempty"` // 1 by default
	MaxQueue      int            `json:"max_queue,omitempty"`      // 64 waiting jobs
	History       int            `json:"history,omitempty"`        // 128 terminal jobs
	MaxSampleAge  time.Duration  `json:"max_sample_age,omitempty"` // 6 seconds
	Recovery      time.Duration  `json:"recovery,omitempty"`       // 30 seconds of consecutive normal samples
	QueueTimeout  time.Duration  `json:"queue_timeout,omitempty"`  // 10 minutes, evaluated by Schedule
	Conflicts     [][2]string    `json:"conflicts,omitempty"`      // pairs of mutually exclusive tags
	LockCapacity  map[string]int `json:"lock_capacity,omitempty"`  // longest prefix match, default 1
}

// Host describes the entire machine, including work managed by this Pool.
// Zero physical memory or an unknown pressure reading delays admission.
// Zero CPU counts or nil utilization constrain starts to one core at a time.
type Host struct {
	ObservedAt      time.Time `json:"observed_at"`
	PhysicalMiB     int64     `json:"physical_mib"`
	UsedMiB         int64     `json:"used_mib"`
	PhysicalCores   int       `json:"physical_cores"`
	LogicalCores    int       `json:"logical_cores"`
	ActiveCores     int       `json:"active_cores"`
	CPUBusyPermille *int      `json:"cpu_busy_permille,omitempty"` // entire host, 0..1000
	Pressure        Pressure  `json:"pressure"`
}

// Pressure is a level from the host monitor. The zero value is unknown.
type Pressure string

const (
	Unknown  Pressure = ""
	Normal   Pressure = "normal"
	Warning  Pressure = "warning"
	Critical Pressure = "critical"
)

// Identity opts in to sharing. Supply all four opaque, non-secret identifiers.
// Revision must identify the actual inputs, including any uncommitted edits.
// Command must cover the executable, working directory, arguments and scope.
type Identity struct {
	Worktree    string `json:"worktree"`
	Revision    string `json:"revision"`
	Environment string `json:"environment"`
	Command     string `json:"command"`
}

// Request describes one job. Positive priorities run earlier. Waiting jobs
// age by one point per minute. Tags and locks use exact, case-sensitive names.
type Request struct {
	MemoryMiB int64     `json:"memory_mib"`          // positive estimated peak
	CPUs      int       `json:"cpus,omitempty"`      // whole cores, defaults to 1
	Priority  int       `json:"priority,omitempty"`  // −1000..1000
	Exclusive bool      `json:"exclusive,omitempty"` // require an otherwise empty pool
	NoQueue   bool      `json:"no_queue,omitempty"`  // reject if blocked at the next Schedule
	Tags      []string  `json:"tags,omitempty"`
	Locks     []string  `json:"locks,omitempty"`
	Share     *Identity `json:"share,omitempty"` // nil means never share
}

// Ticket identifies one subscription. Only the Job ID is shared.
type Ticket struct {
	Job          int64  `json:"job"`
	Subscription uint64 `json:"subscription"`
}

// State is a job lifecycle state. Finish accepts only Succeeded, Failed,
// StartFailed or Canceled. A running job must actually exit before Finish.
type State string

const (
	Queued      State = "queued"
	Running     State = "running"
	Succeeded   State = "succeeded"
	Failed      State = "failed"
	StartFailed State = "start_failed"
	Canceled    State = "canceled"
	Rejected    State = "rejected"
	TimedOut    State = "timed_out"
)

// Reason is stable across changes to human-readable diagnostics.
type Reason string

const (
	Pending             Reason = scheduler.CodeQueued
	CapacityExceeded    Reason = scheduler.CodeCapacity
	CPUCapacityExceeded Reason = scheduler.CodeCPUCapacity
	MemoryPressure      Reason = scheduler.CodePressure
	SampleUnavailable   Reason = scheduler.CodeUnavailable
	ExclusiveBusy       Reason = scheduler.CodeExclusive
	MemoryBudget        Reason = scheduler.CodeMemory
	MemoryHeadroom      Reason = scheduler.CodeHeadroom
	CPUBusy             Reason = scheduler.CodeCPU
	ConcurrencyLimit    Reason = scheduler.CodeHeavy
	Conflict            Reason = scheduler.CodeConflict
	LockBusy            Reason = scheduler.CodeLock
	Reserved            Reason = scheduler.CodeReserved
	QueueExpired        Reason = "queue_timeout"
)

// Status contains no caller-provided strings or mutable pool state.
type Status struct {
	Job         int64  `json:"job"`
	State       State  `json:"state"`
	Reason      Reason `json:"reason,omitempty"`
	NeedMiB     int64  `json:"need_mib,omitempty"`
	NeedCPUs    int    `json:"need_cpus,omitempty"`
	Subscribers int    `json:"subscribers"`
	Exclusive   bool   `json:"exclusive,omitempty"`
}

// Limits describes the total budgets and host headroom before outstanding
// reservations. Reclaimable resources are never spent ahead of release.
type Limits struct {
	CapacityMiB   int64 `json:"capacity_mib"`
	ReserveMiB    int64 `json:"reserve_mib"`
	DesktopMiB    int64 `json:"desktop_mib"`
	NormalMiB     int64 `json:"normal_mib"`
	ExclusiveMiB  int64 `json:"exclusive_mib"`
	HeadroomMiB   int64 `json:"headroom_mib"`
	CPUs          int   `json:"cpus"`
	FreeCPUs      int   `json:"free_cpus"`
	TopologyKnown bool  `json:"topology_known"`
	LoadKnown     bool  `json:"load_known"`
}

// Decision reserves resources for each job in Start exactly once. Waiting
// and Rejected contain stable reasons. Nothing is launched automatically.
type Decision struct {
	Start    []int64  `json:"start"`
	Waiting  []Status `json:"waiting"`
	Rejected []Status `json:"rejected"`
	Limits   Limits   `json:"limits"`
	Health   string   `json:"health"` // normal, warning, critical, recovery or unknown
}

// Usage is the portion of a running job already reflected in Host. Round
// CPUs down to whole busy cores. Missing or stale usage earns no credit.
type Usage struct {
	At        time.Time
	MemoryMiB int64
	CPUs      int
}

// Errors returned by the public API. Use errors.Is when checking a result.
var (
	ErrInvalid     = errors.New("devpool: invalid input")
	ErrTime        = errors.New("devpool: missing or decreasing time")
	ErrQueueFull   = errors.New("devpool: queue full")
	ErrSubscribers = errors.New("devpool: subscriber limit reached")
	ErrNotFound    = errors.New("devpool: unknown or expired job or ticket")
	ErrRunning     = errors.New("devpool: running job must exit before release")
	ErrNotRunning  = errors.New("devpool: job is not running")
	ErrFinished    = errors.New("devpool: job already finished")
)
