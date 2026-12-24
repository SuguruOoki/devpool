package leak

import (
	"math/rand"
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/config"
)

func defaultCfg() config.LeakConfig { return config.Default().Browser.Leak }

func hasSignal(a Assessment, name string) bool {
	for _, s := range a.Signals {
		if s.Name == name {
			return true
		}
	}
	return false
}

// 例: settled 500, 750, 1050, 1400, 1900MB はリークの疑いとして扱う。
func TestSpecExampleIsSuspected(t *testing.T) {
	d := New(defaultCfg())
	t0 := time.Unix(1_700_000_000, 0)
	for i, mb := range []float64{500, 750, 1050, 1400, 1900} {
		d.AddSettled(int64(i+1), mb, t0.Add(time.Duration(i)*time.Minute))
	}
	a := d.Assess()
	if !a.Suspected || !a.RecycleRecommended {
		t.Fatalf("expected suspected leak: %+v", a)
	}
	for _, name := range []string{SignalConsecutive, SignalPerJobSlope, SignalBaseline, SignalMovingAverage} {
		if !hasSignal(a, name) {
			t.Errorf("expected signal %s in %+v", name, a.Signals)
		}
	}
	if a.BaselineDeltaMB != 1400 {
		t.Errorf("baseline delta = %v", a.BaselineDeltaMB)
	}
	if a.SlopeMBPerJob < 340 || a.SlopeMBPerJob > 350 {
		t.Errorf("slope = %v, want ~345", a.SlopeMBPerJob)
	}
	if a.EWMA <= 500 || a.EWMA >= 1900 {
		t.Errorf("ewma = %v", a.EWMA)
	}
}

func TestFlatNoisySeriesNotFlagged(t *testing.T) {
	d := New(defaultCfg())
	rng := rand.New(rand.NewSource(1))
	t0 := time.Unix(1_700_000_000, 0)
	for i := 0; i < 40; i++ {
		mb := 500 + rng.Float64()*40 - 20 // ±20MB の揺れ
		d.AddSettled(int64(i), mb, t0.Add(time.Duration(i)*time.Minute))
		at := t0.Add(time.Duration(i) * 2 * time.Second)
		d.AddSample(600+rng.Float64()*60-30, at)
	}
	a := d.Assess()
	if a.Suspected || a.RecycleRecommended || len(a.Signals) != 0 {
		t.Fatalf("flat noisy series flagged: %+v", a)
	}
}

func TestSingleBigJumpRecommendsRecycleButNotSuspected(t *testing.T) {
	d := New(defaultCfg())
	t0 := time.Unix(1_700_000_000, 0)
	for i, mb := range []float64{500, 505, 498, 502, 1700} {
		d.AddSettled(int64(i+1), mb, t0.Add(time.Duration(i)*time.Minute))
	}
	a := d.Assess()
	if !a.RecycleRecommended {
		t.Fatalf("expected recycle recommended: %+v", a)
	}
	if a.Suspected {
		t.Fatalf("single jump must not be concluded as a leak: %+v", a)
	}
	if !hasSignal(a, SignalBaseline) {
		t.Errorf("expected baseline growth signal: %+v", a.Signals)
	}
	if hasSignal(a, SignalConsecutive) {
		t.Errorf("single jump must not count as consecutive increases: %+v", a.Signals)
	}
	if len(a.Notes) == 0 {
		t.Errorf("expected explanatory note")
	}
}

func TestPerMinuteGrowth(t *testing.T) {
	d := New(defaultCfg())
	t0 := time.Unix(1_700_000_000, 0)
	// 2 秒ごとに 2 分間、600MB/分で増える
	for i := 0; i <= 60; i++ {
		at := t0.Add(time.Duration(i) * 2 * time.Second)
		d.AddSample(400+float64(i)*20, at)
	}
	a := d.Assess()
	if !hasSignal(a, SignalPerMinute) {
		t.Fatalf("expected per-minute growth signal: %+v", a)
	}
	if !a.RecycleRecommended {
		t.Fatal("expected recycle recommended")
	}
	if a.Suspected {
		t.Fatalf("one signal alone must not be suspected: %+v", a)
	}
	if a.SlopeMBPerMin < 590 || a.SlopeMBPerMin > 610 {
		t.Errorf("slope per min = %v", a.SlopeMBPerMin)
	}

	// settled 値も増えていれば 2 つ目の独立した信号になり、疑いになる
	for i, mb := range []float64{500, 620, 760, 900} {
		d.AddSettled(int64(i), mb, t0.Add(time.Duration(i)*time.Second))
	}
	a = d.Assess()
	if !a.Suspected {
		t.Fatalf("expected suspected with per-minute + consecutive: %+v", a)
	}
}

func TestShortSpanPerMinuteNotFlagged(t *testing.T) {
	d := New(defaultCfg())
	t0 := time.Unix(1_700_000_000, 0)
	// 20 秒しか観測していない急増は 1 分あたりの判定に使わない
	for i := 0; i <= 10; i++ {
		d.AddSample(400+float64(i)*100, t0.Add(time.Duration(i)*2*time.Second))
	}
	if a := d.Assess(); hasSignal(a, SignalPerMinute) {
		t.Fatalf("short span flagged: %+v", a)
	}
}

func TestResetClearsBaseline(t *testing.T) {
	d := New(defaultCfg())
	t0 := time.Unix(1_700_000_000, 0)
	for i, mb := range []float64{500, 750, 1050, 1400, 1900} {
		d.AddSettled(int64(i), mb, t0)
	}
	d.Reset()
	d.AddSettled(10, 800, t0)
	a := d.Assess()
	if a.Suspected || a.RecycleRecommended || a.BaselineDeltaMB != 0 || a.SettledCount != 1 {
		t.Fatalf("reset did not clear: %+v", a)
	}
}

func TestBoundedHistory(t *testing.T) {
	d := New(defaultCfg())
	t0 := time.Unix(1_700_000_000, 0)
	for i := 0; i < 5000; i++ {
		d.AddSettled(int64(i), 500, t0.Add(time.Duration(i)*time.Second))
		d.AddSample(500, t0.Add(time.Duration(i)*100*time.Millisecond))
	}
	a := d.Assess()
	if a.SettledCount > maxSettled || a.SampleCount > maxSamples {
		t.Fatalf("history not bounded: %+v", a)
	}
	// 負の値（不明）は無視する
	d.AddSettled(1, -1, t0)
	d.AddSample(-1, t0)
	if b := d.Assess(); b.SettledCount != a.SettledCount {
		t.Fatalf("unknown value recorded")
	}
}
