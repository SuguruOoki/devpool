package scheduler

import (
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
)

func TestServiceCapacityAndPressure(t *testing.T) {
	for _, ram := range []int64{4096, 8192, 24576, 65536, 131072} {
		res := Resources{Now: time.Now(), PhysicalMB: ram, BudgetMB: ram - 1024, ExclusiveBudgetMB: ram - 512, EmergencyReserveMB: 512, UsedMB: ram - 1024}
		s := New(Config{KindConcurrency: map[core.JobKind]int{core.KindPreview: 2}})
		for i := int64(1); i <= 3; i++ {
			s.Submit(Request{ID: i, Kind: core.KindPreview, LongLived: true, ManagedServer: true, EstimateMB: 640}, res.Now)
		}
		for _, state := range []string{"unknown", "warning", "critical", "recovery", "normal"} {
			res.VerificationState = state
			res.ReclaimableMB = 2048
			if d := s.Schedule(res); len(d.Start) != 0 {
				t.Fatal(ram, "reserve or uncollected idle memory ignored", state, d)
			}
		}
		res.UsedMB = ram - 2200
		for _, p := range []core.Pressure{core.PressureWarning, core.PressureCritical} {
			res.Pressure = p
			if d := s.Schedule(res); len(d.Start) != 0 {
				t.Fatal("pressure ignored", d)
			}
		}
		res.Pressure = core.PressureNormal
		if d := s.Schedule(res); len(d.Start) != 2 || d.Start[0] != 1 || d.Start[1] != 2 {
			t.Fatal("wrong server concurrency", ram, d)
		}
		res.VerificationState = "warning"
		if d := s.Schedule(res); len(d.Preempt) != 0 {
			t.Fatal("active server preempted on warning", d)
		}
		res.VerificationState = "critical"
		if d := s.Schedule(res); len(d.Preempt) != 2 || len(d.Start) != 0 {
			t.Fatal("critical must release both unpinned services", d)
		}
	}
}

func TestServiceReservationAndPin(t *testing.T) {
	res := Resources{Now: time.Now(), PhysicalMB: 8192, BudgetMB: 4096, EmergencyReserveMB: 2048, UsedMB: 4800, VerificationState: "normal"}
	s := New(Config{KindConcurrency: map[core.JobKind]int{core.KindPreview: 2}})
	s.Submit(Request{ID: 1, Kind: core.KindPreview, LongLived: true, EstimateMB: 800}, res.Now)
	if d := s.Schedule(res); len(d.Start) != 1 {
		t.Fatal(d)
	}
	s.SetPreviewPinned(1, true)
	s.Submit(Request{ID: 2, Kind: core.KindPreview, LongLived: true, ManagedServer: true, EstimateMB: 800}, res.Now)
	if d := s.Schedule(res); len(d.Start) != 0 {
		t.Fatal("unconsumed reservation ignored", d)
	}
	res.Pressure = core.PressureCritical
	if d := s.Schedule(res); len(d.Preempt) != 0 {
		t.Fatal("pinned preview was preempted", d)
	}
	s.SetPreviewPinned(1, false)
	if d := s.Schedule(res); len(d.Preempt) != 1 {
		t.Fatal("unpin ignored", d)
	}
}
