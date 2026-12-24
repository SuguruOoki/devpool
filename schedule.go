package devpool

import (
	"time"

	"github.com/SuguruOoki/devpool/internal/capacity"
	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/scheduler"
)

func (s *poolState) resources(now time.Time, h Host) (scheduler.Resources, Limits, error) {
	if !sizeOK(h.PhysicalMiB) || !sizeOK(h.UsedMiB) || !cpuOK(h.PhysicalCores) || !cpuOK(h.LogicalCores) || !cpuOK(h.ActiveCores) ||
		h.CPUBusyPermille != nil && (*h.CPUBusyPermille < 0 || *h.CPUBusyPermille > 1000) {
		return scheduler.Resources{}, Limits{}, ErrInvalid
	}
	if h.ObservedAt.After(now) || !h.ObservedAt.IsZero() && h.ObservedAt.Before(s.lastObservation) {
		return scheduler.Resources{}, Limits{}, ErrTime
	}
	pressure := core.PressureNormal
	switch h.Pressure {
	case Unknown, Normal:
	case Warning:
		pressure = core.PressureWarning
	case Critical:
		pressure = core.PressureCritical
	default:
		return scheduler.Resources{}, Limits{}, ErrInvalid
	}
	c := capacity.CPU{Physical: h.PhysicalCores, Logical: h.LogicalCores, Active: h.ActiveCores}
	if h.CPUBusyPermille != nil {
		c.Measured = true
		c.BusyPermille = *h.CPUBusyPermille
	}
	l := capacity.Calculate(h.PhysicalMiB, c, s.policy)
	health := string(h.Pressure)
	fresh := !h.ObservedAt.IsZero() && now.Sub(h.ObservedAt) <= s.age
	if !fresh || h.Pressure == Unknown || h.PhysicalMiB == 0 {
		health = "unknown"
		l = capacity.Limits{}
		pressure = core.PressureNormal
	}
	if !s.lastObservation.IsZero() && h.ObservedAt.Sub(s.lastObservation) > s.age {
		s.recovering = true
		s.normalSince = time.Time{}
	}
	if !h.ObservedAt.IsZero() {
		s.lastObservation = h.ObservedAt
	}
	if health != "normal" {
		s.recovering = true
		s.normalSince = time.Time{}
	} else if s.recovering {
		if s.normalSince.IsZero() {
			s.normalSince = h.ObservedAt
		}
		if h.ObservedAt.Sub(s.normalSince) < s.recovery {
			health = "recovery"
		} else {
			s.recovering = false
		}
	}
	r := scheduler.Resources{Now: now, Limits: &l, PhysicalMB: l.PhysicalMiB, UsedMB: h.UsedMiB, EmergencyReserveMB: l.ReserveMiB,
		BudgetMB: l.NormalMiB, ExclusiveBudgetMB: l.ExclusiveMiB, Pressure: pressure, VerificationState: health}
	return r, Limits{CapacityMiB: l.CapacityMiB, ReserveMiB: l.ReserveMiB, DesktopMiB: l.DesktopMiB, NormalMiB: l.NormalMiB,
		ExclusiveMiB: l.ExclusiveMiB, HeadroomMiB: l.Available(h.UsedMiB), CPUs: l.CPUs, FreeCPUs: l.FreeCPUs,
		LoadKnown: l.LoadKnown, TopologyKnown: l.TopologyKnown}, nil
}

// Schedule advances the pool using a single host observation. Call regularly
// and after completions. A late or unknown sample holds new work. After a
// gap or warning the full recovery interval must be observed. All returned
// starts are already reserved. Call Finish even when launching a job fails.
func (p *Pool) Schedule(now time.Time, h Host) (Decision, error) {
	s, err := p.lock(now)
	if err != nil {
		return Decision{}, err
	}
	defer s.mu.Unlock()
	r, l, err := s.resources(now, h)
	if err != nil {
		return Decision{}, err
	}
	s.last = now
	d := Decision{Health: r.VerificationState, Limits: l, Start: []int64{}, Waiting: []Status{}, Rejected: []Status{}}
	for _, j := range s.s.Jobs() {
		if j.State == core.StateQueued && now.Sub(j.EnqueuedAt) >= s.timeout {
			s.s.Finish(j.ID, core.StateTimedOut, now)
			d.Rejected = append(d.Rejected, s.archive(j.ID, TimedOut, QueueExpired))
		}
		if j.State != core.StateRunning {
			continue
		}
		u := s.active[j.ID].usage
		if u.At.IsZero() || u.At.After(h.ObservedAt) || now.Sub(u.At) > s.age {
			u = Usage{}
		}
		s.s.UpdateMeasured(j.ID, u.MemoryMiB)
		s.s.UpdateCPU(j.ID, u.CPUs)
	}
	result := s.s.Schedule(r)
	d.Start = append(d.Start, result.Start...)
	for _, id := range result.Rejected {
		j, _ := s.s.Get(id)
		d.Rejected = append(d.Rejected, s.archive(id, Rejected, Reason(j.WaitCode)))
	}
	for _, j := range s.s.Queued() {
		v, _ := s.status(j.ID)
		d.Waiting = append(d.Waiting, v)
	}
	return d, nil
}
