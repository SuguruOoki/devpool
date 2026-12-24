package browser

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

type delayedExit struct {
	Process
	remaining *atomic.Bool
}

func (p delayedExit) Members() []int {
	if p.remaining.Load() {
		return []int{123456}
	}
	return p.Process.Members()
}
func (p delayedExit) Terminate(grace time.Duration) []int {
	p.Process.Terminate(grace)
	return p.Members()
}

func TestDrainIdleConfirmsExit(t *testing.T) {
	var remaining atomic.Bool
	remaining.Store(true)
	h := newHarness(t, testConfig(t), func(o *Options) {
		previous := o.Launcher
		o.Launcher = LauncherFunc(func(ctx context.Context, spec LaunchSpec) (Process, error) {
			p, err := previous.Launch(ctx, spec)
			return delayedExit{p, &remaining}, err
		})
	})
	ctx := ctxT(t, 5*time.Second)
	req := LeaseRequest{Bare: true, Purpose: PurposeMCP}
	l, err := h.m.Acquire(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.m.DrainIdle(ctx); !errors.Is(err, ErrBusy) {
		t.Fatal(err)
	}
	if len(h.m.Status().Leases) != 1 {
		t.Fatal("active caller was interrupted")
	}
	if err = h.m.Release(ctx, l, LeaseResult{Success: true}); err != nil {
		t.Fatal(err)
	}
	if result, err := h.m.DrainIdle(ctx); !errors.Is(err, ErrUnreleased) || !result.Stopped || result.Released {
		t.Fatal(result, err)
	}
	if _, err = h.m.DrainIdle(ctx); !errors.Is(err, ErrUnreleased) {
		t.Fatal("forgot prior incomplete stop", err)
	}
	if _, err = h.m.Acquire(ctx, req); !errors.Is(err, ErrUnreleased) {
		t.Fatal("new browser while a member remained", err)
	}
	remaining.Store(false)
	if result, err := h.m.DrainIdle(ctx); err != nil || !result.Released {
		t.Fatal(result, err)
	}
	l, err = h.m.Acquire(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if err = h.m.Release(ctx, l, LeaseResult{Success: true}); err != nil {
		t.Fatal(err)
	}
	if result, err := h.m.DrainIdle(ctx); err != nil || !result.Released || !result.Stopped {
		t.Fatal(result, err)
	}
}

func TestDrainIdleWaitsForConcurrentStop(t *testing.T) {
	h := newHarness(t, testConfig(t), nil)
	h.m.mu.Lock()
	h.m.stopping++
	h.m.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := h.m.DrainIdle(ctx)
	h.m.mu.Lock()
	h.m.stopping--
	h.m.broadcastLocked()
	h.m.mu.Unlock()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}

func TestAdmissionCheckedBeforeAndAfterWaiting(t *testing.T) {
	c := testConfig(t)
	c.MaxContexts = 1
	blocked := errors.New("synthetic pressure")
	var calls atomic.Int32
	h := newHarness(t, c, func(o *Options) {
		o.PollInterval = 5 * time.Millisecond
		o.BeforeAcquire = func() error {
			v := calls.Add(1)
			if v == 1 || v >= 4 {
				return blocked
			}
			return nil
		}
	})
	ctx := ctxT(t, 5*time.Second)
	req := LeaseRequest{Bare: true, Purpose: PurposeMCP}
	if _, err := h.m.Acquire(ctx, req); !errors.Is(err, blocked) {
		t.Fatal(err)
	}
	if n, _, _ := h.fl.counts(); n != 0 {
		t.Fatal("started under pressure")
	}
	l, err := h.m.Acquire(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.m.Acquire(ctx, req); !errors.Is(err, blocked) {
		t.Fatal(err)
	}
	if len(h.m.Status().Waiting) != 0 || len(h.m.Status().Leases) != 1 {
		t.Fatal("waiter leaked or lease disrupted")
	}
	if err = h.m.Release(ctx, l, LeaseResult{Success: true}); err != nil {
		t.Fatal(err)
	}
}
