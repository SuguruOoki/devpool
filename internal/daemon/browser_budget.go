package daemon

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/scheduler"
)

// The scheduler owner protects these fields with d.mu. Never wait on the
// browser manager while holding that mutex. One shared instance is charged
// once, with a smaller additional reservation per extra context.
type directBrowser struct {
	count, cpus           int
	base, extra, measured int64
	at                    time.Time
	exclusive             bool
}

func (b directBrowser) charge(r *scheduler.Resources) {
	if b.count == 0 {
		return
	}
	total := b.base + int64(b.count-1)*b.extra
	seen := b.measured
	if b.at.IsZero() || r.Now.Before(b.at) || r.Now.Sub(b.at) > 6*time.Second {
		seen = 0
	}
	r.ExternalMemoryMB += max(0, total-seen)
	r.ExternalReservedMB += max(total, seen)
	r.ExternalCPUs += b.cpus * b.count
	r.ExternalHeavy++
	r.ExternalExclusive = r.ExternalExclusive || b.exclusive
	if r.ExternalKinds == nil {
		r.ExternalKinds = map[string]string{}
	}
	if r.ExternalHolds == nil {
		r.ExternalHolds = map[string]string{}
	}
	why := fmt.Sprintf("MCP セッション %d 件がブラウザを予約中", b.count)
	r.ExternalKinds[string(core.KindBrowser)] = why
	r.ExternalHolds["browser"] = why
}

// Reserve before entering Manager.Acquire. If Acquire fails, roll back. If
// granted, only Lease.Done releases the reservation, including on disconnect.
func (d *Daemon) reserveBrowser() (release func(), reason string, permanent bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	b := &d.direct
	if b.count >= max(1, d.cfg.Browser.MaxContexts) {
		return nil, "ブラウザのコンテキスト返却待ち", false
	}
	if b.count == 0 {
		m := d.cfg.Browser.Memory
		b.base = max(1, d.cfg.EstimateMB(core.KindBrowser), m.TargetMB)
		b.extra = max(1, min(b.base, max(m.WarningMB-m.TargetMB, (b.base+3)/4)))
		b.cpus = d.cfg.CPURequest(core.KindBrowser)
	}
	res := d.withMemoryLocked(scheduler.Resources{})
	req := scheduler.Request{Kind: core.KindBrowser, CPUs: b.cpus, EstimateMB: b.base, Heavy: true, Locks: []string{"browser"}}
	if b.count > 0 {
		req.EstimateMB = b.extra
		req.Heavy = false
		// The shared instance holds the slot and lock on our behalf.
		delete(res.ExternalHolds, "browser")
	}
	if code, why, stop := d.sched.Probe(req, res); code != "" {
		return nil, code + " " + why, stop
	}
	if b.count == 0 {
		b.exclusive = b.base > res.BudgetMB
	}
	b.count++
	return sync.OnceFunc(func() {
		d.mu.Lock()
		b.count--
		if b.count == 0 {
			*b = directBrowser{}
		}
		d.mu.Unlock()
		d.poke()
	}), "", false
}

func (d *Daemon) recordBrowserMemory(mib int64, at time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.direct.count > 0 {
		d.direct.measured = max(0, mib)
		d.direct.at = at
	}
}

// The manager can queue for a profile, a recycle or a context. Do not use
// stale permission to launch if pressure changed while the caller waited.
func (d *Daemon) beforeBrowser() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	r := d.withMemoryLocked(scheduler.Resources{})
	if r.VerificationState != "normal" || r.Pressure != core.PressureNormal || r.Limits.PhysicalMiB == 0 {
		return errors.New("ブラウザ開始前にホストの状態が変わりました。最新の正常な計測を待ってください")
	}
	pending := r.ExternalMemoryMB
	reserved := r.ExternalReservedMB
	cpus := r.ExternalCPUs
	pendingCPU := r.ExternalCPUs
	budget := r.BudgetMB
	if r.ExternalExclusive {
		budget = r.ExclusiveBudgetMB
	}
	for _, j := range d.sched.Running() {
		if j.UnderParent {
			continue
		}
		if j.Exclusive {
			budget = r.ExclusiveBudgetMB
		}
		pending += max(0, j.ReservedMB-j.MeasuredMB)
		reserved += max(j.ReservedMB, j.MeasuredMB)
		cpus += max(1, j.Req.CPUs, j.MeasuredCPUs)
		measured := j.MeasuredCPUs
		if !r.Limits.LoadKnown {
			measured = 0
		}
		pendingCPU += max(0, max(1, j.Req.CPUs)-measured)
	}
	if reserved > budget || pending > r.Limits.Available(r.UsedMB) || cpus > r.Limits.CPUs || pendingCPU > r.Limits.FreeCPUs || r.Limits.FreeCPUs == 0 {
		return errors.New("ブラウザの予約を現在の CPU・メモリ予算では維持できません")
	}
	return nil
}
