package browser

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// レビューで見つけた不具合の回帰テスト。

// gatedLauncher は Launch の途中で止まる偽の起動（Close と起動の競合を作る）。
type gatedLauncher struct {
	*fakeLauncher
	entered chan struct{}
	gate    chan struct{}
}

func (g *gatedLauncher) Launch(ctx context.Context, spec LaunchSpec) (Process, error) {
	close(g.entered)
	<-g.gate
	return g.fakeLauncher.Launch(ctx, spec)
}

// Close は起動中のブラウザを置き去りにせず、その停止が終わるまで戻らない。
func TestCloseWaitsForInflightLaunch(t *testing.T) {
	gl := &gatedLauncher{fakeLauncher: &fakeLauncher{}, entered: make(chan struct{}), gate: make(chan struct{})}
	h := newHarness(t, testConfig(t), func(o *Options) { o.Launcher = gl })
	ctx := ctxT(t, 10*time.Second)
	acq := make(chan error, 1)
	go func() {
		l, err := h.m.Acquire(ctx, LeaseRequest{JobID: 1})
		if err == nil {
			h.m.Release(ctx, l, LeaseResult{Success: true})
		}
		acq <- err
	}()
	<-gl.entered
	closed := make(chan error, 1)
	go func() { closed <- h.m.Close() }()
	select {
	case err := <-closed:
		t.Fatalf("Close returned (%v) while a launch was in flight", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(gl.gate)
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("Close did not return")
	}
	// Close が戻った時点で、起動されたブラウザは停止済みでプロファイルも無い
	p := gl.last()
	if p == nil {
		t.Fatal("launcher was not called")
	}
	select {
	case <-p.done:
	default:
		t.Fatal("browser launched during Close is still running after Close returned")
	}
	if dirs := profileDirs(t, h.dataDir); len(dirs) != 0 {
		t.Fatalf("profile remains after Close: %v", dirs)
	}
	if err := <-acq; !errors.Is(err, ErrClosed) {
		t.Fatalf("acquire during close: %v", err)
	}
	if _, live, _ := gl.counts(); live != 0 {
		t.Fatalf("live instances after Close: %d", live)
	}
}

// Close は Release が始めた再起動のための停止の完了を待つ。
func TestCloseWaitsForInflightRecycleStop(t *testing.T) {
	cfg := testConfig(t)
	cfg.MaxReuseCount = 1
	h := newHarness(t, cfg, func(o *Options) { o.CloseTimeout = 1500 * time.Millisecond })
	ctx := ctxT(t, 15*time.Second)
	l, err := h.m.Acquire(ctx, LeaseRequest{JobID: 1})
	if err != nil {
		t.Fatal(err)
	}
	proc := h.fl.last()
	proc.fb.hangClose.Store(true) // Browser.close に応答しない → 停止に CloseTimeout かかる
	rel := make(chan error, 1)
	go func() { rel <- h.m.Release(ctx, l, LeaseResult{Success: true}) }()
	if !waitFor(t, 3*time.Second, func() bool { return h.m.Status().State == StateRecycling }) {
		t.Fatalf("recycle stop did not start: %+v", h.m.Status())
	}
	if err := h.m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-proc.done:
	default:
		t.Fatal("Close returned while the recycle stop was still in progress")
	}
	if dirs := profileDirs(t, h.dataDir); len(dirs) != 0 {
		t.Fatalf("profile remains after Close: %v", dirs)
	}
	if err := <-rel; err != nil {
		t.Fatalf("release: %v", err)
	}
}

// 監視（Tick）は期限切れの貸し出しの後始末（SettleSeconds の待ちを含む）で止まらない。
// Close は進行中の回収の完了を待つ。
func TestTickDoesNotBlockOnReapCleanup(t *testing.T) {
	cfg := testConfig(t)
	cfg.LeaseTimeoutSecond = 60
	cfg.Leak.SettleSeconds = 2
	h := newHarness(t, cfg, nil)
	ctx := ctxT(t, 15*time.Second)
	l, err := h.m.Acquire(ctx, LeaseRequest{JobID: 1})
	if err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(61 * time.Second)
	start := time.Now()
	h.m.Tick(ctx)
	if d := time.Since(start); d > time.Second {
		t.Fatalf("Tick blocked %s on lease cleanup (settle 2s)", d)
	}
	if !errors.Is(l.Err(), ErrLeaseExpired) {
		t.Fatalf("err = %v", l.Err())
	}
	// 回収中に Close しても、回収が終わってから戻る
	if err := h.m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-l.Done():
	default:
		t.Fatal("Close returned before the in-flight reap finished")
	}
	if !h.hasEvent("lease-released") {
		t.Fatal("reaped lease was not cleaned up")
	}
}

// Emergency を観測した Tick は、応答確認（ResponsiveTimeout）を待たずに緊急停止へ進む。
func TestEmergencyIsNotDelayedByUnresponsiveBrowser(t *testing.T) {
	h := newHarness(t, testConfig(t), func(o *Options) { o.ResponsiveTimeout = 3 * time.Second })
	ctx := ctxT(t, 15*time.Second)
	l, err := h.m.Acquire(ctx, LeaseRequest{JobID: 1})
	if err != nil {
		t.Fatal(err)
	}
	h.fl.last().fb.hang.Store(true) // Browser.getVersion に応答しない
	h.sampler.set(4500)
	start := time.Now()
	h.m.Tick(ctx)
	if d := time.Since(start); d > 2500*time.Millisecond {
		t.Fatalf("emergency stop delayed by %s (responsiveness check must be skipped)", d)
	}
	select {
	case <-l.Done():
	default:
		t.Fatal("lease not aborted by emergency")
	}
	if !errors.Is(l.Err(), ErrResourceExhausted) {
		t.Fatalf("err = %v", l.Err())
	}
}

// Browser.close に応答しないブラウザでも、強制停止までの待ちは CloseTimeout 1 回分。
func TestShutdownWaitsCloseTimeoutOnce(t *testing.T) {
	h := newHarness(t, testConfig(t), func(o *Options) { o.CloseTimeout = 1500 * time.Millisecond })
	ctx := ctxT(t, 15*time.Second)
	l, err := h.m.Acquire(ctx, LeaseRequest{JobID: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.m.Release(ctx, l, LeaseResult{Success: true}); err != nil {
		t.Fatal(err)
	}
	proc := h.fl.last()
	proc.fb.hangClose.Store(true)
	start := time.Now()
	res, err := h.m.StopIdleNow()
	d := time.Since(start)
	if err != nil || !res.Stopped || !res.Released {
		t.Fatalf("StopIdleNow: %+v %v", res, err)
	}
	if d >= 2600*time.Millisecond {
		t.Fatalf("stop took %s; Browser.close and exit wait must share one CloseTimeout (1.5s)", d)
	}
	if proc.terminate.Load() == 0 {
		t.Fatal("hung browser was not terminated")
	}
}

// ページ作成の途中（attach 後の Page.enable）で失敗したら、作りかけのページを閉じる。
// 残すと返却時にページのリークと誤判定され、不要な再起動になる。
func TestNewPageFailureClosesPartialPage(t *testing.T) {
	cfg := testConfig(t)
	cfg.MaxPagesPerContext = 3
	h := newHarness(t, cfg, nil)
	ctx := ctxT(t, 10*time.Second)
	l, err := h.m.Acquire(ctx, LeaseRequest{JobID: 1})
	if err != nil {
		t.Fatal(err)
	}
	fb := h.fl.last().fb
	countPages := func() int {
		fb.mu.Lock()
		defer fb.mu.Unlock()
		n := 0
		for _, t := range fb.targets {
			if t.ctx == l.ContextID {
				n++
			}
		}
		return n
	}
	fb.failEnable.Store(true)
	if _, err := l.NewPage(ctx); err == nil {
		t.Fatal("NewPage must fail when Page.enable fails")
	}
	fb.failEnable.Store(false)
	if n := countPages(); n != 1 {
		t.Fatalf("partially created page left open: %d page(s) in context", n)
	}
	// 応答しない attach: 期限で失敗し、作りかけのページは閉じる
	fb.hangAttach.Store(true)
	short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	_, err = l.NewPage(short)
	cancel()
	fb.hangAttach.Store(false)
	if err == nil {
		t.Fatal("NewPage must fail when attach does not respond")
	}
	if !waitFor(t, 2*time.Second, func() bool { return countPages() == 1 }) {
		t.Fatalf("page left open after attach timeout: %d", countPages())
	}
	// 上限の数え方も戻っている（2 ページ追加できる）
	for i := 0; i < 2; i++ {
		if _, err := l.NewPage(ctx); err != nil {
			t.Fatalf("NewPage %d after failures: %v", i, err)
		}
	}
	if err := h.m.Release(ctx, l, LeaseResult{Success: true}); err != nil {
		t.Fatalf("release reported a problem after a failed NewPage: %v", err)
	}
	if len(h.m.History()) != 1 || !h.m.History()[0].Running {
		t.Fatalf("instance must not be recycled: %+v", h.m.History())
	}
}

// 同一ドキュメント内の移動（loaderId が無い）は load イベントを待たずに戻る。
func TestNavigateSameDocumentDoesNotWaitForLoad(t *testing.T) {
	h := newHarness(t, testConfig(t), nil) // NavigateTimeout 3 秒
	ctx := ctxT(t, 10*time.Second)
	l, err := h.m.Acquire(ctx, LeaseRequest{JobID: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer h.m.Release(ctx, l, LeaseResult{Success: true})
	p := l.Pages()[0]
	start := time.Now()
	if err := l.Navigate(ctx, p, "http://127.0.0.1:1/x#same-doc"); err != nil {
		t.Fatalf("same-document navigation: %v", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("same-document navigation waited %s for a load event", d)
	}
}

// 1 つのダッシュの接頭辞・大文字・機能名の付加情報で禁止フラグや管理フラグをすり抜けられない。
// フラグ以外の追加引数も受け付けない。
func TestBuildArgsRejectsFlagBypasses(t *testing.T) {
	bad := []string{
		"-no-sandbox",
		"--No-Sandbox",
		"-remote-debugging-port=9222",
		"-user-data-dir=/tmp/somewhere-else",
		"-headless=old",
		"--disable-features=Foo,IsolateOrigins<Study",
		"--disable-features=site-per-process:param/x",
		"-disable-features=*SitePerProcess",
		"https://example.com/",
		"--",
	}
	for _, a := range bad {
		if _, err := BuildArgs(EngineChromium, true, "/tmp/p", []string{a}); err == nil {
			t.Errorf("BuildArgs accepted %q", a)
		}
	}
	if _, err := BuildArgs(EngineChromium, true, "/tmp/p", []string{"--disable-features=Translate", "--window-size=800,600"}); err != nil {
		t.Fatalf("harmless flags rejected: %v", err)
	}
}

// 別のエンジン名の明示指定で利用者の Google Chrome を指しても、AllowChrome が無ければ拒否する。
func TestOverrideCannotSelectUserChrome(t *testing.T) {
	home := t.TempDir()
	chrome := filepath.Join(home, "Applications", "Google Chrome.app", "Contents", "MacOS", "Google Chrome")
	mkExe(t, chrome) // 実行はしない
	link := filepath.Join(t.TempDir(), "chromium")
	if err := os.Symlink(chrome, link); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{chrome, link, strings.ToLower(chrome)} {
		_, err := ResolveExecutableWith(EngineChromium, true, ResolveOptions{Home: home, Overrides: map[string]string{EngineChromium: p}})
		if !errors.Is(err, ErrChromeNotAllowed) {
			// 小文字のパスは大文字と小文字を区別するファイルシステムでは存在しない（その場合は見つからないエラー）
			if p == strings.ToLower(chrome) && err != nil && strings.Contains(err.Error(), "not found") {
				continue
			}
			t.Errorf("override %s: expected ErrChromeNotAllowed, got %v", p, err)
		}
	}
	got, err := ResolveExecutableWith(EngineChromium, true, ResolveOptions{Home: home, AllowChrome: true, Overrides: map[string]string{EngineChromium: chrome}})
	if err != nil || got != chrome {
		t.Fatalf("with AllowChrome: %s %v", got, err)
	}
}

// 並行の Acquire の最中も、Manager が数える貸し出し（準備中・返却中を含む）が上限を超えない。
func TestConcurrentAcquireManagerCountsWithinLimits(t *testing.T) {
	cfg := testConfig(t)
	cfg.MaxConcurrentJobs = 2
	cfg.MaxContexts = 3
	cfg.MaxReuseCount = 1000
	h := newHarness(t, cfg, nil)
	ctx := ctxT(t, 30*time.Second)
	var violations atomic.Int32
	check := func() {
		st := h.m.Status()
		jobs := 0
		for _, li := range st.Leases {
			if li.Purpose == PurposeJob {
				jobs++
			}
		}
		if len(st.Leases) > cfg.MaxContexts || jobs > cfg.MaxConcurrentJobs || st.Instances > 1 {
			violations.Add(1)
		}
	}
	done := make(chan struct{})
	errs := make(chan error, 64)
	for g := 0; g < 5; g++ {
		go func(g int) {
			defer func() { done <- struct{}{} }()
			purpose := PurposeJob
			if g == 4 {
				purpose = PurposeMCP
			}
			for i := 0; i < 4; i++ {
				l, err := h.m.Acquire(ctx, LeaseRequest{JobID: int64(g*100 + i), Purpose: purpose})
				if err != nil {
					errs <- err
					return
				}
				check()
				time.Sleep(2 * time.Millisecond)
				check()
				if err := h.m.Release(ctx, l, LeaseResult{Success: true}); err != nil {
					errs <- err
				}
			}
		}(g)
	}
	for i := 0; i < 5; i++ {
		<-done
	}
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if n := violations.Load(); n != 0 {
		t.Fatalf("manager exceeded limits %d time(s)", n)
	}
	if launches, _, maxLive := h.fl.counts(); launches != 1 || maxLive != 1 {
		t.Fatalf("launches=%d maxLive=%d", launches, maxLive)
	}
}

// Status（表示用）には所有権トークンを載せない。永続化用の Ownership() には残る。
func TestStatusDoesNotExposeOwnerToken(t *testing.T) {
	h := newHarness(t, testConfig(t), nil)
	ctx := ctxT(t, 10*time.Second)
	l, err := h.m.Acquire(ctx, LeaseRequest{JobID: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer h.m.Release(ctx, l, LeaseResult{Success: true})
	st := h.m.Status()
	if st.Ownership == nil || st.Ownership.PID == 0 {
		t.Fatalf("status ownership missing: %+v", st.Ownership)
	}
	if st.Ownership.Token != "" {
		t.Fatalf("status exposes owner token %q", st.Ownership.Token)
	}
	if o, ok := h.m.Ownership(); !ok || o.Token == "" {
		t.Fatalf("Ownership() must keep the token for persistence: %+v", o)
	}
}
