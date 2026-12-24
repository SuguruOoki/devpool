package integration

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReserveOffline(t *testing.T) {
	e := newEnv(t)
	path := filepath.Join(e.home, "config", "config.yaml")
	original := "# local\n" + strings.Replace(testConfig, "physical_memory_gb: auto", "physical_memory_gb: 16", 1)
	write(t, path, original)
	before := treeHash(t, e.home)
	for _, args := range [][]string{
		{"config", "reserve"},
		{"config", "reserve", "--json"},
		{"config", "reserve", "--help", "2GB"},
		{"config", "reserve", "4GB", "--dry-run"},
		{"config", "reserve", "--reset", "--dry-run"},
	} {
		if out, code := e.run("", args...); code != 0 {
			t.Fatalf("%v: %d %s", args, code, out)
		}
	}
	for _, args := range [][]string{
		{"-1"}, {"NaN"}, {"abc"}, {"16GiB"}, {"100%"}, {"4GB", "--reset"}, {"4GB", "5GB"}, {"4GB", "--", "invalid"}, {"--dryrun", "4GB"}, {"--force", "4GB"},
	} {
		if out, code := e.run("", append([]string{"config", "reserve"}, args...)...); code != 64 {
			t.Errorf("%v: exit %d %s", args, code, out)
		}
	}
	if treeHash(t, e.home) != before {
		t.Fatal("read-only or invalid request wrote files")
	}
	out, code := e.run("", "config", "reserve", "25%", "--json")
	var r struct {
		Reserve   int    `json:"reserve_mb"`
		Budget    int    `json:"budget_mb"`
		Exclusive int    `json:"exclusive_budget_mb"`
		Changed   bool   `json:"changed"`
		Active    any    `json:"active"`
		Backup    string `json:"backup"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &r) != nil || !r.Changed || r.Active != nil || r.Reserve != 4096 || r.Budget != 6144 || r.Exclusive != 12288 {
		t.Fatalf("offline: %d %s", code, out)
	}
	if b, err := os.ReadFile(r.Backup); err != nil || string(b) != original {
		t.Fatalf("backup: %v %q", err, b)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != strings.Replace(original, "emergency_reserve_gb: 3", "emergency_reserve_gb: 4", 1) {
		t.Fatalf("config: %v %q", err, b)
	}
	before = treeHash(t, e.home)
	if out, code := e.run("", "config", "reserve", "4096MiB"); code != 0 || before != treeHash(t, e.home) {
		t.Fatalf("no-op wrote files: %d %s", code, out)
	}
	if out, code := e.run("", "version", "--json"); code != 0 || strings.Contains(out, `"daemon"`) {
		t.Fatalf("started daemon: %d %s", code, out)
	}
	if out, code := e.run("", "queue", "--json"); code != 0 || !strings.Contains(out, `"emergency_reserve_mb": 4096`) {
		t.Fatalf("startup: %d %s", code, out)
	}
	if out, code := e.run("", "config", "reserve", "--reset"); code != 0 {
		t.Fatalf("reset: %d %s", code, out)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != strings.Replace(original, "emergency_reserve_gb: 3", "emergency_reserve_gb: auto", 1) {
		t.Fatalf("reset other settings: %v %q", err, b)
	}
}

// 実際にメモリを消費せず、見積もりだけで専有予算の内外を行き来させる。
func TestReserveRunningAndQueued(t *testing.T) {
	e := newEnv(t)
	cfg := strings.Replace(testConfig, "physical_memory_gb: auto", "physical_memory_gb: 16", 1)
	cfg = strings.Replace(cfg, "build: 200", "build: 4096", 1)
	cfg = strings.Replace(cfg, "monitor_interval_seconds: 1", "monitor_interval_seconds: 60", 1)
	write(t, filepath.Join(e.home, "config", "config.yaml"), cfg)
	runOK := func(args ...string) string {
		t.Helper()
		out, code := e.run("", args...)
		if code != 0 {
			t.Fatalf("%v: %d %s", args, code, out)
		}
		return strings.TrimSpace(out)
	}
	pid := runOK("up", "--json")
	first := runOK("run", "--async", "--quiet", "--kind", "typecheck-full", "--", "sh", "-c", "touch ready; while [ ! -e release ]; do sleep 0.05; done; echo done")
	waitFor(t, 10*time.Second, func() bool { _, err := os.Stat(filepath.Join(e.root, "ready")); return err == nil }, "running")
	second := runOK("run", "--async", "--quiet", "--kind", "build", "--", "touch", "should-not-run")
	assertQueue := func(queued, reserve int) {
		t.Helper()
		out := runOK("queue", "--json")
		var q struct {
			Running []jobView `json:"running"`
			Queued  []jobView `json:"queued"`
			Machine struct {
				Reserve   int `json:"emergency_reserve_mb"`
				Exclusive int `json:"exclusive_budget_mb"`
			} `json:"machine"`
		}
		if json.Unmarshal([]byte(out), &q) != nil || len(q.Running) != 1 || len(q.Queued) != queued || q.Machine.Reserve != reserve || q.Machine.Exclusive != 16384-reserve {
			t.Fatalf("queue expected queued=%d reserve=%d, got %s", queued, reserve, out)
		}
	}
	assertQueue(1, 3072)
	runOK("config", "reserve", "14GB", "--dry-run")
	assertQueue(1, 3072)
	// 予備の更新で、編集中の無関係なプロジェクト設定まで読み込まない。
	write(t, filepath.Join(e.home, "config", "projects", "incomplete.yaml"), "name: [\n")
	if s := runOK("config", "reserve", "14GiB", "--json"); !strings.Contains(s, `"reloaded": true`) {
		t.Fatal(s)
	}
	waitFor(t, 5*time.Second, func() bool {
		for _, j := range e.history() {
			if j.Kind == "build" && j.State == "rejected" && j.ExitCode == 75 {
				return true
			}
		}
		return false
	}, "queued build rejected immediately")
	assertQueue(0, 14336)
	if out, code := e.run("", "result", second, "--wait"); code != 75 {
		t.Fatalf("old build: %d %s", code, out)
	}
	if out, code := e.run("", "run", "--kind", "build", "--no-queue", "--", "touch", "should-not-run"); code != 75 || !strings.Contains(out, "専有予算") {
		t.Fatalf("new build: %d %s", code, out)
	}
	if _, err := os.Stat(filepath.Join(e.root, "should-not-run")); !os.IsNotExist(err) {
		t.Fatalf("build executed: %v", err)
	}
	if s := runOK("status", "--json"); !strings.Contains(s, `"emergency_reserve_mb": 14336`) {
		t.Fatal("status did not update")
	}
	if s := runOK("up", "--json"); s != pid {
		t.Fatal("daemon restarted")
	}
	write(t, filepath.Join(e.root, "release"), "")
	runOK("result", first, "--wait")
	runOK("config", "reserve", "--reset")
	runOK("run", "--kind", "build", "--", "true")
}

func TestReserveConcurrentWriters(t *testing.T) {
	e := newEnv(t)
	out, code := e.run("", "up")
	if code != 0 {
		t.Fatal(code, out)
	}
	const writers = 5
	// 各書き込みの直前に見えていた値を集め、最終値を加えるとすべての値が一度ずつ現れる。
	var finish []func() int
	for _, value := range []string{"128MiB", "256MiB", "384MiB", "512MiB", "640MiB"} {
		c, b := e.start("", nil, "config", "reserve", value, "--json")
		finish = append(finish, func() int {
			t.Helper()
			rc := exitCode(c)
			var r struct {
				Reserve  int `json:"reserve_mb"`
				Previous struct {
					Reserve int `json:"reserve_mb"`
				} `json:"previous"`
				Active struct {
					Reserve int `json:"reserve_mb"`
				} `json:"active"`
			}
			if rc != 0 || json.Unmarshal(b.Bytes(), &r) != nil || r.Reserve != r.Active.Reserve {
				t.Errorf("concurrent writer: %d %s", rc, b)
			}
			return r.Previous.Reserve
		})
	}
	seen := map[int]int{}
	for _, f := range finish {
		seen[f()]++
	}
	out, code = e.run("", "config", "reserve", "--json")
	var r struct {
		Reserve int `json:"reserve_mb"`
		Active  struct {
			Reserve int `json:"reserve_mb"`
		} `json:"active"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &r) != nil || r.Reserve != r.Active.Reserve {
		t.Fatal(code, out)
	}
	seen[r.Reserve]++
	for _, n := range []int{3072, 128, 256, 384, 512, 640} {
		if seen[n] != 1 {
			t.Fatalf("lost update: %v", seen)
		}
	}
	files, err := filepath.Glob(filepath.Join(e.home, "config", "config.yaml.bak.*"))
	if err != nil || len(files) != writers {
		t.Fatalf("backups: %v %v", files, err)
	}
}
