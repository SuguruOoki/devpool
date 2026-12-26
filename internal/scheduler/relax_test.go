package scheduler

import (
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
)

func TestRelaxOnlyQueued(t *testing.T) {
	now := time.Now()
	s := New(Config{HeavyThresholdMB: 2048, HeavyConcurrency: 1})
	id := submit(t, s, Request{Kind: core.KindTypecheckFull, EstimateMB: 8000, FlightKey: "k", Locks: []string{"heavy:be", "sandbox:be"}}, now)
	if !s.Relax(id, 1024) {
		t.Fatal("待機中のジョブを変更できない")
	}
	j := get(t, s, id)
	if j.Heavy || j.Req.EstimateMB != 1024 || j.Req.Kind != core.KindLightweight || j.Req.FlightKey != "" || len(j.Req.Locks) != 1 {
		t.Fatalf("%+v", j)
	}
	s.Cancel(id, now)
	if s.Relax(id, 1) {
		t.Fatal("終了済みのジョブを変更した")
	}
}
