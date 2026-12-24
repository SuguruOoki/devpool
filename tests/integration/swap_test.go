package integration

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
)

func TestSwapWatchWithoutDaemon(t *testing.T) {
	e := newEnv(t)
	before := treeHash(t, e.home)
	out, code := e.run("", "swap", "--watch", "--count", "2", "--interval", "1", "--json")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if code != 0 || len(lines) != 2 {
		t.Fatalf("watch: %d %s", code, out)
	}
	var a, b core.SwapReport
	if json.Unmarshal([]byte(lines[0]), &a) != nil || json.Unmarshal([]byte(lines[1]), &b) != nil || a.Source != "local" || a.Rates != nil || a.Trend != nil || b.Source != "local" || b.Usage == nil || b.Rates == nil || b.Trend == nil || b.Rates.Seconds <= 0 || b.PageBytes == 0 || b.Trend.Seconds != b.Rates.Seconds {
		t.Fatalf("invalid stream: %s", out)
	}
	if out, code := e.run("", "swap", "--json"); code != 0 || json.Unmarshal([]byte(out), &b) != nil || b.Source != "local" || b.Rates == nil || b.Usage == nil {
		t.Fatalf("single: %d %s", code, out)
	}
	if treeHash(t, e.home) != before {
		t.Fatal("direct monitoring changed files or started a daemon")
	}
}

func TestSwapDaemonReports(t *testing.T) {
	e := newEnv(t)
	// 使用量が 0 の Mac でも動くよう実測値に応じて履歴を判定する。負荷はかけない。
	cfg := strings.Replace(testConfig, "pressure:\n", "pressure:\n  swap_used_warn_mib: 1\n  swapout_warn_mib_per_sec: 1000000\n", 1)
	path := filepath.Join(e.home, "config", "config.yaml")
	write(t, path, cfg)
	must := func(args ...string) string {
		t.Helper()
		out, code := e.run("", args...)
		if code != 0 {
			t.Fatalf("%v: %d %s", args, code, out)
		}
		return out
	}
	must("up")
	var r core.SwapReport
	waitFor(t, 10*time.Second, func() bool {
		out := must("swap", "--json")
		if err := json.Unmarshal([]byte(out), &r); err != nil {
			t.Fatalf("invalid report: %v", err)
		}
		return r.Source == "daemon" && r.Rates != nil && r.Trend != nil
	}, "daemon swap observations")
	if r.PageBytes == 0 || r.Usage == nil || r.WarnOutMiBPerSec != 1000000 || r.WarnUsedMiB != 1 || r.OutWarning {
		t.Fatalf("bad report: %+v", r)
	}
	for _, cmd := range []string{"status", "memory", "queue"} {
		var v struct {
			Machine struct {
				Memory core.MemorySnapshot `json:"memory"`
			} `json:"machine"`
		}
		out := must(cmd, "--json")
		if err := json.Unmarshal([]byte(out), &v); err != nil {
			t.Fatalf("%s: %v", cmd, err)
		}
		m := v.Machine.Memory
		sw := m.Swap
		if sw == nil || sw.Source != "daemon" || sw.Rates == nil || sw.Usage == nil || !m.At.Equal(sw.At) || m.SwapUsedMB != int64(sw.Usage.UsedMiB) || m.SwapTotalMB != int64(sw.Usage.TotalMiB) || m.SwapOutsPerSec != sw.Rates.OutPagesPerSec {
			t.Fatalf("inconsistent %s: %+v", cmd, m)
		}
	}
	for _, cmd := range []string{"status", "memory", "swap"} {
		out := must(cmd)
		for _, word := range []string{"スワップ", "IN ", "OUT ", "MiB/s", "ピーク"} {
			if !strings.Contains(out, word) {
				t.Fatalf("%s omits %q", cmd, word)
			}
		}
	}
	var events []struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal([]byte(must("events", "--kind", "swap", "--json")), &events); err != nil {
		t.Fatal(err)
	}
	if len(events) > 1 || (len(events) == 1 && events[0].Kind != "swap.usage.high") || (r.Usage.UsedMiB >= 1 && len(events) != 1) {
		t.Fatalf("duplicate or missing notification: %+v", events)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != cfg {
		t.Fatalf("config changed: %v", err)
	}
}
