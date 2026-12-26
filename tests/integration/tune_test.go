package integration

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// 計測から承認・適用・差し戻しまでを、ダミーのテストコマンドで通す。
func TestTuneBenchAndSet(t *testing.T) {
	e := newEnv(t)
	project := "# 手書きのコメント\nname: app\nmatch:\n  git_common_dirs: [\"{{GITDIR}}\"]\ndefault_mode: inplace\n"
	repo := e.newRepo("app", 0, project).main
	path := filepath.Join(e.home, "config", "projects", "app.yaml")
	raw, _ := os.ReadFile(path)
	project = string(raw)
	e.run("", "up")
	seen := filepath.Join(t.TempDir(), "seen")
	fake := filepath.Join(t.TempDir(), "fake-test")
	write(t, fake, "#!/bin/sh\necho \"$VITEST_MAX_WORKERS\" >> '"+seen+"'\nsleep $((6 / VITEST_MAX_WORKERS))\n")
	if err := os.Chmod(fake, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(devpoolBin, "tune", "bench", "--workers", "1,2", "--rounds", "1", "--json", "--", fake)
	cmd.Dir, cmd.Env = repo, e.baseEnv()
	out, err := cmd.Output()
	var b struct {
		Project     string
		Recommended int `json:"recommended_workers"`
		Trials      []struct {
			Workers int
			Seconds float64
			OK      bool
		}
		Next *struct{ Command, Revert string }
	}
	if err != nil || json.Unmarshal(out, &b) != nil || b.Project != "app" || len(b.Trials) != 2 || !b.Trials[1].OK || b.Trials[0].Seconds < b.Trials[1].Seconds+1 {
		t.Fatalf("%v %s", err, out)
	}
	if b.Recommended != 2 || b.Next == nil || !strings.Contains(b.Next.Command, "unit-test-workers 2 --project app --approved") || !strings.Contains(b.Next.Revert, "unit-test-workers 0") {
		t.Fatalf("%s", out)
	}
	if got, _ := os.ReadFile(seen); string(got) != "1\n2\n" {
		t.Fatalf("ワーカー数がコマンドに届いていない: %q", got)
	}
	if got, _ := os.ReadFile(path); string(got) != project {
		t.Fatal("計測だけで設定が変わった")
	}

	// AI エージェントは承認なしでは変更できない。dry-run はできる
	agent := func(args ...string) (string, int) {
		c := exec.Command(devpoolBin, args...)
		c.Dir, c.Env = repo, e.baseEnv("DEVPOOL_AGENT=claude", "CLAUDECODE=1")
		o, _ := c.CombinedOutput()
		return string(o), c.ProcessState.ExitCode()
	}
	set := []string{"tune", "set", "unit-test-workers", "2", "--project", "app"}
	if o, code := agent(set...); code != 64 || !strings.Contains(o, "承認") {
		t.Fatalf("%d %s", code, o)
	}
	if o, code := agent(append(set, "--dry-run")...); code != 0 {
		t.Fatalf("%d %s", code, o)
	}
	if got, _ := os.ReadFile(path); string(got) != project {
		t.Fatal("承認前に設定が変わった")
	}
	if o, code := agent(append(set, "--approved")...); code != 0 || !strings.Contains(o, "反映しました") {
		t.Fatalf("%d %s", code, o)
	}
	got, _ := os.ReadFile(path)
	if !strings.HasPrefix(string(got), project) || !strings.Contains(string(got), "unit_test_workers: 2") {
		t.Fatalf("%s", got)
	}

	// 再起動なしで次のジョブに効く。差し戻しも同じ
	use := func(want string) {
		t.Helper()
		_ = os.Remove(seen)
		c := exec.Command(devpoolBin, "run", "--kind", "unit-test", "--", fake)
		c.Dir, c.Env = repo, e.baseEnv()
		if o, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, o)
		}
		if got, _ := os.ReadFile(seen); strings.TrimSpace(string(got)) != want {
			t.Fatalf("%q, want %s", got, want)
		}
	}
	use("2")
	if o, code := e.run("", "tune", "set", "unit-test-workers", "0", "--project", "app"); code != 0 {
		t.Fatalf("%d %s", code, o)
	}
	use("1")
}

func TestTunePlanAndValidation(t *testing.T) {
	e := newEnv(t)
	cfg := filepath.Join(e.home, "config", "config.yaml")
	before, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	out, code := e.run("", "tune", "--json")
	var p struct {
		Schema  string
		Rules   []string
		Actions []any
		Machine struct {
			Budget int `json:"cpu_budget"`
		}
	}
	if code != 0 || json.Unmarshal([]byte(out), &p) != nil || p.Schema != "devpool.tune/v1" || len(p.Rules) == 0 || p.Machine.Budget < 1 || p.Actions == nil {
		t.Fatalf("%d %s", code, out)
	}
	for _, bad := range [][]string{{"x"}, {"bench"}, {"bench", "--workers", "0", "--", "true"}, {"bench", "--workers", "999", "--", "true"}, {"bench", "--rounds", "9", "--", "true"},
		{"set", "unit-test-workers", "2"}, {"set", "unit-test-workers", "2", "--project", "none"}, {"set", "unit-test-workers", "-1", "--project", "../x"},
		{"set", "estimate.build", "999999"}, {"set", "estimate.nothing", "100"}, {"set", "scheduler.safety_factor", "1"}} {
		if o, code := e.run("", append([]string{"tune"}, bad...)...); code != 64 {
			t.Errorf("%v: %d %s", bad, code, o)
		}
	}
	if o, code := e.run("", "tune", "bench", "--workers", "1", "--rounds", "1", "--json", "--", "/usr/bin/false"); code == 0 || !strings.Contains(o, `"recommended_workers": 0`) {
		t.Errorf("失敗した計測から推奨を出した: %d %s", code, o)
	}
	if now, _ := os.ReadFile(cfg); string(now) != string(before) {
		t.Fatal("参照と不正な指定で設定が変わった")
	}
	if o, code := e.run("", "tune", "set", "estimate.build", "7000", "--json"); code != 0 || !strings.Contains(o, `"value": 7000`) {
		t.Fatalf("%d %s", code, o)
	}
	if now, _ := os.ReadFile(cfg); !strings.Contains(string(now), "build: 7000") {
		t.Fatalf("%s", now)
	}
}
