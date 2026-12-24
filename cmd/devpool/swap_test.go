package main

import (
	"strings"
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
)

func TestSwapFormatting(t *testing.T) {
	r := core.SwapReport{PageBytes: 4096, Usage: &core.SwapUsage{UsedMiB: 4096, TotalMiB: 8192}}
	warm := swapLine(&r)
	if !strings.Contains(warm, "計測中") || strings.Contains(warm, "MiB/s") || strings.Contains(warm, "ピーク") {
		t.Fatalf("first sample: %q", warm)
	}
	if s := swapLine(&core.SwapReport{}); !strings.Contains(s, "取得不能") || !strings.Contains(s, "使用量不明") || strings.Contains(s, "0.00") {
		t.Fatalf("unavailable: %q", s)
	}
	r.UsageHigh = true
	r.Rates = &core.SwapRates{InMiBPerSec: 3.25, OutMiBPerSec: 17.5, Seconds: 5}
	r.Trend = &core.SwapTrend{PeakMiB: 8192, ChangeMiB: -1024, Seconds: 210}
	r.OutWarning = true
	got := memorySwapLine(core.MemorySnapshot{Swap: &r})
	for _, want := range []string{"4.00 / 8.00 GiB", "使用量通知中", "3.25", "17.50", "警告中", "210秒", "-1024.0 MiB", "ピーク 8.00 GiB"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s: %s", want, got)
		}
	}
	legacy := memorySwapLine(core.MemorySnapshot{At: time.Now(), SwapTotalMB: 1024, SwapUsedMB: 768, SwapOutsPerSec: 150})
	if !strings.Contains(legacy, "150 pages/s") || !strings.Contains(legacy, "0.75 / 1.00 GiB") || strings.Contains(legacy, "MiB/s") {
		t.Fatalf("legacy: %q", legacy)
	}
}

func TestSwapInvalidCLI(t *testing.T) {
	t.Setenv("DEVPOOL_HOME", t.TempDir())
	for _, args := range [][]string{{"bad"}, {"--watch", "--interval", "0"}, {"--watch", "--count", "0"}, {"--interval", "4"}, {"--count", "2"}, {"--watch", "--interval", "a"}, {"--mode", "sandbox"}, {"--dry-run"}, {"--", "arg"}} {
		if got := cmdSwap(args); got != exitUsage {
			t.Errorf("swap %v returned %d", args, got)
		}
	}
}

func TestSwapSmallNonzeroRate(t *testing.T) {
	if rateText(0) != "0.00" || rateText(1.0/1024) != "<0.01" || rateText(0.01) != "0.01" {
		t.Fatal("low activity lost")
	}
}
