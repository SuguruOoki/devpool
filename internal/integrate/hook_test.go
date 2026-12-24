package integrate

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/SuguruOoki/devpool/internal/shim"
)

func hookInputJSON(t *testing.T, tool, command, cwd string) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"session_id":      "sess-1",
		"transcript_path": "/tmp/x.jsonl",
		"cwd":             cwd,
		"hook_event_name": "PreToolUse",
		"tool_name":       tool,
		"tool_input":      map[string]any{"command": command, "description": "型検査", "timeout": 600000},
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// shimClassifier は実際の shim.Classify を使う分類関数（呼び出しを記録する）。
type shimClassifier struct {
	calls [][2]string
}

func (c *shimClassifier) classify(cmd, cwd string) (bool, string) {
	c.calls = append(c.calls, [2]string{cmd, cwd})
	argv, err := ShellWords(cmd)
	if err != nil || len(argv) == 0 {
		return false, ""
	}
	d := shim.Classify(argv[1:], cwd, nil, "", nil)
	return d.Action == shim.ActionRoute, string(d.Kind)
}

type hookOut struct {
	HookSpecificOutput *struct {
		HookEventName            string         `json:"hookEventName"`
		PermissionDecision       string         `json:"permissionDecision"`
		PermissionDecisionReason string         `json:"permissionDecisionReason"`
		UpdatedInput             map[string]any `json:"updatedInput"`
		AdditionalContext        string         `json:"additionalContext"`
	} `json:"hookSpecificOutput"`
}

func parseHook(t *testing.T, out []byte) hookOut {
	t.Helper()
	if !json.Valid(out) {
		t.Fatalf("出力が JSON ではない: %s", out)
	}
	var h hookOut
	if err := json.Unmarshal(out, &h); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestClaudePreToolUseAdvise(t *testing.T) {
	c := &shimClassifier{}
	out, code := ClaudePreToolUse(hookInputJSON(t, "Bash", "pnpm typecheck", "/wt/be/lib"), c.classify)
	h := parseHook(t, out)
	if code != 0 || h.HookSpecificOutput == nil || h.HookSpecificOutput.HookEventName != "PreToolUse" {
		t.Fatalf("out=%s code=%d", out, code)
	}
	hs := h.HookSpecificOutput
	if hs.PermissionDecision != "" || hs.UpdatedInput != nil {
		t.Fatal("advise は判断も書き換えもしない")
	}
	if !strings.Contains(hs.AdditionalContext, "devpool run -- pnpm typecheck") || !strings.Contains(hs.AdditionalContext, "typecheck-full") {
		t.Fatalf("助言: %s", hs.AdditionalContext)
	}
	if !reflect.DeepEqual(c.calls, [][2]string{{"pnpm typecheck", "/wt/be/lib"}}) {
		t.Fatalf("calls: %v", c.calls)
	}
	// シムが有効なときは文面が変わる。
	out, _ = ClaudePreToolUseWith(hookInputJSON(t, "Bash", "pnpm test", "/wt"), HookOptions{ShimActive: true}, c.classify)
	if h := parseHook(t, out); !strings.Contains(h.HookSpecificOutput.AdditionalContext, "シム") {
		t.Fatalf("shim 有効の文面: %s", out)
	}
}

func TestClaudePreToolUseNoop(t *testing.T) {
	cases := []struct {
		name, tool, cmd string
	}{
		{"Bash 以外", "Read", "pnpm typecheck"},
		{"pnpm 以外", "Bash", "git status && ls -la"},
		{"install は回さない", "Bash", "pnpm install --frozen-lockfile"},
		{"watch は回さない", "Bash", "pnpm test:watch"},
		{"既に devpool", "Bash", "devpool run -- pnpm typecheck"},
		{"空", "Bash", "   "},
		{"引用が閉じていない", "Bash", "pnpm test 'oops"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &shimClassifier{}
			out, code := ClaudePreToolUse(hookInputJSON(t, tc.tool, tc.cmd, "/wt"), c.classify)
			if code != 0 || strings.TrimSpace(string(out)) != "{}" {
				t.Fatalf("out=%s code=%d", out, code)
			}
		})
	}
	if out, code := ClaudePreToolUse([]byte("not json"), nil); code != 0 || strings.TrimSpace(string(out)) != "{}" {
		t.Fatalf("不正な入力: %s %d", out, code)
	}
}

func TestClaudePreToolUseCwdTracking(t *testing.T) {
	c := &shimClassifier{}
	ClaudePreToolUse(hookInputJSON(t, "Bash", `cd lib && NODE_OPTIONS=--max-old-space-size=4096 pnpm test --run "src/a b.test.ts"`, "/wt/be"), c.classify)
	want := [][2]string{{`pnpm test --run 'src/a b.test.ts'`, "/wt/be/lib"}}
	if !reflect.DeepEqual(c.calls, want) {
		t.Fatalf("calls: %v", c.calls)
	}
	c = &shimClassifier{}
	ClaudePreToolUseWith(hookInputJSON(t, "Bash", "cd ~/repo; pnpm -C lib typecheck", "/elsewhere"), HookOptions{Home: "/fixture/x"}, c.classify)
	if !reflect.DeepEqual(c.calls, [][2]string{{"pnpm -C lib typecheck", "/fixture/x/repo"}}) {
		t.Fatalf("calls: %v", c.calls)
	}
	// cd の先が分からなければ元の cwd を使う。
	c = &shimClassifier{}
	ClaudePreToolUse(hookInputJSON(t, "Bash", "cd $DIR && pnpm lint", "/wt"), c.classify)
	if !reflect.DeepEqual(c.calls, [][2]string{{"pnpm lint", "/wt"}}) {
		t.Fatalf("calls: %v", c.calls)
	}
}

func TestClaudePreToolUseRewrite(t *testing.T) {
	rewrite := HookOptions{Mode: HookRewrite}
	cases := []struct {
		name, cmd, want string // want が空なら advise に落ちる
	}{
		{"単純", "pnpm typecheck", "devpool run --from-hook -- pnpm typecheck"},
		{"cd と出力の絞り込み", "cd lib && pnpm typecheck 2>&1 | tail -50", "cd lib && devpool run --from-hook -- pnpm typecheck 2>&1 | tail -50"},
		{"環境変数の代入", "FOO=1 pnpm test --run", "FOO=1 devpool run --from-hook -- pnpm test --run"},
		{"引用を保つ", `pnpm test --run "src/a b.test.ts"`, `devpool run --from-hook -- pnpm test --run "src/a b.test.ts"`},
		{"他のコマンドを含む", "pnpm test && rm -rf build", ""},
		{"コマンド置換", "pnpm test $(git diff --name-only)", ""},
		{"バックグラウンド", "pnpm typecheck &", ""},
		{"ファイルへのリダイレクト", "pnpm typecheck > out.txt", ""},
		{"2 つの重い処理", "pnpm typecheck && pnpm test", ""},
		{"|| の後ろ", "true || pnpm test", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &shimClassifier{}
			out, code := ClaudePreToolUseWith(hookInputJSON(t, "Bash", tc.cmd, "/wt"), rewrite, c.classify)
			h := parseHook(t, out)
			if code != 0 || h.HookSpecificOutput == nil {
				t.Fatalf("out=%s", out)
			}
			hs := h.HookSpecificOutput
			if tc.want == "" {
				if hs.UpdatedInput != nil || hs.PermissionDecision != "" || hs.AdditionalContext == "" {
					t.Fatalf("advise に落ちるべき: %s", out)
				}
				return
			}
			if hs.PermissionDecision != "allow" || hs.UpdatedInput["command"] != tc.want {
				t.Fatalf("rewrite: %s", out)
			}
			if hs.UpdatedInput["description"] != "型検査" || hs.UpdatedInput["timeout"] != float64(600000) {
				t.Fatalf("他の tool_input を保つべき: %v", hs.UpdatedInput)
			}
		})
	}
}

func TestShellWordsAndLexer(t *testing.T) {
	got, err := ShellWords(`pnpm --filter "@example/web" test -- --run 'a b' c\ d`)
	if err != nil || !reflect.DeepEqual(got, []string{"pnpm", "--filter", "@example/web", "test", "--", "--run", "a b", "c d"}) {
		t.Fatalf("ShellWords = %q %v", got, err)
	}
	for _, bad := range []string{"a && b", "a | b", "a > f", "a $(b)", "a 'x"} {
		if _, err := ShellWords(bad); err == nil {
			t.Errorf("ShellWords(%q) はエラーであるべき", bad)
		}
	}
	segs, ok := lexShell("cd x && pnpm test 2>&1 | tail -n 5 # comment\necho done")
	if !ok || len(segs) != 4 {
		t.Fatalf("segs: %+v", segs)
	}
	if segs[1].redirs[0] != "2>&1" || segs[1].opAfter != "|" || segs[2].words[0].text != "tail" || segs[3].opBefore != ";" {
		t.Fatalf("segs: %+v", segs)
	}
	segs, _ = lexShell("pnpm test >/dev/null 2>/dev/null")
	if !reflect.DeepEqual(segs[0].redirs, []string{">/dev/null", "2>/dev/null"}) {
		t.Fatalf("redirs: %q", segs[0].redirs)
	}
	segs, _ = lexShell("(cd x && pnpm test)")
	for _, s := range segs {
		if !s.complex {
			t.Fatal("サブシェルは complex")
		}
	}
}
