package daemon

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/ipc"
	"github.com/SuguruOoki/devpool/internal/memlog"
	"github.com/SuguruOoki/devpool/internal/scan"
)

const maxReportJobs = 20000

// usageByCategory は重いプロセスとブラウザの使用量を分類ごとに合計する。
func usageByCategory(rep scan.Report) map[string]float64 {
	out := map[string]float64{}
	for _, p := range rep.Processes {
		cat := p.Category
		if cat == "" {
			cat = "other"
		}
		out[cat] += p.MemoryMB
	}
	for _, b := range rep.Browsers {
		out["browser:"+b.Product] += b.TotalMB
	}
	return out
}

func (d *Daemon) memoryTunables() memlog.Tunables {
	d.mu.Lock()
	defer d.mu.Unlock()
	c := d.cfg
	t := memlog.Tunables{PhysicalMB: d.mem.PhysicalMB, ReserveGB: c.Resources.EmergencyReserveGB, DesktopGB: c.Resources.DesktopBaselineGB,
		HeavyConcurrency: c.Resources.HeavyJobConcurrency, SafetyFactor: c.Scheduler.SafetyFactor, MinSamples: c.Scheduler.MinSamples,
		DefaultTimeoutSec: c.Scheduler.DefaultTimeoutSecond, EstimatesMB: map[string]int64{}}
	for k := range c.Estimates {
		t.EstimatesMB[k] = c.EstimateMB(core.JobKind(k))
	}
	return t
}

// recordMemory は監視で得た値を一定間隔で残す。記録のための計測は増やさない。monitorLoop だけが呼ぶ。
func (d *Daemon) recordMemory(now time.Time) {
	d.mu.Lock()
	m, rep := d.mem, d.lastScan
	d.mu.Unlock()
	if m.PhysicalMB <= 0 || now.Sub(m.At) > 10*time.Second || !d.memWindow.Observe(m, now) {
		return // 計測に失敗したときの古い値は残さない
	}
	s := d.memWindow.Flush(m, now)
	if now.Sub(rep.At) < 2*memlog.Interval {
		s.FootprintMB = int64(rep.FootSumMB)
		s.Apps = map[string]int64{}
		for k, v := range usageByCategory(rep) {
			s.Apps[k] = int64(v + 0.5)
		}
	}
	running, queued := d.jobViews()
	for _, j := range append(running, queued...) {
		if j.State == core.StateRunning {
			s.ReservedMB += j.ReservedMB
			s.ManagedMB += j.MeasuredMB
		}
		s.Jobs = append(s.Jobs, memlog.JobPoint{ID: j.ID, Project: j.Project, Kind: string(j.Kind), State: string(j.State),
			EstimateMB: j.EstimateMB, MeasuredMB: j.MeasuredMB, WaitCode: j.WaitCode})
	}
	b, err := json.Marshal(s)
	if err == nil {
		err = d.store.PutMemorySample(now, string(b))
	}
	if err != nil {
		d.logger.Printf("memory record: %v", err)
	}
	// 設定変更の前後を比べられるよう、変わった時点を残す
	if b, err = json.Marshal(d.memoryTunables()); err == nil {
		if prev, err := d.store.Meta("memory_settings"); err == nil && prev != string(b) {
			if d.store.AddEvent("info", "config.memory", string(b)) == nil {
				_ = d.store.SetMeta("memory_settings", string(b))
			}
		}
	}
}

func (d *Daemon) memorySamples(since, until time.Time) ([]memlog.Sample, error) {
	rows, err := d.store.MemorySamples(since, until)
	if err != nil {
		return nil, err
	}
	out := make([]memlog.Sample, 0, len(rows))
	for _, r := range rows {
		var s memlog.Sample
		if err := json.Unmarshal([]byte(r), &s); err != nil {
			d.logger.Printf("memory record: %v", err)
			continue
		}
		out = append(out, s)
	}
	return out, nil
}

func (d *Daemon) handleMemoryLog(cl *client, req ipc.Request) {
	var p struct {
		Since time.Time `json:"since"`
		Until time.Time `json:"until"`
	}
	if err := json.Unmarshal(orEmpty(req.Params), &p); err != nil || p.Since.IsZero() || !p.Since.Before(p.Until) {
		cl.send(errEvent(core.ExitUsage, "期間の指定が正しくありません"))
		return
	}
	samples, err := d.memorySamples(p.Since, p.Until)
	if err != nil {
		cl.send(errEvent(core.ExitInternal, "%v", err))
		return
	}
	if req.Op == "memory-samples" {
		cl.send(ipc.Result(samples))
		return
	}
	jobs, err := d.store.JobsBetween(p.Since, p.Until, maxReportJobs)
	if err != nil {
		cl.send(errEvent(core.ExitInternal, "%v", err))
		return
	}
	r := memlog.Build(samples, jobs, d.memoryTunables(), p.Since, p.Until)
	r.ConfigPath = d.paths.ConfigFile()
	r.Coverage.JobsTruncated = len(jobs) == maxReportJobs
	evs, err := d.store.EventsBetween("config.memory", p.Since, p.Until)
	if err != nil {
		cl.send(errEvent(core.ExitInternal, "%v", fmt.Errorf("設定変更の履歴: %w", err)))
		return
	}
	for _, e := range evs {
		r.ConfigChanges = append(r.ConfigChanges, memlog.ConfigChange{At: e.At, Settings: e.Message})
	}
	cl.send(ipc.Result(r))
}
