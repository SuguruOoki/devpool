package browser

import (
	"errors"
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
)

// Bare の貸し出しはコンテキストもページも作らず、ブラウザの起動と同時数の管理だけを行う。
func TestBareLeaseCreatesNoContext(t *testing.T) {
	h := newHarness(t, testConfig(t), nil)
	ctx := ctxT(t, 10*time.Second)
	l, err := h.m.Acquire(ctx, LeaseRequest{JobID: 0, Purpose: PurposeMCP, Bare: true, Session: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	if l.ContextID != "" || len(l.Pages()) != 0 {
		t.Fatalf("bare lease created context %q / %d pages", l.ContextID, len(l.Pages()))
	}
	if fb := h.fl.last().fb; fb.callCount("Target.createBrowserContext") != 0 {
		t.Fatal("createBrowserContext was called for a bare lease")
	}
	if l.Conn() == nil {
		t.Fatal("bare lease must expose the browser connection")
	}
	if err := h.m.Release(ctx, l, LeaseResult{Success: true}); err != nil {
		t.Fatal(err)
	}
	// Bare でない要求で Pages=0 は従来どおり 1 ページ。
	l2, err := h.m.Acquire(ctx, LeaseRequest{JobID: 2})
	if err != nil {
		t.Fatal(err)
	}
	if l2.ContextID == "" || len(l2.Pages()) != 1 {
		t.Fatalf("normal lease: ctx=%q pages=%d", l2.ContextID, len(l2.Pages()))
	}
	h.m.Release(ctx, l2, LeaseResult{Success: true})
}

// Renew で期限が延び、延長しなければ従来どおり回収される。
func TestRenewExtendsLease(t *testing.T) {
	cfg := testConfig(t)
	cfg.LeaseTimeoutSecond = 60
	h := newHarness(t, cfg, nil)
	ctx := ctxT(t, 10*time.Second)
	l, err := h.m.Acquire(ctx, LeaseRequest{Purpose: PurposeMCP, Bare: true})
	if err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(50 * time.Second)
	if !h.m.Renew(l) {
		t.Fatal("renew failed")
	}
	h.clock.Advance(50 * time.Second)
	h.m.Tick(ctx)
	if l.Err() != nil {
		t.Fatalf("renewed lease reaped: %v", l.Err())
	}
	h.clock.Advance(11 * time.Second)
	h.m.Tick(ctx)
	if !errors.Is(l.Err(), ErrLeaseExpired) {
		t.Fatalf("lease not reaped after expiry: %v", l.Err())
	}
	select {
	case <-l.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("reap did not finish")
	}
	if h.m.Renew(l) {
		t.Fatal("renew of an ended lease must fail")
	}
}

// RequestRecycle: 貸し出し中は印だけ付けて返却後に再生成、アイドルなら今すぐ停止する。
func TestRequestRecycle(t *testing.T) {
	h := newHarness(t, testConfig(t), nil)
	ctx := ctxT(t, 10*time.Second)
	l, err := h.m.Acquire(ctx, LeaseRequest{JobID: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.m.RequestRecycle("test"); !errors.Is(err, ErrBusy) {
		t.Fatalf("busy recycle: %v", err)
	}
	if l.Err() != nil {
		t.Fatal("recycle request must not abort an active lease")
	}
	first := h.fl.last()
	h.m.Release(ctx, l, LeaseResult{Success: true})
	l2, err := h.m.Acquire(ctx, LeaseRequest{JobID: 2})
	if err != nil {
		t.Fatal(err)
	}
	if h.fl.last() == first {
		t.Fatal("browser was not recreated after the marked recycle")
	}
	h.m.Release(ctx, l2, LeaseResult{Success: true})
	res, err := h.m.RequestRecycle("idle")
	if err != nil || !res.Stopped {
		t.Fatalf("idle recycle: %+v %v", res, err)
	}
	if h.m.InstanceAlive() {
		t.Fatal("instance still alive after idle recycle")
	}
}

// ForceStop は貸し出し中でも停止し、ジョブは interrupted（成功扱いしない）になる。
func TestForceStopInterruptsLeases(t *testing.T) {
	h := newHarness(t, testConfig(t), nil)
	ctx := ctxT(t, 10*time.Second)
	l, err := h.m.Acquire(ctx, LeaseRequest{JobID: 7})
	if err != nil {
		t.Fatal(err)
	}
	proc := h.fl.last()
	res := h.m.ForceStop("test")
	if !res.Stopped {
		t.Fatalf("force stop: %+v", res)
	}
	select {
	case <-l.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("lease not ended")
	}
	if l.Outcome() != core.StateInterrupted {
		t.Fatalf("outcome = %q", l.Outcome())
	}
	select {
	case <-proc.done:
	case <-time.After(5 * time.Second):
		t.Fatal("browser process not stopped")
	}
	if h.m.Idle() || h.m.InstanceAlive() {
		t.Fatal("instance still reported alive")
	}
}
