package main

// devpool mcp chrome-devtools [--strict] [--registered-only] -- <元の command> <元の args...>
//
// chrome-devtools-mcp を devpool の管理ブラウザにつなぐラッパー。
//
//   - daemon に mcp.open を送り、MCP セッション専用の CDP プロキシ（127.0.0.1・トークン付き）を受け取る。
//   - 元の引数からブラウザを起動する指定（--executable-path / --channel / --isolated / --headless）を外し、
//     プロキシへの接続先を 0600 の設定ファイル（--config）で渡す。トークンを引数に載せると ps で見えるため。
//   - ブラウザは daemon が管理ブラウザとして起動・共有し、context を MCP セッションごとに分ける。
//   - 元の設定で明示されたブラウザを管理ブラウザで再現できない場合は、別のブラウザに切り替えず、
//     既定では起動を拒む。許可がある場合だけ元のコマンドを実行する。
//   - daemon との接続が切れたら子を終了させる。子が終了したら mcp.close を送り、子の終了コードで終わる。

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/SuguruOoki/devpool/internal/browser"
	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/ipc"
	"github.com/SuguruOoki/devpool/internal/redact"
	"github.com/SuguruOoki/devpool/internal/shim"
	"github.com/SuguruOoki/devpool/internal/worktree"
)

const mcpUsage = `使い方: devpool mcp chrome-devtools [--strict] [--registered-only] -- <元の command> <元の args...>

  chrome-devtools-mcp を devpool の管理ブラウザにつないで起動します。
  --registered-only は登録プロジェクトの Worktree 内でだけ管理します。
  管理不能時は既定で終了コード 69。agents.mcp_fallback: direct のときだけ元のコマンドを起動します。
  --strict は管理対象内での直接起動を常に拒否します。登録外も拒否するには agents.mcp_outside: deny。
`

// mcpPlan は元の引数を解析した結果。
type mcpPlan struct {
	Args     []string // 子に渡す引数（ブラウザ起動の指定を外したもの。接続先は含まない）
	Engine   string   // 明示されたブラウザの種類（空なら設定の browser.engine）
	ExePath  string   // 明示された実行ファイル（--executable-path または --channel から）
	Headless bool
	// Unmanaged が空でなければ管理ブラウザにつながない理由（元のコマンドをそのまま実行する）。
	Unmanaged string
	// Notes は利用者に伝える変更点（stderr に出す）。
	Notes []string
}

// mcpChannelPaths は chrome-devtools-mcp（puppeteer）が --channel から選ぶ macOS の実行ファイル。
var mcpChannelPaths = map[string]string{
	"stable": "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
	"beta":   "/Applications/Google Chrome Beta.app/Contents/MacOS/Google Chrome Beta",
	"dev":    "/Applications/Google Chrome Dev.app/Contents/MacOS/Google Chrome Dev",
	"canary": "/Applications/Google Chrome Canary.app/Contents/MacOS/Google Chrome Canary",
}

// mcpOpt は chrome-devtools-mcp の 1 つの引数の扱い。
type mcpOpt struct {
	value bool // 値を取る（--x v / --x=v）
	// kind: strip（外す）/ engine（--executable-path）/ channel / headless /
	// unmanaged（管理ブラウザでは再現できないため、元のコマンドをそのまま実行する）
	kind string
	why  string
}

// mcpOpts は chrome-devtools-mcp 1.16 のブラウザ関連の引数（camelCase に正規化した名前）。
// ここに無い引数（ツールの有効化・ログなど）は子にそのまま渡す。
var mcpOpts = map[string]mcpOpt{
	"executablePath":         {value: true, kind: "engine"},
	"channel":                {value: true, kind: "channel"},
	"headless":               {kind: "headless"},
	"isolated":               {kind: "strip"}, // 管理ブラウザは MCP セッションごとに context を分ける
	"browserUrl":             {value: true, kind: "unmanaged", why: "既存のブラウザに接続する設定（--browser-url）"},
	"wsEndpoint":             {value: true, kind: "unmanaged", why: "既存のブラウザに接続する設定（--ws-endpoint）"},
	"wsHeaders":              {value: true, kind: "unmanaged", why: "既存のブラウザに接続する設定（--ws-headers）"},
	"autoConnect":            {kind: "unmanaged", why: "既存のブラウザに自動接続する設定（--auto-connect）"},
	"userDataDir":            {value: true, kind: "unmanaged", why: "プロファイルの指定（--user-data-dir）。管理ブラウザは一時プロファイルだけを使い、利用者のプロファイルを読まない"},
	"chromeArg":              {value: true, kind: "unmanaged", why: "ブラウザの起動引数の指定（--chrome-arg）"},
	"ignoreDefaultChromeArg": {value: true, kind: "unmanaged", why: "ブラウザの既定引数の変更（--ignore-default-chrome-arg）"},
	"proxyServer":            {value: true, kind: "unmanaged", why: "プロキシの指定（--proxy-server）"},
	"config":                 {value: true, kind: "unmanaged", why: "設定ファイルの指定（--config）。中のブラウザ設定を確かめられない"},
	// パフォーマンストレースの URL を Google の CrUX API に送る機能。ローカルで完結させるため常に無効にする。
	"performanceCrux": {kind: "crux"},
}

// mcpShort は 1 文字の別名。
var mcpShort = map[string]string{"e": "executablePath", "u": "browserUrl", "w": "wsEndpoint"}

// camelName は --executable-path / --executablePath を executablePath にそろえる。
func camelName(s string) string {
	parts := strings.Split(s, "-")
	for i := 1; i < len(parts); i++ {
		if parts[i] != "" {
			parts[i] = strings.ToUpper(parts[i][:1]) + parts[i][1:]
		}
	}
	return strings.Join(parts, "")
}

// planMCP は元のコマンド（argv[0] を含む）を解析する。chrome-devtools-mcp の本体（パスや
// パッケージ名に chrome-devtools-mcp を含む要素）より後ろだけを MCP の引数として扱う
// （node -e などランタイムの引数を取り違えないため）。
func planMCP(orig []string) mcpPlan {
	var p mcpPlan
	start := -1
	for i, a := range orig {
		if strings.Contains(filepath.Base(a), "chrome-devtools-mcp") || strings.Contains(a, "chrome-devtools-mcp@") {
			start = i
			break
		}
	}
	if start < 0 {
		p.Unmanaged = "元のコマンドに chrome-devtools-mcp の本体が見当たらない"
		p.Args = append([]string(nil), orig...)
		return p
	}
	out := append([]string(nil), orig[:start+1]...)
	rest := orig[start+1:]
	var channel string
	for i := 0; i < len(rest); i++ {
		a := rest[i]
		if a == "--" {
			out = append(out, rest[i:]...)
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			out = append(out, a)
			continue
		}
		name, val, hasVal := strings.Cut(strings.TrimLeft(a, "-"), "=")
		neg := false
		var key string
		if !strings.HasPrefix(a, "--") {
			key = mcpShort[name]
		} else {
			key = camelName(name)
			if strings.HasPrefix(key, "no") && len(key) > 2 {
				if base := strings.ToLower(key[2:3]) + key[3:]; mcpOpts[base].kind != "" && !mcpOpts[base].value {
					key, neg = base, true
				}
			}
		}
		opt, known := mcpOpts[key]
		if !known {
			out = append(out, a)
			continue
		}
		// 値を取り出す（--x v の形なら次の要素を消費する）
		if opt.value {
			if !hasVal {
				if i+1 < len(rest) {
					val = rest[i+1]
					i++
				}
			}
		} else if !hasVal && !neg && i+1 < len(rest) && (rest[i+1] == "true" || rest[i+1] == "false") {
			val, hasVal = rest[i+1], true
			i++
		}
		boolVal := !neg && (!hasVal || val == "true")
		switch opt.kind {
		case "unmanaged":
			if opt.value || boolVal {
				if p.Unmanaged == "" {
					p.Unmanaged = opt.why
				}
			}
		case "engine":
			p.ExePath = val
		case "channel":
			channel = val
		case "headless":
			p.Headless = boolVal
		case "crux":
			if boolVal {
				p.Notes = append(p.Notes, "--performance-crux は無効にします（トレースの URL を外部の CrUX API に送らないため）")
			}
		}
	}
	// 外部への送信を止める（利用統計と更新確認は環境変数で止める）
	out = append(out, "--no-performance-crux")
	p.Args = out
	if p.ExePath == "" && channel != "" {
		path, ok := mcpChannelPaths[channel]
		if !ok {
			if p.Unmanaged == "" {
				p.Unmanaged = fmt.Sprintf("未知の channel %q", channel)
			}
			return p
		}
		p.ExePath = path
	}
	if p.ExePath != "" {
		p.Engine = engineForPath(p.ExePath)
		if p.Engine == "" && p.Unmanaged == "" {
			p.Unmanaged = "指定された実行ファイルのブラウザの種類を判定できない: " + p.ExePath
		}
	}
	return p
}

// engineForPath は実行ファイルのパスからブラウザの種類を決める。判定できなければ空。
func engineForPath(p string) string {
	switch {
	case strings.Contains(p, "Google Chrome Beta.app"):
		return browser.EngineChromeBeta
	case strings.Contains(p, "chrome-headless-shell") || strings.Contains(p, "headless_shell"):
		return browser.EngineHeadlessShell
	case strings.Contains(p, "Google Chrome for Testing.app") || strings.Contains(p, "Chromium.app"):
		return browser.EngineChromium
	case strings.Contains(p, "Google Chrome.app"):
		return browser.EngineChrome
	}
	return ""
}

// samePath はシンボリックリンクを解決して同じファイルかを比べる。
func samePath(a, b string) bool {
	ra, err1 := filepath.EvalSymlinks(config.ExpandHome(a))
	rb, err2 := filepath.EvalSymlinks(config.ExpandHome(b))
	if err1 != nil || err2 != nil {
		return filepath.Clean(config.ExpandHome(a)) == filepath.Clean(config.ExpandHome(b))
	}
	return strings.EqualFold(ra, rb)
}

func cmdMCP(args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(os.Stderr, mcpUsage)
		if len(args) == 0 {
			return exitUsage
		}
		return exitOK
	}
	name := args[0]
	strict := false
	registeredOnly := false
	var orig []string
	for i := 1; i < len(args); i++ {
		switch args[i] {
		case "--registered-only":
			registeredOnly = true
		case "--strict":
			strict = true
		case "--":
			orig = args[i+1:]
			i = len(args)
		default:
			errorf("不明な引数です: %s", args[i])
			fmt.Fprint(os.Stderr, mcpUsage)
			return exitUsage
		}
	}
	if len(orig) == 0 {
		errorf("元のコマンドを -- の後に指定してください")
		return exitUsage
	}
	// 子の環境: 更新確認・利用統計の送信・設定ファイルの自動探索を止める（外部への送信と、意図しない設定の取り込みを避ける）
	env := append(os.Environ(),
		"CHROME_DEVTOOLS_MCP_NO_UPDATE_CHECKS=1",
		"CHROME_DEVTOOLS_MCP_NO_USAGE_STATISTICS=1",
	)
	p := pathsOrDie()
	cfg, cerr := config.Load(p)
	if cerr != nil {
		errorf("devpool の設定を確認できないため MCP の直接起動を中止しました")
		return exitUnavailable
	}
	fallback := func(reason string) int {
		reason = redact.Line(reason)
		if strict || cfg.Agents.MCPFallback != "direct" {
			errorf("chrome-devtools MCP を管理ブラウザにつなげません（直接起動を拒否）: %s", reason)
			return exitUnavailable
		}
		fmt.Fprintf(os.Stderr, "devpool: chrome-devtools MCP を管理ブラウザにつながずに元のコマンドで起動します: %s\n", reason)
		return execDirect(orig, env)
	}
	if name != "chrome-devtools" {
		return fallback(fmt.Sprintf("未対応の MCP サーバー %q", name))
	}
	cwd, _ := os.Getwd()
	if registeredOnly {
		projects, err := config.LoadProjects(p)
		if err != nil {
			return fallback("登録プロジェクトを確認できません")
		}
		wt, err := worktree.Detect(cwd)
		if err != nil {
			// Claude Code が別のディレクトリから MCP を起動する場合。
			if project := os.Getenv("CLAUDE_PROJECT_DIR"); filepath.IsAbs(project) {
				wt, err = worktree.Detect(project)
				if err == nil {
					cwd = project
				}
			}
		}
		if _, matched := worktree.MatchProject(wt, projects); err != nil || !matched {
			if cfg.Agents.MCPOutside == "deny" {
				errorf("登録外または判定不能の MCP 起動を拒否しました")
				return exitUnavailable
			}
			return execDirect(orig, os.Environ())
		}
	}
	plan := planMCP(orig)
	if plan.Unmanaged != "" {
		return fallback(plan.Unmanaged)
	}
	for _, n := range plan.Notes {
		fmt.Fprintf(os.Stderr, "devpool: %s\n", n)
	}
	if !cfg.Browser.Enabled {
		return fallback("devpool のブラウザ管理が無効（browser.enabled: false）")
	}
	if plan.Engine != "" {
		// 明示されたブラウザが、管理ブラウザとして起動するものと同じ実行ファイルかを確かめる（別のブラウザに切り替えない）
		got, err := browser.ResolveExecutableWith(plan.Engine, plan.Headless, browser.ResolveOptions{Overrides: cfg.Browser.Executables})
		if err != nil {
			return fallback(fmt.Sprintf("指定されたブラウザ（%s）を管理ブラウザとして起動できない: %v", plan.Engine, err))
		}
		if !samePath(got, plan.ExePath) {
			return fallback(fmt.Sprintf("指定された実行ファイル %s は管理ブラウザの %s（%s）と異なる。同じものを使うには設定の browser.executables.%s に指定する", plan.ExePath, plan.Engine, got, plan.Engine))
		}
	}
	if err := ensureDaemon(p); err != nil {
		return fallback("daemon に接続できない: " + err.Error())
	}
	conn, err := ipc.Dial(p.Socket(), 5*time.Second)
	if err != nil {
		return fallback("daemon に接続できない: " + err.Error())
	}
	defer conn.Close()
	envMap := map[string]string{}
	for _, e := range os.Environ() {
		k, v, _ := strings.Cut(e, "=")
		envMap[k] = v
	}
	agent, session := shim.AgentFromEnv(envMap)
	params, _ := json.Marshal(map[string]any{"agent": agent, "session": session, "worktree": cwd, "name": name,
		"engine": plan.Engine, "headless": plan.Headless, "config_file": true})
	if err := conn.Send(ipc.Request{Op: "mcp.open", Version: ipc.ProtocolVersion, Params: params}); err != nil {
		return fallback("daemon に要求を送れない: " + err.Error())
	}
	var opened struct {
		ID         string `json:"id"`
		WSURL      string `json:"ws_url"`
		ConfigName string `json:"config_name"`
	}
	_ = conn.Raw().SetReadDeadline(time.Now().Add(30 * time.Second))
	for {
		var ev ipc.Event
		if err := conn.Recv(&ev); err != nil {
			return fallback("daemon から応答がない: " + err.Error())
		}
		if ev.Type == ipc.EvError {
			return fallback(ev.Message)
		}
		if ev.Type == ipc.EvResult {
			if err := json.Unmarshal(ev.Payload, &opened); err != nil || (opened.WSURL == "" && opened.ConfigName == "") {
				return fallback("daemon の応答が不正")
			}
			break
		}
	}
	_ = conn.Raw().SetReadDeadline(time.Time{})

	// 新旧どちらの daemon とも接続できるよう、旧版の場合だけこちらで書く。
	if opened.ConfigName == "" {
		opened.ConfigName, err = ipc.WriteMCPConfig(p.Run, opened.WSURL)
		if err != nil {
			return fallback("接続設定を書けません: " + err.Error())
		}
	}
	cfgFile, err := ipc.MCPConfigPath(p.Run, opened.ConfigName)
	if err != nil {
		errorf("MCP 設定のファイル名が不正です")
		return exitUnavailable
	}
	// daemon だけが異常終了したときも回収する。
	defer os.Remove(cfgFile)
	childArgs := append(append([]string(nil), plan.Args...), "--config", cfgFile)
	path := childArgs[0]
	if !strings.Contains(path, "/") {
		lp, err := exec.LookPath(path)
		if err != nil {
			errorf("コマンドが見つかりません: %s", path)
			return 127
		}
		path = lp
	}
	cmd := exec.Command(path, childArgs[1:]...)
	cmd.Args[0] = childArgs[0]
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	// ラッパーだけが書き込み側を持つ。SIGKILL でも子に EOF が届くよう、
	// エージェントの stdin を直接継承させない。
	input, err := cmd.StdinPipe()
	if err != nil {
		errorf("MCP の入力パイプを作れません: %v", err)
		return 126
	}
	cmd.Env = append(env, "CHROME_DEVTOOLS_MCP_NO_CONFIG_DISCOVERY=1")
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	defer signal.Stop(sigs)
	if err := cmd.Start(); err != nil {
		_ = conn.Send(ipc.Request{Op: "mcp.close", Version: ipc.ProtocolVersion, Params: mustJSON(map[string]any{"id": opened.ID})})
		errorf("起動に失敗しました: %v", err)
		return 126
	}
	// 子が先に終了したときに Wait がエージェントからの入力を待たないよう、
	// 入力の転送は CLI プロセスの寿命内で独立に行う。
	go func() {
		defer input.Close()
		_, _ = io.Copy(input, os.Stdin)
	}()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	lost := make(chan error, 1)
	replies := make(chan struct{}, 1)
	go func() {
		for {
			var ev ipc.Event
			if err := conn.Recv(&ev); err != nil {
				lost <- err
				return
			}
			switch ev.Type {
			case ipc.EvNotice, ipc.EvError:
				fmt.Fprintf(os.Stderr, "devpool: %s\n", ev.Message)
			}
			if ev.Type == ipc.EvResult || ev.Type == ipc.EvError {
				select {
				case replies <- struct{}{}:
				default:
				}
			}
		}
	}()
	daemonLost := false
	for {
		select {
		case s := <-sigs:
			_ = cmd.Process.Signal(s)
		case <-lost:
			if !daemonLost {
				daemonLost = true
				fmt.Fprintln(os.Stderr, "devpool: daemon との接続が切れたため chrome-devtools MCP を終了します")
				_ = cmd.Process.Signal(syscall.SIGTERM)
				go func() {
					time.Sleep(5 * time.Second)
					_ = cmd.Process.Kill()
				}()
			}
		case err := <-done:
			if !daemonLost {
				_ = conn.Send(ipc.Request{Op: "mcp.close", Version: ipc.ProtocolVersion, Params: mustJSON(map[string]any{"id": opened.ID})})
				// mcp.close の応答を短く待つ（届かなくても接続を閉じれば daemon が回収する）
				select {
				case <-replies:
				case <-lost:
				case <-time.After(2 * time.Second):
				}
			}
			code := exitCodeOf(err)
			if daemonLost && code == 0 {
				code = core.ExitUnavailable
			}
			return code
		}
	}
}

// exitCodeOf は子の終了状態を終了コードにする（シグナルなら 128+番号）。
func exitCodeOf(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		return ee.ExitCode()
	}
	return 1
}
