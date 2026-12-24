package scheduler

import (
	"github.com/SuguruOoki/devpool/internal/core"
	"testing"
	"time"
)

func TestAdmission(t *testing.T) {
	s := New(Config{HeavyConcurrency: 5})
	res := Resources{Now: time.Now(), PhysicalMB: 16000, BudgetMB: 12000, ExclusiveBudgetMB: 14000, EmergencyReserveMB: 3000, VerificationMB: 5200}
	for i := int64(1); i <= 5; i++ {
		s.Submit(Request{ID: i, Verification: true, Kind: core.KindUnitTest, EstimateMB: 2048}, res.Now)
	}
	for _, st := range []string{"", "unknown", "warning", "critical", "recovery"} {
		res.VerificationState = st
		if d := s.Schedule(res); len(d.Start) != 0 {
			t.Fatalf("%s started: %v", st, d)
		}
	}
	res.VerificationState = "normal"
	res.VerificationMB = 5000
	if d := s.Schedule(res); len(d.Start) != 0 {
		t.Fatal("reserve ignored")
	}
	res.VerificationMB = 6000
	res.VerificationHold = "external typecheck"
	if d := s.Schedule(res); len(d.Start) != 0 {
		t.Fatal("external lock ignored")
	}
	res.VerificationHold = ""
	if d := s.Schedule(res); len(d.Start) != 1 {
		t.Fatalf("expected one: %v", d)
	}
	s.Submit(Request{ID: 10, Kind: core.KindBuild, EstimateMB: 128}, res.Now)
	if d := s.Schedule(res); len(d.Start) != 0 {
		t.Fatal("legacy heavy job admitted")
	}
	res.VerificationState = "critical"
	d := s.Schedule(res)
	if len(d.Preempt) != 1 || d.Preempt[0] != 1 {
		t.Fatal(d)
	}
	s.Finish(1, core.StateResourceExhausted, res.Now)
	res.VerificationState = "normal"
	d = s.Schedule(res)
	if len(d.Start) != 1 {
		t.Fatal(d)
	}
}
func TestReservations(t *testing.T) {
	s := New(Config{HeavyConcurrency: 1})
	res := Resources{Now: time.Now(), PhysicalMB: 16000, BudgetMB: 12000, ExclusiveBudgetMB: 14000, EmergencyReserveMB: 3000, VerificationMB: 5200, VerificationState: "normal"}
	s.Submit(Request{ID: 1, Kind: core.KindLightweight, EstimateMB: 500}, res.Now)
	s.Schedule(res)
	s.Submit(Request{ID: 2, Verification: true, Kind: core.KindUnitTest, EstimateMB: 2000}, res.Now)
	if len(s.Schedule(res).Start) > 0 {
		t.Fatal("pending reservation not counted")
	}
	s.UpdateMeasured(1, 400)
	if len(s.Schedule(res).Start) != 1 {
		t.Fatal("consumed reservation deducted twice")
	}
}
