package cdpproxy

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Point DEVPOOL_TEST_CDT_MCP at an installed Node entry point for this optional test.
func findMCP() (node, script string) {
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

// mcpProc は stdio で JSON-RPC 2.0 を話す chrome-devtools-mcp プロセス。
type mcpProc struct {
	t       *testing.T
	name    string
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	mu      sync.Mutex
	nextID  int
	waiters map[int]chan json.RawMessage
	exited  chan struct{}
	stderr  *cappedBuffer
}

func startMCP(t *testing.T, name string, args ...string) *mcpProc {
	t.Helper()
	node, script := findMCP()
	if node == "" {
		t.Skip("node or chrome-devtools-mcp not found")
	}
	tmp := t.TempDir()
	full := append([]string{"--max-old-space-size=256", script}, args...)
	// 外部への通信をしないよう、利用統計・CrUX・更新確認・設定ファイル探索を無効にする。
	full = append(full, "--no-usage-statistics", "--no-performance-crux")
	cmd := exec.Command(node, full...)
	cmd.Env = []string{
		"HOME=" + tmp,
		"TMPDIR=" + tmp,
		"PATH=" + filepath.Dir(node) + ":/usr/bin:/bin",
		"CHROME_DEVTOOLS_MCP_NO_UPDATE_CHECKS=1",
		"CHROME_DEVTOOLS_MCP_NO_USAGE_STATISTICS=1",
		"CHROME_DEVTOOLS_MCP_NO_CONFIG_DISCOVERY=1",
	}
	cmd.Dir = tmp
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	p := &mcpProc{t: t, name: name, cmd: cmd, stdin: stdin, waiters: map[int]chan json.RawMessage{},
		exited: make(chan struct{}), stderr: &cappedBuffer{}}
	cmd.Stderr = p.stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 0, 1<<20), 32<<20)
		for sc.Scan() {
			var m struct {
				ID *int `json:"id"`
			}
			line := append([]byte(nil), sc.Bytes()...)
			if json.Unmarshal(line, &m) != nil || m.ID == nil {
				continue
			}
			p.mu.Lock()
			w := p.waiters[*m.ID]
			delete(p.waiters, *m.ID)
			p.mu.Unlock()
			if w != nil {
				w <- line
			}
		}
	}()
	go func() {
		_ = cmd.Wait()
		close(p.exited)
	}()
	t.Cleanup(func() {
		p.stop(5 * time.Second)
		if t.Failed() {
			t.Logf("%s stderr (truncated):\n%s", name, p.stderr.String())
		}
	})
	return p
}

// stop は標準入力を閉じて終了を待ち、終わらなければ自分が起動したプロセスグループだけを止める。
func (p *mcpProc) stop(grace time.Duration) bool {
	_ = p.stdin.Close()
	select {
	case <-p.exited:
		return true
	case <-time.After(grace):
	}
	_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGTERM)
	select {
	case <-p.exited:
		return false
	case <-time.After(3 * time.Second):
	}
	_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
	<-p.exited
	return false
}

func (p *mcpProc) write(v any) {
	p.t.Helper()
	b, _ := json.Marshal(v)
	if _, err := p.stdin.Write(append(b, '\n')); err != nil {
		p.t.Fatalf("%s: write: %v", p.name, err)
	}
}

// request は JSON-RPC リクエストを送り、result を返す（error なら失敗）。
func (p *mcpProc) request(method string, params any, timeout time.Duration) json.RawMessage {
	p.t.Helper()
	p.mu.Lock()
	p.nextID++
	id := p.nextID
	ch := make(chan json.RawMessage, 1)
	p.waiters[id] = ch
	p.mu.Unlock()
	p.write(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	select {
	case line := <-ch:
		var r struct {
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		_ = json.Unmarshal(line, &r)
		if len(r.Error) > 0 {
			p.t.Fatalf("%s: %s error: %s", p.name, method, r.Error)
		}
		return r.Result
	case <-p.exited:
		p.t.Fatalf("%s: process exited during %s\n%s", p.name, method, p.stderr.String())
	case <-time.After(timeout):
		p.t.Fatalf("%s: %s timed out", p.name, method)
	}
	return nil
}

func (p *mcpProc) initialize() {
	p.t.Helper()
	res := p.request("initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "devpool-test", "version": "0.0.0"},
	}, 30*time.Second)
	if !strings.Contains(string(res), "serverInfo") {
		p.t.Fatalf("%s: initialize result = %s", p.name, res)
	}
	p.write(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
}

// tool は tools/call を呼び、テキストの内容を連結して返す。
func (p *mcpProc) tool(name string, args map[string]any) string {
	p.t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	res := p.request("tools/call", map[string]any{"name": name, "arguments": args}, 60*time.Second)
	var r struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(res, &r); err != nil {
		p.t.Fatalf("%s: %s: bad result %s", p.name, name, res)
	}
	var sb strings.Builder
	for _, c := range r.Content {
		if c.Type == "text" {
			sb.WriteString(c.Text)
			sb.WriteString("\n")
		}
	}
	if r.IsError {
		p.t.Fatalf("%s: tool %s returned error: %s", p.name, name, truncate(sb.String(), 2000))
	}
	return sb.String()
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "...(truncated)"
}

// pageIDFor は list_pages の出力（"1: タイトル (URL) [selected]" の形式）から、URL のページ番号を取り出す。
func pageIDFor(out, url string) (int, bool) {
	re := regexp.MustCompile(`(?m)^\s*(\d+):.*\((\S+)\)`)
	for _, m := range re.FindAllStringSubmatch(out, -1) {
		if strings.HasPrefix(m[2], url) {
			var n int
			fmt.Sscanf(m[1], "%d", &n)
			return n, true
		}
	}
	return 0, false
}

func TestRealChromeDevtoolsMCPThroughProxy(t *testing.T) {
	if node, _ := findMCP(); node == "" {
		t.Skip("node or chrome-devtools-mcp not found")
	}
	pb := launchPipeBrowser(t)
	h, err := NewHub(pb, HubOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	srv := testPages(t)
	urlA := srv.URL + "/set"
	urlB := srv.URL + "/plain"
	// A は --wsEndpoint（発見用エンドポイント無効）、B は --browserUrl（/<token>/json/version 経由）で接続する。
	sA := newTestSession(t, h, SessionOptions{Name: "A", Agent: "claude", DisableHTTPDiscovery: true})
	sB := newTestSession(t, h, SessionOptions{Name: "B", Agent: "codex"})

	mA := startMCP(t, "mcp-A", "--wsEndpoint", sA.Endpoint().WSURL)
	mA.initialize()
	tools := string(mA.request("tools/list", map[string]any{}, 30*time.Second))
	for _, name := range []string{"new_page", "list_pages", "evaluate_script", "take_snapshot"} {
		if !strings.Contains(tools, `"name":"`+name+`"`) {
			t.Fatalf("tools/list lacks %s", name)
		}
	}
	out := mA.tool("new_page", map[string]any{"url": urlA})
	pages := mA.tool("list_pages", nil)
	if !strings.Contains(pages, urlA) {
		t.Fatalf("A list_pages lacks its page:\n%s\nnew_page:\n%s", truncate(pages, 2000), truncate(out, 2000))
	}
	args := map[string]any{"function": "() => document.title + '|' + document.cookie + '|' + localStorage.getItem('k')"}
	if id, ok := pageIDFor(pages, urlA); ok && strings.Contains(tools, `"pageId"`) {
		args["pageId"] = id
	}
	ev := mA.tool("evaluate_script", args)
	if !strings.Contains(ev, "Page A|secret=A-only|A-storage") {
		t.Fatalf("A evaluate_script = %s", truncate(ev, 2000))
	}
	snapArgs := map[string]any{}
	if id, ok := args["pageId"]; ok {
		snapArgs["pageId"] = id
	}
	snap := mA.tool("take_snapshot", snapArgs)
	if !strings.Contains(snap, "Hello from A") {
		t.Fatalf("A take_snapshot lacks heading: %s", truncate(snap, 2000))
	}
	if st := sA.Stats(); st.Clients != 1 || st.Contexts != 1 || st.Pages != 1 {
		t.Fatalf("A stats = %+v", st)
	}

	// B は A のページを見られない。
	mB := startMCP(t, "mcp-B", "--browserUrl", sB.Endpoint().HTTPURL)
	mB.initialize()
	mB.tool("new_page", map[string]any{"url": urlB})
	pagesB := mB.tool("list_pages", nil)
	if strings.Contains(pagesB, urlA) || strings.Contains(pagesB, "Page A") {
		t.Fatalf("B list_pages shows A's page:\n%s", truncate(pagesB, 2000))
	}
	if !strings.Contains(pagesB, urlB) {
		t.Fatalf("B list_pages lacks its page:\n%s", truncate(pagesB, 2000))
	}
	argsB := map[string]any{"function": "() => document.title + '|' + document.cookie + '|' + localStorage.getItem('k')"}
	if id, ok := pageIDFor(pagesB, urlB); ok && strings.Contains(tools, `"pageId"`) {
		argsB["pageId"] = id
	}
	if evB := mB.tool("evaluate_script", argsB); !strings.Contains(evB, "Page B||null") {
		t.Fatalf("B evaluate_script = %s", truncate(evB, 2000))
	}

	// A の MCP を終了（標準入力を閉じる）しても共有ブラウザは生きており、A のページも残る。
	if !mA.stop(10 * time.Second) {
		t.Log("mcp-A did not exit on stdin close; it was terminated")
	}
	waitFor(t, 5*time.Second, "A client disconnect", func() bool { return sA.Stats().Clients == 0 })
	if _, err := pb.call("", "Browser.getVersion", nil); err != nil {
		t.Fatalf("shared browser died after MCP exit: %v", err)
	}
	hasA := func() bool {
		for _, ti := range pb.upstreamTargets(t) {
			if ti.Type == "page" && strings.HasPrefix(ti.URL, urlA) {
				return true
			}
		}
		return false
	}
	if !hasA() {
		t.Fatal("A's page disappeared when its MCP exited (should stay until Session.Close)")
	}
	ctxA := sA.ContextIDs()
	if len(ctxA) != 1 {
		t.Fatalf("A contexts = %v", ctxA)
	}
	// Session.Close で A のコンテキストが破棄される。
	sA.Close()
	waitFor(t, 5*time.Second, "A's page closed", func() bool { return !hasA() })
	res, err := pb.call("", "Target.getBrowserContexts", nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(res), ctxA[0]) {
		t.Fatalf("A's context still exists: %s", res)
	}
	// B は影響を受けない。
	if pagesB2 := mB.tool("list_pages", nil); !strings.Contains(pagesB2, urlB) || strings.Contains(pagesB2, urlA) {
		t.Fatalf("B list_pages after A closed:\n%s", truncate(pagesB2, 2000))
	}
	if _, err := pb.call("", "Browser.getVersion", nil); err != nil {
		t.Fatalf("shared browser died: %v", err)
	}
}
