package devpool

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/SuguruOoki/devpool/internal/capacity"
	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/scheduler"
)

// Pool is a concurrency-safe, in-process scheduler. Construct it with New.
// All operation times are nondecreasing. A copied Pool shares the same state.
type Pool struct{ state *poolState }

type subscription struct {
	tickets map[uint64]bool
	usage   Usage
}

type poolState struct {
	mu                                 sync.Mutex
	s                                  *scheduler.Scheduler
	policy                             capacity.Policy
	age, recovery, timeout             time.Duration
	historyLimit                       int
	last, lastObservation, normalSince time.Time
	recovering                         bool
	next                               uint64
	active                             map[int64]*subscription
	history                            map[int64]Status
	order                              []int64
}

const (
	maxMemory  = 1 << 40
	maxCPU     = 1 << 20
	maxEntries = 4096
)

func sizeOK(n int64) bool { return n >= 0 && n <= maxMemory }
func cpuOK(n int) bool    { return n >= 0 && n <= maxCPU }
func label(s string) bool {
	return len(s) <= 256 && strings.TrimSpace(s) != "" && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

func own(v *int64) *int64 {
	if v == nil {
		return nil
	}
	value := *v
	return &value
}

// New creates an empty Pool. All state is local to this instance. Counts,
// queue length and retained terminal history are bounded to 4096 entries.
func New(c Config) (*Pool, error) {
	if !sizeOK(c.MaxMemoryMiB) || !cpuOK(c.MaxCPUs) ||
		c.ReserveMiB != nil && !sizeOK(*c.ReserveMiB) || c.DesktopMiB != nil && !sizeOK(*c.DesktopMiB) ||
		c.MaxSampleAge < 0 || c.QueueTimeout < 0 || c.Recovery < 0 ||
		len(c.Conflicts) > maxEntries || len(c.LockCapacity) > maxEntries {
		return nil, ErrInvalid
	}
	for _, n := range []int{c.MaxConcurrent, c.MaxQueue, c.History} {
		if n < 0 || n > maxEntries {
			return nil, ErrInvalid
		}
	}
	for k, n := range c.LockCapacity {
		if !label(k) || n < 1 || n > maxEntries {
			return nil, ErrInvalid
		}
	}
	for _, pair := range c.Conflicts {
		if !label(pair[0]) || !label(pair[1]) {
			return nil, ErrInvalid
		}
	}
	if c.MaxConcurrent == 0 {
		c.MaxConcurrent = 1
	}
	if c.MaxQueue == 0 {
		c.MaxQueue = 64
	}
	if c.History == 0 {
		c.History = 128
	}
	if c.MaxSampleAge == 0 {
		c.MaxSampleAge = 6 * time.Second
	}
	if c.Recovery == 0 {
		c.Recovery = 30 * time.Second
	}
	if c.QueueTimeout == 0 {
		c.QueueTimeout = 10 * time.Minute
	}
	s := scheduler.New(scheduler.Config{MaxQueue: c.MaxQueue, HeavyConcurrency: c.MaxConcurrent,
		LockCapacity: c.LockCapacity, Conflicts: c.Conflicts, AgingInterval: time.Minute, AgingStep: 1, StarvationAfter: 5 * time.Minute})
	return &Pool{&poolState{s: s, policy: capacity.Policy{ReserveMiB: own(c.ReserveMiB), DesktopMiB: own(c.DesktopMiB), MaxMemoryMiB: c.MaxMemoryMiB, MaxCPUs: c.MaxCPUs},
		age: c.MaxSampleAge, timeout: c.QueueTimeout, recovery: c.Recovery, historyLimit: c.History,
		active: map[int64]*subscription{}, history: map[int64]Status{}}}, nil
}

func (p *Pool) lock(now time.Time) (*poolState, error) {
	if p == nil || p.state == nil {
		return nil, ErrInvalid
	}
	s := p.state
	s.mu.Lock()
	if now.IsZero() || now.Before(s.last) {
		s.mu.Unlock()
		return nil, ErrTime
	}
	return s, nil
}

func request(r Request) (scheduler.Request, error) {
	if r.MemoryMiB < 1 || !sizeOK(r.MemoryMiB) || !cpuOK(r.CPUs) || r.Priority < -1000 || r.Priority > 1000 ||
		len(r.Tags) > 64 || len(r.Locks) > 64 {
		return scheduler.Request{}, ErrInvalid
	}
	for _, xs := range [][]string{r.Tags, r.Locks} {
		for _, x := range xs {
			if !label(x) {
				return scheduler.Request{}, ErrInvalid
			}
		}
	}
	r.CPUs = max(1, r.CPUs)
	var key string
	if i := r.Share; i != nil {
		if !label(i.Worktree) || !label(i.Revision) || !label(i.Environment) || !label(i.Command) {
			return scheduler.Request{}, fmt.Errorf("%w: incomplete sharing identity", ErrInvalid)
		}
		// The complete, validated request is compared, not a delimiter join.
		b, err := json.Marshal(r)
		if err != nil {
			return scheduler.Request{}, ErrInvalid
		}
		key = string(b)
	}
	return scheduler.Request{Kind: core.KindCustom, Heavy: true, EstimateMB: r.MemoryMiB, CPUs: r.CPUs, Priority: r.Priority + 1001,
		Exclusive: r.Exclusive, Tags: r.Tags, Locks: r.Locks, FlightKey: key, NoQueue: r.NoQueue, DeferCapacity: true, ExplicitTags: true}, nil
}

// Submit queues a job or joins a matching active request. A ticket does not
// authorize starting work. Only IDs returned by Schedule may be started.
func (p *Pool) Submit(now time.Time, r Request) (Ticket, error) {
	req, err := request(r)
	if err != nil {
		return Ticket{}, err
	}
	s, err := p.lock(now)
	if err != nil {
		return Ticket{}, err
	}
	defer s.mu.Unlock()
	if s.next >= 1<<63-1 {
		return Ticket{}, ErrSubscribers
	}
	o := s.s.Submit(req, now)
	if o.Kind == scheduler.Rejected {
		if o.Code == scheduler.CodeQueueFull {
			return Ticket{}, ErrQueueFull
		}
		return Ticket{}, ErrInvalid
	}
	a := s.active[o.JobID]
	if a == nil {
		a = &subscription{tickets: map[uint64]bool{}}
		s.active[o.JobID] = a
	}
	if len(a.tickets) >= maxEntries {
		s.s.Detach(o.JobID)
		return Ticket{}, ErrSubscribers
	}
	s.last = now
	s.next++
	a.tickets[s.next] = true
	return Ticket{Job: o.JobID, Subscription: s.next}, nil
}

func (s *poolState) status(id int64) (Status, bool) {
	if v, ok := s.history[id]; ok {
		return v, true
	}
	j, ok := s.s.Get(id)
	if !ok {
		return Status{}, false
	}
	return Status{Job: id, State: State(j.State), Reason: Reason(j.WaitCode), Subscribers: len(s.active[id].tickets),
		Exclusive: j.Exclusive || j.State == core.StateQueued && j.NeedsExclusive, NeedMiB: j.NeedMB, NeedCPUs: j.NeedCPUs}, true
}

// Get returns a copy. Terminal jobs expire in order of completion.
func (p *Pool) Get(id int64) (Status, bool) {
	if p == nil || p.state == nil {
		return Status{}, false
	}
	s := p.state
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status(id)
}

func (s *poolState) archive(id int64, state State, reason Reason) Status {
	v, _ := s.status(id)
	v.State, v.Reason = state, reason
	if state != Rejected {
		v.NeedMiB, v.NeedCPUs = 0, 0
	}
	s.s.Forget(id)
	delete(s.active, id)
	if len(s.order) >= s.historyLimit {
		delete(s.history, s.order[0])
		s.order = s.order[1:]
	}
	s.order = append(s.order, id)
	s.history[id] = v
	return v
}

func (s *poolState) live(id int64) (*subscription, error) {
	if a := s.active[id]; a != nil {
		return a, nil
	}
	if _, ok := s.history[id]; ok {
		return nil, ErrFinished
	}
	return nil, ErrNotFound
}

// Cancel withdraws one queued subscription. The last withdrawal cancels
// the queued job. Running jobs retain reservations until Finish.
func (p *Pool) Cancel(now time.Time, t Ticket) error { return p.withdraw(now, t, false) }

// Detach is like Cancel but can also drop a running subscription. It never
// releases running resources, even after the final subscriber disconnects.
func (p *Pool) Detach(now time.Time, t Ticket) error { return p.withdraw(now, t, true) }

func (p *Pool) withdraw(now time.Time, t Ticket, runningOK bool) error {
	s, err := p.lock(now)
	if err != nil {
		return err
	}
	defer s.mu.Unlock()
	a, err := s.live(t.Job)
	if err != nil {
		return err
	}
	if !a.tickets[t.Subscription] {
		return ErrNotFound
	}
	j, _ := s.s.Get(t.Job)
	if j.State == core.StateRunning && !runningOK {
		return ErrRunning
	}
	s.last = now
	delete(a.tickets, t.Subscription)
	s.s.Detach(t.Job)
	if len(a.tickets) == 0 && s.s.Cancel(t.Job, now) {
		s.archive(t.Job, Canceled, "")
	}
	return nil
}

// Finish releases a running reservation after exit or failed startup. It
// cannot release queued work. Repeated completion returns an error.
func (p *Pool) Finish(now time.Time, id int64, outcome State) error {
	switch outcome {
	case Succeeded, Failed, StartFailed, Canceled:
	default:
		return ErrInvalid
	}
	s, err := p.lock(now)
	if err != nil {
		return err
	}
	defer s.mu.Unlock()
	if _, err = s.live(id); err != nil {
		return err
	}
	j, _ := s.s.Get(id)
	if j.State != core.StateRunning {
		return ErrNotRunning
	}
	s.last = now
	s.s.Finish(id, core.JobState(outcome), now)
	s.archive(id, outcome, "")
	return nil
}

// Observe records usage for an active job. Observations must not precede
// its reservation or the most recent usage measurement for that job.
func (p *Pool) Observe(id int64, u Usage) error {
	if p == nil || p.state == nil || !sizeOK(u.MemoryMiB) || !cpuOK(u.CPUs) {
		return ErrInvalid
	}
	s := p.state
	s.mu.Lock()
	defer s.mu.Unlock()
	a, err := s.live(id)
	if err != nil {
		return err
	}
	j, _ := s.s.Get(id)
	if j.State != core.StateRunning {
		return ErrNotRunning
	}
	if u.At.Before(j.StartedAt) || u.At.Before(a.usage.At) || u.At.IsZero() {
		return ErrTime
	}
	a.usage = u
	return nil
}
