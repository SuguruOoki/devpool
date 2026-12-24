package browser

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/cdp"
	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/core"
)

// TestMain は、このテストバイナリが偽の Chrome（--remote-debugging-pipe）や偽の子プロセスとして
// 再実行された場合にその役を演じる。通常のテスト実行ではそのまま m.Run する。
func TestMain(m *testing.M) {
	switch {
	case os.Getenv("DEVPOOL_FAKE_CHILD") == "1":
		runFakeChild()
		return
	case os.Getenv("DEVPOOL_FAKE_CHROME") == "1":
		runReexecFakeChrome()
		return
	}
	os.Exit(m.Run())
}

// runFakeChild は renderer を模した子プロセス。親が居なくなったら終了する（取り残し防止）。
func runFakeChild() {
	ppid := os.Getppid()
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		if os.Getppid() != ppid {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// runReexecFakeChrome は fd 3 / fd 4 で CDP を話す偽の Chrome。
func runReexecFakeChrome() {
	if p := os.Getenv("DEVPOOL_FAKE_CHROME_ARGS"); p != "" {
		_ = os.WriteFile(p, []byte(strings.Join(os.Args[1:], "\n")), 0o600)
	}
	// 子プロセスに CDP のパイプを引き継がせない
	syscall.CloseOnExec(3)
	syscall.CloseOnExec(4)
	if os.Getenv("DEVPOOL_FAKE_CHROME_CHILD") == "1" {
		// 子孫プロセス（renderer 相当）を 1 つ持つ。所有権トークンとプロセスグループを引き継ぐ。
		c := exec.Command(os.Args[0], "--type=renderer", "--fake-child")
		c.Env = append(os.Environ(), "DEVPOOL_FAKE_CHILD=1")
		_ = c.Start()
	}
	in := os.NewFile(3, "cdp-in")
	out := os.NewFile(4, "cdp-out")
	if in == nil || out == nil {
		os.Exit(2)
	}
	fb := newFakeBrowser(out)
	fb.onClose = func() { os.Exit(0) }
	fb.ignoreClose = os.Getenv("DEVPOOL_FAKE_CHROME_IGNORE_CLOSE") == "1"
	fb.serve(in)
	os.Exit(0)
}

type fakeTarget struct {
	id      string
	ctx     string
	url     string
	opener  string
	session string
}

// fakeBrowser は Chrome の CDP を最小限に模す。
type fakeBrowser struct {
	wmu sync.Mutex
	out io.Writer

	mu          sync.Mutex
	nextID      int
	contexts    map[string]bool
	targets     map[string]*fakeTarget
	sessions    map[string]string
	downloads   map[string]string
	calls       map[string]int
	leakDispose bool // true なら disposeBrowserContext でターゲットを消さない（コンテキストのリークを模す）
	hang        atomic.Bool
	ignoreClose bool        // true なら Browser.close に応答しても終了しない（強制停止の経路を試す）
	exitEarly   bool        // true なら Target.setDiscoverTargets に応答した直後に終了する（起動直後の異常終了を模す）
	failEnable  atomic.Bool // true なら Page.enable を失敗させる（ページ作成の途中での失敗を模す）
	hangAttach  atomic.Bool // true なら Target.attachToTarget に応答しない（応答しないブラウザを模す）
	hangClose   atomic.Bool // true なら Browser.close に応答せず終了もしない
	onClose     func()
}

func newFakeBrowser(out io.Writer) *fakeBrowser {
	fb := &fakeBrowser{
		out: out, contexts: map[string]bool{}, targets: map[string]*fakeTarget{},
		sessions: map[string]string{}, downloads: map[string]string{}, calls: map[string]int{},
	}
	fb.targets["T0"] = &fakeTarget{id: "T0", url: "about:blank"}
	return fb
}

func (fb *fakeBrowser) send(v any) {
	b, _ := json.Marshal(v)
	fb.wmu.Lock()
	defer fb.wmu.Unlock()
	_, _ = fb.out.Write(append(b, 0))
}

func (fb *fakeBrowser) callCount(method string) int {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	return fb.calls[method]
}

func (fb *fakeBrowser) serve(r io.Reader) {
	br := bufio.NewReader(r)
	for {
		b, err := br.ReadBytes(0)
		if err != nil {
			return
		}
		var msg struct {
			ID        int64           `json:"id"`
			Method    string          `json:"method"`
			Params    json.RawMessage `json:"params"`
			SessionID string          `json:"sessionId"`
		}
		if json.Unmarshal(b[:len(b)-1], &msg) != nil {
			continue
		}
		if fb.handle(msg.ID, msg.Method, msg.Params, msg.SessionID) {
			return
		}
	}
}

func (fb *fakeBrowser) reply(id int64, session string, result any) {
	m := map[string]any{"id": id, "result": result}
	if session != "" {
		m["sessionId"] = session
	}
	fb.send(m)
}

func (fb *fakeBrowser) fail(id int64, session string, code int, msg string) {
	m := map[string]any{"id": id, "error": map[string]any{"code": code, "message": msg}}
	if session != "" {
		m["sessionId"] = session
	}
	fb.send(m)
}

func (fb *fakeBrowser) info(t *fakeTarget) map[string]any {
	m := map[string]any{"targetId": t.id, "type": "page", "url": t.url, "attached": t.session != "", "browserContextId": t.ctx}
	if t.opener != "" {
		m["openerId"] = t.opener
	}
	return m
}

// handle は 1 メッセージを処理する。true を返すと終了する。
func (fb *fakeBrowser) handle(id int64, method string, raw json.RawMessage, session string) bool {
	var p map[string]any
	_ = json.Unmarshal(raw, &p)
	str := func(k string) string { s, _ := p[k].(string); return s }
	fb.mu.Lock()
	fb.calls[method]++
	fb.mu.Unlock()
	switch method {
	case "Browser.getVersion":
		if fb.hang.Load() {
			return false
		}
		fb.reply(id, session, map[string]any{"product": "FakeChrome/1.0", "protocolVersion": "1.3"})
	case "Target.setDiscoverTargets":
		fb.reply(id, session, map[string]any{})
		if fb.exitEarly {
			if fb.onClose != nil {
				fb.onClose()
			}
			return true
		}
	case "Page.enable", "Runtime.enable", "Performance.enable", "Inspector.enable", "Network.enable":
		if method == "Page.enable" && fb.failEnable.Load() {
			fb.fail(id, session, -32000, "Page.enable failed (fake)")
			return false
		}
		fb.reply(id, session, map[string]any{})
	case "Target.createBrowserContext":
		fb.mu.Lock()
		fb.nextID++
		cid := fmt.Sprintf("CTX%d", fb.nextID)
		fb.contexts[cid] = true
		fb.mu.Unlock()
		fb.reply(id, session, map[string]any{"browserContextId": cid})
	case "Target.disposeBrowserContext":
		cid := str("browserContextId")
		fb.mu.Lock()
		if !fb.contexts[cid] {
			fb.mu.Unlock()
			fb.fail(id, session, -32602, "Failed to find context with id "+cid)
			return false
		}
		delete(fb.contexts, cid)
		var destroyed []string
		if !fb.leakDispose {
			for tid, t := range fb.targets {
				if t.ctx == cid {
					delete(fb.targets, tid)
					delete(fb.sessions, t.session)
					destroyed = append(destroyed, tid)
				}
			}
		}
		fb.mu.Unlock()
		for _, tid := range destroyed {
			fb.send(map[string]any{"method": "Target.targetDestroyed", "params": map[string]any{"targetId": tid}})
		}
		fb.reply(id, session, map[string]any{})
	case "Target.getBrowserContexts":
		fb.mu.Lock()
		ids := []string{}
		for c := range fb.contexts {
			ids = append(ids, c)
		}
		fb.mu.Unlock()
		fb.reply(id, session, map[string]any{"browserContextIds": ids})
	case "Target.createTarget":
		cid := str("browserContextId")
		fb.mu.Lock()
		if cid != "" && !fb.contexts[cid] {
			fb.mu.Unlock()
			fb.fail(id, session, -32602, "Failed to find browser context with id "+cid)
			return false
		}
		fb.nextID++
		t := &fakeTarget{id: fmt.Sprintf("T%d", fb.nextID), ctx: cid, url: str("url")}
		fb.targets[t.id] = t
		info := fb.info(t)
		fb.mu.Unlock()
		fb.send(map[string]any{"method": "Target.targetCreated", "params": map[string]any{"targetInfo": info}})
		fb.reply(id, session, map[string]any{"targetId": t.id})
	case "Target.attachToTarget":
		if fb.hangAttach.Load() {
			return false
		}
		fb.mu.Lock()
		t := fb.targets[str("targetId")]
		if t == nil {
			fb.mu.Unlock()
			fb.fail(id, session, -32602, "No target with given id found")
			return false
		}
		fb.nextID++
		t.session = fmt.Sprintf("S%d", fb.nextID)
		fb.sessions[t.session] = t.id
		sid := t.session
		fb.mu.Unlock()
		fb.reply(id, session, map[string]any{"sessionId": sid})
	case "Target.closeTarget":
		tid := str("targetId")
		fb.mu.Lock()
		t := fb.targets[tid]
		if t == nil {
			fb.mu.Unlock()
			fb.fail(id, session, -32602, "No target with given id found")
			return false
		}
		delete(fb.targets, tid)
		delete(fb.sessions, t.session)
		fb.mu.Unlock()
		fb.send(map[string]any{"method": "Target.targetDestroyed", "params": map[string]any{"targetId": tid}})
		fb.reply(id, session, map[string]any{"success": true})
	case "Target.getTargets":
		fb.mu.Lock()
		infos := []any{}
		for _, t := range fb.targets {
			infos = append(infos, fb.info(t))
		}
		fb.mu.Unlock()
		fb.reply(id, session, map[string]any{"targetInfos": infos})
	case "Browser.setDownloadBehavior":
		fb.mu.Lock()
		fb.downloads[str("browserContextId")] = str("behavior")
		fb.mu.Unlock()
		fb.reply(id, session, map[string]any{})
	case "Browser.close":
		if fb.hangClose.Load() {
			return false
		}
		fb.reply(id, session, map[string]any{})
		if fb.ignoreClose {
			return false
		}
		if fb.onClose != nil {
			fb.onClose()
		}
		return true
	case "Page.navigate":
		url := str("url")
		fb.mu.Lock()
		tid := fb.sessions[session]
		if t := fb.targets[tid]; t != nil {
			t.url = url
		}
		fb.mu.Unlock()
		if strings.HasPrefix(url, "#") || strings.Contains(url, "#same-doc") {
			// 同一ドキュメント内の移動: loaderId を省き、load イベントも送らない（Chrome と同じ）
			fb.reply(id, session, map[string]any{"frameId": "F-" + tid})
			return false
		}
		fb.reply(id, session, map[string]any{"frameId": "F-" + tid, "loaderId": "L1"})
		if url == "fake://crash" {
			fb.send(map[string]any{"method": "Target.targetCrashed", "params": map[string]any{"targetId": tid, "status": "crashed", "errorCode": 11}})
			return false
		}
		if url == "fake://popup" {
			fb.mu.Lock()
			t := fb.targets[tid]
			fb.nextID++
			pop := &fakeTarget{id: fmt.Sprintf("T%d", fb.nextID), ctx: t.ctx, url: "about:blank", opener: tid}
			fb.targets[pop.id] = pop
			info := fb.info(pop)
			fb.mu.Unlock()
			fb.send(map[string]any{"method": "Target.targetCreated", "params": map[string]any{"targetInfo": info}})
		}
		fb.send(map[string]any{"method": "Runtime.consoleAPICalled", "sessionId": session, "params": map[string]any{"type": "log", "args": []any{map[string]any{"type": "string", "value": "loaded " + url}}}})
		fb.send(map[string]any{"method": "Page.loadEventFired", "sessionId": session, "params": map[string]any{"timestamp": 1.0}})
	case "Runtime.evaluate":
		expr := str("expression")
		if strings.Contains(expr, "throw") {
			fb.reply(id, session, map[string]any{"result": map[string]any{"type": "object"}, "exceptionDetails": map[string]any{"text": "Uncaught", "exception": map[string]any{"description": "Error: boom"}}})
			return false
		}
		fb.reply(id, session, map[string]any{"result": map[string]any{"type": "number", "value": 42}})
	case "Performance.getMetrics":
		fb.reply(id, session, map[string]any{"metrics": []any{
			map[string]any{"name": "JSHeapUsedSize", "value": 1048576}, map[string]any{"name": "JSHeapTotalSize", "value": 2097152},
			map[string]any{"name": "Nodes", "value": 10}, map[string]any{"name": "JSEventListeners", "value": 3},
			map[string]any{"name": "Documents", "value": 1}, map[string]any{"name": "Frames", "value": 1},
		}})
	case "Memory.getDOMCounters":
		fb.reply(id, session, map[string]any{"documents": 1, "nodes": 10, "jsEventListeners": 3})
	case "Page.captureScreenshot":
		fb.reply(id, session, map[string]any{"data": base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\nfake"))})
	default:
		fb.fail(id, session, -32601, "'"+method+"' wasn't found")
	}
	return false
}

// ---- 同一プロセス内の偽プロセス ----

type fakeProc struct {
	pid       int
	conn      *cdp.Conn
	fb        *fakeBrowser
	done      chan struct{}
	once      sync.Once
	toFake    *io.PipeWriter
	fromFake  *io.PipeWriter
	stopped   atomic.Bool
	terminate atomic.Int32
	owner     core.Ownership
}

func (p *fakeProc) PID() int                  { return p.pid }
func (p *fakeProc) Ownership() core.Ownership { return p.owner }
func (p *fakeProc) Conn() *cdp.Conn           { return p.conn }
func (p *fakeProc) Done() <-chan struct{}     { return p.done }
func (p *fakeProc) Members() []int {
	if p.stopped.Load() {
		return nil
	}
	return []int{p.pid}
}
func (p *fakeProc) Terminate(time.Duration) []int {
	p.terminate.Add(1)
	p.exit()
	return nil
}

// exit はプロセスの終了を模す（パイプを閉じる）。
func (p *fakeProc) exit() {
	p.once.Do(func() {
		p.stopped.Store(true)
		p.fromFake.Close()
		p.toFake.Close()
		close(p.done)
	})
}

// fakeLauncher は同一プロセス内の偽ブラウザを起動する。起動数と同時に生きている数を数える。
type fakeLauncher struct {
	mu       sync.Mutex
	procs    []*fakeProc
	launches int
	live     int
	maxLive  int
	setup    func(fb *fakeBrowser)
	specs    []LaunchSpec
}

func (fl *fakeLauncher) Launch(ctx context.Context, spec LaunchSpec) (Process, error) {
	r1, w1 := io.Pipe() // manager → fake
	r2, w2 := io.Pipe() // fake → manager
	fb := newFakeBrowser(w2)
	if fl.setup != nil {
		fl.setup(fb)
	}
	fl.mu.Lock()
	fl.launches++
	fl.live++
	if fl.live > fl.maxLive {
		fl.maxLive = fl.live
	}
	pid := 900000 + fl.launches
	fl.specs = append(fl.specs, spec)
	fl.mu.Unlock()
	p := &fakeProc{pid: pid, fb: fb, done: make(chan struct{}), toFake: w1, fromFake: w2,
		owner: core.Ownership{PID: pid, PGID: pid, Token: "fake", Role: RoleBrowser, StartTime: time.Now()}}
	fb.onClose = func() { go p.exit() }
	p.conn = cdp.NewPipeConn(w1, r2)
	go func() {
		<-p.done
		fl.mu.Lock()
		fl.live--
		fl.mu.Unlock()
	}()
	go fb.serve(r1)
	fl.mu.Lock()
	fl.procs = append(fl.procs, p)
	fl.mu.Unlock()
	return p, nil
}

func (fl *fakeLauncher) last() *fakeProc {
	fl.mu.Lock()
	defer fl.mu.Unlock()
	if len(fl.procs) == 0 {
		return nil
	}
	return fl.procs[len(fl.procs)-1]
}

func (fl *fakeLauncher) counts() (launches, live, maxLive int) {
	fl.mu.Lock()
	defer fl.mu.Unlock()
	return fl.launches, fl.live, fl.maxLive
}

// fakeClock は手で進める時計。
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)} }
func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// fakeSampler は設定した合計メモリを本体・renderer・GPU に配分して返す。
type fakeSampler struct {
	mb    atomic.Int64
	extra []ProcessSample // 追加で子孫として報告するプロセス
	mu    sync.Mutex
}

func (s *fakeSampler) set(mb int64) { s.mb.Store(mb) }
func (s *fakeSampler) sample(root int) ([]ProcessSample, error) {
	total := float64(s.mb.Load())
	out := []ProcessSample{
		{PID: root, Type: "browser", FootprintMB: total * 0.3, CPUPercent: 1},
		{PID: root + 100000, PPID: root, Type: "renderer", FootprintMB: total * 0.5, CPUPercent: 2},
		{PID: root + 200000, PPID: root, Type: "gpu-process", FootprintMB: total * 0.2, CPUPercent: 0},
	}
	s.mu.Lock()
	out = append(out, s.extra...)
	s.mu.Unlock()
	return out, nil
}

// testExe は ResolveExecutable が受け付ける実行可能なダミーファイルを作る（起動はしない）。
func testExe(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fake-browser")
	if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

// testConfig はテスト用の設定（待ち時間を短くする）。
func testConfig(t *testing.T) config.BrowserConfig {
	t.Helper()
	c := config.Default().Browser
	exe := testExe(t)
	c.Executables = map[string]string{EngineChromium: exe, EngineHeadlessShell: exe, EngineChromeBeta: exe}
	c.Leak.SettleSeconds = 0
	c.CooldownSeconds = 30
	c.Memory = config.BrowserMemory{TargetMB: 100, WarningMB: 2000, RecycleMB: 3000, EmergencyMB: 4000, MonitorIntervalSeconds: 2}
	return c
}

type harness struct {
	m       *Manager
	fl      *fakeLauncher
	clock   *fakeClock
	sampler *fakeSampler
	dataDir string
	artDir  string
}

func newHarness(t *testing.T, cfg config.BrowserConfig, mod func(*Options)) *harness {
	t.Helper()
	h := &harness{fl: &fakeLauncher{}, clock: newFakeClock(), sampler: &fakeSampler{}, dataDir: filepath.Join(t.TempDir(), "browser"), artDir: filepath.Join(t.TempDir(), "artifacts")}
	h.sampler.set(500)
	opts := Options{
		Clock: h.clock.Now, Sampler: h.sampler.sample, Launcher: h.fl, ManualMonitor: true,
		CloseTimeout: time.Second, TerminateGrace: 500 * time.Millisecond, ResponsiveTimeout: time.Second,
		NavigateTimeout: 3 * time.Second, CleanupTimeout: 3 * time.Second, PollInterval: 20 * time.Millisecond,
	}
	if mod != nil {
		mod(&opts)
	}
	h.m = NewManager(cfg, h.dataDir, h.artDir, opts)
	t.Cleanup(func() { h.m.Close() })
	return h
}

func (h *harness) hasEvent(kind string) bool {
	for _, e := range h.m.Events() {
		if e.Kind == kind {
			return true
		}
	}
	return false
}

func (h *harness) eventMessages(kind string) []string {
	var out []string
	for _, e := range h.m.Events() {
		if e.Kind == kind {
			out = append(out, e.Message)
		}
	}
	return out
}

func ctxT(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

// profileDirs は dataDir 直下の profile-* を返す。
func profileDirs(t *testing.T, dataDir string) []string {
	t.Helper()
	entries, _ := os.ReadDir(dataDir)
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), profilePrefix) {
			out = append(out, e.Name())
		}
	}
	return out
}
