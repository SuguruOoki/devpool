package integration

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGenericGoProject(t *testing.T) {
	e := newEnv(t)
	r := e.newRepo("generic", 1, sandboxProject)
	profile := filepath.Join(e.home, "config", "projects", "generic.yaml")
	if err := os.Remove(profile); err != nil {
		t.Fatal(err)
	}
	wt := r.wts[0]
	write(t, filepath.Join(wt, "go.mod"), "module example.invalid/toy\n\ngo 1.27.5\n")
	write(t, filepath.Join(wt, "calc_test.go"), "package toy\nimport (\"testing\";\"os\")\nfunc TestToy(t *testing.T){if os.Getenv(\"MISE_TRUSTED_CONFIG_PATHS\")!=\"\"{t.Fatal(\"unexpected trust\")};if os.WriteFile(\"artifact\",[]byte(\"test\"),0600)!=nil{t.Fatal(\"sandbox write\")}}\n")
	write(t, filepath.Join(wt, ".env"), "SYNTHETIC=ignored")
	template, err := filepath.Abs("../../internal/templates/projects/go.yaml")
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"project", "add", "generic", "--template-file", template, "--root", r.main}
	before := treeHash(t, e.root)
	if out, rc := e.run("", append(args, "--dry-run")...); rc != 0 || !strings.Contains(out, "unit-test") {
		t.Fatal(rc, out)
	}
	if _, err := os.Stat(profile); !os.IsNotExist(err) {
		t.Fatal("dry run registered project")
	}
	if out, rc := e.run("", args...); rc != 0 {
		t.Fatal(rc, out)
	}
	home := t.TempDir()
	if out, rc := e.runEnv(wt, []string{"HOME=" + home, "GOCACHE=" + filepath.Join(home, "cache")}, "test"); rc != 0 || !strings.Contains(out, "example.invalid/toy") {
		t.Fatal(rc, out)
	}
	if before != treeHash(t, e.root) {
		t.Fatal("test changed worktree or git directory")
	}
	if _, err := os.Stat(filepath.Join(wt, "artifact")); !os.IsNotExist(err) {
		t.Fatal("artifact written to worktree")
	}
	name := filepath.Join(home, "link.yaml")
	if err := os.Symlink(template, name); err != nil {
		t.Fatal(err)
	}
	if _, rc := e.run("", "project", "add", "other", "--root", r.main, "--template-file", name, "--dry-run"); rc == 0 {
		t.Fatal("accepted linked template")
	}
}

func TestMCPPolicy(t *testing.T) {
	e := newEnv(t)
	r := e.newRepo("local", 1, sandboxProject)
	cfg := filepath.Join(e.home, "config", "config.yaml")
	for _, tc := range []struct {
		name, policy    string
		strict, outside bool
		want            int
	}{
		{"default", "", false, false, 69},
		{"explicit", "agents:\n  mcp_fallback: direct\n", false, false, 17},
		{"strict", "agents:\n  mcp_fallback: direct\n", true, false, 69},
		{"ignore-unregistered", "", true, true, 17},
		{"block-unregistered", "agents:\n  mcp_outside: deny\n", false, true, 69},
		{"bad-config", "agents:\n  mcp_fallback: bad\n", false, false, 69},
		{"bad-config-outside", "agents:\n  mcp_fallback: bad\n", false, true, 69},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write(t, cfg, testConfig+"\n"+tc.policy)
			args := []string{"mcp", "chrome-devtools", "--registered-only"}
			if tc.strict {
				args = append(args, "--strict")
			}
			args = append(args, "--", "/bin/sh", "-c", "echo test-direct;exit 17")
			cwd := r.main
			if tc.outside {
				cwd = e.root
			}
			out, rc := e.runEnv(cwd, []string{"CLAUDE_PROJECT_DIR="}, args...)
			if rc != tc.want || strings.Contains(out, "test-direct") != (tc.want == 17) {
				t.Fatal(rc, out)
			}
		})
	}
}

func TestLocalProjectRegistration(t *testing.T) {
	e := newEnv(t)
	r := e.newRepo("demo", 1, sandboxProject)
	dir := filepath.Join(e.home, "config", "projects")
	if err := os.Remove(filepath.Join(dir, "demo.yaml")); err != nil {
		t.Fatal(err)
	}
	before := treeHash(t, dir)
	for _, args := range [][]string{
		{"project", "add", "sample", "--help"},
		{"project", "add", "sample", "--template", "pnpm", "--dry-run"},
		{"project", "templates", "--json"},
	} {
		if out, code := e.run(r.main, args...); code != 0 || !strings.Contains(out, "pnpm") && args[len(args)-1] != "--help" {
			t.Fatal(args, code, out)
		}
	}
	for _, opts := range [][]string{{"--template", "go", "--template-file", "other.yaml"}, {"--root", ""}, {"--repo", ""}, {"--template", "unknown"}, {"--root", ".", "--root", "."}} {
		if out, code := e.run(r.main, append([]string{"project", "add", "sample"}, opts...)...); code != 64 {
			t.Fatal(opts, code, out)
		}
	}
	if treeHash(t, dir) != before {
		t.Fatal("inspection changed local config")
	}
	if out, code := e.run(r.main, "project", "add", "sample", "--template", "pnpm"); code != 0 {
		t.Fatal(code, out)
	}
	saved := treeHash(t, dir)
	if out, code := e.run(r.wts[0], "project", "add", "again"); code != 0 || treeHash(t, dir) != saved {
		t.Fatal("registered a second time", code, out)
	}
	if out, code := e.run(r.wts[0], "typecheck", "--dry-run"); code != 0 || !strings.Contains(out, "pnpm") || !strings.Contains(out, "typecheck") {
		t.Fatal("unrecognized worktree", code, out)
	}
}
