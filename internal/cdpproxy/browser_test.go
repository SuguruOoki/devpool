package cdpproxy

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// --- テスト専用のパイプ起動器（daemon の管理ブラウザ接続の代わり） ---

// findHeadlessShell は Playwright のキャッシュから番号の最も大きい chrome-headless-shell を探す。
// DEVPOOL_TEST_CHROME で明示もできる。
func findHeadlessShell() string {
	if p := os.Getenv("DEVPOOL_TEST_CHROME"); p != "" {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	dirs, _ := filepath.Glob(filepath.Join(home, "Library", "Caches", "ms-playwright", "chromium_headless_shell-*"))
	type cand struct {
		n    int
		path string
	}
	var cs []cand
	for _, d := range dirs {
		n, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(d), "chromium_headless_shell-"))
		if err != nil {
			continue
		}
		for _, sub := range []string{"chrome-headless-shell-mac-arm64", "chrome-headless-shell-mac-x64"} {
			p := filepath.Join(d, sub, "chrome-headless-shell")
			if _, err := os.Stat(p); err == nil {
				cs = append(cs, cand{n, p})
			}
		}
	}
	if len(cs) == 0 {
		return ""
	}
	sort.Slice(cs, func(i, j int) bool { return cs[i].n > cs[j].n })
	return cs[0].path
}

// pipeBrowser は --remote-debugging-pipe で起動した headless shell。Upstream を実装する。
type pipeBrowser struct {
	cmd    *exec.Cmd
	w      *os.File // Chrome の fd3（Chrome が読む）
	r      *os.File // Chrome の fd4（Chrome が書く）
	wmu    sync.Mutex
	smu    sync.Mutex
	subs   map[int]func([]byte)
	nsub   int
	done   chan struct{}
	stderr *cappedBuffer

	// daemon 自身のコマンド（id は 1<<30 未満）。
	cmu     sync.Mutex
	nextID  int64
	waiters map[int64]chan upMsg
}

type cappedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.buf.Len() < 64<<10 {
		c.buf.Write(p)
	}
	return len(p), nil
}

func (c *cappedBuffer) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func launchPipeBrowser(t *testing.T) *pipeBrowser {
	t.Helper()
	if testing.Short() {
		t.Skip("real browser test skipped in -short mode")
	}
	bin := findHeadlessShell()
	if bin == "" {
		t.Skip("chrome-headless-shell not found")
	}
	r1, w1, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	r2, w2, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	args := []string{
		"--remote-debugging-pipe",
		"--user-data-dir=" + filepath.Join(tmp, "profile"),
		"--headless",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-background-networking",
		"--disable-component-update",
		"--disable-default-apps",
		"--disable-extensions",
		"--disable-sync",
		"--disable-breakpad",
		"--disable-crash-reporter",
		"--disable-domain-reliability",
		"--metrics-recording-only",
		"--password-store=basic",
		"--use-mock-keychain",
		"--mute-audio",
		// ループバック以外への通信は存在しないプロキシに向けて失敗させる（ループバックは既定で直通）。
		"--proxy-server=http://127.0.0.1:9",
		"--disable-features=Translate,OptimizationHints,MediaRouter,AutofillServerCommunication",
		"about:blank",
	}
	cmd := exec.Command(bin, args...)
	cmd.ExtraFiles = []*os.File{r1, w2}
	cmd.Env = append(os.Environ(), "HOME="+tmp)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	pb := &pipeBrowser{cmd: cmd, w: w1, r: r2, subs: map[int]func([]byte){}, done: make(chan struct{}),
		stderr: &cappedBuffer{}, waiters: map[int64]chan upMsg{}}
	cmd.Stderr = pb.stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	r1.Close()
	w2.Close()
	waitDone := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(waitDone)
	}()
	go pb.readLoop()
	t.Cleanup(func() {
		// パイプを閉じると Chrome は終了する。終わらなければ自分が起動したプロセスグループだけを止める。
		pb.w.Close()
		select {
		case <-waitDone:
		case <-time.After(5 * time.Second):
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
			select {
			case <-waitDone:
			case <-time.After(3 * time.Second):
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				<-waitDone
			}
		}
		pb.r.Close()
		if t.Failed() {
			t.Logf("chrome stderr (truncated):\n%s", pb.stderr.String())
		}
	})
	// 起動確認。
	if _, err := pb.call("", "Browser.getVersion", nil); err != nil {
		t.Fatalf("browser did not respond: %v\n%s", err, pb.stderr.String())
	}
	return pb
}

func (p *pipeBrowser) readLoop() {
	defer close(p.done)
	br := bufio.NewReaderSize(p.r, 1<<20)
	for {
		msg, err := br.ReadBytes(0)
		if err != nil {
			return
		}
		msg = msg[:len(msg)-1]
		var m upMsg
		if json.Unmarshal(msg, &m) == nil && m.ID != nil && *m.ID < DefaultIDBase {
			p.cmu.Lock()
			w := p.waiters[*m.ID]
			delete(p.waiters, *m.ID)
			p.cmu.Unlock()
			if w != nil {
				w <- m
			}
		}
		p.smu.Lock()
		subs := make([]func([]byte), 0, len(p.subs))
		for _, s := range p.subs {
			subs = append(subs, s)
		}
		p.smu.Unlock()
		for _, s := range subs {
			s(msg)
		}
	}
}

func (p *pipeBrowser) Send(msg []byte) error {
	p.wmu.Lock()
	defer p.wmu.Unlock()
	if _, err := p.w.Write(append(append([]byte(nil), msg...), 0)); err != nil {
		return err
	}
	return nil
}

func (p *pipeBrowser) Subscribe(fn func([]byte)) func() {
	p.smu.Lock()
	id := p.nsub
	p.nsub++
	p.subs[id] = fn
	p.smu.Unlock()
	return func() {
		p.smu.Lock()
		delete(p.subs, id)
		p.smu.Unlock()
	}
}

func (p *pipeBrowser) Done() <-chan struct{} { return p.done }

// call は daemon 自身として（1<<30 未満の id で）コマンドを送る。
func (p *pipeBrowser) call(sessionID, method string, params any) (json.RawMessage, error) {
	p.cmu.Lock()
	p.nextID++
	id := p.nextID
	ch := make(chan upMsg, 1)
	p.waiters[id] = ch
	p.cmu.Unlock()
	var raw json.RawMessage
	if params != nil {
		raw = mustJSON(params)
	}
	if err := p.Send(buildRequest(id, method, sessionID, raw)); err != nil {
		return nil, err
	}
	select {
	case m := <-ch:
		if len(m.Error) > 0 {
			return nil, errors.New(string(m.Error))
		}
		return m.Result, nil
	case <-p.done:
		return nil, errors.New("browser gone")
	case <-time.After(10 * time.Second):
		return nil, errors.New("timeout")
	}
}

// upstreamTargets は daemon 側から見た全ターゲット（url → info）。
func (p *pipeBrowser) upstreamTargets(t *testing.T) []targetInfo {
	t.Helper()
	res, err := p.call("", "Target.getTargets", map[string]any{"filter": []any{map[string]any{}}})
	if err != nil {
		t.Fatalf("daemon getTargets: %v", err)
	}
	var r struct {
		Infos []targetInfo `json:"targetInfos"`
	}
	_ = json.Unmarshal(res, &r)
	return r.Infos
}

// testPages はテスト用の小さなページを返すローカル HTTP サーバー。
func testPages(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/set", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "secret", Value: "A-only", Path: "/"})
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><title>Page A</title><h1>Hello from A</h1>
<script>localStorage.setItem('k', 'A-storage'); document.body.dataset.ready = '1';</script>`)
	})
	mux.HandleFunc("/plain", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><title>Page B</title><h1>Hello from B</h1>`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// evalValue は Runtime.evaluate の値（JSON）を返す。
func evalValue(t *testing.T, c *cdpClient, sid, expr string) json.RawMessage {
	t.Helper()
	res := c.ok(sid, "Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true})
	var r struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails json.RawMessage `json:"exceptionDetails"`
	}
	_ = json.Unmarshal(res, &r)
	if len(r.ExceptionDetails) > 0 {
		t.Fatalf("evaluate %q threw: %s", expr, r.ExceptionDetails)
	}
	return r.Result.Value
}

func waitEval(t *testing.T, c *cdpClient, sid, expr string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		r := c.call(sid, "Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true})
		if r.Error == nil && strings.Contains(string(r.Result), `"value":true`) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("condition %q not met: %s", expr, r.Result)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestRealBrowserSessionIsolation(t *testing.T) {
	pb := launchPipeBrowser(t)
	h, err := NewHub(pb, HubOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	srv := testPages(t)
	sA := newTestSession(t, h, SessionOptions{Name: "A"})
	sB := newTestSession(t, h, SessionOptions{Name: "B"})
	// daemon が Chrome 本来の既定コンテキストに置いた Cookie。どの Session からも見えてはならない。
	u, _ := url.Parse(srv.URL)
	if _, err := pb.call("", "Storage.setCookies", map[string]any{"cookies": []any{
		map[string]any{"name": "daemon", "value": "D-only", "domain": u.Hostname(), "path": "/"}}}); err != nil {
		t.Fatal(err)
	}

	// A: 自分のターゲットを作り、Cookie と localStorage を設定するページへ移動する。
	a := dialCDP(t, sA.Endpoint().WSURL)
	ta := createTarget(t, a, map[string]any{"url": "about:blank"})
	sidA := paramString(a.ok("", "Target.attachToTarget", map[string]any{"targetId": ta, "flatten": true}), "sessionId")
	a.ok(sidA, "Page.navigate", map[string]any{"url": srv.URL + "/set"})
	waitEval(t, a, sidA, `document.readyState === 'complete' && document.body && document.body.dataset.ready === '1'`)
	if v := string(evalValue(t, a, sidA, "document.cookie")); !strings.Contains(v, "secret=A-only") {
		t.Fatalf("A cookie = %s", v)
	}

	// B: 同じオリジンのページを自分のコンテキストで開く。
	b := dialCDP(t, sB.Endpoint().WSURL)
	tb := createTarget(t, b, map[string]any{"url": srv.URL + "/plain"})
	sidB := paramString(b.ok("", "Target.attachToTarget", map[string]any{"targetId": tb, "flatten": true}), "sessionId")
	waitEval(t, b, sidB, `document.readyState === 'complete' && document.title === 'Page B'`)
	if v := string(evalValue(t, b, sidB, "document.cookie")); strings.Contains(v, "secret") {
		t.Fatalf("B sees A's cookie via document.cookie: %s", v)
	}
	if v := string(evalValue(t, b, sidB, "localStorage.getItem('k')")); v != "null" {
		t.Fatalf("B sees A's localStorage: %s", v)
	}
	if res := b.ok(sidB, "Network.getCookies", map[string]any{"urls": []string{srv.URL}}); strings.Contains(string(res), "A-only") {
		t.Fatalf("B Network.getCookies leaks: %s", res)
	}
	if res := b.ok("", "Storage.getCookies", nil); strings.Contains(string(res), "A-only") {
		t.Fatalf("B Storage.getCookies leaks: %s", res)
	}
	if res := a.ok("", "Storage.getCookies", nil); !strings.Contains(string(res), "A-only") {
		t.Fatalf("A Storage.getCookies should include its cookie: %s", res)
	}
	// 回帰: ページセッション上の Storage.getCookies は browserContextId を省略すると Chrome 本来の既定
	// コンテキストを読む。プロキシが Session の既定コンテキストを差し込むので、daemon の Cookie は見えず、
	// 自分の Cookie は見える。
	if res := b.ok(sidB, "Storage.getCookies", map[string]any{}); strings.Contains(string(res), "D-only") || strings.Contains(string(res), "A-only") {
		t.Fatalf("B scoped Storage.getCookies leaks: %s", res)
	}
	if res := a.ok(sidA, "Storage.getCookies", map[string]any{}); !strings.Contains(string(res), "A-only") || strings.Contains(string(res), "D-only") {
		t.Fatalf("A scoped Storage.getCookies = %s", res)
	}
	for _, c := range []*cdpClient{a, b} {
		if res := c.ok("", "Storage.getCookies", nil); strings.Contains(string(res), "D-only") {
			t.Fatalf("browser-level Storage.getCookies leaks daemon cookie: %s", res)
		}
	}
	if r := b.call(sidB, "Network.getAllCookies", nil); r.Error == nil && strings.Contains(string(r.Result), "D-only") {
		t.Fatalf("B Network.getAllCookies leaks daemon cookie: %s", r.Result)
	}
	// B の getTargets に A のターゲットは出ない。
	var gt struct {
		Infos []targetInfo `json:"targetInfos"`
	}
	_ = json.Unmarshal(b.ok("", "Target.getTargets", nil), &gt)
	foundB := false
	for _, ti := range gt.Infos {
		if ti.TargetID == ta || strings.Contains(ti.URL, "/set") {
			t.Fatalf("B sees A's target: %+v", ti)
		}
		if ti.TargetID == tb {
			foundB = true
		}
	}
	if !foundB {
		t.Fatalf("B does not see its own target: %+v", gt.Infos)
	}
	if msg := b.fails("", "Target.attachToTarget", map[string]any{"targetId": ta, "flatten": true}); msg != msgTargetNotFound {
		t.Fatalf("B attach to A = %q", msg)
	}
	if r := b.call(sidA, "Runtime.evaluate", map[string]any{"expression": "document.cookie"}); r.Error == nil {
		t.Fatal("B could use A's CDP session")
	}
	// B の Browser.close は共有ブラウザを閉じず、B のコンテキストだけを破棄する。
	b.ok("", "Browser.close", nil)
	if _, err := pb.call("", "Browser.getVersion", nil); err != nil {
		t.Fatalf("shared browser died: %v", err)
	}
	if v := string(evalValue(t, a, sidA, "document.title")); v != `"Page A"` {
		t.Fatalf("A affected by B's Browser.close: %s", v)
	}
	waitFor(t, 5*time.Second, "B's target disposed", func() bool {
		for _, ti := range pb.upstreamTargets(t) {
			if ti.TargetID == tb {
				return false
			}
		}
		return true
	})
	if len(sB.ContextIDs()) != 0 {
		t.Fatalf("B contexts after Browser.close = %v", sB.ContextIDs())
	}
}
