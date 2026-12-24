package shim

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestShouldIntercept(t *testing.T) {
	human := map[string]string{"PATH": "/usr/bin", "HOME": "/fixture/x", "TERM": "xterm"}
	with := func(base map[string]string, kv ...string) map[string]string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	cases := []struct {
		name string
		env  map[string]string
		cfg  InterceptConfig
		want bool
	}{
		{"人間の端末", human, InterceptConfig{}, false},
		{"Claude Code", with(human, "CLAUDECODE", "1"), InterceptConfig{}, true},
		{"Orca", with(human, "ORCA_AGENT_SESSION_ID", "s1"), InterceptConfig{}, true},
		{"Codex", with(human, "CODEX_THREAD_ID", "th"), InterceptConfig{}, true},
		{"Codex sandbox prefix", with(human, "CODEX_SANDBOX_NETWORK_DISABLED", "1"), InterceptConfig{}, true},
		{"DEVPOOL_AGENT", with(human, "DEVPOOL_AGENT", "codex"), InterceptConfig{}, true},
		{"空のマーカーは無視", with(human, "CLAUDECODE", ""), InterceptConfig{}, false},
		{"再入防止 ACTIVE", with(human, "CLAUDECODE", "1", "DEVPOOL_ACTIVE", "1"), InterceptConfig{}, false},
		{"再入防止 JOB_ID", with(human, "DEVPOOL_AGENT", "claude", "DEVPOOL_JOB_ID", "j1"), InterceptConfig{}, false},
		{"無効化", with(human, "CLAUDECODE", "1", "DEVPOOL_DISABLE", "1"), InterceptConfig{}, false},
		{"無効化 true", with(human, "CLAUDECODE", "1", "DEVPOOL_DISABLE", "TRUE"), InterceptConfig{}, false},
		{"DISABLE=0 は有効", with(human, "CLAUDECODE", "1", "DEVPOOL_DISABLE", "0"), InterceptConfig{}, true},
		{"設定で無効", with(human, "CLAUDECODE", "1"), InterceptConfig{Disabled: true}, false},
		{"独自マーカーのみ", with(human, "CLAUDECODE", "1"), InterceptConfig{AgentMarkers: []string{"MY_AGENT"}}, false},
		{"独自マーカー一致", with(human, "MY_AGENT", "x"), InterceptConfig{AgentMarkers: []string{"MY_AGENT"}}, true},
		{"シムの連鎖の内側", with(human, "CLAUDECODE", "1", EnvShimDepth, "1"), InterceptConfig{}, false},
		{"深さが不正なら 0", with(human, "CLAUDECODE", "1", EnvShimDepth, "abc"), InterceptConfig{}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := ShouldIntercept(tc.env, tc.cfg)
			if got != tc.want {
				t.Fatalf("ShouldIntercept = %v (%s), want %v", got, reason, tc.want)
			}
			if reason == "" {
				t.Fatal("理由が空")
			}
		})
	}
}

func TestAgentFromEnv(t *testing.T) {
	cases := []struct {
		env            map[string]string
		agent, session string
	}{
		{map[string]string{}, "", ""},
		{map[string]string{"DEVPOOL_AGENT": "claude", "DEVPOOL_SESSION": "dp1", "CODEX_THREAD_ID": "t"}, "claude", "dp1"},
		{map[string]string{"DEVPOOL_AGENT": "codex", "CODEX_THREAD_ID": "t9"}, "codex", "t9"},
		{map[string]string{"CODEX_THREAD_ID": "t1", "ORCA_AGENT_SESSION_ID": "o1"}, "codex", "t1"},
		{map[string]string{"CLAUDECODE": "1", "CLAUDE_CODE_SESSION_ID": "c1", "ORCA_AGENT_SESSION_ID": "o1"}, "claude", "c1"},
		{map[string]string{"CLAUDECODE": "1", "ORCA_AGENT_SESSION_ID": "o1"}, "claude", "o1"},
		{map[string]string{"ORCA_AGENT_SESSION_ID": "o2"}, "orca", "o2"},
		{map[string]string{"CODEX_SANDBOX": "seatbelt"}, "codex", ""},
	}
	for i, tc := range cases {
		a, s := AgentFromEnv(tc.env)
		if a != tc.agent || s != tc.session {
			t.Errorf("#%d AgentFromEnv = (%q,%q), want (%q,%q)", i, a, s, tc.agent, tc.session)
		}
	}
}

func TestEnvMap(t *testing.T) {
	m := EnvMap([]string{"A=1", "B=x=y", "=bad", "NOEQ", "A=2"})
	if m["A"] != "2" || m["B"] != "x=y" || len(m) != 2 {
		t.Fatalf("EnvMap = %v", m)
	}
}

// writeExec は実行可能な小さなシェルスクリプトを作る。
func writeExec(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

// resolveLayout はこの Mac の構成を模した PATH を作る。
//
//	shims/pnpm            → ../devpool-bin（devpool のシム）
//	localbin/pnpm         → ../deps/pnpm（既存のラッパー）
//	mise/shims/pnpm       （本物の pnpm の代わり）
type resolveLayout struct {
	root, self, shims, localBin, deps, mise string
}

func newLayout(t *testing.T) resolveLayout {
	t.Helper()
	root := t.TempDir()
	l := resolveLayout{
		root:     root,
		self:     filepath.Join(root, "devpool-bin"),
		shims:    filepath.Join(root, "shims"),
		localBin: filepath.Join(root, "localbin"),
		deps:     filepath.Join(root, "deps", "pnpm"),
		mise:     filepath.Join(root, "mise", "shims"),
	}
	writeExec(t, l.self, "echo devpool")
	symlink(t, l.self, filepath.Join(l.shims, "pnpm"))
	writeExec(t, l.deps, "echo wrapper")
	writeExec(t, filepath.Join(l.mise, "pnpm"), "echo real")
	return l
}

func joinPath(dirs ...string) string { return strings.Join(dirs, string(os.PathListSeparator)) }

func TestResolveRealChainsToWrapper(t *testing.T) {
	l := newLayout(t)
	symlink(t, l.deps, filepath.Join(l.localBin, "pnpm"))
	path := joinPath(l.shims, l.localBin, l.mise)

	got, err := ResolveReal("pnpm", path, []string{l.shims}, l.self)
	if err != nil || got != filepath.Join(l.localBin, "pnpm") {
		t.Fatalf("ResolveReal = %q, %v; ラッパーを見つけるべき", got, err)
	}
	// skipDirs が無くても self と同じ実体なので除外される。
	got, err = ResolveReal("pnpm", path, nil, l.self)
	if err != nil || got != filepath.Join(l.localBin, "pnpm") {
		t.Fatalf("self 判定: ResolveReal = %q, %v", got, err)
	}
	// 空・相対の PATH 要素は無視する。
	got, err = ResolveReal("pnpm", joinPath("", "relative/dir", l.shims, l.localBin), []string{l.shims}, l.self)
	if err != nil || got != filepath.Join(l.localBin, "pnpm") {
		t.Fatalf("相対 PATH: ResolveReal = %q, %v", got, err)
	}
}

func TestResolveRealSkipsLinkIntoShim(t *testing.T) {
	l := newLayout(t)
	// グローバル連携 適用後: ~/.local/bin/pnpm がシムを指す。PATH 探索では mise に行き着く（ラッパーはマニフェストから得る）。
	symlink(t, filepath.Join(l.shims, "pnpm"), filepath.Join(l.localBin, "pnpm"))
	got, err := ResolveReal("pnpm", joinPath(l.localBin, l.mise), []string{l.shims}, "")
	if err != nil || got != filepath.Join(l.mise, "pnpm") {
		t.Fatalf("ResolveReal = %q, %v", got, err)
	}
}

func TestResolveRealLoopIsError(t *testing.T) {
	l := newLayout(t)
	symlink(t, filepath.Join(l.shims, "pnpm"), filepath.Join(l.localBin, "pnpm"))
	done := make(chan struct{})
	var got string
	var err error
	go func() {
		got, err = ResolveReal("pnpm", joinPath(l.shims, l.localBin), []string{l.shims}, l.self)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("ResolveReal が終わらない")
	}
	if err == nil || !errors.Is(err, ErrNoReal) {
		t.Fatalf("循環でエラーになるべき: %q, %v", got, err)
	}
	if !strings.Contains(err.Error(), "skipped") {
		t.Fatalf("除外したものを示すべき: %v", err)
	}
}

func TestResolveRealSymlinkCycleAndNonExec(t *testing.T) {
	l := newLayout(t)
	cyc := filepath.Join(l.root, "cyc")
	if err := os.MkdirAll(cyc, 0o755); err != nil {
		t.Fatal(err)
	}
	symlink(t, filepath.Join(cyc, "b"), filepath.Join(cyc, "pnpm"))
	symlink(t, filepath.Join(cyc, "pnpm"), filepath.Join(cyc, "b"))
	noexec := filepath.Join(l.root, "noexec")
	if err := os.MkdirAll(noexec, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(noexec, "pnpm"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := ResolveReal("pnpm", joinPath(cyc, noexec, l.mise), nil, "")
	if err != nil || got != filepath.Join(l.mise, "pnpm") {
		t.Fatalf("ResolveReal = %q, %v", got, err)
	}
	if _, err := ResolveReal("pnpm", joinPath(cyc, noexec), nil, ""); !errors.Is(err, ErrNoReal) {
		t.Fatalf("見つからないときは ErrNoReal: %v", err)
	}
	if _, err := ResolveReal("a/pnpm", l.mise, nil, ""); err == nil {
		t.Fatal("パスを含む名前はエラー")
	}
}

func TestResolveRealSymlinkedShimDir(t *testing.T) {
	l := newLayout(t)
	alias := filepath.Join(l.root, "shims-alias")
	symlink(t, l.shims, alias)
	// skipDirs は別名、PATH は実体（またはその逆）でも除外する。self は渡さない。
	got, err := ResolveReal("pnpm", joinPath(l.shims, l.mise), []string{alias}, "")
	if err != nil || got != filepath.Join(l.mise, "pnpm") {
		t.Fatalf("ResolveReal = %q, %v", got, err)
	}
	got, err = ResolveReal("pnpm", joinPath(alias, l.mise), []string{l.shims}, "")
	if err != nil || got != filepath.Join(l.mise, "pnpm") {
		t.Fatalf("ResolveReal(alias in PATH) = %q, %v", got, err)
	}
}

func TestStripPath(t *testing.T) {
	l := newLayout(t)
	in := joinPath(l.shims, "/usr/bin", l.shims+"/", l.localBin)
	got := StripPath(in, []string{l.shims})
	if got != joinPath("/usr/bin", l.localBin) {
		t.Fatalf("StripPath = %q", got)
	}
}

// pnpm-shim の適用後はスクリプトの中の pnpm も毎回シムを通る（ラッパーは exec 時に元の PATH を渡す）。
// pnpm run a → pnpm run b → pnpm exec c 程度の正当な入れ子を拒否しない上限であること。
func TestMaxShimDepthAllowsNestedPnpm(t *testing.T) {
	if MaxShimDepth < 5 {
		t.Fatalf("MaxShimDepth = %d は正当な入れ子（エージェント → ジョブ → スクリプト内の pnpm の連鎖）を拒否し得る", MaxShimDepth)
	}
	for d := 1; d < MaxShimDepth; d++ {
		ok, _ := ShouldIntercept(map[string]string{"CLAUDECODE": "1", EnvShimDepth: strconv.Itoa(d)}, InterceptConfig{})
		if ok {
			t.Fatalf("depth %d で横取りした（入れ子の pnpm は素通しするべき）", d)
		}
	}
}
