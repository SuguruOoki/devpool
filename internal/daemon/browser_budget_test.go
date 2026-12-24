package daemon

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/capacity"
	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/scheduler"
)

func budgetDaemon() *Daemon {
	now := time.Now()
	c := config.DefaultsFor(24 * 1024)
	d := &Daemon{cfg: c, sched: scheduler.New(schedulerConfig(c, nil)), kick: make(chan struct{}, 1),
		mem: core.MemorySnapshot{At: now, PhysicalMB: 24576, UsedMB: 8192, VerificationMB: 12288},
		cpu: capacity.CPU{Physical: 8, Logical: 16, Active: 16, Measured: true, At: now}}
	d.gate.Sample(now, true, core.PressureNormal, 0)
	return d
}

func TestDirectMCPSlots(t *testing.T) {
	d := budgetDaemon()
	type result struct {
		release func()
		reason  string
	}
	ch := make(chan result, 5)
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() { defer wg.Done(); rel, why, _ := d.reserveBrowser(); ch <- result{rel, why} }()
	}
	wg.Wait()
	close(ch)
	var releases []func()
	for o := range ch {
		if o.release != nil {
			releases = append(releases, o.release)
		} else if o.reason == "" {
			t.Fatal("missing explanation")
		}
	}
	if len(releases) != 2 {
		t.Fatal(len(releases))
	}
	if err := d.beforeBrowser(); err != nil {
		t.Fatal(err)
	}
	d.recordBrowserMemory(1200, time.Now())
	r := d.resources()
	if r.ExternalReservedMB != 2000 || r.ExternalMemoryMB != 800 || r.ExternalCPUs != 2 || r.ExternalHeavy != 1 || len(r.ExternalKinds) != 1 {
		t.Fatal(r)
	}
	if got := d.sched.Submit(scheduler.Request{ID: 5, Kind: core.KindTypecheckFull, EstimateMB: 12000}, time.Now()); got.Kind != scheduler.Enqueued {
		t.Fatal(got)
	}
	if len(d.sched.Schedule(r).Start) != 0 {
		t.Fatal("typecheck started during browser use")
	}
	releases[0]()
	releases[0]()
	if r = d.resources(); r.ExternalReservedMB != 1500 || r.ExternalCPUs != 1 || len(d.sched.Schedule(r).Start) != 0 {
		t.Fatal(r)
	}
	releases[1]()
	if r = d.resources(); r.ExternalReservedMB != 0 || r.ExternalCPUs != 0 || len(d.sched.Schedule(r).Start) != 1 {
		t.Fatal(r)
	}
	if rel, why, _ := d.reserveBrowser(); rel != nil || why == "" {
		t.Fatal("browser started with full typecheck")
	}
}

func TestDirectMCPGuard(t *testing.T) {
	for _, tc := range []struct {
		code   string
		change func(*Daemon)
	}{
		{"sample_unavailable", func(d *Daemon) { d.mem.At = time.Now().Add(-time.Minute) }},
		{"pressure", func(d *Daemon) { d.gate.Sample(time.Now(), true, core.PressureWarning, time.Second) }},
		{"cpu", func(d *Daemon) { d.cpu.BusyPermille = 950 }},
		{"memory_headroom", func(d *Daemon) { d.mem.UsedMB = 21000 }},
		{"capacity", func(d *Daemon) { d.cfg.Resources.EmergencyReserveGB = 24 }},
	} {
		t.Run(tc.code, func(t *testing.T) {
			d := budgetDaemon()
			tc.change(d)
			rel, why, stop := d.reserveBrowser()
			if rel != nil || !strings.HasPrefix(why, tc.code+" ") || stop != (tc.code == "capacity") || d.direct.count != 0 {
				t.Fatal(why, stop, d.direct)
			}
			if len(d.sched.Jobs()) != 0 {
				t.Fatal("probe created persistent job")
			}
		})
	}
	d := budgetDaemon()
	end, _, _ := d.reserveBrowser()
	if end == nil {
		t.Fatal("initial reservation")
	}
	defer end()
	d.gate.Sample(time.Now(), true, core.PressureWarning, time.Second)
	if d.beforeBrowser() == nil {
		t.Fatal("stale launch permission survived warning")
	}
}

func TestMCPRaceWithAtomicAdmission(t *testing.T) {
	for range 100 {
		d := budgetDaemon()
		ch := make(chan func(), 1)
		go func() { rel, _, _ := d.reserveBrowser(); ch <- rel }()
		res := d.externalResources()
		d.mu.Lock()
		d.sched.Submit(scheduler.Request{ID: 1, Kind: core.KindTypecheckFull, EstimateMB: 200}, time.Now())
		dec := d.sched.Schedule(d.withMemoryLocked(res))
		d.mu.Unlock()
		rel := <-ch
		if (rel != nil) == (len(dec.Start) > 0) {
			t.Fatal("expected exactly one winner", dec)
		}
		if rel != nil {
			rel()
		}
	}
}

func TestDirectMCPExclusiveOnSmallBudget(t *testing.T) {
	d := budgetDaemon()
	d.mem.PhysicalMB = 4096
	d.mem.UsedMB = 1024
	d.cfg = config.DefaultsFor(d.mem.PhysicalMB)
	d.cfg.Resources.DesktopBaselineGB = 2
	d.sched = scheduler.New(schedulerConfig(d.cfg, nil))
	end, why, _ := d.reserveBrowser()
	if end == nil {
		t.Fatal(why)
	}
	defer end()
	if r := d.resources(); !r.ExternalExclusive || r.BudgetMB >= r.ExternalReservedMB || r.ExternalReservedMB > r.ExclusiveBudgetMB {
		t.Fatal("expected exclusive charge", r)
	}
	if err := d.beforeBrowser(); err != nil {
		t.Fatal(err)
	}
	if next, why, _ := d.reserveBrowser(); next != nil || why == "" {
		t.Fatal("unexpected second lease", why)
	}
	j := scheduler.Request{ID: 4, EstimateMB: 256, CPUs: 1}
	if d.sched.Submit(j, time.Now()).Kind != scheduler.Enqueued {
		t.Fatal("submit")
	}
	if len(d.sched.Schedule(d.resources()).Start) != 0 {
		t.Fatal("overlapped with exclusive browser")
	}
	end()
	if len(d.sched.Schedule(d.resources()).Start) != 1 {
		t.Fatal("budget not returned")
	}
}

func TestDirectMCPRechecksUsageAndLoad(t *testing.T) {
	d := budgetDaemon()
	for range 2 {
		end, why, _ := d.reserveBrowser()
		if end == nil {
			t.Fatal(why)
		}
		defer end()
	}
	for _, at := range []time.Time{time.Time{}, time.Now().Add(-8 * time.Second), time.Now().Add(time.Minute)} {
		d.recordBrowserMemory(1900, at)
		if d.resources().ExternalMemoryMB != 2000 {
			t.Fatal("credited stale browser sample")
		}
	}
	d.cpu.BusyPermille = 830 // one CPU units free, two reserved
	if d.resources().Limits.FreeCPUs != 1 || d.beforeBrowser() == nil {
		t.Fatal("launch allowed despite CPU pressure")
	}
}
