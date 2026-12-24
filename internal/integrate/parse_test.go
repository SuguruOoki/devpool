package integrate

import (
	"reflect"
	"strings"
	"testing"
)

func TestTableName(t *testing.T) {
	cases := map[string]string{
		`mcp_servers.chrome-devtools`:             "mcp_servers.chrome-devtools",
		`mcp_servers."chrome-devtools"`:           "mcp_servers.chrome-devtools",
		` mcp_servers . 'chrome-devtools' `:       "mcp_servers.chrome-devtools",
		`projects."/fixture/x/a.b"`:               "projects./fixture/x/a.b",
		`hooks.state."/x/hooks.json:pre:0:0"`:     "hooks.state./x/hooks.json:pre:0:0",
		`apps.a.tools."slack.slack_send_message"`: "apps.a.tools.slack.slack_send_message",
	}
	for in, want := range cases {
		if got, ok := tableName(in); !ok || got != want {
			t.Errorf("tableName(%q) = %q %v, want %q", in, got, ok, want)
		}
	}
}

func TestFindTOMLSectionFixture(t *testing.T) {
	src := string(readTestdata(t, "config.toml"))
	sec, ok, err := findTOMLSection(src, "mcp_servers.chrome-devtools")
	if err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	var keys []string
	for _, kv := range sec.kvs {
		keys = append(keys, kv.key)
	}
	if !reflect.DeepEqual(keys, []string{"enabled", "command", "args"}) {
		t.Fatalf("keys: %v", keys)
	}
	// 複数行文字列の中の "[not a header]" を見出しと誤認しない。
	notes, ok, err := findTOMLSection(src, "profiles.notes")
	if err != nil || !ok || len(notes.kvs) != 1 || !strings.Contains(src[notes.kvs[0].valStart:notes.kvs[0].valEnd], "[not a header]") {
		t.Fatalf("profiles.notes: %+v %v", notes, err)
	}
	if _, ok, _ := findTOMLSection(src, "not-a-header"); ok {
		t.Fatal("存在しないテーブル")
	}
	rules, _, _ := findTOMLSection(src, "rules")
	allow, _ := rules.get("allow")
	got, err := decodeTOMLStringArray(src[allow.valStart:allow.valEnd])
	if err != nil || !reflect.DeepEqual(got, []string{"git status", `literal \path`, `with "escape" and [brackets]`}) {
		t.Fatalf("allow: %q %v", got, err)
	}
	kv, found, err := topLevelKV(src, "approval_policy")
	if err != nil || !found || src[kv.valStart:kv.valEnd] != `"on-request"` {
		t.Fatalf("top-level: %v %v", found, err)
	}
	if _, found, _ := topLevelKV(src, "trust_level"); found {
		t.Fatal("テーブル内のキーはトップレベルではない")
	}
}

func TestTOMLQuoteRoundTrip(t *testing.T) {
	for _, s := range []string{"plain", `a "quoted" \ path`, "tab\tnl\n", "日本語", "\x01ctl"} {
		got, err := decodeTOMLString(tomlQuote(s))
		if err != nil || got != s {
			t.Errorf("round trip %q → %q (%v)", s, got, err)
		}
	}
	arr := []string{"a", `b"c`, "d e"}
	got, err := decodeTOMLStringArray(tomlStringArray(arr))
	if err != nil || !reflect.DeepEqual(got, arr) {
		t.Fatalf("array: %q %v", got, err)
	}
	if _, err := decodeTOMLString(`"\q"`); err == nil {
		t.Fatal("不正なエスケープ")
	}
	if v, err := decodeTOMLString(`"日\U0001F600"`); err != nil || v != "日😀" {
		t.Fatalf("unicode escape: %q %v", v, err)
	}
}

func TestQuotedSectionHeaderCodexEdit(t *testing.T) {
	env := testEnv(t)
	src := "[mcp_servers.\"chrome-devtools\"] # コメント\ncommand = 'node'\n"
	c, err := codexMCPItem{}.compute(env, []byte(src), true)
	if err != nil {
		t.Fatal(err)
	}
	want := "[mcp_servers.\"chrome-devtools\"] # コメント\ncommand = " + tomlQuote(env.DevpoolBin) + "\nargs = [\"mcp\", \"chrome-devtools\", \"--registered-only\", \"--\", \"node\"]\n"
	if string(c.newData) != want {
		t.Fatalf("got:\n%s\nwant:\n%s", c.newData, want)
	}
}

func TestJSONScanner(t *testing.T) {
	src := []byte(`{"a": [1, {"b": "x\"}"}], "c": {"d": true, "d": false}, "e": "é"}`)
	top, err := parseContainer(src, 0)
	if err != nil || len(top.items) != 3 {
		t.Fatalf("%+v %v", top, err)
	}
	c, err := lookupObject(src, "c")
	if err != nil {
		t.Fatal(err)
	}
	it, _, _ := c.member("d")
	if string(src[it.valStart:it.valEnd]) != "false" {
		t.Fatal("重複キーは後勝ち")
	}
	if _, err := lookupObject(src, "zzz"); err == nil {
		t.Fatal("無いキー")
	}
	if _, err := parseContainer([]byte(`{"a": }`), 0); err == nil {
		t.Fatal("構文エラー")
	}
	// 要素の削除（先頭・途中・唯一）。
	arrSrc := []byte("[\n  1,\n  2,\n  3\n]")
	arr, _ := parseContainer(arrSrc, 0)
	if got := string(applyEdits(arrSrc, []edit{removeItemEdit(arr, 0)})); got != "[\n  2,\n  3\n]" {
		t.Fatalf("先頭: %q", got)
	}
	if got := string(applyEdits(arrSrc, []edit{removeItemEdit(arr, 2)})); got != "[\n  1,\n  2\n]" {
		t.Fatalf("末尾: %q", got)
	}
	one := []byte(`[ 1 ]`)
	oc, _ := parseContainer(one, 0)
	if got := string(applyEdits(one, []edit{removeItemEdit(oc, 0)})); got != "[]" {
		t.Fatalf("唯一: %q", got)
	}
	// 1 行の配列への追加。
	line := []byte(`{"x": [1, 2]}`)
	lc, _ := lookupObject(line, "x")
	e, err := appendItemEdit(line, lc, "", func(string) ([]byte, error) { return []byte(`{"k": 3}`), nil }, "  ")
	if err != nil || string(applyEdits(line, []edit{e})) != `{"x": [1, 2, {"k":3}]}` {
		t.Fatalf("1 行: %s %v", applyEdits(line, []edit{e}), err)
	}
}

func TestUnifiedDiff(t *testing.T) {
	a := []byte("l1\nl2\nl3\nl4\nl5\nl6\nl7\nl8\nl9\n")
	b := []byte("l1\nl2\nl3\nl4\nX5\nl6\nl7\nl8\nl9\n")
	got := unifiedDiff("f", a, b, 3)
	want := "--- f\n+++ f (devpool)\n@@ -2,7 +2,7 @@\n l2\n l3\n l4\n-l5\n+X5\n l6\n l7\n l8\n"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	if unifiedDiff("f", a, a, 3) != "" {
		t.Fatal("同じなら空")
	}
	got = unifiedDiff("f", []byte("a\nb"), []byte("a\nc"), 1)
	if !strings.Contains(got, "-b\n\\ No newline at end of file\n+c\n\\ No newline at end of file\n") {
		t.Fatalf("末尾改行なし:\n%s", got)
	}
	// トークンらしき文字列はマスクする。
	sample := "ghp_" + strings.Repeat("x", 32)
	got = unifiedDiff("f", []byte("x\n"), []byte(sample+"\n"), 1)
	if strings.Contains(got, sample) {
		t.Fatalf("マスクされていない: %s", got)
	}
}
