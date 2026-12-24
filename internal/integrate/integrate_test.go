package integrate

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// testEnv は一時 HOME に合成した設定ファイルを置いた環境を作る。実際の ~ には一切触れない。
func testEnv(t *testing.T) Env {
	t.Helper()
	home := t.TempDir()
	tick := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	return Env{
		Home:       home,
		DataDir:    filepath.Join(home, "devpool-data"),
		DevpoolBin: filepath.Join(home, "bin", "devpool"),
		Now: func() time.Time {
			tick = tick.Add(time.Second)
			return tick
		},
	}
}

func readTestdata(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func put(t *testing.T, path string, data []byte, perm os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, perm); err != nil {
		t.Fatal(err)
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type fixture struct {
	item ItemName
	rel  string // Home からの相対パス
	data string // testdata のファイル名
}

var textFixtures = []fixture{
	{ItemMCPClaude, ".claude.json", "claude.json"},
	{ItemMCPCodex, ".codex/config.toml", "config.toml"},
	{ItemClaudeHook, ".claude/settings.json", "settings.json"},
}

// changedRegion は a と b の共通の先頭・末尾を除いた範囲（a 側の開始・終了）。
func changedRegion(a, b []byte) (int, int) {
	p := 0
	for p < len(a) && p < len(b) && a[p] == b[p] {
		p++
	}
	s := 0
	for s < len(a)-p && s < len(b)-p && a[len(a)-1-s] == b[len(b)-1-s] {
		s++
	}
	return p, len(a) - s
}

func TestPlanApplyRevertRoundTrip(t *testing.T) {
	for _, fx := range textFixtures {
		t.Run(string(fx.item), func(t *testing.T) {
			env := testEnv(t)
			path := filepath.Join(env.Home, fx.rel)
			orig := readTestdata(t, fx.data)
			put(t, path, orig, 0o600)

			plan, err := PlanItem(env, fx.item)
			if err != nil {
				t.Fatal(err)
			}
			if plan.NoOp || plan.Diff == "" || !strings.HasPrefix(plan.Diff, "--- ~/"+fx.rel) {
				t.Fatalf("plan: %+v", plan)
			}
			if !bytes.Equal(mustRead(t, path), orig) {
				t.Fatal("Plan がファイルを書き換えた")
			}
			if _, err := os.Stat(env.DataDir); err == nil {
				t.Fatal("Plan がデータディレクトリを作った")
			}

			res, err := ApplyItem(env, plan)
			if err != nil {
				t.Fatal(err)
			}
			if res.Action != "applied" || res.Backup == "" || !strings.Contains(res.Backup, ".devpool-backup-20261216T") {
				t.Fatalf("apply: %+v", res)
			}
			if !bytes.Equal(mustRead(t, res.Backup), orig) {
				t.Fatal("バックアップが元のバイト列ではない")
			}
			if fi, _ := os.Stat(res.Backup); fi.Mode().Perm() != 0o600 {
				t.Fatalf("バックアップの権限: %v", fi.Mode())
			}
			after := mustRead(t, path)
			if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
				t.Fatalf("適用後の権限が変わった: %v", fi.Mode())
			}
			checkApplied(t, fx.item, env, orig, after)

			st, err := StatusOf(env, fx.item)
			if err != nil || !st.Applied || !st.Recorded || st.Drift != "" {
				t.Fatalf("status: %+v %v", st, err)
			}
			m, _ := LoadManifest(env.DataDir)
			rec := m.Items[fx.item]
			if rec == nil || rec.OriginalSHA256 != sha256Hex(orig) || rec.AppliedSHA256 != sha256Hex(after) || rec.Backup != res.Backup {
				t.Fatalf("manifest: %+v", rec)
			}
			if fi, _ := os.Stat(filepath.Join(env.DataDir, ManifestFile)); fi.Mode().Perm() != 0o600 {
				t.Fatalf("manifest の権限: %v", fi.Mode())
			}

			// 2 回目の計画は変更なし。古い計画での再適用も何もしない。
			if p2, err := PlanItem(env, fx.item); err != nil || !p2.NoOp {
				t.Fatalf("2 回目の plan: %+v %v", p2, err)
			}
			if r2, err := ApplyItem(env, plan); err != nil || r2.Action != "already-applied" {
				t.Fatalf("再適用: %+v %v", r2, err)
			}

			rv, err := RevertItem(env, fx.item)
			if err != nil || rv.Action != "restored-exact" {
				t.Fatalf("revert: %+v %v", rv, err)
			}
			if !bytes.Equal(mustRead(t, path), orig) {
				t.Fatal("Revert が元のバイト列に戻していない")
			}
			m, _ = LoadManifest(env.DataDir)
			if m.Items[fx.item] != nil {
				t.Fatal("Revert 後も記録が残っている")
			}
			if st, _ := StatusOf(env, fx.item); st.Applied || st.Recorded || st.Drift != "" {
				t.Fatalf("revert 後の status: %+v", st)
			}
			if rv2, err := RevertItem(env, fx.item); err != nil || rv2.Action != "nothing-to-revert" {
				t.Fatalf("2 回目の revert: %+v %v", rv2, err)
			}
			if !bytes.Equal(mustRead(t, path), orig) {
				t.Fatal("2 回目の Revert が書き換えた")
			}
		})
	}
}

// checkApplied は適用後の内容が意図どおりで、対象以外が変わっていないことを確かめる。
func checkApplied(t *testing.T, item ItemName, env Env, orig, after []byte) {
	t.Helper()
	start, end := changedRegion(orig, after)
	switch item {
	case ItemMCPClaude:
		obj, err := lookupObject(orig, "mcpServers", MCPServerName)
		if err != nil {
			t.Fatal(err)
		}
		if start < obj.start || end > obj.end {
			t.Fatalf("chrome-devtools の外が変わった: [%d,%d) / [%d,%d)", start, end, obj.start, obj.end)
		}
		var doc struct {
			MCPServers map[string]struct {
				Type       string   `json:"type"`
				Command    string   `json:"command"`
				Args       []string `json:"args"`
				AlwaysLoad bool     `json:"alwaysLoad"`
			} `json:"mcpServers"`
		}
		if err := json.Unmarshal(after, &doc); err != nil {
			t.Fatal(err)
		}
		cd := doc.MCPServers[MCPServerName]
		if cd.Command != env.DevpoolBin || len(cd.Args) != 9 || !reflect.DeepEqual(cd.Args[:5], []string{"mcp", MCPServerName, "--registered-only", "--", "/fixture/runtime/bin/node"}) || !cd.AlwaysLoad || cd.Type != "stdio" {
			t.Fatalf("wrapped: %+v", cd)
		}
		// 意味的にも chrome-devtools の command / args 以外は同じ。
		if err := verifyJSONEdit(orig, after, func(r map[string]any) error { return setMCPServer(r, cd.Command, cd.Args) }); err != nil {
			t.Fatal(err)
		}
		if !bytes.HasSuffix(after, []byte("1797295587019\n}")) {
			t.Fatal("末尾（改行なし）が変わった")
		}
	case ItemMCPCodex:
		src := string(orig)
		sec, ok, err := findTOMLSection(src, codexSection)
		if err != nil || !ok {
			t.Fatal(err)
		}
		if start < sec.bodyStart || end > sec.end {
			t.Fatalf("[mcp_servers.chrome-devtools] の外が変わった")
		}
		ol, al := strings.Split(src, "\n"), strings.Split(string(after), "\n")
		if len(ol) != len(al) {
			t.Fatalf("行数が変わった: %d → %d", len(ol), len(al))
		}
		diffLines := 0
		for i := range ol {
			if ol[i] != al[i] {
				diffLines++
				if !strings.HasPrefix(ol[i], "command = ") && !strings.HasPrefix(ol[i], "args = ") {
					t.Fatalf("command / args 以外の行が変わった: %q", ol[i])
				}
			}
		}
		if diffLines != 2 {
			t.Fatalf("変わった行数: %d", diffLines)
		}
		s, err := locateCodexServer(string(after))
		if err != nil || s.command != env.DevpoolBin || len(s.args) < 5 || s.args[2] != "--registered-only" || s.args[4] != "/fixture/runtime/bin/node" {
			t.Fatalf("codex: %+v %v", s, err)
		}
		if !strings.Contains(string(after), `"--no-usage-statistics"] # 末尾のコメント`) {
			t.Fatal("行末のコメントが消えた")
		}
	case ItemClaudeHook:
		root, _ := decodeAny(after)
		arr := preToolUse(root.(map[string]any))
		if len(arr) != 3 || !entryHasCommand(arr[2], HookCommand(env.DevpoolBin)) {
			t.Fatalf("PreToolUse: %v", arr)
		}
		// 既存の 2 要素はバイト単位で同じ（追加は 2 つ目の要素の後ろ）。
		before, _ := lookupObject(orig, "hooks")
		ptu, _, _ := before.member("PreToolUse")
		arrC, _ := parseContainer(orig, ptu.valStart)
		if start < arrC.items[1].valEnd {
			t.Fatal("既存の PreToolUse の要素が変わった")
		}
	}
}

func TestApplyRefusesWhenChangedSincePlan(t *testing.T) {
	for _, fx := range textFixtures[1:] { // config.toml と settings.json はファイル全体で照合する
		t.Run(string(fx.item), func(t *testing.T) {
			env := testEnv(t)
			path := filepath.Join(env.Home, fx.rel)
			put(t, path, readTestdata(t, fx.data), 0o600)
			plan, err := PlanItem(env, fx.item)
			if err != nil {
				t.Fatal(err)
			}
			changed := append(mustRead(t, path), []byte("\n")...)
			put(t, path, changed, 0o600)
			if _, err := ApplyItem(env, plan); !errors.Is(err, ErrChangedSincePlan) {
				t.Fatalf("変更後の適用は拒否されるべき: %v", err)
			}
			if !bytes.Equal(mustRead(t, path), changed) {
				t.Fatal("拒否したのに書き換えた")
			}
			matches, _ := filepath.Glob(path + ".devpool-backup-*")
			if len(matches) != 0 {
				t.Fatalf("拒否したのにバックアップを作った: %v", matches)
			}
		})
	}
}

func TestClaudeJSONConcurrentRewrite(t *testing.T) {
	env := testEnv(t)
	path := filepath.Join(env.Home, ".claude.json")
	orig := readTestdata(t, "claude.json")
	put(t, path, orig, 0o600)
	plan, err := PlanItem(env, ItemMCPClaude)
	if err != nil {
		t.Fatal(err)
	}
	if plan.HashScope != "fragment" {
		t.Fatalf("HashScope: %s", plan.HashScope)
	}
	// Claude Code が他の部分を書き換えた（numStartups の更新）→ chrome-devtools は同じなので適用できる。
	bumped := bytes.Replace(orig, []byte(`"numStartups": 54`), []byte(`"numStartups": 55`), 1)
	put(t, path, bumped, 0o600)
	res, err := ApplyItem(env, plan)
	if err != nil || res.Action != "applied" {
		t.Fatalf("apply: %+v %v", res, err)
	}
	after := mustRead(t, path)
	if !bytes.Contains(after, []byte(`"numStartups": 55`)) {
		t.Fatal("同時に行われた他の変更が失われた")
	}
	if !bytes.Equal(mustRead(t, res.Backup), bumped) {
		t.Fatal("バックアップは適用直前の内容であるべき")
	}

	// 適用後に Claude Code がさらに書き換えた → Revert は対象部分だけを戻す（他の変更は残る）。
	drifted := bytes.Replace(after, []byte(`"numStartups": 55`), []byte(`"numStartups": 56`), 1)
	drifted = bytes.Replace(drifted, []byte(`"grantLinksNoted": 1797295587019`), []byte(`"grantLinksNoted": 1797295587019,
  "newKeyFromClaude": {"x": [1, 2]}`), 1)
	put(t, path, drifted, 0o600)
	if st, _ := StatusOf(env, ItemMCPClaude); !st.Applied || st.Drift == "" {
		t.Fatalf("status: %+v", st)
	}
	rv, err := RevertItem(env, ItemMCPClaude)
	if err != nil || rv.Action != "inverse-edit" {
		t.Fatalf("revert: %+v %v", rv, err)
	}
	want := bytes.Replace(orig, []byte(`"numStartups": 54`), []byte(`"numStartups": 56`), 1)
	want = bytes.Replace(want, []byte(`"grantLinksNoted": 1797295587019`), []byte(`"grantLinksNoted": 1797295587019,
  "newKeyFromClaude": {"x": [1, 2]}`), 1)
	if got := mustRead(t, path); !bytes.Equal(got, want) {
		t.Fatalf("逆編集の結果が期待と違う:\n%s", unifiedDiff("x", want, got, 2))
	}

	// 計画の後に chrome-devtools 自体が変わった → 拒否。
	put(t, path, orig, 0o600)
	plan, _ = PlanItem(env, ItemMCPClaude)
	put(t, path, bytes.Replace(orig, []byte(`"--isolated",`), []byte(`"--isolated", "--headless",`), 1), 0o600)
	if _, err := ApplyItem(env, plan); !errors.Is(err, ErrChangedSincePlan) {
		t.Fatalf("chrome-devtools の変更後は拒否: %v", err)
	}
}

func TestRevertSemanticUnwrapWhenWrappedValueEdited(t *testing.T) {
	env := testEnv(t)
	path := filepath.Join(env.Home, ".claude.json")
	orig := readTestdata(t, "claude.json")
	put(t, path, orig, 0o600)
	plan, _ := PlanItem(env, ItemMCPClaude)
	if _, err := ApplyItem(env, plan); err != nil {
		t.Fatal(err)
	}
	// 利用者が包まれた args に引数を足した。
	edited := bytes.Replace(mustRead(t, path), []byte(`"--no-usage-statistics"`), []byte(`"--no-usage-statistics",
        "--headless"`), 1)
	put(t, path, edited, 0o600)
	rv, err := RevertItem(env, ItemMCPClaude)
	if err != nil || rv.Action != "inverse-edit" || !strings.Contains(strings.Join(rv.Notes, " "), "ラッパーだけを外した") {
		t.Fatalf("revert: %+v %v", rv, err)
	}
	s, err := locateClaudeServer(mustRead(t, path))
	if err != nil {
		t.Fatal(err)
	}
	if s.command != "/fixture/runtime/bin/node" || s.args[len(s.args)-1] != "--headless" || len(s.args) != 5 {
		t.Fatalf("unwrap: %+v", s)
	}
}

func TestCodexAndHookInverseEditAfterDrift(t *testing.T) {
	t.Run("codex", func(t *testing.T) {
		env := testEnv(t)
		path := filepath.Join(env.Home, ".codex", "config.toml")
		orig := readTestdata(t, "config.toml")
		put(t, path, orig, 0o600)
		plan, _ := PlanItem(env, ItemMCPCodex)
		if _, err := ApplyItem(env, plan); err != nil {
			t.Fatal(err)
		}
		extra := "\n[projects.\"/fixture/example/new\"]\ntrust_level = \"trusted\"\n"
		put(t, path, append(mustRead(t, path), extra...), 0o600)
		rv, err := RevertItem(env, ItemMCPCodex)
		if err != nil || rv.Action != "inverse-edit" {
			t.Fatalf("revert: %+v %v", rv, err)
		}
		if got := mustRead(t, path); string(got) != string(orig)+extra {
			t.Fatalf("逆編集の結果:\n%s", unifiedDiff("x", append(orig, extra...), got, 2))
		}
	})
	t.Run("hook", func(t *testing.T) {
		env := testEnv(t)
		path := filepath.Join(env.Home, ".claude", "settings.json")
		orig := readTestdata(t, "settings.json")
		put(t, path, orig, 0o644)
		// The offline suite uses umask 077. Establish the intended initial
		// mode on this dummy file, leaving the process umask untouched.
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		plan, _ := PlanItem(env, ItemClaudeHook)
		if _, err := ApplyItem(env, plan); err != nil {
			t.Fatal(err)
		}
		if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o644 {
			t.Fatalf("権限が変わった: %v", fi.Mode())
		}
		put(t, path, bytes.Replace(mustRead(t, path), []byte(`"theme": "dark"`), []byte(`"theme": "light"`), 1), 0o644)
		rv, err := RevertItem(env, ItemClaudeHook)
		if err != nil || rv.Action != "inverse-edit" {
			t.Fatalf("revert: %+v %v", rv, err)
		}
		want := bytes.Replace(orig, []byte(`"theme": "dark"`), []byte(`"theme": "light"`), 1)
		if got := mustRead(t, path); !bytes.Equal(got, want) {
			t.Fatalf("逆編集の結果:\n%s", unifiedDiff("x", want, got, 2))
		}
	})
}

func TestClaudeHookVariants(t *testing.T) {
	t.Run("ファイルが無い → 作成して Revert で削除", func(t *testing.T) {
		env := testEnv(t)
		path := filepath.Join(env.Home, ".claude", "settings.json")
		plan, err := PlanItem(env, ItemClaudeHook)
		if err != nil || plan.BeforeHash != "absent" {
			t.Fatalf("plan: %+v %v", plan, err)
		}
		res, err := ApplyItem(env, plan)
		if err != nil || res.Backup != "" {
			t.Fatalf("apply: %+v %v", res, err)
		}
		root, err := decodeAny(mustRead(t, path))
		if err != nil || !entryHasCommand(preToolUse(root.(map[string]any))[0], HookCommand(env.DevpoolBin)) {
			t.Fatalf("created: %v", err)
		}
		rv, err := RevertItem(env, ItemClaudeHook)
		if err != nil || rv.Action != "removed-created" {
			t.Fatalf("revert: %+v %v", rv, err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("作成したファイルが残っている")
		}
	})
	t.Run("hooks キーが無い → 新設し、逆編集で取り除く", func(t *testing.T) {
		env := testEnv(t)
		path := filepath.Join(env.Home, ".claude", "settings.json")
		orig := []byte("{\n  \"model\": \"opus\",\n  \"theme\": \"dark\"\n}\n")
		put(t, path, orig, 0o600)
		plan, _ := PlanItem(env, ItemClaudeHook)
		if _, err := ApplyItem(env, plan); err != nil {
			t.Fatal(err)
		}
		after := mustRead(t, path)
		if !bytes.HasPrefix(after, []byte("{\n  \"model\": \"opus\",\n  \"theme\": \"dark\",\n  \"hooks\": {\n    \"PreToolUse\": [\n      {\n        \"matcher\": \"Bash\",")) {
			t.Fatalf("挿入の書式:\n%s", after)
		}
		put(t, path, bytes.Replace(after, []byte(`"opus"`), []byte(`"sonnet"`), 1), 0o600)
		if _, err := RevertItem(env, ItemClaudeHook); err != nil {
			t.Fatal(err)
		}
		want := bytes.Replace(orig, []byte(`"opus"`), []byte(`"sonnet"`), 1)
		if got := mustRead(t, path); !bytes.Equal(got, want) {
			t.Fatalf("got:\n%s", got)
		}
	})
	t.Run("PreToolUse が無い", func(t *testing.T) {
		env := testEnv(t)
		path := filepath.Join(env.Home, ".claude", "settings.json")
		orig := []byte("{\n  \"hooks\": {\n    \"Stop\": []\n  }\n}\n")
		put(t, path, orig, 0o600)
		plan, _ := PlanItem(env, ItemClaudeHook)
		res, err := ApplyItem(env, plan)
		if err != nil {
			t.Fatal(err)
		}
		m, _ := LoadManifest(env.DataDir)
		if !reflect.DeepEqual(m.Items[ItemClaudeHook].CreatedKeys, []string{"hooks.PreToolUse"}) {
			t.Fatalf("created keys: %v", m.Items[ItemClaudeHook].CreatedKeys)
		}
		if rv, err := RevertItem(env, ItemClaudeHook); err != nil || rv.Action != "restored-exact" {
			t.Fatalf("revert: %+v %v (%s)", rv, err, res.Backup)
		}
		if !bytes.Equal(mustRead(t, path), orig) {
			t.Fatal("元に戻っていない")
		}
	})
}

func TestStatusDetectsExternalRevert(t *testing.T) {
	env := testEnv(t)
	path := filepath.Join(env.Home, ".codex", "config.toml")
	orig := readTestdata(t, "config.toml")
	put(t, path, orig, 0o600)
	plan, _ := PlanItem(env, ItemMCPCodex)
	if _, err := ApplyItem(env, plan); err != nil {
		t.Fatal(err)
	}
	put(t, path, orig, 0o600) // 外部で元に戻された
	st, err := StatusOf(env, ItemMCPCodex)
	if err != nil || st.Applied || !st.Recorded || st.Drift == "" {
		t.Fatalf("status: %+v %v", st, err)
	}
	rv, err := RevertItem(env, ItemMCPCodex)
	if err != nil || rv.Action != "nothing-to-revert" || !bytes.Equal(mustRead(t, path), orig) {
		t.Fatalf("revert: %+v %v", rv, err)
	}
}

func TestPlanTextAndCommands(t *testing.T) {
	env := testEnv(t)
	put(t, filepath.Join(env.Home, ".claude.json"), readTestdata(t, "claude.json"), 0o600)
	plan, err := PlanItem(env, ItemMCPClaude)
	if err != nil {
		t.Fatal(err)
	}
	text := plan.Text()
	for _, want := range []string{"claude mcp remove -s user chrome-devtools", "claude mcp add-json -s user chrome-devtools '{", `"alwaysLoad":true`, "+      \"command\": \"" + env.DevpoolBin + "\",", "@@ "} {
		if !strings.Contains(text, want) {
			t.Errorf("plan text に %q が無い:\n%s", want, text)
		}
	}
	// 計画の JSON は保存して別プロセスで使える。
	b, _ := json.Marshal(plan)
	var p2 Plan
	if err := json.Unmarshal(b, &p2); err != nil || p2.BeforeHash != plan.BeforeHash {
		t.Fatalf("plan json: %v", err)
	}
	if _, err := ApplyItem(env, p2); err != nil {
		t.Fatal(err)
	}
}

func TestValidation(t *testing.T) {
	env := testEnv(t)
	bad := env
	bad.DevpoolBin = "devpool"
	if _, err := PlanItem(bad, ItemMCPClaude); err == nil {
		t.Fatal("相対の DevpoolBin は拒否")
	}
	bad = env
	bad.Home = ""
	if _, err := ApplyItem(bad, Plan{Item: ItemMCPClaude}); err == nil {
		t.Fatal("Home が空は拒否")
	}
	if _, err := PlanItem(env, "unknown"); err == nil {
		t.Fatal("未知の項目")
	}
	if _, err := PlanItem(env, ItemMCPClaude); err == nil {
		t.Fatal("~/.claude.json が無いときはエラー")
	}
	put(t, filepath.Join(env.Home, ".claude.json"), []byte(`{"mcpServers": {"other": {"command": "x"}}}`), 0o600)
	if _, err := PlanItem(env, ItemMCPClaude); err == nil || !strings.Contains(err.Error(), "chrome-devtools") {
		t.Fatalf("chrome-devtools が無いときはエラー: %v", err)
	}
	put(t, filepath.Join(env.Home, ".codex", "config.toml"), []byte("[mcp_servers]\nchrome-devtools = { command = \"x\" }\n"), 0o600)
	if _, err := PlanItem(env, ItemMCPCodex); err == nil {
		t.Fatal("インラインテーブルは未対応としてエラー")
	}
}

// ---- pnpm-shim ----

func pnpmEnv(t *testing.T, relative bool) (Env, string, string) {
	t.Helper()
	env := testEnv(t)
	wrapper := filepath.Join(env.Home, ".config", "example-tools", "pnpm")
	put(t, wrapper, []byte("#!/bin/sh\nexec true\n"), 0o755)
	shim := filepath.Join(env.DataDir, "shims", "pnpm")
	put(t, shim, []byte("#!/bin/sh\nexec true\n"), 0o755)
	link := filepath.Join(env.Home, ".local", "bin", "pnpm")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	target := wrapper
	if relative {
		target = "../../.config/example-tools/pnpm"
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	return env, link, target
}

func TestPnpmShimRoundTrip(t *testing.T) {
	for _, relative := range []bool{false, true} {
		env, link, target := pnpmEnv(t, relative)
		plan, err := PlanItem(env, ItemPnpmShim)
		if err != nil || plan.NoOp || !strings.Contains(plan.Diff, "-~/.local/bin/pnpm -> "+target) {
			t.Fatalf("plan: %+v %v", plan, err)
		}
		if got, _ := os.Readlink(link); got != target {
			t.Fatal("Plan がリンクを変えた")
		}
		res, err := ApplyItem(env, plan)
		if err != nil || res.Action != "applied" {
			t.Fatalf("apply: %+v %v", res, err)
		}
		if got, _ := os.Readlink(link); got != env.shimPath() {
			t.Fatalf("リンク先: %s", got)
		}
		if got, _ := os.Readlink(res.Backup); got != target {
			t.Fatalf("バックアップのリンク: %s", got)
		}
		real, ok, err := RealPnpm(env.DataDir)
		wantReal := filepath.Join(env.Home, ".config", "example-tools", "pnpm")
		if err != nil || !ok || real != wantReal {
			t.Fatalf("RealPnpm = %q %v %v, want %q", real, ok, err, wantReal)
		}
		if st, _ := StatusOf(env, ItemPnpmShim); !st.Applied || !st.Recorded || st.Drift != "" {
			t.Fatalf("status: %+v", st)
		}
		if p2, _ := PlanItem(env, ItemPnpmShim); !p2.NoOp {
			t.Fatal("2 回目は変更なし")
		}
		rv, err := RevertItem(env, ItemPnpmShim)
		if err != nil || rv.Action != "restored-exact" {
			t.Fatalf("revert: %+v %v", rv, err)
		}
		if got, _ := os.Readlink(link); got != target {
			t.Fatalf("元のリンク値（文字列）に戻っていない: %s", got)
		}
		if _, ok, _ := RealPnpm(env.DataDir); ok {
			t.Fatal("Revert 後も RealPnpm が残っている")
		}
	}
}

func TestPnpmShimGuards(t *testing.T) {
	env, link, target := pnpmEnv(t, false)
	// シムが無いと計画できない（pnpm を壊さないため）。
	noShim := env
	noShim.ShimPath = filepath.Join(env.Home, "missing-shim")
	if _, err := PlanItem(noShim, ItemPnpmShim); err == nil {
		t.Fatal("シムが無いときはエラー")
	}
	// 計画の後にリンクが変わったら拒否。
	plan, _ := PlanItem(env, ItemPnpmShim)
	other := filepath.Join(env.Home, "other-pnpm")
	put(t, other, []byte("#!/bin/sh\n"), 0o755)
	_ = os.Remove(link)
	_ = os.Symlink(other, link)
	if _, err := ApplyItem(env, plan); !errors.Is(err, ErrChangedSincePlan) {
		t.Fatalf("拒否されるべき: %v", err)
	}
	// 適用後に利用者がリンクを変えたら Revert は触らない。
	_ = os.Remove(link)
	_ = os.Symlink(target, link)
	plan, _ = PlanItem(env, ItemPnpmShim)
	if _, err := ApplyItem(env, plan); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(link)
	_ = os.Symlink(other, link)
	rv, err := RevertItem(env, ItemPnpmShim)
	if err != nil || rv.Action != "drift-not-reverted" {
		t.Fatalf("revert: %+v %v", rv, err)
	}
	if got, _ := os.Readlink(link); got != other {
		t.Fatal("利用者の変更を上書きした")
	}
	if st, _ := StatusOf(env, ItemPnpmShim); st.Drift == "" {
		t.Fatalf("drift を報告すべき: %+v", st)
	}
	// 通常ファイルは置き換えない。
	_ = os.Remove(link)
	put(t, link, []byte("#!/bin/sh\n"), 0o755)
	if _, err := PlanItem(env, ItemPnpmShim); err == nil {
		t.Fatal("通常ファイルはエラー")
	}
}

func TestPnpmShimAbsentLink(t *testing.T) {
	env := testEnv(t)
	put(t, env.shimPath(), []byte("#!/bin/sh\n"), 0o755)
	plan, err := PlanItem(env, ItemPnpmShim)
	if err != nil || plan.BeforeHash != "absent" {
		t.Fatalf("plan: %+v %v", plan, err)
	}
	if _, err := ApplyItem(env, plan); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := RealPnpm(env.DataDir); ok {
		t.Fatal("元が無いときは RealPnpm を記録しない（PATH から探す）")
	}
	rv, err := RevertItem(env, ItemPnpmShim)
	if err != nil || rv.Action != "removed-created" {
		t.Fatalf("revert: %+v %v", rv, err)
	}
	if _, err := os.Lstat(filepath.Join(env.Home, ".local", "bin", "pnpm")); !os.IsNotExist(err) {
		t.Fatal("作成したリンクが残っている")
	}
}
