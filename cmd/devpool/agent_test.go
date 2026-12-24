package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/shim"
)

func TestAgentEnvPrependsShimOnce(t *testing.T) {
	env := []string{"PATH=/a:/shims:/b", "HOME=/h", shim.EnvShimDepth + "=2", core.EnvAgent + "=old"}
	got := shim.EnvMap(agentEnv(env, "/shims", "claude", "claude-1"))
	if got["PATH"] != "/shims:/a:/b" {
		t.Errorf("PATH = %q", got["PATH"])
	}
	if got[core.EnvAgent] != "claude" || got[core.EnvShimDir] != "/shims" || got[core.EnvSession] != "claude-1" {
		t.Errorf("env = %v", got)
	}
	if _, ok := got[shim.EnvShimDepth]; ok {
		t.Error("shim depth must not be inherited")
	}
	if got["HOME"] != "/h" {
		t.Error("other variables must be kept")
	}
}

func TestWritePrivateFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "agent-1")
	path := filepath.Join(dir, "agents", "x.json")
	if err := writePrivateFiles(dir, map[string][]byte{path: []byte("{}")}); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]os.FileMode{dir: 0o700, filepath.Dir(path): 0o700, path: 0o600} {
		st, err := os.Stat(p)
		if err != nil || st.Mode().Perm() != want {
			t.Errorf("%s: %v %v", p, st.Mode().Perm(), err)
		}
	}
	if err := writePrivateFiles(dir, map[string][]byte{filepath.Join(filepath.Dir(dir), "outside.json"): nil}); err == nil {
		t.Error("a path outside the directory must be rejected")
	}
}

func TestParseItems(t *testing.T) {
	items, err := parseItems([]string{"mcp-claude", "mcp-claude", "pnpm-shim"})
	if err != nil || len(items) != 2 {
		t.Fatalf("%v %v", items, err)
	}
	if _, err := parseItems([]string{"nope"}); err == nil {
		t.Error("unknown item must be rejected")
	}
}

func TestTerminalSignalsReachUsFalseForDevNull(t *testing.T) {
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	old := os.Stdin
	os.Stdin = f
	defer func() { os.Stdin = old }()
	if terminalSignalsReachUs() {
		t.Error("/dev/null is not a terminal")
	}
}

func TestHookClassifier(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found")
	}
	repo := t.TempDir()
	other := t.TempDir()
	for _, d := range []string{repo, other} {
		cmd := exec.Command("git", "init", "-q", d)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git init: %v %s", err, out)
		}
		if err := os.WriteFile(filepath.Join(d, "package.json"), []byte(`{"scripts":{"typecheck":"tsc --noEmit","test:sql":"vitest run","dev":"vite"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	out, err := exec.Command("git", "-C", repo, "rev-parse", "--path-format=absolute", "--git-common-dir").Output()
	if err != nil {
		t.Fatal(err)
	}
	proj, err := config.ParseProject([]byte("name: demo\nmatch:\n  git_common_dirs: [" + strings.TrimSpace(string(out)) + "]\n" +
		"kinds:\n  typecheck-full:\n    command: [pnpm, run, typecheck]\n  sql-test:\n    command: [pnpm, run, test:sql]\n    shim_only: DB を共有する\n" +
		"scripts:\n  \"typecheck\": typecheck-full\n  \"test:sql\": sql-test\n"))
	if err != nil {
		t.Fatal(err)
	}
	classify := hookClassifier([]config.Project{proj})
	cases := []struct {
		cmd, cwd string
		route    bool
		kind     string
	}{
		{"pnpm typecheck", repo, true, "typecheck-full"},
		{"pnpm test:sql", repo, false, ""},   // shim_only はフックで書き換えない
		{"pnpm dev", repo, false, ""},        // 常駐プロセスは素通し
		{"pnpm typecheck", other, false, ""}, // 登録外のリポジトリ
		{"pnpm typecheck", "relative", false, ""},
	}
	for _, c := range cases {
		route, kind := classify(c.cmd, c.cwd)
		if route != c.route || kind != c.kind {
			t.Errorf("%q in %s: got (%v, %q), want (%v, %q)", c.cmd, c.cwd, route, kind, c.route, c.kind)
		}
	}
}
