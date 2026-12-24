package daemon

import (
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/pressure"
)

func TestPortableSwapDefaults(t *testing.T) {
	for _, page := range []uint64{4096, 16384} {
		for _, mib := range []uint64{124, 125} {
			cfg := PressureConfig(config.DefaultsFor(8192).Pressure)
			var m pressure.SwapMonitor
			s := core.SwapSample{At: time.Unix(30, 0), PageBytes: page, Usage: &core.SwapUsage{TotalMiB: 16384, UsedMiB: 9000}}
			m.Observe(s, cfg, 2*time.Second)
			for sample := range 2 {
				s.At = s.At.Add(2 * time.Second)
				s.PagesOut += mib * (1 << 20) / page
				r := m.Observe(s, cfg, 2*time.Second)
				if r.WarnOutMiBPerSec != 62.5 || r.OutWarning != (mib == 125 && sample == 1) || !r.UsageHigh {
					t.Fatalf("page %d, %d MiB in 2 seconds, %+v", page, mib, r)
				}
			}
		}
	}
}

func TestSwapEventTransitions(t *testing.T) {
	config := pressure.Config{SwapoutWarnMiBPerSec: 16, SwapUsedWarnMiB: 8192, EscalateSamples: 2, RecoveryStable: 5 * time.Second}
	var m pressure.SwapMonitor
	var prev *core.SwapReport
	var out uint64
	for i, v := range []struct {
		used float64
		out  uint64
		want string
	}{
		{0, 0, ""},
		{8192, 16, "swap.usage.high"},
		{8200, 18, "swap.out.warning"},
		{8201, 18, ""},
		{8190, 18, ""},
		{8000, 0, "swap.usage.recovered"},
		{8000, 0, "swap.out.recovered"},
		{8000, 0, ""},
	} {
		out += v.out * 5 * 64
		s := core.SwapSample{At: time.Unix(50+int64(i)*5, 0), PageBytes: 16384, PagesOut: out, Usage: &core.SwapUsage{UsedMiB: v.used, TotalMiB: 9000}}
		r := m.Observe(s, config, 5*time.Second)
		evs := swapEvents(prev, r)
		if v.want == "" && len(evs) != 0 || v.want != "" && (len(evs) != 1 || evs[0].Kind != v.want || (evs[0].Level == "warn") != (v.want == "swap.out.warning")) {
			t.Fatalf("sample %d: got %+v, want %q", i, evs, v.want)
		}
		prev = &r
	}
}

func TestSwapEventsIndependent(t *testing.T) {
	report := core.SwapReport{OutWarning: true, UsageHigh: true, WarnOutMiBPerSec: 1, WarnUsedMiB: 10, Rates: &core.SwapRates{}, Usage: &core.SwapUsage{}}
	if evs := swapEvents(nil, report); len(evs) != 2 {
		t.Fatalf("missing simultaneous change: %+v", evs)
	}
	if evs := swapEvents(&report, core.SwapReport{}); len(evs) != 0 {
		t.Fatal("missing samples produced a recovery")
	}
}
