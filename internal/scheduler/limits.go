package scheduler

import (
	"fmt"

	"github.com/SuguruOoki/devpool/internal/core"
)

// Stable codes cross the API boundary. Diagnostic messages may be localized.
const (
	CodeQueued      = "queued"
	CodeCapacity    = "capacity"
	CodeCPUCapacity = "cpu_capacity"
	CodeQueueFull   = "queue_full"
	CodePressure    = "pressure"
	CodeUnavailable = "sample_unavailable"
	CodeExclusive   = "exclusive"
	CodeMemory      = "memory_budget"
	CodeHeadroom    = "memory_headroom"
	CodeCPU         = "cpu"
	CodeHeavy       = "concurrency"
	CodeKind        = "kind"
	CodeConflict    = "conflict"
	CodeLock        = "lock"
	CodeReserved    = "reserved"
)

func (b block) reasonCode() string {
	if b.code != "" {
		return b.code
	}
	switch b.cat {
	case catReject:
		return CodeCapacity
	case catExclusive, catExclusiveRunning:
		return CodeExclusive
	case catExclusiveBudget, catMemory:
		return CodeMemory
	case catHeadroom:
		return CodeHeadroom
	case catCPU:
		return CodeCPU
	case catUnavailable:
		return CodeUnavailable
	case catPressure:
		return CodePressure
	case catHeavy:
		return CodeHeavy
	case catKind:
		return CodeKind
	case catConflict:
		return CodeConflict
	case catLock:
		return CodeLock
	case catReserved:
		return CodeReserved
	}
	return CodeQueued
}

// Only permanent limits justify refusal. Missing observations are transient.
func (p *planner) impossible(j *Job) block {
	l := p.res.Limits
	if l == nil {
		return block{}
	}
	if l.PhysicalMiB > 0 && j.Req.EstimateMB > l.ExclusiveMiB {
		return block{cat: catReject, code: CodeCapacity, needMB: j.Req.EstimateMB - l.ExclusiveMiB,
			reason: fmt.Sprintf("専有予算を超えています（必要 %d MiB / 上限 %d MiB）", j.Req.EstimateMB, l.ExclusiveMiB)}
	}
	if l.TopologyKnown && j.Req.CPUs > l.CPUs {
		return block{cat: catReject, code: CodeCPUCapacity, needCPU: j.Req.CPUs - l.CPUs,
			reason: fmt.Sprintf("CPU の上限を超えています（必要 %d / 上限 %d）", j.Req.CPUs, l.CPUs)}
	}
	return block{}
}

// liveLimits checks both constraints in the same plan before reserving either.
// Measured use already contributes to host load; only unspent reservations
// reduce the measured headroom. Potential future reclamation has no value.
func (p *planner) liveLimits(j *Job, exclusive bool) block {
	r := p.res
	l := r.Limits
	if l == nil {
		return block{}
	}
	if l.PhysicalMiB <= 0 || r.UsedMB < 0 || r.VerificationState == "unknown" || r.VerificationState == "" {
		return block{cat: catUnavailable, reason: "マシンの最新の計測を待っています"}
	}
	if r.Pressure != core.PressureNormal || r.VerificationState != "normal" {
		return block{cat: catPressure, reason: fmt.Sprintf("メモリの回復待ち（%s / %s）", r.Pressure, r.VerificationState)}
	}
	free := l.Available(r.UsedMB)
	target := l.NormalMiB
	if exclusive {
		target = l.ExclusiveMiB
	}
	budget := max(0, target-max(0, r.ExternalReservedMB))
	free = max(0, free-max(0, r.ExternalMemoryMB))
	cpuBudget := max(0, l.CPUs-max(0, r.ExternalCPUs))
	cpuFree := max(0, l.FreeCPUs-max(0, r.ExternalCPUs))
	for _, e := range p.entries {
		budget = max(0, budget-e.memMB)
		free = max(0, free-e.pendingMB)
		claimed := max(1, e.job.Req.CPUs)
		actual := e.job.MeasuredCPUs
		cpuBudget = max(0, cpuBudget-max(claimed, actual))
		if !l.LoadKnown {
			actual = 0
		}
		cpuFree = max(0, cpuFree-max(0, claimed-actual))
	}
	est := j.Req.EstimateMB
	if remaining := min(free, budget); remaining < est {
		b := block{cat: catHeadroom, needMB: est - remaining, reservable: len(p.entries) > 0 && !allLongLived(p.entries)}
		if budget <= free {
			b.cat = catMemory
		}
		b.reason = fmt.Sprintf("予備・予約を除くメモリが不足（必要 %d MiB / 予算残 %d MiB / 実際の余裕 %d MiB）", est, budget, free)
		if r.ReclaimableMB > 0 {
			b.reclaim = []string{ReclaimBrowserIdle, ReclaimPreviewIdle}
		}
		return b
	}
	need := max(1, j.Req.CPUs)
	if left := min(cpuBudget, cpuFree); left < need {
		return block{cat: catCPU, needCPU: need - left, reservable: len(p.entries) > 0 && !allLongLived(p.entries),
			reason: fmt.Sprintf("CPU の空き待ち（必要 %d / 予算残 %d / 負荷を考慮した残り %d）", need, cpuBudget, cpuFree)}
	}
	return block{}
}

// Probe evaluates a short-lived reservation behind already queued work.
// It never enqueues or starts any job. The owner must serialize this check,
// recording the reservation and future Schedule calls under its own lock.
func (s *Scheduler) Probe(req Request, res Resources) (code, why string, rejected bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := &Scheduler{cfg: s.cfg, conflicts: s.conflicts, budgetMB: s.budgetMB, exclusiveBudgetMB: s.exclusiveBudgetMB, lastNow: s.lastNow, jobs: map[int64]*Job{}}
	for id, j := range s.jobs {
		if !j.State.Terminal() {
			t.jobs[id] = j
		}
	}
	id := int64(-1)
	for t.jobs[id] != nil {
		id--
	}
	req.Priority = -1
	req.NoQueue = false
	t.jobs[id] = &Job{ID: id, Req: req, EnqueuedAt: res.Now, State: core.StateQueued, Heavy: req.Heavy}
	p := t.plan(res)
	if b, ok := p.rejectBlock[id]; ok {
		return b.reasonCode(), b.reason, true
	}
	if b, ok := p.waiting[id]; ok {
		return b.reasonCode(), b.reason, false
	}
	for _, started := range p.start {
		if started == id {
			return "", "", false
		}
	}
	return CodeUnavailable, "資源の確認待ち", false
}
