package integrate

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestClaudeLaunch(t *testing.T) {
	env := testEnv(t)
	orig := readTestdata(t, "claude.json")
	put(t, filepath.Join(env.Home, ".claude.json"), orig, 0o600)
	argv, files, err := ClaudeLaunch(env.Home, env.DevpoolBin, LaunchOptions{DataDir: env.DataDir, SessionID: "s/1", Cwd: "/fixture/example/work/app", ExtraArgs: []string{"--resume"}})
	if err != nil {
		t.Fatal(err)
	}
	wantPath := filepath.Join(env.DataDir, "agents", "claude-mcp-s_1.json")
	if len(files) != 1 || files[wantPath] == nil {
		t.Fatalf("files: %v", files)
	}
	if _, err := os.Stat(env.DataDir); err == nil {
		t.Fatal("ClaudeLaunch はファイルを書かない")
	}
	if argv[0] != "claude" || argv[1] != "--mcp-config" || argv[2] != wantPath || argv[3] != "--strict-mcp-config" || argv[4] != "--append-system-prompt" || argv[len(argv)-1] != "--resume" {
		t.Fatalf("argv: %q", argv[:4])
	}
	guide := argv[5]
	for _, want := range []string{"devpool result <id> --wait", "devpool run -- pnpm", "検証レベル"} {
		if !strings.Contains(guide, want) {
			t.Errorf("案内に %q が無い", want)
		}
	}

	var gen struct {
		MCPServers map[string]map[string]any `json:"mcpServers"`
	}
	if err := json.Unmarshal(files[wantPath], &gen); err != nil {
		t.Fatal(err)
	}
	var src struct {
		MCPServers map[string]map[string]any `json:"mcpServers"`
	}
	_ = json.Unmarshal(orig, &src)
	if len(gen.MCPServers) != 4 { // user の 3 つ + local スコープの local-only
		t.Fatalf("servers: %v", keys(gen.MCPServers))
	}
	for _, name := range []string{"sample-local", "sample-remote"} {
		if !reflect.DeepEqual(gen.MCPServers[name], src.MCPServers[name]) {
			t.Errorf("%s が変わった: %v", name, gen.MCPServers[name])
		}
	}
	cd := gen.MCPServers[MCPServerName]
	if cd["command"] != env.DevpoolBin || cd["alwaysLoad"] != true || cd["type"] != "stdio" {
		t.Fatalf("chrome-devtools: %v", cd)
	}
	args := cd["args"].([]any)
	origArgs := src.MCPServers[MCPServerName]["args"].([]any)
	want := append([]any{"mcp", MCPServerName, "--", src.MCPServers[MCPServerName]["command"]}, origArgs...)
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("args: %v", args)
	}
	if gen.MCPServers["local-only"]["command"] != "/usr/bin/true" {
		t.Fatal("local スコープのサーバーが無い")
	}

	// 既に包まれていれば二重に包まない。~/.claude.json が無ければ空。
	put(t, filepath.Join(env.Home, ".claude.json"), []byte(`{"mcpServers":{"chrome-devtools":{"command":"/x/devpool","args":["mcp","chrome-devtools","--","node","a.js"]}}}`), 0o600)
	_, files, err = ClaudeLaunch(env.Home, env.DevpoolBin, LaunchOptions{DataDir: env.DataDir, SessionID: "s2", NoGuide: true})
	if err != nil || !strings.Contains(string(files[filepath.Join(env.DataDir, "agents", "claude-mcp-s2.json")]), `"/x/devpool"`) {
		t.Fatalf("二重に包んだ: %v %s", err, files)
	}
	empty := t.TempDir()
	argv, files, err = ClaudeLaunch(empty, env.DevpoolBin, LaunchOptions{SessionID: "s3", NoGuide: true, ClaudeBin: "/opt/homebrew/bin/claude"})
	if err != nil || len(argv) != 4 || argv[0] != "/opt/homebrew/bin/claude" {
		t.Fatalf("空: %q %v", argv, err)
	}
	if _, _, err := ClaudeLaunch(env.Home, "devpool", LaunchOptions{}); err == nil {
		t.Fatal("相対の devpoolBin は拒否")
	}
}

func TestClaudeLaunchProjectMCPJSON(t *testing.T) {
	env := testEnv(t)
	cwd := filepath.Join(env.Home, "repo")
	put(t, filepath.Join(cwd, ".mcp.json"), []byte(`{"mcpServers":{"approved":{"command":"a"},"pending":{"command":"b"}}}`), 0o600)
	cfg := `{"mcpServers":{},"projects":{"` + cwd + `":{"enabledMcpjsonServers":["approved"],"mcpServers":{}}}}`
	put(t, filepath.Join(env.Home, ".claude.json"), []byte(cfg), 0o600)
	_, files, err := ClaudeLaunch(env.Home, env.DevpoolBin, LaunchOptions{DataDir: env.DataDir, SessionID: "p", Cwd: cwd, IncludeProjectMCPJSON: true})
	if err != nil {
		t.Fatal(err)
	}
	var gen struct {
		MCPServers map[string]any `json:"mcpServers"`
	}
	for _, b := range files {
		_ = json.Unmarshal(b, &gen)
	}
	if _, ok := gen.MCPServers["approved"]; !ok {
		t.Fatal("承認済みの .mcp.json のサーバーが無い")
	}
	if _, ok := gen.MCPServers["pending"]; ok {
		t.Fatal("未承認のサーバーを含めた")
	}
}

func keys(m map[string]map[string]any) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// cValue は argv の -c key=value から key の値を取り出す。
func cValue(t *testing.T, argv []string, key string) (string, bool) {
	t.Helper()
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == "-c" && strings.HasPrefix(argv[i+1], key+"=") {
			return strings.TrimPrefix(argv[i+1], key+"="), true
		}
	}
	return "", false
}

func TestCodexLaunch(t *testing.T) {
	env := testEnv(t)
	put(t, filepath.Join(env.Home, ".codex", "config.toml"), readTestdata(t, "config.toml"), 0o600)
	// 空白と引用符を含む devpool のパスでも TOML として正しく引用される。
	bin := filepath.Join(env.Home, "my tools", `dev"pool`, "devpool")
	argv, err := CodexLaunch(env.Home, bin, LaunchOptions{ExtraArgs: []string{"exec", "hi"}})
	if err != nil {
		t.Fatal(err)
	}
	if argv[0] != "codex" || argv[len(argv)-2] != "exec" {
		t.Fatalf("argv: %q", argv)
	}
	cmdV, ok := cValue(t, argv, "mcp_servers.chrome-devtools.command")
	if !ok {
		t.Fatal("command の上書きが無い")
	}
	if got, err := decodeTOMLString(cmdV); err != nil || got != bin {
		t.Fatalf("command: %q %v", got, err)
	}
	argsV, _ := cValue(t, argv, "mcp_servers.chrome-devtools.args")
	got, err := decodeTOMLStringArray(argsV)
	if err != nil || got[0] != "mcp" || got[3] != "/fixture/runtime/bin/node" || got[len(got)-1] != "--no-usage-statistics" || len(got) != 8 {
		t.Fatalf("args: %q %v", got, err)
	}
	di, ok := cValue(t, argv, "developer_instructions")
	if !ok {
		t.Fatal("developer_instructions が無い")
	}
	if s, err := decodeTOMLString(di); err != nil || !strings.Contains(s, "devpool result <id> --wait") {
		t.Fatalf("instructions: %v", err)
	}

	// 既存の developer_instructions には追記する。包まれていれば上書きしない。
	cfg := "developer_instructions = \"既存の指示\"\n\n[mcp_servers.chrome-devtools]\ncommand = \"/x/devpool\"\nargs = [\"mcp\", \"chrome-devtools\", \"--\", \"node\"]\n"
	put(t, filepath.Join(env.Home, ".codex", "config.toml"), []byte(cfg), 0o600)
	argv, err = CodexLaunch(env.Home, env.DevpoolBin, LaunchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cValue(t, argv, "mcp_servers.chrome-devtools.command"); ok {
		t.Fatal("包まれているのに上書きした")
	}
	di, _ = cValue(t, argv, "developer_instructions")
	if s, _ := decodeTOMLString(di); !strings.HasPrefix(s, "既存の指示\n\n# devpool") {
		t.Fatalf("追記: %q", s)
	}
	// 複数行の developer_instructions は読めないので上書きしない。
	put(t, filepath.Join(env.Home, ".codex", "config.toml"), []byte("developer_instructions = \"\"\"\nmulti\n\"\"\"\n"), 0o600)
	argv, _ = CodexLaunch(env.Home, env.DevpoolBin, LaunchOptions{})
	if _, ok := cValue(t, argv, "developer_instructions"); ok {
		t.Fatal("読めない既存の指示を上書きした")
	}
	// 設定ファイルが無くても起動できる。
	argv, err = CodexLaunch(t.TempDir(), env.DevpoolBin, LaunchOptions{NoGuide: true, CodexBin: "/opt/homebrew/bin/codex"})
	if err != nil || len(argv) != 1 {
		t.Fatalf("設定なし: %q %v", argv, err)
	}
}
