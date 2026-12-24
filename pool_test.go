package devpool_test

import (
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/SuguruOoki/devpool"
)

var at = time.Unix(1700000000, 0).UTC()

func ptr[T any](x T) *T { return &x }
func host(gib int64, cores int) devpool.Host {
	return devpool.Host{ObservedAt: at, PhysicalMiB: gib * 1024, UsedMiB: gib * 256, Pressure: devpool.Normal, PhysicalCores: cores,
		ActiveCores: cores, LogicalCores: cores, CPUBusyPermille: ptr(0)}
}
func pool(t *testing.T, c devpool.Config) *devpool.Pool {
	t.Helper()
	p, e := devpool.New(c)
	if e != nil {
		t.Fatal(e)
	}
	return p
}
func submit(t *testing.T, p *devpool.Pool, r devpool.Request) devpool.Ticket {
	t.Helper()
	k, e := p.Submit(at, r)
	if e != nil {
		t.Fatal(e)
	}
	return k
}
func plan(t *testing.T, p *devpool.Pool, h devpool.Host) devpool.Decision {
	t.Helper()
	d, e := p.Schedule(h.ObservedAt, h)
	if e != nil {
		t.Fatal(e)
	}
	return d
}
func require(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("want %v got %v", want, err)
	}
}
func TestResourceMatrix(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		gib                      int64
		cores, cpus, load, limit int
		reason                   devpool.Reason
	}{
		{"memory", 8, 8, 1, 0, 2, devpool.MemoryBudget},
		{"cores", 64, 2, 1, 0, 2, devpool.CPUBusy},
		{"manual", 24, 15, 1, 0, 1, devpool.ConcurrencyLimit},
		{"parallel", 64, 16, 2, 0, 2, ""},
		{"load", 64, 8, 2, 700, 2, devpool.CPUBusy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := pool(t, devpool.Config{MaxConcurrent: tc.limit})
			h := host(tc.gib, tc.cores)
			h.CPUBusyPermille = ptr(tc.load)
			for range 2 {
				submit(t, p, devpool.Request{MemoryMiB: 3072, CPUs: tc.cpus})
			}
			d := plan(t, p, h)
			if tc.reason == "" {
				if !slices.Equal(d.Start, []int64{1, 2}) {
					t.Fatal(d)
				}
			} else {
				if !slices.Equal(d.Start, []int64{1}) || len(d.Waiting) != 1 || d.Waiting[0].Reason != tc.reason {
					t.Fatal(d)
				}
				require(t, p.Finish(at, 1, devpool.StartFailed), nil)
				if next := plan(t, p, h); !slices.Equal(next.Start, []int64{2}) {
					t.Fatal(next)
				}
			}
		})
	}
}
func TestFirstJobWarningRecoveryAndStaleSamples(t *testing.T) {
	p := pool(t, devpool.Config{Recovery: 3 * time.Second, MaxSampleAge: 4 * time.Second})
	submit(t, p, devpool.Request{MemoryMiB: 16000})
	h := host(24, 10)
	h.UsedMiB = 20 * 1024
	h.Pressure = devpool.Warning
	if d := plan(t, p, h); len(d.Waiting) != 1 || d.Waiting[0].Reason != devpool.MemoryPressure || len(d.Start) != 0 {
		t.Fatal(d)
	}
	h.Pressure = devpool.Normal
	for _, second := range []int{1, 3, 4} {
		h.ObservedAt = at.Add(time.Duration(second) * time.Second)
		d := plan(t, p, h)
		if len(d.Start) > 0 || len(d.Waiting) != 1 {
			t.Fatal(d)
		}
		if second < 4 && d.Health != "recovery" {
			t.Fatal(d)
		}
		if second == 4 && (d.Waiting[0].Reason != devpool.MemoryHeadroom || d.Waiting[0].NeedMiB != 14976) {
			t.Fatal(d)
		}
	}
	h.UsedMiB = 4096
	d, err := p.Schedule(at.Add(12*time.Second), h)
	if err != nil || len(d.Waiting) != 1 || d.Waiting[0].Reason != devpool.SampleUnavailable {
		t.Fatal(d, err)
	}
	for _, second := range []int{13, 16} {
		h.ObservedAt = at.Add(time.Duration(second) * time.Second)
		d = plan(t, p, h)
		if (len(d.Start) == 1) != (second == 16) {
			t.Fatal(d)
		}
	}
	if s, ok := p.Get(1); !ok || !s.Exclusive {
		t.Fatal(s)
	}
}
func TestRecordedUsageAndPolicyCap(t *testing.T) {
	r := int64(3072)
	p := pool(t, devpool.Config{MaxConcurrent: 2, MaxMemoryMiB: 24576, ReserveMiB: &r})
	r = 0
	h := host(64, 16)
	h.UsedMiB = 52 * 1024
	submit(t, p, devpool.Request{MemoryMiB: 4096})
	submit(t, p, devpool.Request{MemoryMiB: 8192})
	d := plan(t, p, h)
	if len(d.Start) != 1 || d.Waiting[0].NeedMiB != 3072 || d.Limits.ReserveMiB != 3072 || d.Limits.HeadroomMiB != 9216 {
		t.Fatal(d)
	}
	require(t, p.Observe(1, devpool.Usage{At: at, MemoryMiB: 3072}), nil)
	if next := plan(t, p, h); !slices.Equal(next.Start, []int64{2}) {
		t.Fatal(next)
	}
}
func TestActualZeroAndMissingObservations(t *testing.T) {
	p := pool(t, devpool.Config{ReserveMiB: ptr(int64(4096))})
	submit(t, p, devpool.Request{MemoryMiB: 10})
	plan(t, p, host(16, 4))
	require(t, p.Finish(at, 1, devpool.Succeeded), nil)
	submit(t, p, devpool.Request{MemoryMiB: 10})
	d := plan(t, p, host(4, 4))
	if len(d.Rejected) != 1 || d.Rejected[0].Reason != devpool.CapacityExceeded || d.Rejected[0].NeedMiB != 10 || d.Limits.ExclusiveMiB != 0 {
		t.Fatal(d)
	}
	submit(t, p, devpool.Request{MemoryMiB: 10})
	if d = plan(t, p, host(0, 4)); d.Health != "unknown" || len(d.Waiting) != 1 {
		t.Fatal(d)
	}
	p = pool(t, devpool.Config{MaxConcurrent: 2})
	submit(t, p, devpool.Request{MemoryMiB: 100, CPUs: 2})
	h := host(8, 0)
	h.CPUBusyPermille = nil
	if d = plan(t, p, h); len(d.Waiting) != 1 || d.Waiting[0].Reason != devpool.CPUBusy {
		t.Fatal(d)
	}
	h = host(8, 2)
	if d = plan(t, p, h); len(d.Rejected) != 1 || d.Rejected[0].Reason != devpool.CPUCapacityExceeded {
		t.Fatal(d)
	}
}

func TestSharingAndAcknowledgedExit(t *testing.T) {
	p := pool(t, devpool.Config{MaxConcurrent: 2, MaxQueue: 8})
	id := devpool.Identity{Worktree: "one", Revision: "snapshot-a", Environment: "test", Command: "build"}
	r := devpool.Request{MemoryMiB: 512, Share: &id, Locks: []string{"database"}}
	a, b := submit(t, p, r), submit(t, p, r)
	if a.Job != b.Job || a.Subscription == b.Subscription {
		t.Fatal(a, b)
	}
	id.Revision = "snapshot-b"
	c := submit(t, p, r)
	id.Environment = "prod"
	d := submit(t, p, r)
	id.Worktree = "other"
	e := submit(t, p, r)
	if c.Job == a.Job || d.Job == c.Job || d.Job == e.Job {
		t.Fatal(c, d, e)
	}
	require(t, p.Cancel(at, b), nil)
	require(t, p.Cancel(at, b), devpool.ErrNotFound)
	require(t, p.Cancel(at, e), nil)
	h := host(16, 8)
	if d := plan(t, p, h); len(d.Start) != 1 || d.Start[0] != a.Job || d.Waiting[0].Reason != devpool.LockBusy {
		t.Fatal(d)
	}
	require(t, p.Cancel(at, a), devpool.ErrRunning)
	require(t, p.Detach(at, a), nil)
	if d := plan(t, p, h); len(d.Start) != 0 {
		t.Fatal(d)
	}
	require(t, p.Finish(at, a.Job, devpool.Failed), nil)
	require(t, p.Finish(at, a.Job, devpool.Succeeded), devpool.ErrFinished)
	if d := plan(t, p, h); !slices.Equal(d.Start, []int64{c.Job}) {
		t.Fatal(d)
	}
}

func TestErrorsTimeoutAndHistory(t *testing.T) {
	_, err := devpool.New(devpool.Config{ReserveMiB: ptr(int64(-1))})
	require(t, err, devpool.ErrInvalid)
	p := pool(t, devpool.Config{History: 1, MaxQueue: 1, QueueTimeout: time.Second})
	for _, bad := range []devpool.Request{{}, {MemoryMiB: -1}, {MemoryMiB: 1, CPUs: -1}, {MemoryMiB: 1, Share: &devpool.Identity{}}, {MemoryMiB: 1, Locks: []string{""}}} {
		_, err := p.Submit(at, bad)
		require(t, err, devpool.ErrInvalid)
	}
	a := submit(t, p, devpool.Request{MemoryMiB: 20})
	_, err = p.Submit(at, devpool.Request{MemoryMiB: 20})
	require(t, err, devpool.ErrQueueFull)
	require(t, p.Finish(at, a.Job, devpool.Succeeded), devpool.ErrNotRunning)
	require(t, p.Cancel(at.Add(-time.Second), a), devpool.ErrTime)
	h := host(32, 4)
	_, err = p.Schedule(at.Add(-time.Second), h)
	require(t, err, devpool.ErrTime)
	h.ObservedAt = at.Add(time.Second)
	if d := plan(t, p, h); len(d.Rejected) != 1 || d.Rejected[0].State != devpool.TimedOut {
		t.Fatal(d)
	}
	b, err := p.Submit(h.ObservedAt, devpool.Request{MemoryMiB: 30})
	require(t, err, nil)
	require(t, p.Cancel(h.ObservedAt, b), nil)
	if _, ok := p.Get(a.Job); ok {
		t.Fatal("unbounded history")
	}
	if v, ok := p.Get(b.Job); !ok || v.State != devpool.Canceled {
		t.Fatal(v)
	}
}

func TestAtomicConflictsAndOwnership(t *testing.T) {
	pairs := [][2]string{{"build", "watch"}}
	p := pool(t, devpool.Config{MaxConcurrent: 4, Conflicts: pairs})
	pairs[0][1] = "other"
	tags := []string{"build"}
	submit(t, p, devpool.Request{MemoryMiB: 128, Tags: tags, Priority: 20})
	tags[0] = "other"
	submit(t, p, devpool.Request{MemoryMiB: 128, Tags: []string{"watch"}, Locks: []string{"gpu"}, NoQueue: true})
	submit(t, p, devpool.Request{MemoryMiB: 128, Locks: []string{"gpu"}})
	d := plan(t, p, host(32, 8))
	if !slices.Equal(d.Start, []int64{1, 3}) || len(d.Rejected) != 1 || d.Rejected[0].Reason != devpool.Conflict {
		t.Fatal(d)
	}
	d.Start[0] = 22
	d.Rejected[0].Reason = "changed"
	if v, _ := p.Get(2); v.Reason != devpool.Conflict {
		t.Fatal(v)
	}
}
func TestConcurrentAccess(t *testing.T) {
	p := pool(t, devpool.Config{MaxQueue: 128, MaxConcurrent: 4})
	r := devpool.Request{MemoryMiB: 256, Share: &devpool.Identity{Worktree: "w", Revision: "r", Environment: "e", Command: "c"}}
	var wg sync.WaitGroup
	for range 64 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			x, e := p.Submit(at, r)
			if e != nil || x.Job != 1 {
				t.Errorf("%+v %v", x, e)
			}
			p.Get(x.Job)
		}()
	}
	wg.Wait()
	d := plan(t, p, host(32, 8))
	if len(d.Start) != 1 {
		t.Fatal(d)
	}
	v, ok := p.Get(1)
	if !ok || v.Subscribers != 64 {
		t.Fatal(v)
	}
}

func TestPriorityAgeAndExplicitTags(t *testing.T) {
	p := pool(t, devpool.Config{MaxConcurrent: 2, MaxSampleAge: 6 * time.Minute,
		Conflicts: [][2]string{{"custom", "custom"}}})
	h := host(16, 6)
	low := submit(t, p, devpool.Request{MemoryMiB: 100, Priority: -1000, Exclusive: true})
	h.ObservedAt = at.Add(5 * time.Minute)
	for range 2 {
		if _, err := p.Submit(h.ObservedAt, devpool.Request{MemoryMiB: 100, Priority: 1000}); err != nil {
			t.Fatal(err)
		}
	}
	d := plan(t, p, h)
	if !slices.Equal(d.Start, []int64{low.Job}) || len(d.Waiting) != 2 {
		t.Fatal(d)
	}
	require(t, p.Finish(h.ObservedAt, low.Job, devpool.Failed), nil)
	if d = plan(t, p, h); !slices.Equal(d.Start, []int64{2, 3}) {
		t.Fatal(d)
	}
}

func TestMissingLoadNeverCreditsUsage(t *testing.T) {
	p := pool(t, devpool.Config{MaxConcurrent: 2})
	h := host(32, 8)
	for range 2 {
		submit(t, p, devpool.Request{MemoryMiB: 100})
	}
	h.CPUBusyPermille = nil
	if d := plan(t, p, h); !slices.Equal(d.Start, []int64{1}) {
		t.Fatal(d)
	}
	require(t, p.Observe(1, devpool.Usage{At: at, CPUs: 1}), nil)
	if d := plan(t, p, h); len(d.Start) != 0 || len(d.Waiting) != 1 || d.Waiting[0].Reason != devpool.CPUBusy {
		t.Fatal(d)
	}
}

func TestBoundedSubscribersAndInvalidTime(t *testing.T) {
	p := pool(t, devpool.Config{MaxQueue: 1})
	r := devpool.Request{MemoryMiB: 1, Share: &devpool.Identity{Worktree: "a", Revision: "b", Environment: "c", Command: "d"}}
	k := submit(t, p, r)
	for i := 1; i < 4096; i++ {
		if next := submit(t, p, r); next.Job != k.Job {
			t.Fatal(next)
		}
	}
	_, err := p.Submit(at, r)
	require(t, err, devpool.ErrSubscribers)
	require(t, p.Cancel(at, k), nil)
	if v, ok := p.Get(k.Job); !ok || v.Subscribers != 4095 {
		t.Fatal(v)
	}
	_, err = p.Submit(at.Add(-time.Second), r)
	require(t, err, devpool.ErrTime)
	next := submit(t, p, r)
	if v, ok := p.Get(next.Job); !ok || v.Subscribers != 4096 {
		t.Fatal(v)
	}
}

func TestWaitingOrderMatchesNextAdmission(t *testing.T) {
	p := pool(t, devpool.Config{MaxConcurrent: 2, MaxSampleAge: 6 * time.Minute})
	h := host(8, 6)
	h.UsedMiB = 1024 // enough host headroom for 5500 MiB above the normal budget
	first := submit(t, p, devpool.Request{MemoryMiB: 100, Exclusive: true})
	if d := plan(t, p, h); !slices.Equal(d.Start, []int64{first.Job}) {
		t.Fatal(d)
	}
	old := submit(t, p, devpool.Request{MemoryMiB: 5500, Priority: -1000})
	h.ObservedAt = at.Add(5 * time.Minute)
	newer, err := p.Submit(h.ObservedAt, devpool.Request{MemoryMiB: 200, Priority: 1000})
	require(t, err, nil)
	d := plan(t, p, h)
	if len(d.Waiting) != 2 || d.Waiting[0].Job != old.Job || !d.Waiting[0].Exclusive || d.Waiting[1].Job != newer.Job {
		t.Fatal(d)
	}
	require(t, p.Finish(h.ObservedAt, first.Job, devpool.Succeeded), nil)
	if d = plan(t, p, h); !slices.Equal(d.Start, []int64{old.Job}) {
		t.Fatal(d)
	}
}
