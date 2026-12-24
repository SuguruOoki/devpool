package integration

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// 専用の agent 起動を使わず、ユーザーの pnpm リンクを通る経路を隔離して確認する。
func TestGlobalPnpmAgentRouting(t *testing.T) {
	e := newEnv(t)
	r := e.newRepo("demo", 1, sandboxProject+"scripts:\n  test: unit-test\n")
	home := t.TempDir()
	link := filepath.Join(home, ".local", "bin", "pnpm")
	original := filepath.Join(home, "tools", "original-pnpm")
	write(t, original, `#!/bin/sh
printf 'probe:%s:%s:%s\n' "${DEVPOOL_ACTIVE:-no}" "${VITEST_MAX_WORKERS:-default}" "$2"
exit 7
`)
	if err := os.Chmod(original, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(link), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(original, link); err != nil {
		t.Fatal(err)
	}
	extra := []string{"DEVPOOL_INTEGRATE_HOME=" + home, "VITEST_MAX_WORKERS="}
	for _, op := range []string{"apply", "revert"} {
		if out, code := e.runEnv("", extra, "integrate", op, "pnpm-shim", "--yes"); code != 0 {
			t.Fatalf("%s: %d %s", op, code, out)
		}
		if op == "revert" {
			break
		}
		for _, tc := range []struct{ dir, marker, want string }{
			{r.wts[0], "CODEX_THREAD_ID=test", "1:1"},
			{r.wts[0], "CLAUDECODE=1", "1:1"},
			{r.wts[0], "CLAUDECODE=", "no:default"},
			{e.root, "CODEX_THREAD_ID=test", "no:default"},
		} {
			cmd := exec.Command(link, "test", "arg with spaces")
			cmd.Dir = tc.dir
			cmd.Env = e.baseEnv(append(extra, tc.marker)...)
			out, err := cmd.CombinedOutput()
			if err == nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 7 || !strings.Contains(string(out), "probe:"+tc.want+":arg with spaces") {
				t.Fatalf("%s %v %s", tc.marker, err, out)
			}
		}
	}
	if target, err := os.Readlink(link); err != nil || target != original {
		t.Fatalf("original link not restored: %v", err)
	}
}
