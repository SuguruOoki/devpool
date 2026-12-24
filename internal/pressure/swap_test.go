package pressure

import (
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
)

func swapPoint(seconds int, pageBytes, in, out uint64, used float64) core.SwapSample {
	return core.SwapSample{At: t0.Add(time.Duration(seconds) * time.Second), PageBytes: pageBytes, PagesIn: in, PagesOut: out, Usage: &core.SwapUsage{TotalMiB: 64 * 1024, UsedMiB: used}}
}

func TestSwapRateAndPortableThreshold(t *testing.T) {
	for _, page := range []uint64{4096, 16384} {
		cfg := baseConfig()
		cfg.SwapoutWarnMiBPerSec = 16
		cfg.SwapoutWarnPagesPerSec = 1e9
		cfg.SwapUsedWarnMiB = 8192
		cfg.EscalateSamples = 2
		cfg.RecoveryStable = 10 * time.Second
		var m SwapMonitor
		pressure := New(cfg)
		var in, out uint64
		// 同じ 80 MiB の OUT。4 KiB なら毎秒 4096 ページ、16 KiB なら 1024 ページ。
		for i, want := range []core.Pressure{N, N, W, W, W, N} {
			if i > 0 {
				in += 40 * (1 << 20) / page
			}
			if i == 1 || i == 2 {
				out += 80 * (1 << 20) / page
			}
			r := m.Observe(swapPoint(i*5, page, in, out, 42*1024), cfg, 5*time.Second)
			if !r.UsageHigh || r.WarnOutMiBPerSec != 16 || r.OutWarning != (want == W) {
				t.Fatalf("page=%d i=%d report=%+v", page, i, r)
			}
			if i == 0 && (r.Rates != nil || r.Trend != nil) {
				t.Fatalf("initial values synthesized: %+v", r)
			}
			if i > 0 && (r.Rates == nil || r.Rates.InMiBPerSec != 8 || r.Rates.Seconds != 5 || r.Trend.ChangeMiB != 0) {
				t.Fatalf("page=%d i=%d rates/trend: %+v %+v", page, i, r.Rates, r.Trend)
			}
			if i == 1 && (r.Rates.OutMiBPerSec != 16 || r.Rates.OutPagesPerSec != float64(16*(1<<20)/page)) {
				t.Fatalf("out: %+v", r.Rates)
			}
			s := snap(i*5, 1, 8000)
			s.Swap = &r
			s.SwapUsedMB = 42 * 1024
			if got := pressure.Observe(s); got != want {
				t.Fatalf("page=%d i=%d pressure %v want %v", page, i, got, want)
			}
		}
	}
}

func TestSwapLegacyLimitAndOverride(t *testing.T) {
	for _, page := range []uint64{4096, 16384} {
		cfg := Config{SwapoutWarnPagesPerSec: 4000}
		var m SwapMonitor
		m.Observe(swapPoint(0, page, 0, 0, 0), cfg, time.Second)
		r := m.Observe(swapPoint(1, page, 0, 4000, 0), cfg, time.Second)
		if r.WarnOutMiBPerSec != float64(page*4000)/(1<<20) || !r.OutWarning {
			t.Fatalf("legacy: %+v", r)
		}
		s := snap(1, 1, 8000)
		s.Swap = &r
		s.SwapOutsPerSec = 4000
		if New(cfg).Candidate(s) != W {
			t.Fatal("legacy threshold ignored")
		}
		cfg.SwapoutWarnMiBPerSec = 64
		if New(cfg).Candidate(s) != N {
			t.Fatal("page threshold overrode explicit MiB/s")
		}
		cfg.SwapoutWarnMiBPerSec = 0
		cfg.SwapoutWarnPagesPerSec = 0
		if New(cfg).Candidate(s) != N {
			t.Fatal("disabled threshold raised pressure")
		}
	}
}

func TestSwapActualIntervalAndCounterReset(t *testing.T) {
	cfg := Config{SwapoutWarnMiBPerSec: 32, EscalateSamples: 2, RecoveryStable: 5 * time.Second}
	var m SwapMonitor
	first := swapPoint(2, 16384, 1<<50, 1<<50, 100)
	m.Observe(first, cfg, 2*time.Second)
	next := first
	next.At = first.At.Add(2500 * time.Millisecond)
	next.PagesOut += 6400
	next.PagesIn += 320
	r := m.Observe(next, cfg, 2*time.Second)
	if r.Rates == nil || r.Rates.OutMiBPerSec != 40 || r.Rates.InMiBPerSec != 2 || r.OutWarning {
		t.Fatalf("bad rate or one spike raised warning: %+v", r)
	}
	for _, sample := range []core.SwapSample{
		swapPoint(5, 16384, 20, 20, 130),    // カウンター巻き戻り
		swapPoint(6, 4096, 30, 30, 120),     // ページサイズ変更
		swapPoint(6, 4096, 40, 40, 100),     // 同時刻
		swapPoint(4, 4096, 50, 50, 100),     // 時計が逆行
		swapPoint(30, 4096, 51, 1<<45, 102), // 長い空白
		swapPoint(31, 0, 0, 0, 105),         // Mach 取得不能
		swapPoint(32, 4096, 60, 1<<46, 105),
	} {
		r = m.Observe(sample, cfg, 2*time.Second)
		if r.Rates != nil || r.OutWarning {
			t.Fatalf("invalid interval generated rate or warning: %+v", r)
		}
	}
	s := swapPoint(33, 4096, 60, 1<<46, 0)
	s.Usage = nil
	r = m.Observe(s, cfg, 2*time.Second)
	if r.Usage != nil || r.Trend != nil || r.Rates == nil || r.Rates.OutMiBPerSec != 0 {
		t.Fatalf("independent data sources: %+v", r)
	}
	r = m.Observe(swapPoint(34, 4096, 60, 1<<46, 0), cfg, 2*time.Second)
	if r.Usage == nil || r.Usage.UsedMiB != 0 || r.Trend != nil {
		t.Fatalf("missing sample bridged or real zero lost: %+v", r)
	}
}

func TestSwapUsageWarningIsInformational(t *testing.T) {
	cfg := Config{SwapUsedWarnMiB: 8192, SwapoutWarnMiBPerSec: 16, RecoveryStable: 10 * time.Second}
	var m SwapMonitor
	for i, used := range []float64{8191, 8192, 8191, 8192, 0, 0, 0} {
		r := m.Observe(swapPoint(i*5, 16384, uint64(i)*100000, 0, used), cfg, 5*time.Second)
		if r.UsageHigh != (i >= 1 && i < 6) || r.OutWarning {
			t.Fatalf("i=%d %+v", i, r)
		}
		s := snap(i*5, 1, 8000)
		s.Swap = &r
		s.SwapUsedMB = int64(used)
		if New(cfg).Candidate(s) != N {
			t.Fatal("high usage or swap-ins raised pressure")
		}
	}
}

func TestSwapWindowBoundedAndGaps(t *testing.T) {
	cfg := Config{SwapoutWarnMiBPerSec: 1, EscalateSamples: 2, RecoveryStable: 5 * time.Second}
	var m SwapMonitor
	for i := 0; i <= 1200; i++ {
		r := m.Observe(swapPoint(i, 4096, 0, uint64(i)*256, float64(1200-i)), cfg, time.Second)
		if m.count != min(i+1, swapPoints) {
			t.Fatalf("size %d after %d", m.count, i)
		}
		if i > 0 {
			span := float64(min(i, 300))
			if r.Trend == nil || r.Trend.Seconds != span || r.Trend.ChangeMiB != -span || r.Trend.PeakMiB != float64(1200-i)+span {
				t.Fatalf("trend at %d: %+v", i, r.Trend)
			}
		}
	}
	for i := 0; i <= 7; i++ {
		r := m.Observe(swapPoint(5000+i, 4096, 0, 1<<40, 25), cfg, time.Second)
		if i == 0 && (r.Trend != nil || r.Rates != nil) {
			t.Fatal("rate after sleep")
		}
		if r.OutWarning != (i < 6) {
			t.Fatalf("recovery without consecutive low samples i=%d %+v", i, r)
		}
	}
}

func TestSwapPeakAndNetChange(t *testing.T) {
	var m SwapMonitor
	for i, n := range []float64{600, 675.75, 610.25} {
		r := m.Observe(swapPoint(i*5, 4096, 0, 0, n), Config{}, 5*time.Second)
		if i == 2 && (r.Trend == nil || r.Trend.PeakMiB != 675.75 || r.Trend.ChangeMiB != 10.25 || r.Trend.Seconds != 10) {
			t.Fatalf("%+v", r.Trend)
		}
	}
}

func TestSwapDisableAlertsImmediately(t *testing.T) {
	cfg := Config{SwapoutWarnMiBPerSec: 1, SwapUsedWarnMiB: 1, RecoveryStable: time.Minute}
	var m SwapMonitor
	m.Observe(swapPoint(0, 4096, 0, 0, 1), cfg, time.Second)
	r := m.Observe(swapPoint(1, 4096, 0, 256, 1), cfg, time.Second)
	if !r.OutWarning || !r.UsageHigh {
		t.Fatalf("warnings missing: %+v", r)
	}
	r = m.Observe(swapPoint(2, 4096, 0, 512, 1), Config{}, time.Second)
	if r.OutWarning || r.UsageHigh || r.Rates == nil || r.Rates.OutMiBPerSec != 1 {
		t.Fatalf("disabled or data: %+v", r)
	}
}
