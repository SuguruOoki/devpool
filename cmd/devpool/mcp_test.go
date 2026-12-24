package main

import (
	"reflect"
	"testing"
)

func TestPlanMCP(t *testing.T) {
	const script = "/fixture/u/.local/share/chrome-devtools/node_modules/chrome-devtools-mcp/out/Default/gen/src/bin/chrome-devtools-mcp.js"
	const beta = "/fixture/u/.local/share/chrome-devtools/Google Chrome Beta.app/Contents/MacOS/Google Chrome Beta"
	cases := []struct {
		name      string
		orig      []string
		args      []string
		engine    string
		exe       string
		headless  bool
		unmanaged bool
	}{
		{
			name:   "利用者の設定（Chrome Beta・isolated・統計なし）",
			orig:   []string{"node", script, "--executable-path=" + beta, "--isolated", "--no-usage-statistics"},
			args:   []string{"node", script, "--no-usage-statistics"},
			engine: "chrome-beta", exe: beta,
		},
		{
			name:   "値を次の要素で渡す形と camelCase",
			orig:   []string{"node", script, "--executablePath", beta, "--isolated", "true", "--slim"},
			args:   []string{"node", script, "--slim"},
			engine: "chrome-beta", exe: beta,
		},
		{
			name:   "1 文字の別名 -e",
			orig:   []string{"node", script, "-e", beta},
			args:   []string{"node", script},
			engine: "chrome-beta", exe: beta,
		},
		{
			name:   "npx と channel=beta と headless",
			orig:   []string{"npx", "-y", "chrome-devtools-mcp@latest", "--channel=beta", "--headless"},
			args:   []string{"npx", "-y", "chrome-devtools-mcp@latest"},
			engine: "chrome-beta", exe: "/Applications/Google Chrome Beta.app/Contents/MacOS/Google Chrome Beta", headless: true,
		},
		{
			name: "headless false を値で渡す",
			orig: []string{"node", script, "--headless", "false", "--isolated=false"},
			args: []string{"node", script},
		},
		{
			name: "--no-isolated も外す",
			orig: []string{"node", script, "--no-isolated", "--log-file", "/tmp/x.log"},
			args: []string{"node", script, "--log-file", "/tmp/x.log"},
		},
		{
			name: "ランタイムの -e は MCP の引数として扱わない",
			orig: []string{"node", "-e", "1", script},
			args: []string{"node", "-e", "1", script},
		},
		{
			name: "明示が無ければ設定の engine を使う",
			orig: []string{"chrome-devtools-mcp"},
			args: []string{"chrome-devtools-mcp"},
		},
		{
			name: "CrUX への送信は明示されていても止める",
			orig: []string{"node", script, "--performance-crux", "--no-performance-crux=false"},
			args: []string{"node", script},
		},
		{name: "既存ブラウザへの接続は管理しない", orig: []string{"node", script, "--browser-url", "http://127.0.0.1:9222"}, unmanaged: true},
		{name: "ws-endpoint は管理しない", orig: []string{"node", script, "-w", "ws://127.0.0.1:1/x"}, unmanaged: true},
		{name: "プロファイル指定は管理しない", orig: []string{"node", script, "--user-data-dir=/tmp/p"}, unmanaged: true},
		{name: "起動引数の指定は管理しない", orig: []string{"node", script, "--chrome-arg=--foo"}, unmanaged: true},
		{name: "設定ファイルの指定は管理しない", orig: []string{"node", script, "--config", "/tmp/c.json"}, unmanaged: true},
		{name: "未知の channel", orig: []string{"node", script, "--channel=nightly"}, unmanaged: true},
		{name: "種類を判定できない実行ファイル", orig: []string{"node", script, "--executable-path=/opt/brave/brave"}, unmanaged: true},
		{name: "本体が見当たらない", orig: []string{"node", "server.js"}, unmanaged: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := planMCP(c.orig)
			if c.unmanaged {
				if p.Unmanaged == "" {
					t.Fatalf("Unmanaged が空: %+v", p)
				}
				return
			}
			if p.Unmanaged != "" {
				t.Fatalf("Unmanaged = %q", p.Unmanaged)
			}
			want := append(append([]string(nil), c.args...), "--no-performance-crux")
			if !reflect.DeepEqual(p.Args, want) {
				t.Errorf("Args = %q, want %q", p.Args, want)
			}
			if p.Engine != c.engine || p.ExePath != c.exe || p.Headless != c.headless {
				t.Errorf("engine=%q exe=%q headless=%v, want %q %q %v", p.Engine, p.ExePath, p.Headless, c.engine, c.exe, c.headless)
			}
		})
	}
}

func TestCamelName(t *testing.T) {
	for in, want := range map[string]string{"executable-path": "executablePath", "executablePath": "executablePath", "ignore-default-chrome-arg": "ignoreDefaultChromeArg", "isolated": "isolated"} {
		if got := camelName(in); got != want {
			t.Errorf("camelName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestEngineForPath(t *testing.T) {
	for in, want := range map[string]string{
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome":                                             "chrome",
		"/x/Google Chrome Beta.app/Contents/MacOS/Google Chrome Beta":                                              "chrome-beta",
		"/x/chromium-1200/chrome-mac-arm64/Google Chrome for Testing.app/Contents/MacOS/Google Chrome for Testing": "chromium",
		"/x/chromium_headless_shell-1200/chrome-headless-shell-mac-arm64/chrome-headless-shell":                    "headless-shell",
		"/opt/other": "",
	} {
		if got := engineForPath(in); got != want {
			t.Errorf("engineForPath(%q) = %q, want %q", in, got, want)
		}
	}
}
