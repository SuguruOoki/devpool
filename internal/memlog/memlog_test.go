package memlog

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/store"
)

func TestWindowKeepsExtremesAndRecordsEscalation(t *testing.T) {
	now := time.Now()
	var w Window
	m := core.MemorySnapshot{UsedMB: 10, AvailableMB: 90}
	if !w.Observe(m, now) {
		t.Fatal("初回を記録しない")
	}
	w.Flush(m, now)
	if w.Observe(m, now.Add(2*time.Second)) {
		t.Fatal("間隔より早く記録した")
	}
	if w.Observe(core.MemorySnapshot{UsedMB: 80, AvailableMB: 20, SwapOutsPerSec: 7}, now.Add(4*time.Second)) {
		t.Fatal("間隔より早く記録した")
	}
	if !w.Observe(m, now.Add(Interval)) {
		t.Fatal("間隔が過ぎても記録しない")
	}
	if s := w.Flush(m, now.Add(Interval)); s.MaxUsedMB != 80 || s.MinAvailableMB != 20 || s.MaxSwapOut != 7 || s.UsedMB != 10 {
		t.Fatalf("%+v", s)
	}
	w.Observe(m, now.Add(Interval+time.Second))
	m.Pressure = core.PressureCritical
	if !w.Observe(m, now.Add(Interval+2*time.Second)) {
		t.Fatal("段階の悪化をすぐに記録しない")
	}
}

func TestBuild(t *testing.T) {
	now := time.Now().Truncate(time.Hour).Add(30 * time.Minute)
	var jobs []store.JobRecord
	for i := range 20 {
		peak := int64(500)
		if i < 2 {
			peak = 8000
		}
		jobs = append(jobs, store.JobRecord{Project: "p", Kind: core.KindLint, Mode: core.ModeInPlace, State: core.StateSucceeded,
			Command: "/secret/path/pnpm lint --token=SECRET", Scope: "SECRET", EstimateMB: 9200, PeakMB: peak, EnqueuedAt: now, StartedAt: now.Add(10 * time.Second)})
	}
	jobs = append(jobs, store.JobRecord{Project: "p", Kind: core.KindLint, Mode: core.ModeInPlace, State: core.StateTimedOut, EnqueuedAt: now},
		store.JobRecord{Project: "p", Kind: core.KindLint, Mode: core.ModeInPlace, State: core.StateSkipped, EnqueuedAt: now})
	var ss []Sample
	for i := range 70 {
		at := now.Add(time.Duration(i) * Interval)
		if i >= 60 {
			at = at.Add(5 * time.Hour) // 停止・スリープ
		}
		ss = append(ss, Sample{At: at, UsedMB: 100, AvailableMB: 50, MinAvailableMB: 40, Pressure: "NORMAL", Apps: map[string]int64{"docker": 6000},
			Jobs: []JobPoint{{Kind: "lint", State: "queued", WaitCode: "memory_headroom"}}})
	}
	cur := Tunables{PhysicalMB: 24576, SafetyFactor: 1.15, MinSamples: 5, EstimatesMB: map[string]int64{"lint": 1500}}
	r := Build(ss, jobs, cur, now, now.Add(8*time.Hour))
	k := r.JobKinds[0]
	if k.Runs != 20 || k.PeakMB != (Stat{500, 8000, 8000}) || k.NeverStarted != 1 || k.Skipped != 1 || k.WaitSec.P50 != 10 {
		t.Fatalf("%+v", k)
	}
	if len(r.WaitMinutes) != 1 || r.WaitMinutes[0].Minutes != 71 || r.Coverage.RecordedMinutes != 71 {
		t.Fatalf("空白を待機時間に数えた: %+v %+v", r.WaitMinutes, r.Coverage)
	}
	codes := map[string]Finding{}
	for _, f := range r.Findings {
		codes[f.Code] = f
	}
	if codes["initial_estimate"].Proposed != int64(9200) || codes["mixed_workloads"].Setting != "" {
		t.Fatalf("%+v", r.Findings)
	}
	for _, c := range []string{"mixed_workloads", "timed_out_waiting", "heavy_app"} {
		if _, ok := codes[c]; !ok {
			t.Errorf("%s がない", c)
		}
	}
	b, _ := json.Marshal(r)
	if strings.Contains(string(b), "SECRET") || strings.Contains(string(b), "/secret") {
		t.Fatalf("引数やパスが出ている: %s", b)
	}
	var mixed []store.JobRecord
	for i := range 40 {
		j := store.JobRecord{Project: "small", Kind: core.KindLint, State: core.StateSucceeded, PeakMB: 2000, EstimateMB: 1500}
		if i >= 20 {
			j.Project, j.PeakMB = "large", 10000
		}
		if i%20 == 0 {
			j.EstimateMB = 12000 // 最新の予測は足りている
		}
		mixed = append(mixed, j)
	}
	if e := Build(nil, mixed, cur, now, now.Add(time.Hour)); len(e.Findings) != 0 {
		t.Fatalf("解消済み、またはまとめられない候補を出した: %+v", e.Findings)
	}
	if e := Build(nil, jobs[:19], cur, now, now.Add(time.Hour)); len(e.Findings) != 0 {
		t.Fatalf("件数が足りないのに候補を出した: %+v", e.Findings)
	}
}
