package integrate

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// 行の継続（"\" + 改行）は語を区切らず、空の語も作らない。空の語は空文字列の引数に化け、
// vitest などでは「すべてに一致するフィルター」として意味が変わる。
func TestLexShellLineContinuation(t *testing.T) {
	got, err := ShellWords("pnpm vitest run \\\n  src/a.test.ts")
	if err != nil || !reflect.DeepEqual(got, []string{"pnpm", "vitest", "run", "src/a.test.ts"}) {
		t.Fatalf("ShellWords = %q %v", got, err)
	}
	got, err = ShellWords("pnpm test --run=src/a\\\nb.test.ts")
	if err != nil || !reflect.DeepEqual(got, []string{"pnpm", "test", "--run=src/ab.test.ts"}) {
		t.Fatalf("語の途中の継続: %q %v", got, err)
	}
	// フックが classify に渡すコマンドにも空の引数が入らない。
	c := &shimClassifier{}
	ClaudePreToolUse(hookInputJSON(t, "Bash", "cd lib && \\\n  pnpm test \\\n    --run src/a.test.ts", "/wt/be"), c.classify)
	want := [][2]string{{"pnpm test --run src/a.test.ts", "/wt/be/lib"}}
	if !reflect.DeepEqual(c.calls, want) {
		t.Fatalf("calls: %q", c.calls)
	}
}

// rewrite で埋め込む devpool のコマンドは引用する（空白を含む絶対パスでも 1 語のまま）。
func TestClaudePreToolUseRewriteQuotesDevpoolCommand(t *testing.T) {
	dp := "/fixture/x/My Tools/devpool"
	c := &shimClassifier{}
	out, _ := ClaudePreToolUseWith(hookInputJSON(t, "Bash", "pnpm typecheck", "/wt"), HookOptions{Mode: HookRewrite, DevpoolCommand: dp}, c.classify)
	h := parseHook(t, out)
	if h.HookSpecificOutput == nil || h.HookSpecificOutput.PermissionDecision != "allow" {
		t.Fatalf("rewrite されるべき: %s", out)
	}
	cmd, _ := h.HookSpecificOutput.UpdatedInput["command"].(string)
	words, err := ShellWords(cmd)
	if err != nil || len(words) < 5 || words[0] != dp || words[1] != "run" || words[2] != "--from-hook" || words[3] != "--" || words[4] != "pnpm" {
		t.Fatalf("書き換え後のコマンド %q → %q %v", cmd, words, err)
	}
	// 助言の文面のコマンドも引用する。
	out, _ = ClaudePreToolUseWith(hookInputJSON(t, "Bash", "pnpm typecheck", "/wt"), HookOptions{DevpoolCommand: dp}, c.classify)
	if h := parseHook(t, out); !strings.Contains(h.HookSpecificOutput.AdditionalContext, "'"+dp+"' run -- pnpm typecheck") {
		t.Fatalf("助言: %s", out)
	}
}

// allow は権限確認を省くため、ファイルを書けるコマンド（uniq IN OUT、sort -o）を含むなら書き換えない。
func TestClaudePreToolUseRewriteRejectsWritingCommands(t *testing.T) {
	for _, cmd := range []string{
		"pnpm typecheck 2>&1 | uniq /dev/null /tmp/victim",
		"pnpm typecheck 2>&1 | sort -o /tmp/victim",
		"pnpm typecheck 2>&1 | sort --compress-program=sh",
	} {
		c := &shimClassifier{}
		out, _ := ClaudePreToolUseWith(hookInputJSON(t, "Bash", cmd, "/wt"), HookOptions{Mode: HookRewrite}, c.classify)
		h := parseHook(t, out)
		if h.HookSpecificOutput == nil || h.HookSpecificOutput.PermissionDecision != "" || h.HookSpecificOutput.UpdatedInput != nil {
			t.Errorf("%q は advise に落ちるべき: %s", cmd, out)
		}
	}
}

// 助言で提案するコマンドは元のテキストを使い、$VAR などを引用し直さない（引用すると展開されず意味が変わる）。
func TestClaudePreToolUseAdviseKeepsOriginalText(t *testing.T) {
	c := &shimClassifier{}
	out, _ := ClaudePreToolUse(hookInputJSON(t, "Bash", `pnpm test --run "$FILE" 2>&1 | tail -5`, "/wt"), c.classify)
	h := parseHook(t, out)
	if h.HookSpecificOutput == nil || !strings.Contains(h.HookSpecificOutput.AdditionalContext, "`devpool run -- pnpm test --run \"$FILE\"`") {
		t.Fatalf("助言: %s", out)
	}
}

// 利用者が devpool の要素（同じ matcher）にフックを足した後の Revert は、devpool のフックだけを外す。
func TestClaudeHookRevertKeepsUserHookInSameEntry(t *testing.T) {
	env := testEnv(t)
	path := filepath.Join(env.Home, ".claude", "settings.json")
	put(t, path, readTestdata(t, "settings.json"), 0o600)
	plan, err := PlanItem(env, ItemClaudeHook)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyItem(env, plan); err != nil {
		t.Fatal(err)
	}
	// devpool が追加した要素の hooks 配列に利用者のフックを足す（/hooks で同じ matcher に追加した状態）。
	var doc map[string]any
	applied := mustRead(t, path)
	if err := json.Unmarshal(applied, &doc); err != nil {
		t.Fatal(err)
	}
	cmd := HookCommand(env.DevpoolBin)
	quoted, _ := json.Marshal(cmd)
	i := strings.Index(string(applied), string(quoted))
	if i < 0 {
		t.Fatalf("適用後に devpool のフックが無い: %s", applied)
	}
	j := i + strings.Index(string(applied[i:]), "}") + 1
	modified := string(applied[:j]) + `, {"type": "command", "command": "user-hook"}` + string(applied[j:])
	put(t, path, []byte(modified), 0o600)

	res, err := RevertItem(env, ItemClaudeHook)
	if err != nil || res.Action != "inverse-edit" {
		t.Fatalf("revert: %+v %v", res, err)
	}
	after := mustRead(t, path)
	if strings.Contains(string(after), string(quoted)) {
		t.Fatalf("devpool のフックが残っている: %s", after)
	}
	// 期待: 元の内容 + matcher "Bash" の要素に利用者のフックだけが残る。
	var got, orig map[string]any
	if err := json.Unmarshal(after, &got); err != nil {
		t.Fatalf("逆編集の結果が JSON ではない: %v\n%s", err, after)
	}
	if err := json.Unmarshal(readTestdata(t, "settings.json"), &orig); err != nil {
		t.Fatal(err)
	}
	ptu := orig["hooks"].(map[string]any)["PreToolUse"].([]any)
	orig["hooks"].(map[string]any)["PreToolUse"] = append(ptu, map[string]any{
		"matcher": "Bash",
		"hooks":   []any{map[string]any{"type": "command", "command": "user-hook"}},
	})
	if !reflect.DeepEqual(got, orig) {
		gb, _ := json.MarshalIndent(got, "", "  ")
		t.Fatalf("利用者のフック以外は元に戻り、利用者のフックは残るべき:\n%s", gb)
	}
}

// 計画を作ったときと違う devpool の実行ファイル・シムの場所では適用しない（表示した差分と違う内容を書かない）。
func TestApplyRefusesDifferentEnvThanPlan(t *testing.T) {
	env := testEnv(t)
	path := filepath.Join(env.Home, ".codex", "config.toml")
	orig := readTestdata(t, "config.toml")
	put(t, path, orig, 0o600)
	plan, err := PlanItem(env, ItemMCPCodex)
	if err != nil {
		t.Fatal(err)
	}
	// JSON で保存して読み直す（別のプロセスで適用する想定）。
	b, _ := json.Marshal(plan)
	var loaded Plan
	if err := json.Unmarshal(b, &loaded); err != nil {
		t.Fatal(err)
	}
	other := env
	other.DevpoolBin = "/other/devpool"
	if _, err := ApplyItem(other, loaded); !errors.Is(err, ErrChangedSincePlan) {
		t.Fatalf("DevpoolBin が違えば ErrChangedSincePlan: %v", err)
	}
	if string(mustRead(t, path)) != string(orig) {
		t.Fatal("拒否したのにファイルが変わった")
	}
	if _, err := ApplyItem(env, loaded); err != nil {
		t.Fatalf("同じ環境なら適用できる: %v", err)
	}

	// pnpm-shim: シムの場所が違えば適用しない。
	env2 := testEnv(t)
	shimA := filepath.Join(env2.Home, "shims-a", "pnpm")
	shimB := filepath.Join(env2.Home, "shims-b", "pnpm")
	for _, s := range []string{shimA, shimB} {
		put(t, s, []byte("#!/bin/sh\n"), 0o755)
	}
	wrapper := filepath.Join(env2.Home, ".config", "example-tools", "pnpm")
	put(t, wrapper, []byte("#!/bin/sh\n"), 0o755)
	link := filepath.Join(env2.Home, ".local", "bin", "pnpm")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(wrapper, link); err != nil {
		t.Fatal(err)
	}
	env2.ShimPath = shimA
	p2, err := PlanItem(env2, ItemPnpmShim)
	if err != nil {
		t.Fatal(err)
	}
	env2.ShimPath = shimB
	if _, err := ApplyItem(env2, p2); !errors.Is(err, ErrChangedSincePlan) {
		t.Fatalf("ShimPath が違えば ErrChangedSincePlan: %v", err)
	}
	if tgt, _ := os.Readlink(link); tgt != wrapper {
		t.Fatalf("拒否したのにリンクが変わった: %s", tgt)
	}
}

// 計画の差分（文脈行を含む）と手作業のコマンドに、他の設定の秘密情報を出さない。適用する内容はマスクしない。
func TestPlanMasksSecrets(t *testing.T) {
	const secret = "abcdef0123456789secret"
	env := testEnv(t)
	cj := `{
  "mcpServers": {
    "chrome-devtools": {
      "type": "stdio",
      "command": "/usr/bin/node",
      "args": ["x.js"],
      "env": {
        "SAMPLE_API_KEY": "` + secret + `"
      },
      "headers": {"X-Api-Key": "` + secret + `"}
    }
  }
}
`
	cpath := filepath.Join(env.Home, ".claude.json")
	put(t, cpath, []byte(cj), 0o600)
	plan, err := PlanItem(env, ItemMCPClaude)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(plan.Diff, secret) || strings.Contains(strings.Join(plan.Commands, "\n"), secret) || strings.Contains(plan.Text(), secret) {
		t.Fatalf("計画に秘密情報が出ている:\n%s", plan.Text())
	}
	if !strings.Contains(plan.Diff, `"SAMPLE_API_KEY": "***"`) {
		t.Fatalf("マスクした行が差分に無い:\n%s", plan.Diff)
	}
	if !strings.Contains(strings.Join(plan.Notes, "\n"), "***") {
		t.Fatalf("手作業のコマンドをマスクしたことを注意書きに示すべき: %v", plan.Notes)
	}
	if _, err := ApplyItem(env, plan); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(mustRead(t, cpath)), secret); n != 2 {
		t.Fatalf("適用後のファイルの秘密情報が変わった（%d 個）", n)
	}

	// TOML: chrome-devtools の前の表と直後の env の値も文脈行に出る。
	env2 := testEnv(t)
	toml := "[mcp_servers.other.env]\nGITHUB_TOKEN = '" + secret + "'\n\n[mcp_servers.chrome-devtools]\ncommand = \"/usr/bin/node\"\nargs = [\"x.js\"]\nenv = { API_TOKEN = \"" + secret + "\" }\n"
	tpath := filepath.Join(env2.Home, ".codex", "config.toml")
	put(t, tpath, []byte(toml), 0o600)
	p2, err := PlanItem(env2, ItemMCPCodex)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(p2.Diff, secret) {
		t.Fatalf("TOML の差分に秘密情報が出ている:\n%s", p2.Diff)
	}
}

func TestMaskLine(t *testing.T) {
	cases := []struct{ in, want string }{
		{`      "SAMPLE_API_KEY": "abc",`, `      "SAMPLE_API_KEY": "***",`},
		{`"Authorization": "Basic Zm9vOmJhcg=="`, `"Authorization": "***"`},
		{`API_TOKEN = "x" # c`, `API_TOKEN = "***" # c`},
		{`env = { SECRET_X = 'y', MODE = "dev" }`, `env = { SECRET_X = '***', MODE = "dev" }`},
		{`"command": "/usr/bin/node",`, `"command": "/usr/bin/node",`},
		{`"args": ["--executable-path=/a b/Chrome", "--isolated"],`, `"args": ["--executable-path=/a b/Chrome", "--isolated"],`},
		{`trusted_hash = "sha256:0000"`, `trusted_hash = "sha256:0000"`},
	}
	for _, tc := range cases {
		if got := maskLine(tc.in); got != tc.want {
			t.Errorf("maskLine(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// 案内の検証レベルのコマンドは cmd/devpool の実際のサブコマンド（recommend）に合わせる。
func TestAgentGuideLevelCommand(t *testing.T) {
	g := AgentGuide(GuideOptions{})
	if !strings.Contains(g, "`devpool recommend`") || strings.Contains(g, "devpool level") {
		t.Fatalf("案内の検証レベルのコマンド: %s", g)
	}
	if g := AgentGuide(GuideOptions{DevpoolCommand: "/x/devpool"}); !strings.Contains(g, "`/x/devpool recommend`") {
		t.Fatalf("DevpoolCommand を反映するべき: %s", g)
	}
}
