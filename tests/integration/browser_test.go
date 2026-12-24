package integration

// ブラウザの結合テスト。実際のヘッドレスブラウザ（Playwright の chromium）を
// 1 インスタンスだけ使い、メモリ不足は起こさない（閾値は既定のまま、ページは数 KB）。
// ブラウザが無い環境・-short では飛ばす。

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/browser"
)

func needBrowser(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("-short ではブラウザを起動しない")
	}
	if _, err := browser.ResolveExecutableWith(browser.EngineChromium, true, browser.ResolveOptions{}); err != nil {
		t.Skipf("chromium が無い: %v", err)
	}
}

// pageServer は検証用のページを 127.0.0.1 で配る。ページは読み込み時に、それまでの Cookie と
// LocalStorage を window.__prior に記録してから自分の値を書く（前の検証の値が見えれば混入）。
func pageServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><title>devpool it</title><h1>ready</h1>
<script>
window.__prior = document.cookie + '|' + localStorage.getItem('seen');
document.cookie = 'seen=1; max-age=3600';
localStorage.setItem('seen', '1');
setTimeout(() => { const p = document.createElement('p'); p.textContent = 'late-text'; document.body.appendChild(p); }, Number(new URLSearchParams(location.search).get('late') || 0));
</script>`)
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return "http://" + ln.Addr().String() + "/"
}

type browserStatusJSON struct {
	Browser struct {
		State     string `json:"state"`
		Instances int    `json:"instances"`
		Contexts  int    `json:"contexts"`
		Leases    []struct {
			ID      int64  `json:"id"`
			Purpose string `json:"purpose"`
		} `json:"leases"`
	} `json:"browser"`
	MCP []struct {
		ID        string `json:"id"`
		Lease     string `json:"lease"`
		LastError string `json:"last_error"`
	} `json:"mcp"`
}

func (e *env) browserStatus() browserStatusJSON {
	e.t.Helper()
	out, code := e.run("", "browser", "status", "--json")
	var st browserStatusJSON
	if code != 0 {
		e.t.Fatalf("browser status: %d %s", code, out)
	}
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		e.t.Fatalf("browser status json: %v\n%s", err, out)
	}
	return st
}

// browserProcs は、このテストの DEVPOOL_HOME の一時プロファイルを使うブラウザのプロセス。
func (e *env) browserProcs() []int {
	return processesMatching(filepath.Join(e.home, "share", "browser"))
}

// 5 つのエージェントが同時に検証を要求しても、ブラウザは 1 インスタンス・同時の貸し出しは上限以内で、
// 各検証は新しいコンテキストで Cookie・LocalStorage が混入せず、全員に結果が返る。
// 終わったあと daemon を止めるとブラウザのプロセスは残らない。
func TestBrowserFiveAgentsIsolatedAndLimited(t *testing.T) {
	needBrowser(t)
	e := newEnv(t)
	url := pageServer(t)
	e.run("", "up")
	stop := make(chan struct{})
	var maxInst, maxLeases int
	var mu sync.Mutex
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(150 * time.Millisecond):
			}
			out, code := e.run("", "browser", "status", "--json")
			if code != 0 {
				continue
			}
			var st browserStatusJSON
			if json.Unmarshal([]byte(out), &st) == nil {
				mu.Lock()
				maxInst = max(maxInst, st.Browser.Instances)
				maxLeases = max(maxLeases, len(st.Browser.Leases))
				mu.Unlock()
			}
		}
	}()
	type res struct {
		out  string
		code int
	}
	results := make([]res, 5)
	var wg sync.WaitGroup
	for i := range 5 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			dir := filepath.Join(e.root, fmt.Sprintf("agent%d", i+1))
			os.MkdirAll(dir, 0o755)
			out, code := e.runEnv(dir, []string{fmt.Sprintf("DEVPOOL_AGENT=agent%d", i+1), fmt.Sprintf("DEVPOOL_SESSION=s%d", i+1)},
				"browser", "check", url, "--wait-text", "ready", "--expect", "window.__prior === '|null'", "--fail-on-console-error")
			results[i] = res{out, code}
		}(i)
	}
	wg.Wait()
	close(stop)
	for i, r := range results {
		if r.code != 0 {
			t.Errorf("agent%d: exit %d（前の検証の Cookie・LocalStorage が見えた可能性）:\n%s", i+1, r.code, r.out)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if maxInst > 1 {
		t.Errorf("ブラウザのインスタンスが同時に %d 個（上限 1）", maxInst)
	}
	if maxLeases > 1 {
		t.Errorf("同時の貸し出しが %d 件（max_concurrent_jobs 1）", maxLeases)
	}
	if maxInst == 0 || maxLeases == 0 {
		t.Errorf("検証中のインスタンス・貸し出しを観測できなかった（inst %d / leases %d）", maxInst, maxLeases)
	}
	t.Logf("観測した最大値: インスタンス %d、同時の貸し出し %d", maxInst, maxLeases)
	e.run("", "down")
	waitFor(t, 15*time.Second, func() bool { return len(e.browserProcs()) == 0 }, "daemon の停止後にブラウザのプロセスが残らない")
}

// 検証の失敗を成功扱いしない（expect が偽 → 1、待機の時間切れ → 124）。
func TestBrowserFailureIsNotSuccess(t *testing.T) {
	needBrowser(t)
	e := newEnv(t)
	url := pageServer(t)
	if out, code := e.run("", "browser", "check", url, "--expect", "document.title === 'other'"); code != 1 {
		t.Fatalf("expect が偽なのに exit %d:\n%s", code, out)
	}
	if out, code := e.run("", "browser", "check", url, "--wait-text", "never-appears", "--timeout", "3"); code != 124 {
		t.Fatalf("待機の時間切れなのに exit %d:\n%s", code, out)
	}
	if out, code := e.run("", "browser", "check", url, "--wait-text", "ready"); code != 0 {
		t.Fatalf("成功するはずの検証が exit %d:\n%s", code, out)
	}
	var failed, succeeded int
	for _, j := range e.history() {
		if j.Kind != "browser" {
			continue
		}
		switch j.State {
		case "failed", "timed_out":
			failed++
		case "succeeded":
			succeeded++
		}
	}
	if failed != 2 || succeeded != 1 {
		t.Fatalf("履歴: 失敗 %d 件・成功 %d 件（期待は 2 件・1 件）", failed, succeeded)
	}
}

// ブラウザ検証の実行中は Full Typecheck を開始せず、検証の後の型検査では
// アイドルのブラウザを先に止めて解放を確かめてから開始する。
func TestBrowserTypecheckExclusion(t *testing.T) {
	needBrowser(t)
	e := newEnv(t)
	url := pageServer(t)
	r := e.newRepo("demo", 1, sandboxProject)
	e.run("", "up")
	// 3 秒後に現れる文字を待つ検証（実行に 3 秒以上かかる）
	bc, bbuf := e.start(e.root, nil, "browser", "check", url+"?late=3000", "--wait-text", "late-text")
	waitFor(t, 20*time.Second, func() bool { return strings.Contains(readBuf(bbuf), "開始しました") }, "ブラウザ検証の開始")
	out, code := e.run(r.wts[0], "typecheck")
	if c := exitCode(bc); c != 0 {
		t.Fatalf("ブラウザ検証 exit %d:\n%s", c, readBuf(bbuf))
	}
	if code != 0 {
		t.Fatalf("typecheck exit %d:\n%s", code, out)
	}
	// 区間が重ならない
	hist, _ := e.run("", "history", "--json", "--limit", "10")
	var jobs []struct {
		Kind       string    `json:"kind"`
		StartedAt  time.Time `json:"started_at"`
		FinishedAt time.Time `json:"finished_at"`
	}
	if err := json.Unmarshal([]byte(hist), &jobs); err != nil {
		t.Fatal(err)
	}
	var bEnd, tStart time.Time
	for _, j := range jobs {
		switch j.Kind {
		case "browser":
			bEnd = j.FinishedAt
		case "typecheck-full":
			tStart = j.StartedAt
		}
	}
	if bEnd.IsZero() || tStart.IsZero() || tStart.Before(bEnd) {
		t.Fatalf("Full Typecheck（開始 %s）がブラウザ検証（終了 %s）と重なった", tStart.Format(time.RFC3339Nano), bEnd.Format(time.RFC3339Nano))
	}
	if !strings.Contains(out, "排他: browser と typecheck-full") && !strings.Contains(out, "待機") {
		t.Logf("注: typecheck の出力に待機理由が無い（検証が先に終わった可能性）:\n%s", out)
	}
	if !strings.Contains(out, "アイドルの管理ブラウザを停止しました") {
		t.Errorf("型検査の前にアイドルのブラウザを止めていない:\n%s", out)
	}
	if n := len(e.browserProcs()); n != 0 {
		t.Errorf("型検査の後もブラウザのプロセスが %d 個残っている", n)
	}
}

// childPIDs は ppid の直接の子プロセス。
func childPIDs(ppid int) []int {
	out, err := exec.Command("ps", "-axo", "pid=,ppid=").Output()
	if err != nil {
		return nil
	}
	var pids []int
	for _, line := range strings.Split(string(out), "\n") {
		var pid, pp int
		if n, _ := fmt.Sscan(line, &pid, &pp); n == 2 && pp == ppid {
			pids = append(pids, pid)
		}
	}
	return pids
}

// Point DEVPOOL_TEST_CDT_MCP at an installed Node entry point for this optional test.
func cdmScript() (node, script string) {
	node = os.Getenv("DEVPOOL_TEST_NODE")
	if node == "" {
		node, _ = exec.LookPath("node")
	}
	script = os.Getenv("DEVPOOL_TEST_CDT_MCP")
	if fi, err := os.Stat(script); err != nil || !fi.Mode().IsRegular() {
		return "", ""
	}
	if fi, err := os.Stat(node); err != nil || !fi.Mode().IsRegular() {
		return "", ""
	}
	return node, script
}

// mcpClient は devpool mcp chrome-devtools を stdio の MCP クライアントとして操作する。
type mcpClient struct {
	t     *testing.T
	cmd   *exec.Cmd
	in    io.WriteCloser
	out   *bufio.Reader
	errb  *strings.Builder
	errMu sync.Mutex
	id    int
}

func (e *env) startMCP(t *testing.T, node, script string) *mcpClient {
	cmd := exec.Command(devpoolBin, "mcp", "chrome-devtools", "--strict", "--", node, script, "--headless", "--isolated", "--no-usage-statistics")
	cmd.Dir = e.root
	cmd.Env = e.baseEnv("DEVPOOL_AGENT=mcp-it", "DEVPOOL_SESSION=it")
	in, _ := cmd.StdinPipe()
	outp, _ := cmd.StdoutPipe()
	errp, _ := cmd.StderrPipe()
	c := &mcpClient{t: t, cmd: cmd, in: in, out: bufio.NewReaderSize(outp, 1<<20), errb: &strings.Builder{}}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		s := bufio.NewScanner(errp)
		for s.Scan() {
			c.errMu.Lock()
			c.errb.WriteString(s.Text() + "\n")
			c.errMu.Unlock()
		}
	}()
	t.Cleanup(func() {
		in.Close()
		if cmd.ProcessState == nil {
			done := make(chan struct{})
			go func() { cmd.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				cmd.Process.Kill()
			}
		}
	})
	return c
}

func (c *mcpClient) stderr() string {
	c.errMu.Lock()
	defer c.errMu.Unlock()
	return c.errb.String()
}

func (c *mcpClient) call(method string, params any, timeout time.Duration) map[string]any {
	c.t.Helper()
	c.id++
	msg := map[string]any{"jsonrpc": "2.0", "id": c.id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	b, _ := json.Marshal(msg)
	if _, err := c.in.Write(append(b, '\n')); err != nil {
		c.t.Fatalf("MCP に書けない: %v\n%s", err, c.stderr())
	}
	type line struct {
		b   []byte
		err error
	}
	deadline := time.After(timeout)
	for {
		ch := make(chan line, 1)
		go func() { l, err := c.out.ReadBytes('\n'); ch <- line{l, err} }()
		select {
		case <-deadline:
			c.t.Fatalf("MCP %s の応答が無い\n%s", method, c.stderr())
		case l := <-ch:
			if l.err != nil {
				c.t.Fatalf("MCP の出力が閉じた: %v\n%s", l.err, c.stderr())
			}
			var r map[string]any
			if json.Unmarshal(l.b, &r) != nil {
				continue
			}
			if id, ok := r["id"].(float64); ok && int(id) == c.id {
				return r
			}
		}
	}
}

func (c *mcpClient) notify(method string) {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method})
	c.in.Write(append(b, '\n'))
}

// MCP（chrome-devtools-mcp）がブラウザで検証している間は Full Typecheck を開始せず、
// MCP のラッパー（エージェント側）が異常終了したら daemon がセッションと貸し出しを回収し、
// 待っていた型検査が始まる。ブラウザ制御側のプロセス（chrome-devtools-mcp）も残らない。
func TestMCPLeaseReclaimedOnAbnormalExit(t *testing.T) {
	needBrowser(t)
	node, script := cdmScript()
	if node == "" || script == "" {
		t.Skip("chrome-devtools-mcp が無い（DEVPOOL_TEST_CDT_MCP・DEVPOOL_TEST_NODE で指定できる）")
	}
	e := newEnv(t)
	url := pageServer(t)
	r := e.newRepo("demo", 1, sandboxProject)
	e.run("", "up")
	c := e.startMCP(t, node, script)
	if res := c.call("initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "it", "version": "1"}}, 60*time.Second); res["error"] != nil {
		t.Fatalf("initialize: %v", res["error"])
	}
	c.notify("notifications/initialized")
	res := c.call("tools/call", map[string]any{"name": "new_page", "arguments": map[string]any{"url": url}}, 120*time.Second)
	if res["error"] != nil || !strings.Contains(fmt.Sprint(res["result"]), "devpool it") {
		t.Fatalf("new_page: %v\n%s", res, c.stderr())
	}
	st := e.browserStatus()
	if len(st.MCP) != 1 || st.MCP[0].Lease != "active" {
		t.Fatalf("MCP セッションの貸し出しが active でない: %+v", st.MCP)
	}
	// 検証中の Full Typecheck は待機する
	tc, tbuf := e.start(r.wts[0], nil, "typecheck")
	waitFor(t, 20*time.Second, func() bool { return strings.Contains(readBuf(tbuf), "MCP セッション") }, "Full Typecheck が MCP の検証を待つ")
	// ラッパーの直接の子（このテストの chrome-devtools-mcp）だけを記録してから、ラッパーを SIGKILL する。
	// 名前では探さない（利用者自身の chrome-devtools-mcp も一致するため）
	files, err := filepath.Glob(filepath.Join(e.home, "share", "run", "mcp-*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("接続設定が一つではない: %v (%v)", files, err)
	}
	if info, err := os.Stat(files[0]); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("接続設定の権限が 0600 ではない: %v (%v)", info, err)
	}
	cdm := childPIDs(c.cmd.Process.Pid)
	if len(cdm) == 0 {
		t.Fatal("ラッパーの子プロセスが見つからない")
	}
	if err := c.cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 20*time.Second, func() bool {
		st := e.browserStatus()
		return len(st.MCP) == 0 && len(st.Browser.Leases) == 0
	}, "ラッパーの異常終了で MCP セッションと貸し出しが回収される")
	waitFor(t, 5*time.Second, func() bool { _, err := os.Stat(files[0]); return os.IsNotExist(err) }, "接続設定が回収される")
	if code := exitCode(tc); code != 0 {
		t.Fatalf("待っていた Full Typecheck が exit %d:\n%s", code, readBuf(tbuf))
	}
	// エージェント側の stdin はテスト終了まで開いたままにする。ラッパーの消滅だけで子も終了すること。
	waitFor(t, 15*time.Second, func() bool {
		for _, pid := range cdm {
			if alive(pid) {
				return false
			}
		}
		return true
	}, "chrome-devtools-mcp のプロセスが残らない")
	if re := regexp.MustCompile(`ws://127\.0\.0\.1:\d+/[A-Za-z0-9]`); re.MatchString(c.stderr()) {
		t.Errorf("ラッパーの stderr にトークン付きの接続先が出ている")
	}
}
