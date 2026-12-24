package scheduler

import (
	"strings"
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
)

var t0 = time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)

func at(d time.Duration) time.Time { return t0.Add(d) }

// testConfig はテストの基準設定。各テストで必要な項目だけ上書きする。
func testConfig() Config {
	return Config{
		HeavyConcurrency: 1,
		KindConcurrency:  map[core.JobKind]int{},
		LockCapacity:     map[string]int{"sandbox:": 1, "browser": 1},
		Conflicts:        [][2]string{{"e2e", "typecheck-full"}, {"e2e", "e2e"}},
		AgingInterval:    time.Minute,
		AgingStep:        5,
		StarvationAfter:  10 * time.Minute,
		MaxQueue:         50,
		HeavyThresholdMB: 3000,
	}
}

// normalRes は余裕のある NORMAL の資源状況（24GB、通常予算 12000MB、専有予算 18000MB）。
func normalRes(now time.Time) Resources {
	return Resources{
		Now:                now,
		Pressure:           core.PressureNormal,
		PhysicalMB:         24576,
		BudgetMB:           12000,
		ExclusiveBudgetMB:  18000,
		UsedMB:             8000,
		EmergencyReserveMB: 2048,
	}
}

type opt func(*Request)

func mk(kind core.JobKind, est int64, opts ...opt) Request {
	r := Request{
		Project:    "sample-api",
		Worktree:   "/tmp/wt/main",
		Kind:       kind,
		Mode:       core.ModeInPlace,
		EstimateMB: est,
		Command:    string(kind),
	}
	for _, o := range opts {
		o(&r)
	}
	return r
}

func prio(p int) opt                 { return func(r *Request) { r.Priority = p } }
func tags(ts ...string) opt          { return func(r *Request) { r.Tags = ts } }
func locks(ls ...string) opt         { return func(r *Request) { r.Locks = ls } }
func flight(k string) opt            { return func(r *Request) { r.FlightKey = k } }
func latest(k string) opt            { return func(r *Request) { r.LatestKey = k } }
func scope(sc string) opt            { return func(r *Request) { r.Scope = sc } }
func worktree(w string) opt          { return func(r *Request) { r.Worktree = w } }
func parent(id int64) opt            { return func(r *Request) { r.ParentJob = id } }
func longLived(pinned bool) opt      { return func(r *Request) { r.LongLived = true; r.Pinned = pinned } }
func withFlags(f func(*Request)) opt { return f }

var (
	noQueue   = withFlags(func(r *Request) { r.NoQueue = true })
	force     = withFlags(func(r *Request) { r.Force = true })
	exclusive = withFlags(func(r *Request) { r.Exclusive = true })
	heavy     = withFlags(func(r *Request) { r.Heavy = true })
)

// submit は Enqueued になることを確かめてジョブ ID を返す。
func submit(t *testing.T, s *Scheduler, r Request, now time.Time) int64 {
	t.Helper()
	out := s.Submit(r, now)
	if out.Kind != Enqueued {
		t.Fatalf("Submit(%s) = %+v, want enqueued", r.Kind, out)
	}
	return out.JobID
}

func get(t *testing.T, s *Scheduler, id int64) Job {
	t.Helper()
	j, ok := s.Get(id)
	if !ok {
		t.Fatalf("job %d が見つからない", id)
	}
	return j
}

func wantState(t *testing.T, s *Scheduler, id int64, want core.JobState) {
	t.Helper()
	if got := get(t, s, id).State; got != want {
		t.Fatalf("job %d の状態 = %s, want %s（WaitReason=%q）", id, got, want, get(t, s, id).WaitReason)
	}
}

func wantReason(t *testing.T, s *Scheduler, id int64, substr string) {
	t.Helper()
	if got := get(t, s, id).WaitReason; !strings.Contains(got, substr) {
		t.Fatalf("job %d の WaitReason = %q, want %q を含む", id, got, substr)
	}
}

// scheduleStarts は Schedule して、開始したジョブが want と一致することを確かめる。
func scheduleStarts(t *testing.T, s *Scheduler, res Resources, want ...int64) Decision {
	t.Helper()
	d := s.Schedule(res)
	if !sameIDs(d.Start, want) {
		t.Fatalf("Start = %v, want %v", d.Start, want)
	}
	return d
}

func sameIDs(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func hasReclaim(d Decision, k string) bool {
	for _, v := range d.Reclaim {
		if v == k {
			return true
		}
	}
	return false
}
