package scan

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/SuguruOoki/devpool/internal/sysinfo"
)

func TestScanSmoke(t *testing.T) {
	rep, err := Scan(sysinfo.NewSampler(), Options{ThresholdMB: 300})
	if err != nil {
		t.Fatal(err)
	}
	// Test logs can be copied into diagnostics. Keep process arguments,
	// current worktree names, ports and launchers out of them.
	for _, p := range rep.Processes {
		if p.PID <= 0 || p.MemoryMB < 0 {
			t.Fatal("invalid process observation")
		}
	}
	t.Logf("browsers=%d processes=%d rss_sum=%.0fMB footprint_sum=%.0fMB", len(rep.Browsers), len(rep.Processes), rep.RSSSumMB, rep.FootSumMB)
}

func TestWorktreeOf(t *testing.T) {
	if got := worktreeOf("/private/tmp/sample-feature.abcdefgh/src/lib"); got != "tmp:sample-feature.abcdefgh" {
		t.Fatalf("got %q", got)
	}
	home, _ := os.UserHomeDir()
	if got := worktreeOf(filepath.Join(home, "orca", "workspaces", "sample-api", "demo-branch", "lib")); got != "sample-api/demo-branch" {
		t.Fatalf("got %q", got)
	}
	if got := worktreeOf(home + "/ghq/github.com/example/sample-web/src"); got != "ghq:sample-web" {
		t.Fatalf("got %q", got)
	}
}
