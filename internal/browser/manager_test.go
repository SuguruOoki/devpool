package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/cdp"
	"github.com/SuguruOoki/devpool/internal/core"
)

func TestDisabledReturnsImmediately(t *testing.T) {
	cfg := testConfig(t)
	cfg.Enabled = false
	h := newHarness(t, cfg, nil)
	start := time.Now()
	_, err := h.m.Acquire(ctxT(t, 5*time.Second), LeaseRequest{JobID: 1})
	if !errors.Is(err, ErrDisabled) {
		t.Fatalf("expected ErrDisabled, got %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("disabled acquire must not wait")
	}
	if l, _, _ := h.fl.counts(); l != 0 {
		t.Fatal("browser launched while disabled")
	}
}

func TestAcquireReleaseBasic(t *testing.T) {
	cfg := testConfig(t)
	h := newHarness(t, cfg, nil)
	ctx := ctxT(t, 10*time.Second)
	l, err := h.m.Acquire(ctx, LeaseRequest{JobID: 7, Worktree: "/tmp/wt", Agent: "codex", Pages: 2})
	if err != nil {
		t.Fatal(err)
	}
	if l.ContextID == "" || len(l.Pages()) != 2 {
		t.Fatalf("bad lease: ctx=%q pages=%v", l.ContextID, l.Pages())
	}
	fb := h.fl.last().fb
	fb.mu.Lock()
	dl := fb.downloads[l.ContextID]
	fb.mu.Unlock()
	if dl != "deny" {
		t.Fatalf("downloads must be denied by default, got %q", dl)
	}
	if _, err := l.NewPage(ctx); err == nil {
		t.Fatal("NewPage beyond max_pages_per_context must fail")
	}
	p := l.Pages()[0]
	if err := l.Navigate(ctx, p, "http://127.0.0.1:1/x"); err != nil {
		t.Fatal(err)
	}
	v, err := l.Evaluate(ctx, p, "21*2")
	if err != nil || string(v) != "42" {
		t.Fatalf("evaluate: %s %v", v, err)
	}
	if _, err := l.Evaluate(ctx, p, "throw new Error('x')"); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("expected exception error, got %v", err)
	}
	shot := filepath.Join(t.TempDir(), "s.png")
	if err := l.Screenshot(ctx, p, shot); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(shot); !strings.HasPrefix(string(b), "\x89PNG") {
		t.Fatalf("screenshot content: %q", b)
	}
	ms, err := l.Metrics(ctx)
	if err != nil || len(ms) != 2 || ms[0].JSHeapUsedSize != 1048576 || ms[0].Nodes != 10 || ms[0].DOMListeners != 3 || len(ms[0].Unknown) != 0 {
		t.Fatalf("metrics: %+v %v", ms, err)
	}
	logs := l.ConsoleLog()
	if len(logs) == 0 || !strings.Contains(logs[0].Text, "loaded http://127.0.0.1:1/x") {
		t.Fatalf("console log: %+v", logs)
	}
	st := h.m.Status()
	if st.Instances != 1 || st.Contexts != 1 || st.Pages != 2 || st.State != StateRunning || st.CurrentJob != 7 || st.CurrentWorktree != "/tmp/wt" {
		t.Fatalf("status: %+v", st)
	}
	if len(st.Processes) != 3 || st.MemoryMB <= 0 {
		t.Fatalf("status processes: %+v", st.Processes)
	}
	if err := h.m.Release(ctx, l, LeaseResult{Success: true}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-l.Done():
	default:
		t.Fatal("lease not done after release")
	}
	if l.Err() != nil || l.Outcome() != "" {
		t.Fatalf("normal release must have no error: %v", l.Err())
	}
	if _, err := l.Evaluate(ctx, p, "1"); !errors.Is(err, ErrLeaseEnded) {
		t.Fatalf("use after release: %v", err)
	}
	if err := h.m.Release(ctx, l, LeaseResult{Success: true}); !errors.Is(err, ErrLeaseEnded) {
		t.Fatalf("double release: %v", err)
	}
	// コンテキストとページは閉じられている
	fb.mu.Lock()
	nctx := len(fb.contexts)
	ntargets := len(fb.targets)
	fb.mu.Unlock()
	if nctx != 0 || ntargets != 1 { // T0（起動時の about:blank）だけが残る
		t.Fatalf("contexts=%d targets=%d after release", nctx, ntargets)
	}
	st = h.m.Status()
	if st.ReuseCount != 1 || st.State != StateIdle || st.Contexts != 0 {
		t.Fatalf("status after release: %+v", st)
	}
	phases := map[string]bool{}
	for _, s := range h.m.Samples() {
		phases[s.Phase] = true
	}
	for _, ph := range []string{PhaseLaunch, PhaseBeforeJob, PhaseAfterLoad, PhaseAfterPageClose, PhaseAfterContextClose, PhaseSettled} {
		if !phases[ph] {
			t.Errorf("missing sample phase %s (have %v)", ph, phases)
		}
	}
	hist := h.m.History()
	if len(hist) != 1 || !hist[0].Running || len(hist[0].Settled) != 1 || hist[0].Settled[0].JobID != 7 {
		t.Fatalf("history: %+v", hist)
	}
}

func TestDownloadsAllowed(t *testing.T) {
	h := newHarness(t, testConfig(t), nil)
	ctx := ctxT(t, 10*time.Second)
	l, err := h.m.Acquire(ctx, LeaseRequest{JobID: 1, Downloads: true})
	if err != nil {
		t.Fatal(err)
	}
	defer h.m.Release(ctx, l, LeaseResult{Success: true})
	fb := h.fl.last().fb
	fb.mu.Lock()
	dl := fb.downloads[l.ContextID]
	fb.mu.Unlock()
	dir, _ := l.ArtifactsDir()
	if dl != "allowAndName" || !strings.HasPrefix(dir, h.artDir) {
		t.Fatalf("downloads=%q dir=%q", dl, dir)
	}
}

func TestFailureScreenshotOnRelease(t *testing.T) {
	h := newHarness(t, testConfig(t), nil)
	ctx := ctxT(t, 10*time.Second)
	l, err := h.m.Acquire(ctx, LeaseRequest{JobID: 3})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.m.Release(ctx, l, LeaseResult{Success: false}); err != nil {
		t.Fatal(err)
	}
	if !h.hasEvent("screenshot") {
		t.Fatal("expected failure screenshot")
	}
	l2, err := h.m.Acquire(ctx, LeaseRequest{JobID: 4})
	if err != nil {
		t.Fatal(err)
	}
	before := len(h.eventMessages("screenshot"))
	h.m.Release(ctx, l2, LeaseResult{Success: true})
	if len(h.eventMessages("screenshot")) != before {
		t.Fatal("screenshot on success with on-failure policy")
	}
}

func TestWarningSuppressesNewLeases(t *testing.T) {
	cfg := testConfig(t)
	cfg.MaxConcurrentJobs = 2
	h := newHarness(t, cfg, nil)
	ctx := ctxT(t, 10*time.Second)
	a, err := h.m.Acquire(ctx, LeaseRequest{JobID: 1})
	if err != nil {
		t.Fatal(err)
	}
	h.sampler.set(2100)
	h.m.Tick(ctx)
	if st := h.m.Status(); st.State != StateWarning {
		t.Fatalf("state = %s", st.State)
	}
	if !h.hasEvent("memory-warning") {
		t.Fatal("no memory-warning event")
	}
	short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	_, err = h.m.Acquire(short, LeaseRequest{JobID: 2})
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "warning") {
		t.Fatalf("expected suppressed acquire, got %v", err)
	}
	// 既存の貸し出しは中断しない
	if a.Err() != nil {
		t.Fatalf("warning aborted lease: %v", a.Err())
	}
	if err := h.m.Release(ctx, a, LeaseResult{Success: true}); err != nil {
		t.Fatal(err)
	}
	// 貸し出しが無くなれば Warning のインスタンスは停止され、新しいインスタンスで貸し出せる
	h.sampler.set(500)
	b, err := h.m.Acquire(ctx, LeaseRequest{JobID: 3})
	if err != nil {
		t.Fatal(err)
	}
	defer h.m.Release(ctx, b, LeaseResult{Success: true})
	if launches, _, maxLive := h.fl.counts(); launches != 2 || maxLive != 1 {
		t.Fatalf("launches=%d maxLive=%d", launches, maxLive)
	}
}

func TestRecycleAfterRelease(t *testing.T) {
	cfg := testConfig(t)
	h := newHarness(t, cfg, nil)
	ctx := ctxT(t, 10*time.Second)
	a, err := h.m.Acquire(ctx, LeaseRequest{JobID: 1})
	if err != nil {
		t.Fatal(err)
	}
	h.sampler.set(3200)
	h.m.Tick(ctx)
	st := h.m.Status()
	if st.State != StateRecycling || len(st.RecycleReasons) == 0 {
		t.Fatalf("status: %+v", st)
	}
	if a.Err() != nil {
		t.Fatal("recycle must not abort the running lease")
	}
	if !h.hasEvent("diagnostics") {
		t.Fatal("expected diagnostics")
	}
	hist := h.m.History()
	d := hist[len(hist)-1].Diagnostics
	if d == nil || len(d.Processes) != 3 || len(d.Pages) != 1 || d.Path == "" {
		t.Fatalf("diagnostics: %+v", d)
	}
	if _, err := os.Stat(d.Path); err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	if _, err := h.m.Acquire(short, LeaseRequest{JobID: 2, Purpose: PurposeMCP}); err == nil {
		t.Fatal("new lease granted while recycle pending")
	}
	first := h.fl.last()
	if err := h.m.Release(ctx, a, LeaseResult{Success: true}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-first.done:
	case <-time.After(3 * time.Second):
		t.Fatal("instance not stopped after last lease released")
	}
	hist = h.m.History()
	if len(hist) != 1 || !strings.Contains(hist[0].StopReason, "recycle") || !hist[0].Released {
		t.Fatalf("history: %+v", hist)
	}
	if dirs := profileDirs(t, h.dataDir); len(dirs) != 0 {
		t.Fatalf("profile not removed: %v", dirs)
	}
	h.sampler.set(500)
	b, err := h.m.Acquire(ctx, LeaseRequest{JobID: 3})
	if err != nil {
		t.Fatal(err)
	}
	h.m.Release(ctx, b, LeaseResult{Success: true})
	if launches, _, _ := h.fl.counts(); launches != 2 {
		t.Fatalf("launches = %d", launches)
	}
}

func TestEmergencyAbortsJobLeasesAndCooldown(t *testing.T) {
	cfg := testConfig(t)
	cfg.MaxConcurrentJobs = 1
	cfg.MaxContexts = 2
	cfg.CooldownSeconds = 30
	h := newHarness(t, cfg, nil)
	ctx := ctxT(t, 15*time.Second)
	job, err := h.m.Acquire(ctx, LeaseRequest{JobID: 1, Purpose: PurposeJob})
	if err != nil {
		t.Fatal(err)
	}
	mcp, err := h.m.Acquire(ctx, LeaseRequest{JobID: 2, Purpose: PurposeMCP, Session: "agent-1"})
	if err != nil {
		t.Fatal(err)
	}
	proc := h.fl.last()
	h.sampler.set(4500)
	h.m.Tick(ctx)
	for _, l := range []*Lease{job, mcp} {
		select {
		case <-l.Done():
		case <-time.After(3 * time.Second):
			t.Fatalf("lease %d not aborted", l.ID())
		}
		if !errors.Is(l.Err(), ErrResourceExhausted) || l.Outcome() != core.StateResourceExhausted {
			t.Fatalf("lease %d err=%v outcome=%s", l.ID(), l.Err(), l.Outcome())
		}
	}
	if err := h.m.Release(ctx, job, LeaseResult{Success: true}); !errors.Is(err, ErrResourceExhausted) {
		t.Fatalf("release of aborted lease must report resource exhausted, got %v", err)
	}
	select {
	case <-proc.done:
	default:
		t.Fatal("browser not stopped in emergency")
	}
	if proc.fb.callCount("Browser.close") == 0 {
		t.Error("Browser.close not attempted before terminate")
	}
	msgs := strings.Join(h.eventMessages("lease-aborted"), "\n")
	if !strings.Contains(msgs, "resource_exhausted") || !strings.Contains(msgs, "agent-1") {
		t.Fatalf("abort events: %s", msgs)
	}
	if st := h.m.Status(); st.State != StateCooldown || st.Instances != 0 {
		t.Fatalf("status after emergency: %+v", st)
	}
	// クールダウン中は待つ
	short, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	if _, err := h.m.Acquire(short, LeaseRequest{JobID: 3}); err == nil || !strings.Contains(err.Error(), "cooldown") {
		t.Fatalf("expected cooldown wait, got %v", err)
	}
	// 時計を進めると貸し出せる
	got := make(chan error, 1)
	go func() {
		l, err := h.m.Acquire(ctx, LeaseRequest{JobID: 4})
		if err == nil {
			err = h.m.Release(ctx, l, LeaseResult{Success: true})
		}
		got <- err
	}()
	time.Sleep(50 * time.Millisecond)
	h.sampler.set(500)
	h.clock.Advance(31 * time.Second)
	h.m.Tick(ctx)
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("acquire did not proceed after cooldown")
	}
}

func TestIdleTimeoutStopsInstance(t *testing.T) {
	cfg := testConfig(t)
	cfg.IdleTimeoutSeconds = 60
	h := newHarness(t, cfg, nil)
	ctx := ctxT(t, 10*time.Second)
	l, err := h.m.Acquire(ctx, LeaseRequest{JobID: 1})
	if err != nil {
		t.Fatal(err)
	}
	h.m.Release(ctx, l, LeaseResult{Success: true})
	proc := h.fl.last()
	h.clock.Advance(30 * time.Second)
	h.m.Tick(ctx)
	if st := h.m.Status(); st.Instances != 1 {
		t.Fatal("stopped before idle timeout")
	}
	h.clock.Advance(31 * time.Second)
	h.m.Tick(ctx)
	select {
	case <-proc.done:
	case <-time.After(3 * time.Second):
		t.Fatal("idle browser not stopped")
	}
	st := h.m.Status()
	if st.State != StateStopped || st.Instances != 0 {
		t.Fatalf("status: %+v", st)
	}
	if !h.hasEvent("idle-stop") {
		t.Fatal("no idle-stop event")
	}
	if dirs := profileDirs(t, h.dataDir); len(dirs) != 0 {
		t.Fatalf("profile not removed: %v", dirs)
	}
}

func TestStopIdleNow(t *testing.T) {
	h := newHarness(t, testConfig(t), nil)
	ctx := ctxT(t, 10*time.Second)
	if res, err := h.m.StopIdleNow(); err != nil || res.Stopped {
		t.Fatalf("no instance: %+v %v", res, err)
	}
	l, err := h.m.Acquire(ctx, LeaseRequest{JobID: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.m.StopIdleNow(); !errors.Is(err, ErrBusy) {
		t.Fatalf("expected ErrBusy, got %v", err)
	}
	h.m.Release(ctx, l, LeaseResult{Success: true})
	res, err := h.m.StopIdleNow()
	if err != nil || !res.Stopped || !res.Released || res.FreedMB <= 0 {
		t.Fatalf("stop idle: %+v %v", res, err)
	}
}

func TestReuseCountTriggersRecycle(t *testing.T) {
	cfg := testConfig(t)
	cfg.MaxReuseCount = 3
	h := newHarness(t, cfg, nil)
	ctx := ctxT(t, 10*time.Second)
	for i := 1; i <= 4; i++ {
		l, err := h.m.Acquire(ctx, LeaseRequest{JobID: int64(i)})
		if err != nil {
			t.Fatal(err)
		}
		if err := h.m.Release(ctx, l, LeaseResult{Success: true}); err != nil {
			t.Fatal(err)
		}
	}
	launches, _, maxLive := h.fl.counts()
	if launches != 2 || maxLive != 1 {
		t.Fatalf("launches=%d maxLive=%d", launches, maxLive)
	}
	hist := h.m.History()
	if len(hist) != 2 || hist[0].ReuseCount != 3 || !strings.Contains(hist[0].StopReason, "reuse count 3") {
		t.Fatalf("history: %+v", hist)
	}
	if st := h.m.Status(); st.ReuseCount != 1 || st.MaxReuse != 3 {
		t.Fatalf("status: %+v", st)
	}
}

func TestMaxLifetimeRecycle(t *testing.T) {
	cfg := testConfig(t)
	cfg.MaxLifetimeSeconds = 100
	h := newHarness(t, cfg, nil)
	ctx := ctxT(t, 10*time.Second)
	l, err := h.m.Acquire(ctx, LeaseRequest{JobID: 1})
	if err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(101 * time.Second)
	h.m.Tick(ctx)
	if st := h.m.Status(); st.State != StateRecycling {
		t.Fatalf("state %s", st.State)
	}
	h.m.Release(ctx, l, LeaseResult{Success: true})
	if st := h.m.Status(); st.Instances != 0 {
		t.Fatalf("instance not recycled: %+v", st)
	}
}

func TestLeaseTimeoutReaping(t *testing.T) {
	cfg := testConfig(t)
	cfg.LeaseTimeoutSecond = 60
	h := newHarness(t, cfg, nil)
	ctx := ctxT(t, 10*time.Second)
	l, err := h.m.Acquire(ctx, LeaseRequest{JobID: 9})
	if err != nil {
		t.Fatal(err)
	}
	if ids := h.m.Reap(); len(ids) != 0 {
		t.Fatalf("reaped early: %v", ids)
	}
	h.clock.Advance(61 * time.Second)
	h.m.Tick(ctx) // Tick が回収を始める（後始末の完了は待たない）
	if !errors.Is(l.Err(), ErrLeaseExpired) {
		t.Fatalf("expired lease must report ErrLeaseExpired immediately, got %v", l.Err())
	}
	select {
	case <-l.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("expired lease not reaped")
	}
	if !errors.Is(l.Err(), ErrLeaseExpired) || l.Outcome() != core.StateTimedOut {
		t.Fatalf("err=%v outcome=%s", l.Err(), l.Outcome())
	}
	fb := h.fl.last().fb
	fb.mu.Lock()
	n := len(fb.contexts)
	fb.mu.Unlock()
	if n != 0 {
		t.Fatal("expired lease context not disposed")
	}
	if !h.hasEvent("lease-expired") {
		t.Fatal("no lease-expired event")
	}
	if err := h.m.Release(ctx, l, LeaseResult{Success: true}); !errors.Is(err, ErrLeaseExpired) {
		t.Fatalf("release after reap: %v", err)
	}
	if st := h.m.Status(); len(st.Leases) != 0 {
		t.Fatalf("leases remain: %+v", st.Leases)
	}
}

func TestConcurrentAcquireRespectsLimits(t *testing.T) {
	cfg := testConfig(t)
	cfg.MaxConcurrentJobs = 2
	cfg.MaxContexts = 3
	cfg.MaxReuseCount = 1000
	h := newHarness(t, cfg, nil)
	ctx := ctxT(t, 30*time.Second)
	var jobs, contexts, maxJobs, maxContexts atomic.Int32
	update := func(v *atomic.Int32, max *atomic.Int32) {
		n := v.Load()
		for {
			m := max.Load()
			if n <= m || max.CompareAndSwap(m, n) {
				return
			}
		}
	}
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for g := 0; g < 5; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 4; i++ {
				purpose := PurposeJob
				if g == 4 {
					purpose = PurposeMCP
				}
				l, err := h.m.Acquire(ctx, LeaseRequest{JobID: int64(g*100 + i), Purpose: purpose})
				if err != nil {
					errs <- err
					return
				}
				contexts.Add(1)
				update(&contexts, &maxContexts)
				if purpose == PurposeJob {
					jobs.Add(1)
					update(&jobs, &maxJobs)
				}
				if _, err := l.Evaluate(ctx, l.Pages()[0], "1"); err != nil {
					errs <- err
				}
				time.Sleep(5 * time.Millisecond)
				if purpose == PurposeJob {
					jobs.Add(-1)
				}
				contexts.Add(-1)
				if err := h.m.Release(ctx, l, LeaseResult{Success: true}); err != nil {
					errs <- err
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if maxJobs.Load() > 2 || maxContexts.Load() > 3 {
		t.Fatalf("limits exceeded: jobs=%d contexts=%d", maxJobs.Load(), maxContexts.Load())
	}
	launches, _, maxLive := h.fl.counts()
	if launches != 1 || maxLive != 1 {
		t.Fatalf("launches=%d maxLive=%d (only one instance may exist)", launches, maxLive)
	}
}

func TestBrowserCrashFailsLeasesAndRecovers(t *testing.T) {
	h := newHarness(t, testConfig(t), nil)
	ctx := ctxT(t, 10*time.Second)
	l, err := h.m.Acquire(ctx, LeaseRequest{JobID: 1})
	if err != nil {
		t.Fatal(err)
	}
	h.fl.last().exit() // ブラウザの異常終了を模す
	select {
	case <-l.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("lease not failed after crash")
	}
	if !errors.Is(l.Err(), ErrBrowserCrashed) || l.Outcome() != core.StateFailed {
		t.Fatalf("err=%v", l.Err())
	}
	if !h.hasEvent("browser-crash") {
		t.Fatal("no browser-crash event")
	}
	deadline := time.Now().Add(3 * time.Second)
	for len(profileDirs(t, h.dataDir)) != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if dirs := profileDirs(t, h.dataDir); len(dirs) != 0 {
		t.Fatalf("profile not cleaned after crash: %v", dirs)
	}
	l2, err := h.m.Acquire(ctx, LeaseRequest{JobID: 2})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.m.Release(ctx, l2, LeaseResult{Success: true}); err != nil {
		t.Fatal(err)
	}
	if launches, _, _ := h.fl.counts(); launches != 2 {
		t.Fatalf("launches = %d", launches)
	}
}

func TestCrashRightAfterLaunchDoesNotStick(t *testing.T) {
	h := newHarness(t, testConfig(t), nil)
	ctx := ctxT(t, 10*time.Second)
	h.fl.setup = func(fb *fakeBrowser) { fb.exitEarly = true }
	if l, err := h.m.Acquire(ctx, LeaseRequest{JobID: 1}); err == nil {
		h.m.Release(ctx, l, LeaseResult{Success: true})
		t.Fatal("expected acquire to fail when the browser exits right after launch")
	}
	h.fl.setup = nil
	l, err := h.m.Acquire(ctx, LeaseRequest{JobID: 2})
	if err != nil {
		t.Fatalf("next acquire must launch a fresh instance: %v", err)
	}
	if err := h.m.Release(ctx, l, LeaseResult{Success: true}); err != nil {
		t.Fatal(err)
	}
	if launches, _, maxLive := h.fl.counts(); launches != 2 || maxLive != 1 {
		t.Fatalf("launches=%d maxLive=%d", launches, maxLive)
	}
}

func TestPageLeakDetectedViaRawCDP(t *testing.T) {
	h := newHarness(t, testConfig(t), nil)
	ctx := ctxT(t, 10*time.Second)
	l, err := h.m.Acquire(ctx, LeaseRequest{JobID: 1})
	if err != nil {
		t.Fatal(err)
	}
	// 生の CDP でコンテキストにページを追加し、閉じずに返却する
	got := make(chan struct{}, 1)
	unsub := l.Conn().OnRaw(func(b []byte) {
		if strings.Contains(string(b), fmt.Sprintf(`"id":%d`, cdp.RawIDBase+77)) {
			got <- struct{}{}
		}
	})
	msg, _ := json.Marshal(map[string]any{"id": cdp.RawIDBase + 77, "method": "Target.createTarget", "params": map[string]any{"url": "about:blank", "browserContextId": l.ContextID}})
	if err := l.Conn().SendRaw(msg); err != nil {
		t.Fatal(err)
	}
	select {
	case <-got:
	case <-time.After(3 * time.Second):
		t.Fatal("raw response not received")
	}
	unsub()
	err = h.m.Release(ctx, l, LeaseResult{Success: true})
	if err == nil || !strings.Contains(err.Error(), "page leak") {
		t.Fatalf("expected page leak error, got %v", err)
	}
	if !h.hasEvent("page-leak") {
		t.Fatal("no page-leak event")
	}
	// 再起動対象になり、貸し出しが無いので停止された
	hist := h.m.History()
	if len(hist) != 1 || !strings.Contains(hist[0].StopReason, "page leak") {
		t.Fatalf("history: %+v", hist)
	}
}

func TestPopupIsTrackedNotLeak(t *testing.T) {
	h := newHarness(t, testConfig(t), nil)
	ctx := ctxT(t, 10*time.Second)
	l, err := h.m.Acquire(ctx, LeaseRequest{JobID: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Navigate(ctx, l.Pages()[0], "fake://popup"); err != nil {
		t.Fatal(err)
	}
	if err := h.m.Release(ctx, l, LeaseResult{Success: true}); err != nil {
		t.Fatalf("popup should be closed as part of the lease, got %v", err)
	}
	if h.hasEvent("page-leak") {
		t.Fatal("popup reported as leak")
	}
}

func TestContextLeakDetected(t *testing.T) {
	h := newHarness(t, testConfig(t), nil)
	h.fl.setup = func(fb *fakeBrowser) { fb.leakDispose = true }
	ctx := ctxT(t, 10*time.Second)
	l, err := h.m.Acquire(ctx, LeaseRequest{JobID: 1})
	if err != nil {
		t.Fatal(err)
	}
	// 貸し出しが作っていないページをコンテキストに残す（dispose でも消えない）
	if _, err := l.Conn().Call(ctx, "Target.createTarget", map[string]any{"url": "about:blank", "browserContextId": l.ContextID}, ""); err != nil {
		t.Fatal(err)
	}
	err = h.m.Release(ctx, l, LeaseResult{Success: true})
	if err == nil || !strings.Contains(err.Error(), "context leak") {
		t.Fatalf("expected context leak, got %v", err)
	}
	if !h.hasEvent("context-leak") {
		t.Fatal("no context-leak event")
	}
}

func TestRendererCrashRecycles(t *testing.T) {
	h := newHarness(t, testConfig(t), nil)
	ctx := ctxT(t, 10*time.Second)
	l, err := h.m.Acquire(ctx, LeaseRequest{JobID: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Navigate(ctx, l.Pages()[0], "fake://crash"); !errors.Is(err, ErrTargetCrashed) {
		t.Fatalf("expected ErrTargetCrashed, got %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for !h.hasEvent("renderer-crash") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if st := h.m.Status(); st.State != StateRecycling {
		t.Fatalf("state %s", st.State)
	}
	h.m.Release(ctx, l, LeaseResult{Success: false})
	l2, err := h.m.Acquire(ctx, LeaseRequest{JobID: 2})
	if err != nil {
		t.Fatal(err)
	}
	if err := l2.Navigate(ctx, l2.Pages()[0], "http://127.0.0.1:1/"); err != nil {
		t.Fatal(err)
	}
	h.m.Release(ctx, l2, LeaseResult{Success: true})
	if launches, _, _ := h.fl.counts(); launches != 2 {
		t.Fatalf("launches = %d", launches)
	}
}

func TestUnresponsiveMarksRecycle(t *testing.T) {
	h := newHarness(t, testConfig(t), func(o *Options) { o.ResponsiveTimeout = 100 * time.Millisecond })
	ctx := ctxT(t, 10*time.Second)
	l, err := h.m.Acquire(ctx, LeaseRequest{JobID: 1})
	if err != nil {
		t.Fatal(err)
	}
	h.fl.last().fb.hang.Store(true)
	h.m.Tick(ctx)
	if !h.hasEvent("unresponsive") || h.m.Status().State != StateRecycling {
		t.Fatalf("unresponsive not detected: %+v", h.m.Status())
	}
	h.fl.last().fb.hang.Store(false)
	h.m.Release(ctx, l, LeaseResult{Success: true})
}

func TestIdentitySwitchWaitsForIdle(t *testing.T) {
	cfg := testConfig(t)
	cfg.MaxConcurrentJobs = 2
	h := newHarness(t, cfg, nil)
	ctx := ctxT(t, 10*time.Second)
	a, err := h.m.Acquire(ctx, LeaseRequest{JobID: 1, Engine: EngineChromium, Headless: true})
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan *Lease, 1)
	go func() {
		l, err := h.m.Acquire(ctx, LeaseRequest{JobID: 2, Engine: EngineHeadlessShell, Headless: true})
		if err != nil {
			t.Error(err)
		}
		got <- l
	}()
	time.Sleep(100 * time.Millisecond)
	select {
	case <-got:
		t.Fatal("identity switch happened while lease active")
	default:
	}
	// 切り替え待ちの間は、現在の種類の新しい貸し出しも止める
	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if _, err := h.m.Acquire(short, LeaseRequest{JobID: 3, Engine: EngineChromium, Headless: true}); err == nil {
		t.Fatal("same-identity lease granted while switch pending")
	}
	h.m.Release(ctx, a, LeaseResult{Success: true})
	var b *Lease
	select {
	case b = <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("switch did not happen")
	}
	if st := h.m.Status(); st.Engine != EngineHeadlessShell || st.Instances != 1 {
		t.Fatalf("status: %+v", st)
	}
	h.m.Release(ctx, b, LeaseResult{Success: true})
	launches, _, maxLive := h.fl.counts()
	if launches != 2 || maxLive != 1 {
		t.Fatalf("launches=%d maxLive=%d", launches, maxLive)
	}
	h.fl.mu.Lock()
	spec := h.fl.specs[1]
	h.fl.mu.Unlock()
	if spec.Engine != EngineHeadlessShell || strings.Contains(strings.Join(spec.Args, " "), "--headless") {
		t.Fatalf("spec: %+v", spec)
	}
}

func TestLeakDetectorTriggersRecycle(t *testing.T) {
	cfg := testConfig(t)
	cfg.MaxReuseCount = 100
	h := newHarness(t, cfg, nil)
	ctx := ctxT(t, 10*time.Second)
	for i, mb := range []int64{500, 750, 1050, 1400, 1900} {
		l, err := h.m.Acquire(ctx, LeaseRequest{JobID: int64(i + 1)})
		if err != nil {
			t.Fatal(err)
		}
		h.sampler.set(mb)
		h.m.Release(ctx, l, LeaseResult{Success: true})
		h.sampler.set(500)
	}
	if !h.hasEvent("leak-suspected") {
		t.Fatalf("no leak-suspected event; events=%v", h.m.Events())
	}
	hist := h.m.History()
	if len(hist) < 1 || !strings.Contains(hist[0].StopReason, "leak detector") {
		t.Fatalf("history: %+v", hist)
	}
}

func TestCloseFailsLeasesAndStops(t *testing.T) {
	h := newHarness(t, testConfig(t), nil)
	ctx := ctxT(t, 10*time.Second)
	l, err := h.m.Acquire(ctx, LeaseRequest{JobID: 1})
	if err != nil {
		t.Fatal(err)
	}
	proc := h.fl.last()
	h.m.Close()
	select {
	case <-l.Done():
	default:
		t.Fatal("lease not ended by Close")
	}
	if !errors.Is(l.Err(), ErrClosed) {
		t.Fatalf("err = %v", l.Err())
	}
	select {
	case <-proc.done:
	default:
		t.Fatal("browser not stopped by Close")
	}
	if _, err := h.m.Acquire(ctx, LeaseRequest{JobID: 2}); !errors.Is(err, ErrClosed) {
		t.Fatalf("acquire after close: %v", err)
	}
	if dirs := profileDirs(t, h.dataDir); len(dirs) != 0 {
		t.Fatalf("profile not removed: %v", dirs)
	}
}

func TestInvalidRequests(t *testing.T) {
	h := newHarness(t, testConfig(t), nil)
	ctx := ctxT(t, 5*time.Second)
	if _, err := h.m.Acquire(ctx, LeaseRequest{Pages: 99}); err == nil {
		t.Fatal("too many pages accepted")
	}
	if _, err := h.m.Acquire(ctx, LeaseRequest{Purpose: "other"}); err == nil {
		t.Fatal("unknown purpose accepted")
	}
	if _, err := h.m.Acquire(ctx, LeaseRequest{Engine: EngineChrome, Headless: true}); !errors.Is(err, ErrChromeNotAllowed) {
		t.Fatalf("chrome without opt-in: %v", err)
	}
	if _, err := h.m.Acquire(ctx, LeaseRequest{Engine: "netscape"}); err == nil {
		t.Fatal("unknown engine accepted")
	}
	if l, _, _ := h.fl.counts(); l != 0 {
		t.Fatal("launched for invalid request")
	}
}

func TestAcquireCanceledWhileWaiting(t *testing.T) {
	cfg := testConfig(t)
	h := newHarness(t, cfg, nil)
	ctx := ctxT(t, 10*time.Second)
	a, err := h.m.Acquire(ctx, LeaseRequest{JobID: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer h.m.Release(ctx, a, LeaseResult{Success: true})
	wctx, cancel := context.WithCancel(ctx)
	errc := make(chan error, 1)
	go func() {
		_, err := h.m.Acquire(wctx, LeaseRequest{JobID: 2})
		errc <- err
	}()
	time.Sleep(80 * time.Millisecond)
	st := h.m.Status()
	if len(st.Waiting) != 1 || !strings.Contains(st.Waiting[0].Reason, "max_concurrent_jobs") {
		t.Fatalf("waiting: %+v", st.Waiting)
	}
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("acquire did not return after cancel")
	}
	if st := h.m.Status(); len(st.Waiting) != 0 {
		t.Fatalf("waiter not removed: %+v", st.Waiting)
	}
}

func TestOnEventCallback(t *testing.T) {
	var mu sync.Mutex
	var kinds []string
	h := newHarness(t, testConfig(t), func(o *Options) {
		o.OnEvent = func(e Event) {
			mu.Lock()
			kinds = append(kinds, e.Kind)
			mu.Unlock()
		}
	})
	ctx := ctxT(t, 5*time.Second)
	l, err := h.m.Acquire(ctx, LeaseRequest{JobID: 1})
	if err != nil {
		t.Fatal(err)
	}
	h.m.Release(ctx, l, LeaseResult{Success: true})
	h.m.Close()
	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(kinds, ",")
	for _, k := range []string{"launch", "lease-granted", "lease-released", "stop"} {
		if !strings.Contains(joined, k) {
			t.Errorf("missing event %s in %s", k, joined)
		}
	}
}
