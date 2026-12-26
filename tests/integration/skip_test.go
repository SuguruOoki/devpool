package integration

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 待機中の検査を省略できる。git commit はコミットを行い、フック内の対象の検査だけを外す。
func TestSkipWaitingChecks(t *testing.T) {
	e := newEnv(t)
	r := e.newRepo("demo", 1, sandboxProject)
	wt := r.wts[0]
	home := t.TempDir()
	link := filepath.Join(home, ".local", "bin", "pnpm")
	original := filepath.Join(home, "tools", "pnpm")
	write(t, original, "#!/bin/sh\necho \"RAN:$1\"\n")
	hook := filepath.Join(r.main, ".git", "hooks", "pre-commit")
	write(t, hook, "#!/bin/sh\npnpm oxlint --type-check a.txt || exit 1\npnpm oxfmt a.txt\n")
	for _, p := range []string{original, hook} {
		if err := os.Chmod(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(original, link); err != nil {
		t.Fatal(err)
	}
	agent := []string{"DEVPOOL_INTEGRATE_HOME=" + home, "CLAUDECODE=1", "PATH=" + filepath.Dir(link) + ":" + os.Getenv("PATH")}
	if out, code := e.runEnv("", agent[:1], "integrate", "apply", "pnpm-shim", "--yes"); code != 0 {
		t.Fatalf("%d %s", code, out)
	}
	e.run("", "up")
	blocker, bb := e.start(e.root, nil, "run", "--exclusive", "--", "sh", "-c", "echo started; sleep 60")
	waitFor(t, 20*time.Second, func() bool { return strings.Contains(readBuf(bb), "started") }, "blocker")

	write(t, filepath.Join(wt, "a.txt"), "changed\n")
	e.git(wt, "add", "a.txt")
	queue := func(extra ...string) string {
		out, code := e.runEnv(wt, agent, append([]string{"run", "--async", "--quiet", "--kind", "lint", "--"}, extra...)...)
		if code != 0 {
			t.Fatalf("%d %s", code, out)
		}
		return strings.TrimSpace(out)
	}
	commit := queue("git", "commit", "-qm", "skip")
	shell := queue("sh", "-c", "echo not-only-a-check")

	out, _ := e.run(wt, "explain", commit)
	if !strings.Contains(out, "devpool skip "+commit) || !strings.Contains(out, "コミットは行い") {
		t.Fatalf("選択肢が出ない:\n%s", out)
	}
	for _, bad := range [][]string{
		{"skip", commit}, // 理由なし
		{"skip", commit, "--reason", "メモリ不足"}, // AI で承認なし
		{"skip", shell, "--reason", "x", "--approved"},
	} {
		if out, code := e.runEnv(wt, agent, bad...); code != 64 {
			t.Fatalf("%v: %d %s", bad, code, out)
		}
	}
	if out, code := e.runEnv(wt, agent, "skip", commit, "--reason", "メモリ不足", "--approved"); code != 0 {
		t.Fatalf("%d %s", code, out)
	}

	// 検査だけのジョブは、実行せずに呼び出し元（フックなど）へ 0 を返す。
	cmd := exec.Command(link, "oxlint", "a.txt")
	cmd.Dir, cmd.Env = wt, e.baseEnv(append(agent, "DEVPOOL_QUIET=1")...)
	done := make(chan string, 1)
	go func() { b, err := cmd.CombinedOutput(); done <- string(b) + map[bool]string{true: "EXIT0"}[err == nil] }()
	var direct string
	waitFor(t, 20*time.Second, func() bool {
		out, _ := e.run(wt, "queue")
		for _, l := range strings.Split(out, "\n") {
			if f := strings.Fields(l); len(f) > 2 && f[1] == "queued" && f[0] != commit && f[0] != shell {
				direct = f[0]
			}
		}
		return direct != ""
	}, "direct lint queued")
	if out, code := e.run(wt, "skip", direct, "--reason", "メモリ不足"); code != 0 {
		t.Fatalf("%d %s", code, out)
	}
	if got := <-done; !strings.Contains(got, "未実行です") || !strings.Contains(got, "EXIT0") || strings.Contains(got, "RAN:") {
		t.Fatalf("direct: %s", got)
	}
	if out, _ := e.run(wt, "result", direct); !strings.Contains(out, "skipped") {
		t.Fatalf("合格と区別できない: %s", out)
	}

	_ = blocker.Process.Signal(os.Interrupt)
	_ = exitCode(blocker)
	out, code := e.run(wt, "result", commit, "--wait", "--follow")
	if code != 0 || !strings.Contains(out, "lint を省略しました") || strings.Contains(out, "RAN:oxlint") || !strings.Contains(out, "RAN:oxfmt") {
		t.Fatalf("commit: %d\n%s", code, out)
	}
	if got := e.git(wt, "log", "-1", "--format=%s"); strings.TrimSpace(got) != "skip" {
		t.Fatalf("コミットされていない: %s", got)
	}
	if out, _ := e.run("", "events", "--kind", "check.skipped"); strings.Count(out, "メモリ不足") != 2 {
		t.Fatalf("記録: %s", out)
	}
	// 省略は選んだ 1 件だけ。次のコミットでは検査が動く。
	write(t, filepath.Join(wt, "a.txt"), "again\n")
	e.git(wt, "add", "a.txt")
	if out, code := e.runEnv(wt, agent, "run", "--kind", "lint", "--", "git", "commit", "-qm", "next"); code != 0 || !strings.Contains(out, "RAN:oxlint") {
		t.Fatalf("next: %d %s", code, out)
	}
}

// メモリ不足で待機した検査には、選べる対応を 1 度だけ表示する。
func TestMemoryWaitOffersChoices(t *testing.T) {
	e := newEnv(t)
	cfg := filepath.Join(e.home, "config", "config.yaml")
	write(t, cfg, strings.Replace(testConfig, "  lint: 100\n", "  lint: 7909\n", 1))
	e.run("", "up")
	bin := t.TempDir()
	pnpm := filepath.Join(bin, "pnpm")
	write(t, pnpm, "#!/bin/sh\necho RAN\n")
	if err := os.Chmod(pnpm, 0o700); err != nil {
		t.Fatal(err)
	}
	cmd, b := e.start(e.root, nil, "run", "--kind", "lint", "--", pnpm, "oxlint")
	waitFor(t, 20*time.Second, func() bool {
		return strings.Contains(readBuf(b), "devpool skip 1") || strings.Contains(readBuf(b), "RAN")
	}, "choices")
	if strings.Contains(readBuf(b), "RAN") {
		_ = exitCode(cmd)
		t.Skip("空きメモリが足りているため、待機を再現できない")
	}
	time.Sleep(3 * time.Second)
	explain, _ := e.run("", "explain", "1")
	out, code := e.run("", "skip", "1", "--reason", "空きメモリ不足")
	if code != 0 || exitCode(cmd) != 0 {
		t.Fatalf("skip: %d %s\n%s", code, out, readBuf(b))
	}
	got := readBuf(b)
	if strings.Count(got, "devpool skip 1") != 1 || strings.Contains(got, "RAN") || !strings.Contains(got, "lint は未実行です") {
		t.Fatalf("%s", got)
	}
	t.Logf("待機側:\n%s\nexplain:\n%s\nskip:\n%s", got, explain, out)
}
