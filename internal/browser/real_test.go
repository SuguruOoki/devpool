package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/cdp"
	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/procmgr"
)

// 実ブラウザ（chrome-headless-shell）を使うテスト。
//   - testing.Short() または実行ファイルが無い場合はスキップする。
//   - 同時に動かすブラウザは 1 つまで（t.Parallel を使わず、各テストの終わりに Manager.Close する）。
//   - ページは 127.0.0.1 の httptest サーバーが返す小さな HTML だけ。利用者の Chrome やプロファイルは使わない。

func realExecutable(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("real browser test skipped in -short mode")
	}
	exe, err := ResolveExecutable(EngineHeadlessShell, true, nil)
	if err != nil {
		t.Skipf("headless-shell not available: %v", err)
	}
	return exe
}

func realConfig(t *testing.T, exe string) config.BrowserConfig {
	t.Helper()
	c := config.Default().Browser
	c.Engine = EngineHeadlessShell
	c.Headless = true
	c.Executables = map[string]string{EngineHeadlessShell: exe}
	c.MaxConcurrentJobs = 2
	c.MaxContexts = 2
	c.Leak = config.LeakConfig{ConsecutiveIncreases: 100, PerJobGrowthMB: 100000, BaselineGrowthMB: 100000, PerMinuteGrowthMB: 100000, SettleSeconds: 0}
	c.Memory = config.BrowserMemory{TargetMB: 1500, WarningMB: 8000, RecycleMB: 9000, EmergencyMB: 10000, MonitorIntervalSeconds: 2}
	return c
}

func newRealManager(t *testing.T, cfg config.BrowserConfig, mod func(*Options)) (*Manager, string) {
	t.Helper()
	dataDir := filepath.Join(t.TempDir(), "browser")
	opts := Options{
		ManualMonitor: true, LaunchTimeout: 60 * time.Second, CloseTimeout: 5 * time.Second, TerminateGrace: 2 * time.Second,
		NavigateTimeout: 20 * time.Second, CleanupTimeout: 15 * time.Second, PollInterval: 20 * time.Millisecond,
		Env: []string{"HOME=" + t.TempDir()},
	}
	if mod != nil {
		mod(&opts)
	}
	m := NewManager(cfg, dataDir, filepath.Join(t.TempDir(), "artifacts"), opts)
	t.Cleanup(func() {
		owner, ok := m.Ownership()
		m.Close()
		if ok {
			if ms := procmgr.Members(owner); len(ms) != 0 {
				t.Errorf("owned browser processes remain after Close: %+v", ms)
			}
		}
	})
	return m, dataDir
}

func storageServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/set", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "sid", Value: "from-A", Path: "/"})
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><title>set</title><script>localStorage.setItem('k','v-from-A');sessionStorage.setItem('s','1');console.log('stored');</script><p>set</p>`)
	})
	mux.HandleFunc("/check", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><title>check</title><p>check</p>`)
	})
	srv := httptest.NewServer(mux) // 127.0.0.1 のみ
	t.Cleanup(srv.Close)
	if !strings.HasPrefix(srv.URL, "http://127.0.0.1:") {
		t.Fatalf("test server not on loopback: %s", srv.URL)
	}
	return srv
}

type storageState struct {
	Cookie string  `json:"cookie"`
	LS     *string `json:"ls"`
}

func readStorage(t *testing.T, ctx context.Context, l *Lease, p Page) storageState {
	t.Helper()
	v, err := l.Evaluate(ctx, p, `JSON.stringify({cookie: document.cookie, ls: localStorage.getItem('k')})`)
	if err != nil {
		t.Fatal(err)
	}
	var s string
	if err := json.Unmarshal(v, &s); err != nil {
		t.Fatalf("evaluate result %s: %v", v, err)
	}
	var st storageState
	if err := json.Unmarshal([]byte(s), &st); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestRealBrowserContextIsolationAndPageLeak(t *testing.T) {
	exe := realExecutable(t)
	srv := storageServer(t)
	m, dataDir := newRealManager(t, realConfig(t, exe), nil)
	ctx := ctxT(t, 90*time.Second)

	// 順番に: A が書いた Cookie / localStorage は B から見えない
	a, err := m.Acquire(ctx, LeaseRequest{JobID: 1, Worktree: "/tmp/wt-a"})
	if err != nil {
		t.Fatal(err)
	}
	pa := a.Pages()[0]
	if err := a.Navigate(ctx, pa, srv.URL+"/set"); err != nil {
		t.Fatal(err)
	}
	if st := readStorage(t, ctx, a, pa); !strings.Contains(st.Cookie, "sid=from-A") || st.LS == nil || *st.LS != "v-from-A" {
		t.Fatalf("context A did not store state: %+v", st)
	}
	found := false
	for _, e := range a.ConsoleLog() {
		if strings.Contains(e.Text, "stored") {
			found = true
		}
	}
	if !found {
		t.Errorf("console log missing: %+v", a.ConsoleLog())
	}
	if err := m.Release(ctx, a, LeaseResult{Success: true}); err != nil {
		t.Fatal(err)
	}
	b, err := m.Acquire(ctx, LeaseRequest{JobID: 2})
	if err != nil {
		t.Fatal(err)
	}
	pb := b.Pages()[0]
	if err := b.Navigate(ctx, pb, srv.URL+"/check"); err != nil {
		t.Fatal(err)
	}
	if st := readStorage(t, ctx, b, pb); st.Cookie != "" || st.LS != nil {
		t.Fatalf("context B sees state from A: %+v", st)
	}
	if err := m.Release(ctx, b, LeaseResult{Success: true}); err != nil {
		t.Fatal(err)
	}

	// 同時に（MaxContexts=2）: 2 つのコンテキストが同時に存在しても分離されている
	var wg sync.WaitGroup
	leases := make([]*Lease, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			leases[i], errs[i] = m.Acquire(ctx, LeaseRequest{JobID: int64(10 + i)})
		}(i)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if st := m.Status(); st.Contexts != 2 || st.Instances != 1 {
		t.Fatalf("status with two leases: %+v", st)
	}
	a2, b2 := leases[0], leases[1]
	if err := a2.Navigate(ctx, a2.Pages()[0], srv.URL+"/set"); err != nil {
		t.Fatal(err)
	}
	if err := b2.Navigate(ctx, b2.Pages()[0], srv.URL+"/check"); err != nil {
		t.Fatal(err)
	}
	if st := readStorage(t, ctx, b2, b2.Pages()[0]); st.Cookie != "" || st.LS != nil {
		t.Fatalf("concurrent context B sees state from A: %+v", st)
	}
	if err := a2.Navigate(ctx, a2.Pages()[0], srv.URL+"/check"); err != nil {
		t.Fatal(err)
	}
	if st := readStorage(t, ctx, a2, a2.Pages()[0]); !strings.Contains(st.Cookie, "sid=from-A") || st.LS == nil {
		t.Fatalf("context A lost its own state: %+v", st)
	}
	for _, l := range leases {
		if err := m.Release(ctx, l, LeaseResult{Success: true}); err != nil {
			t.Fatal(err)
		}
	}
	if h := m.History(); len(h) != 1 {
		t.Fatalf("unexpected recycle during isolation checks: %+v", h)
	}

	// ページのリーク: 生の CDP でコンテキストにページを足し、閉じずに返却する
	c, err := m.Acquire(ctx, LeaseRequest{JobID: 20})
	if err != nil {
		t.Fatal(err)
	}
	owner, _ := m.Ownership()
	rawID := cdp.RawIDBase + 1
	got := make(chan string, 1)
	unsub := c.Conn().OnRaw(func(b []byte) {
		if strings.Contains(string(b), fmt.Sprintf(`"id":%d`, rawID)) {
			select {
			case got <- string(b):
			default:
			}
		}
	})
	msg, _ := json.Marshal(map[string]any{"id": rawID, "method": "Target.createTarget", "params": map[string]any{"url": "about:blank", "browserContextId": c.ContextID}})
	if err := c.Conn().SendRaw(msg); err != nil {
		t.Fatal(err)
	}
	select {
	case resp := <-got:
		if !strings.Contains(resp, "targetId") {
			t.Fatalf("raw createTarget failed: %s", resp)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("raw response not received")
	}
	unsub()
	err = m.Release(ctx, c, LeaseResult{Success: true})
	if err == nil || !strings.Contains(err.Error(), "page leak") {
		t.Fatalf("expected page leak to be detected, got %v", err)
	}
	h := m.History()
	if len(h) != 1 || !strings.Contains(h[0].StopReason, "page leak") || !h[0].Released {
		t.Fatalf("instance not recycled after page leak: %+v", h)
	}
	if !waitFor(t, 5*time.Second, func() bool { return len(procmgr.Members(owner)) == 0 }) {
		t.Fatalf("owned processes remain after recycle: %+v", procmgr.Members(owner))
	}
	if dirs := profileDirs(t, dataDir); len(dirs) != 0 {
		t.Fatalf("profile not removed after recycle: %v", dirs)
	}
}

func TestRealBrowserRendererCrashRecovery(t *testing.T) {
	exe := realExecutable(t)
	srv := storageServer(t)
	m, _ := newRealManager(t, realConfig(t, exe), nil)
	ctx := ctxT(t, 90*time.Second)
	l, err := m.Acquire(ctx, LeaseRequest{JobID: 1})
	if err != nil {
		t.Fatal(err)
	}
	p := l.Pages()[0]
	if err := l.Navigate(ctx, p, srv.URL+"/check"); err != nil {
		t.Fatal(err)
	}
	crashed := func() bool {
		for _, e := range m.Events() {
			if e.Kind == "renderer-crash" {
				return true
			}
		}
		return false
	}
	// Page.crash は renderer 内で処理されるため応答は返らない。短い期限で打ち切る。
	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	_, _ = l.Conn().Call(cctx, "Page.crash", nil, p.SessionID)
	cancel()
	if waitFor(t, 10*time.Second, crashed) {
		t.Log("renderer crash detected after Page.crash")
	} else {
		// 予備: chrome://crash への移動
		_ = l.Navigate(ctx, p, "chrome://crash")
		if !waitFor(t, 10*time.Second, crashed) {
			t.Fatalf("renderer crash not detected; events=%+v", m.Events())
		}
		t.Log("renderer crash detected after navigating to chrome://crash")
	}
	for _, e := range m.Events() {
		if e.Kind == "renderer-crash" {
			t.Logf("event: %s", e.Message)
		}
	}
	if st := m.Status(); st.State != StateRecycling {
		t.Fatalf("state after renderer crash = %s", st.State)
	}
	_ = m.Release(ctx, l, LeaseResult{Success: false})
	if h := m.History(); len(h) != 1 || !strings.Contains(h[0].StopReason, "renderer crash") {
		t.Fatalf("history: %+v", h)
	}
	l2, err := m.Acquire(ctx, LeaseRequest{JobID: 2})
	if err != nil {
		t.Fatal(err)
	}
	p2 := l2.Pages()[0]
	if err := l2.Navigate(ctx, p2, srv.URL+"/check"); err != nil {
		t.Fatal(err)
	}
	v, err := l2.Evaluate(ctx, p2, "1+1")
	if err != nil || string(v) != "2" {
		t.Fatalf("evaluate after recovery: %s %v", v, err)
	}
	if err := m.Release(ctx, l2, LeaseResult{Success: true}); err != nil {
		t.Fatal(err)
	}
}

func TestRealBrowserSamplingIdleStopAndClose(t *testing.T) {
	exe := realExecutable(t)
	srv := storageServer(t)
	clock := newFakeClock()
	cfg := realConfig(t, exe)
	cfg.IdleTimeoutSeconds = 60
	m, dataDir := newRealManager(t, cfg, func(o *Options) { o.Clock = clock.Now })
	ctx := ctxT(t, 90*time.Second)
	l, err := m.Acquire(ctx, LeaseRequest{JobID: 1})
	if err != nil {
		t.Fatal(err)
	}
	p := l.Pages()[0]
	if err := l.Navigate(ctx, p, srv.URL+"/check"); err != nil {
		t.Fatal(err)
	}
	// 同一ドキュメント内の移動（# の変更）は load イベントが来ないが、待たずに戻る
	start := time.Now()
	if err := l.Navigate(ctx, p, srv.URL+"/check#frag"); err != nil {
		t.Fatalf("same-document navigation: %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("same-document navigation took %s", d)
	}
	if v, err := l.Evaluate(ctx, p, "location.hash"); err != nil || string(v) != `"#frag"` {
		t.Fatalf("hash after same-document navigation: %s %v", v, err)
	}
	m.Tick(ctx)
	st := m.Status()
	byType := map[string]float64{}
	for _, ps := range st.Processes {
		if ps.FootprintMB > 0 {
			byType[ps.Type] += ps.FootprintMB
		}
	}
	t.Logf("browser memory %.0fMB by type: %v (%d processes)", st.MemoryMB, byType, len(st.Processes))
	if byType["browser"] < 10 || byType["renderer"] < 5 {
		t.Fatalf("implausible per-type breakdown: %v", byType)
	}
	if st.MemoryMB < 20 || st.MemoryMB > 4000 {
		t.Fatalf("implausible total: %.0fMB", st.MemoryMB)
	}
	ms, err := l.Metrics(ctx)
	if err != nil || len(ms) != 1 || ms[0].JSHeapUsedSize <= 0 || ms[0].Nodes <= 0 || ms[0].Documents <= 0 {
		t.Fatalf("metrics: %+v %v", ms, err)
	}
	t.Logf("page metrics: %+v", ms[0])
	shot := filepath.Join(t.TempDir(), "page.png")
	if err := l.Screenshot(ctx, p, shot); err != nil {
		t.Fatal(err)
	}
	if err := m.Release(ctx, l, LeaseResult{Success: true}); err != nil {
		t.Fatal(err)
	}
	owner, ok := m.Ownership()
	if !ok {
		t.Fatal("no instance")
	}
	clock.Advance(61 * time.Second)
	m.Tick(ctx)
	if st := m.Status(); st.Instances != 0 || st.State != StateStopped {
		t.Fatalf("idle browser not stopped: %+v", st)
	}
	if !waitFor(t, 5*time.Second, func() bool { return len(procmgr.Members(owner)) == 0 }) {
		t.Fatalf("owned processes remain after idle stop: %+v", procmgr.Members(owner))
	}
	if dirs := profileDirs(t, dataDir); len(dirs) != 0 {
		t.Fatalf("profile not removed after idle stop: %v", dirs)
	}
	h := m.History()
	if len(h) != 1 || !h[0].Released || !strings.Contains(h[0].StopReason, "idle") {
		t.Fatalf("history: %+v", h)
	}

	// 再び貸し出すと新しいインスタンスが起動し、Close でプロセスグループごと停止する
	l2, err := m.Acquire(ctx, LeaseRequest{JobID: 2})
	if err != nil {
		t.Fatal(err)
	}
	owner2, _ := m.Ownership()
	if owner2.PID == owner.PID {
		t.Fatal("expected a new browser instance")
	}
	_ = l2
	m.Close()
	if !waitFor(t, 5*time.Second, func() bool { return len(procmgr.Members(owner2)) == 0 }) {
		t.Fatalf("owned processes remain after Close: %+v", procmgr.Members(owner2))
	}
	if dirs := profileDirs(t, dataDir); len(dirs) != 0 {
		t.Fatalf("profile not removed after Close: %v", dirs)
	}
}
