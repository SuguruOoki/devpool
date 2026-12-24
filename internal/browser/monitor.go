package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/SuguruOoki/devpool/internal/cdp"
	"github.com/SuguruOoki/devpool/internal/leak"
)

// monitorLoop は MonitorIntervalSeconds ごとに Tick を呼ぶ。
func (m *Manager) monitorLoop() {
	defer close(m.loopDone)
	t := time.NewTicker(time.Duration(m.cfg.Memory.MonitorIntervalSeconds) * time.Second)
	defer t.Stop()
	for {
		select {
		case <-m.stopLoop:
			return
		case <-t.C:
			m.Tick(context.Background())
		}
	}
}

// Tick は監視を 1 回行う（通常は内部のループが呼ぶ。ManualMonitor のテストでは直接呼ぶ）。
//
// 内容: 期限切れの貸し出しの回収の開始（後始末は別のゴルーチンで行い、完了は待たない）→
// ブラウザ本体と全子孫のメモリの計測（--type= で種別を判定）→
// 応答確認（Browser.getVersion。Emergency を観測した回は省く）→ 閾値の判定（Warning / Recycle / Emergency）→
// 再起動規則（再利用回数・寿命・リーク検知）→ アイドル停止。
//
// macOS ではハードなメモリ上限は無く、計測の間に一時的に閾値を超えることがある。
func (m *Manager) Tick(ctx context.Context) {
	// 期限切れの回収は待たない（後始末の CDP 操作と SettleSeconds の間も監視を続ける）
	m.startReap()

	m.mu.Lock()
	inst := m.inst
	if inst == nil || inst.stopping || m.closed {
		m.broadcastLocked()
		m.mu.Unlock()
		return
	}
	m.mu.Unlock()

	sampledAt := m.clock()
	samples, serr := m.sampler(inst.proc.PID())
	total := totalMB(samples)
	if r, ok := inst.proc.(interface{ Refresh() }); ok {
		r.Refresh()
	}
	// Emergency を観測したら応答確認（最大 ResponsiveTimeout）を飛ばし、すぐ緊急停止へ進む
	responsive := true
	if serr != nil || m.classify(total) != memEmergency {
		responsive = m.checkResponsive(ctx, inst)
	}
	now := m.clock()
	if serr == nil {
		m.detector.AddSample(total, now)
	}
	assessment := m.detector.Assess()

	m.mu.Lock()
	if m.inst != inst || inst.stopping {
		m.mu.Unlock()
		return
	}
	m.lastAssessment = assessment
	if serr == nil && !sampledAt.Before(inst.lastSampleAt) {
		inst.lastSamples = samples
		inst.lastSampleAt = sampledAt
		inst.lastTotal = total
		if total > inst.peak {
			inst.peak = total
		}
		m.pushSampleLocked(m.buildSampleLocked(inst, nil, PhaseMonitor, now, samples, nil))
	} else if serr != nil {
		m.emitLocked(Event{Kind: "sample-failed", Level: "warn", InstanceID: inst.id, Message: "memory sampling failed: " + serr.Error()})
	}

	prev := inst.memState
	state := memNormal
	if serr == nil {
		state = m.classify(total)
	} else {
		state = prev
	}
	if state == memEmergency {
		m.mu.Unlock()
		m.emergencyStop(inst, total, samples)
		return
	}
	inst.memState = state
	needDiag := false
	if state >= memWarning && prev < memWarning {
		m.emitLocked(Event{Kind: "memory-warning", Level: "warn", InstanceID: inst.id,
			Message: fmt.Sprintf("browser memory %.0fMB >= warning %dMB (trend %.0fMB/min); new leases suspended", total, m.cfg.Memory.WarningMB, assessment.SlopeMBPerMin),
			Data:    map[string]any{"total_mb": total, "trend_mb_per_min": assessment.SlopeMBPerMin}})
		m.warnHumanLeasesLocked(inst, "memory warning")
	}
	if state >= memRecycle {
		if prev < memRecycle {
			m.emitLocked(Event{Kind: "memory-recycle", Level: "warn", InstanceID: inst.id,
				Message: fmt.Sprintf("browser memory %.0fMB >= recycle %dMB; recycling after current leases finish", total, m.cfg.Memory.RecycleMB)})
			m.warnHumanLeasesLocked(inst, "memory recycle threshold")
		}
		m.markRecycleLocked(inst, fmt.Sprintf("memory %.0fMB >= recycle %dMB", total, m.cfg.Memory.RecycleMB))
		if !inst.diagSaved {
			inst.diagSaved = true
			needDiag = true
		}
	}
	if !responsive {
		m.emitLocked(Event{Kind: "unresponsive", Level: "warn", InstanceID: inst.id, Message: fmt.Sprintf("Browser.getVersion did not respond within %s", m.opts.ResponsiveTimeout)})
		m.markRecycleLocked(inst, "browser unresponsive")
	}
	m.applyAssessmentLocked(inst, assessment)
	m.applyRecycleRulesLocked(inst, now)

	busy := m.leasesOnLocked(inst)
	stopReason := ""
	switch {
	case busy > 0:
	case inst.recycle:
		stopReason = "recycle: " + strings.Join(inst.recycleReasons, "; ")
	case inst.memState >= memWarning:
		stopReason = fmt.Sprintf("memory %.0fMB >= warning %dMB while idle", total, m.cfg.Memory.WarningMB)
	case now.Sub(m.lastActivity) >= time.Duration(m.cfg.IdleTimeoutSeconds)*time.Second:
		stopReason = fmt.Sprintf("idle for %ds", m.cfg.IdleTimeoutSeconds)
	}
	if stopReason != "" {
		m.beginStopLocked(inst)
		if strings.HasPrefix(stopReason, "idle") {
			m.emitLocked(Event{Kind: "idle-stop", InstanceID: inst.id, Message: "stopping idle browser: " + stopReason})
		}
	}
	m.broadcastLocked()
	m.mu.Unlock()

	if needDiag {
		m.saveDiagnostics(ctx, inst, total, samples)
	}
	if stopReason != "" {
		m.finishStop(inst, stopReason, true)
	}
}

func (m *Manager) classify(total float64) memState {
	mem := m.cfg.Memory
	switch {
	case total >= float64(mem.EmergencyMB):
		return memEmergency
	case total >= float64(mem.RecycleMB):
		return memRecycle
	case total >= float64(mem.WarningMB):
		return memWarning
	}
	return memNormal
}

// warnHumanLeasesLocked は MCP セッション・人間が使う貸し出しに警告を出す（自動では中断しない）。
func (m *Manager) warnHumanLeasesLocked(inst *instance, why string) {
	for _, l := range m.leases {
		if l.inst == inst && (l.req.Purpose == PurposeMCP || l.req.Pinned) {
			m.emitLocked(Event{Kind: "mcp-warning", Level: "warn", InstanceID: inst.id, LeaseID: l.id, JobID: l.req.JobID,
				Message: fmt.Sprintf("browser %s: %s session %q is kept open but should be closed soon", why, l.req.Purpose, l.req.Session)})
		}
	}
}

// applyAssessmentLocked はリーク検知の結果を反映する。
func (m *Manager) applyAssessmentLocked(inst *instance, a leak.Assessment) {
	if a.RecycleRecommended {
		names := make([]string, 0, len(a.Signals))
		for _, s := range a.Signals {
			names = append(names, s.Name)
		}
		m.markRecycleLocked(inst, "leak detector: "+strings.Join(names, ","))
	}
	if a.Suspected && !inst.leakNotified {
		inst.leakNotified = true
		details := make([]string, 0, len(a.Signals))
		for _, s := range a.Signals {
			details = append(details, s.Name+": "+s.Detail)
		}
		m.emitLocked(Event{Kind: "leak-suspected", Level: "warn", InstanceID: inst.id, Message: "browser memory leak suspected: " + strings.Join(details, "; ")})
	}
}

// applyRecycleRulesLocked は再利用回数と寿命の規則を反映する。
func (m *Manager) applyRecycleRulesLocked(inst *instance, now time.Time) {
	if inst.reuse >= m.cfg.MaxReuseCount {
		m.markRecycleLocked(inst, fmt.Sprintf("reuse count %d >= max_reuse_count %d", inst.reuse, m.cfg.MaxReuseCount))
	}
	if now.Sub(inst.launchedAt) >= time.Duration(m.cfg.MaxLifetimeSeconds)*time.Second {
		m.markRecycleLocked(inst, fmt.Sprintf("uptime >= max_lifetime_seconds %d", m.cfg.MaxLifetimeSeconds))
	}
}

func (m *Manager) checkResponsive(ctx context.Context, inst *instance) bool {
	if inst.conn.Err() != nil {
		return true // 切断は watch が扱う
	}
	rctx, cancel := context.WithTimeout(ctx, m.opts.ResponsiveTimeout)
	defer cancel()
	_, err := inst.conn.Call(rctx, "Browser.getVersion", nil, "")
	if err == nil || inst.conn.Err() != nil || ctx.Err() != nil {
		return true
	}
	var ce *cdp.Error
	if errors.As(err, &ce) {
		return true // エラーでも応答はしている
	}
	// 期限内に応答が無ければ無応答
	return rctx.Err() == nil
}

// emergencyStop は Emergency 閾値を超えたときの緊急停止。
// 自動ジョブ（Purpose "job"）の貸し出しは ErrResourceExhausted（resource_exhausted）で中断し、
// MCP セッション・人間の貸し出しも閉じる（イベントでその旨を伝える）。コンテキストを閉じ、Browser.close を
// 期限付きで送り、それでも残る場合は所有するプロセスグループだけを停止する。その後クールダウンに入る。
func (m *Manager) emergencyStop(inst *instance, total float64, samples []ProcessSample) {
	m.mu.Lock()
	if m.inst != inst || inst.stopping {
		m.mu.Unlock()
		return
	}
	m.emergency = true
	inst.memState = memEmergency
	m.beginStopLocked(inst)
	now := m.clock()
	if m.cfg.CooldownSeconds > 0 {
		m.cooldownUntil = now.Add(time.Duration(m.cfg.CooldownSeconds) * time.Second)
	}
	var victims []*Lease
	var ctxIDs []string
	for _, l := range m.leases {
		if l.inst == inst && m.claimEndLocked(l, ErrResourceExhausted) {
			victims = append(victims, l)
			if l.ContextID != "" {
				ctxIDs = append(ctxIDs, l.ContextID)
			}
		}
	}
	m.emitLocked(Event{Kind: "memory-emergency", Level: "error", InstanceID: inst.id,
		Message: fmt.Sprintf("browser memory %.0fMB >= emergency %dMB; aborting %d lease(s) and stopping the browser", total, m.cfg.Memory.EmergencyMB, len(victims)),
		Data:    map[string]any{"total_mb": total, "processes": len(samples)}})
	for _, l := range victims {
		if l.req.Purpose == PurposeJob && !l.req.Pinned {
			m.emitLocked(Event{Kind: "lease-aborted", Level: "error", InstanceID: inst.id, LeaseID: l.id, JobID: l.req.JobID,
				Message: fmt.Sprintf("job lease %d aborted: resource_exhausted (browser memory emergency)", l.id), Data: map[string]any{"result": "resource_exhausted"}})
		} else {
			m.emitLocked(Event{Kind: "lease-aborted", Level: "error", InstanceID: inst.id, LeaseID: l.id, JobID: l.req.JobID,
				Message: fmt.Sprintf("%s lease %d (session %q) closed due to browser memory emergency", l.req.Purpose, l.id, l.req.Session), Data: map[string]any{"result": "resource_exhausted", "human": true}})
		}
	}
	m.mu.Unlock()

	if inst.conn.Err() == nil && len(ctxIDs) > 0 {
		cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		for _, id := range ctxIDs {
			_, _ = inst.conn.Call(cctx, "Target.disposeBrowserContext", map[string]any{"browserContextId": id}, "")
		}
		cancel()
	}
	res := m.finishStop(inst, fmt.Sprintf("emergency: memory %.0fMB >= %dMB", total, m.cfg.Memory.EmergencyMB), true)

	m.mu.Lock()
	for _, l := range victims {
		m.finishLeaseLocked(l)
	}
	m.emergency = false
	if !m.cooldownUntil.IsZero() && m.clock().Before(m.cooldownUntil) {
		m.emitLocked(Event{Kind: "cooldown", Level: "warn", InstanceID: inst.id,
			Message: fmt.Sprintf("browser cooldown until %s (released=%v)", m.cooldownUntil.Format(time.RFC3339), res.Released)})
	}
	m.broadcastLocked()
	m.mu.Unlock()
}

// saveDiagnostics は Recycle 閾値に達したときの最小限の診断を保存する（ヒープスナップショットは取らない）。
func (m *Manager) saveDiagnostics(ctx context.Context, inst *instance, total float64, samples []ProcessSample) {
	d := &Diagnostics{At: m.clock(), TotalMB: total, Processes: samples}
	m.mu.Lock()
	var leases []*Lease
	for _, l := range m.leases {
		if l.inst == inst && l.state == leaseActive {
			leases = append(leases, l)
		}
	}
	m.mu.Unlock()
	for _, l := range leases {
		if pms, err := l.Metrics(ctx); err == nil {
			d.Pages = append(d.Pages, pms...)
		}
	}
	if m.artifactsDir != "" {
		dir := filepath.Join(m.artifactsDir, "browser", "diagnostics")
		if err := os.MkdirAll(dir, 0o700); err == nil {
			path := filepath.Join(dir, fmt.Sprintf("instance-%d-%s.json", inst.id, d.At.Format("20060102-150405")))
			if b, err := json.MarshalIndent(d, "", "  "); err == nil {
				if os.WriteFile(path, b, 0o600) == nil {
					d.Path = path
				}
			}
		}
	}
	m.mu.Lock()
	if inst.record != nil {
		inst.record.Diagnostics = d
	}
	m.emitLocked(Event{Kind: "diagnostics", InstanceID: inst.id, Message: "saved browser diagnostics", Data: map[string]any{"path": d.Path, "processes": len(samples), "pages": len(d.Pages)}})
	m.mu.Unlock()
}

// recordPhase は時系列サンプルを記録し、ブラウザ全体のメモリ（MB）を返す。取得できなければ -1。
func (m *Manager) recordPhase(ctx context.Context, inst *instance, l *Lease, phase string, withMetrics bool) float64 {
	if inst == nil {
		return -1
	}
	sampledAt := m.clock()
	samples, err := m.sampler(inst.proc.PID())
	total := -1.0
	if err == nil {
		total = totalMB(samples)
	}
	var pms []PageMetrics
	if withMetrics && l != nil {
		if v, err := l.Metrics(ctx); err == nil {
			pms = v
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err == nil && !sampledAt.Before(inst.lastSampleAt) {
		inst.lastSamples = samples
		inst.lastSampleAt = sampledAt
		inst.lastTotal = total
		if total > inst.peak {
			inst.peak = total
		}
	}
	m.pushSampleLocked(m.buildSampleLocked(inst, l, phase, m.clock(), samples, pms))
	return total
}

func (m *Manager) buildSampleLocked(inst *instance, l *Lease, phase string, at time.Time, samples []ProcessSample, pms []PageMetrics) TimeSample {
	ts := TimeSample{At: at, Phase: phase, InstanceID: inst.id, TotalMB: -1, JSHeapUsedMB: -1, DOMNodes: -1, Listeners: -1,
		Documents: -1, WebSockets: -1, CPUPercent: -1}
	if samples != nil {
		ts.TotalMB = totalMB(samples)
		ts.CPUPercent = totalCPU(samples)
		for _, s := range samples {
			if s.Type == "renderer" {
				ts.Renderers = append(ts.Renderers, s)
			}
		}
	}
	if l != nil {
		ts.JobID = l.req.JobID
		ts.Worktree = l.req.Worktree
		ts.WebSockets = l.webSockets()
	}
	if len(pms) > 0 {
		var heap, nodes, lis, docs int64
		okHeap, okNodes, okLis, okDocs := true, true, true, true
		for _, p := range pms {
			if p.JSHeapUsedSize < 0 {
				okHeap = false
			}
			heap += p.JSHeapUsedSize
			if p.Nodes < 0 {
				okNodes = false
			}
			nodes += p.Nodes
			if p.JSEventListeners < 0 {
				okLis = false
			}
			lis += p.JSEventListeners
			if p.Documents < 0 {
				okDocs = false
			}
			docs += p.Documents
		}
		if okHeap {
			ts.JSHeapUsedMB = float64(heap) / (1 << 20)
		}
		if okNodes {
			ts.DOMNodes = nodes
		}
		if okLis {
			ts.Listeners = lis
		}
		if okDocs {
			ts.Documents = docs
		}
	}
	for _, o := range m.leases {
		if o.inst == inst {
			if o.ContextID != "" {
				ts.Contexts++
			}
			o.mu.Lock()
			ts.Pages += len(o.pages)
			o.mu.Unlock()
		}
	}
	return ts
}

func (m *Manager) pushSampleLocked(ts TimeSample) {
	m.samples = append(m.samples, ts)
	if len(m.samples) > maxSamples {
		m.samples = append([]TimeSample(nil), m.samples[len(m.samples)-maxSamples:]...)
	}
}

// onBrowserEvent はブラウザ全体の CDP イベントを処理する（配送ゴルーチンから呼ばれる）。
func (m *Manager) onBrowserEvent(inst *instance, ev cdp.Event) {
	switch ev.Method {
	case "Target.targetCrashed":
		var p struct {
			TargetID  string `json:"targetId"`
			Status    string `json:"status"`
			ErrorCode int    `json:"errorCode"`
		}
		_ = json.Unmarshal(ev.Params, &p)
		m.onTargetCrashed(inst, p.TargetID, fmt.Sprintf("status=%s code=%d", p.Status, p.ErrorCode))
	case "Inspector.targetCrashed":
		m.mu.Lock()
		l := inst.sessions[ev.SessionID]
		var target string
		if l != nil {
			l.mu.Lock()
			for _, pg := range l.pages {
				if pg.SessionID == ev.SessionID {
					target = pg.TargetID
				}
			}
			l.mu.Unlock()
		}
		m.mu.Unlock()
		if target != "" {
			m.onTargetCrashed(inst, target, "Inspector.targetCrashed")
		}
	case "Target.targetCreated":
		var p struct {
			TargetInfo targetInfo `json:"targetInfo"`
		}
		if json.Unmarshal(ev.Params, &p) != nil || p.TargetInfo.OpenerID == "" {
			return
		}
		m.mu.Lock()
		if l := inst.targets[p.TargetInfo.OpenerID]; l != nil && p.TargetInfo.BrowserContextID == l.ContextID {
			inst.targets[p.TargetInfo.TargetID] = l
			l.mu.Lock()
			if l.popups == nil {
				l.popups = map[string]bool{}
			}
			l.popups[p.TargetInfo.TargetID] = true
			l.mu.Unlock()
		}
		m.mu.Unlock()
	case "Target.targetDestroyed":
		var p struct {
			TargetID string `json:"targetId"`
		}
		if json.Unmarshal(ev.Params, &p) != nil {
			return
		}
		m.mu.Lock()
		if l := inst.targets[p.TargetID]; l != nil {
			l.mu.Lock()
			delete(l.popups, p.TargetID)
			for i, pg := range l.pages {
				if pg.TargetID == p.TargetID {
					l.pages = append(l.pages[:i:i], l.pages[i+1:]...)
					l.pageCount--
					delete(inst.sessions, pg.SessionID)
					break
				}
			}
			l.mu.Unlock()
			delete(inst.targets, p.TargetID)
		}
		m.mu.Unlock()
	case "Runtime.consoleAPICalled", "Runtime.exceptionThrown":
		m.mu.Lock()
		l := inst.sessions[ev.SessionID]
		m.mu.Unlock()
		if l == nil {
			return
		}
		e := parseConsole(ev)
		l.mu.Lock()
		for _, pg := range l.pages {
			if pg.SessionID == ev.SessionID {
				e.TargetID = pg.TargetID
			}
		}
		l.mu.Unlock()
		e.At = m.clock()
		l.addConsole(e)
	case "Network.webSocketCreated", "Network.webSocketClosed":
		m.mu.Lock()
		l := inst.sessions[ev.SessionID]
		m.mu.Unlock()
		if l == nil {
			return
		}
		var p struct {
			RequestID string `json:"requestId"`
		}
		_ = json.Unmarshal(ev.Params, &p)
		l.mu.Lock()
		if l.wsOpen == nil {
			l.wsOpen = map[string]bool{}
		}
		if ev.Method == "Network.webSocketCreated" {
			l.wsOpen[p.RequestID] = true
		} else {
			delete(l.wsOpen, p.RequestID)
		}
		l.mu.Unlock()
	}
}

func (m *Manager) onTargetCrashed(inst *instance, targetID, detail string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l := inst.targets[targetID]
	var leaseID, jobID int64
	if l != nil {
		leaseID, jobID = l.id, l.req.JobID
		l.mu.Lock()
		if l.crashed == nil {
			l.crashed = map[string]bool{}
		}
		already := l.crashed[targetID]
		l.crashed[targetID] = true
		l.mu.Unlock()
		if already {
			return
		}
	}
	m.emitLocked(Event{Kind: "renderer-crash", Level: "error", InstanceID: inst.id, LeaseID: leaseID, JobID: jobID,
		Message: fmt.Sprintf("renderer crashed for target %s (%s)", targetID, detail)})
	if !inst.stopping {
		m.markRecycleLocked(inst, "renderer crash")
	}
}

func parseConsole(ev cdp.Event) ConsoleEntry {
	if ev.Method == "Runtime.exceptionThrown" {
		var p struct {
			ExceptionDetails struct {
				Text      string `json:"text"`
				Exception *struct {
					Description string `json:"description"`
				} `json:"exception"`
			} `json:"exceptionDetails"`
		}
		_ = json.Unmarshal(ev.Params, &p)
		text := p.ExceptionDetails.Text
		if p.ExceptionDetails.Exception != nil && p.ExceptionDetails.Exception.Description != "" {
			text = p.ExceptionDetails.Exception.Description
		}
		return ConsoleEntry{Level: "exception", Text: text}
	}
	var p struct {
		Type string `json:"type"`
		Args []struct {
			Type        string          `json:"type"`
			Value       json.RawMessage `json:"value"`
			Description string          `json:"description"`
		} `json:"args"`
	}
	_ = json.Unmarshal(ev.Params, &p)
	parts := make([]string, 0, len(p.Args))
	for _, a := range p.Args {
		switch {
		case len(a.Value) > 0:
			var s string
			if json.Unmarshal(a.Value, &s) == nil {
				parts = append(parts, s)
			} else {
				parts = append(parts, string(a.Value))
			}
		case a.Description != "":
			parts = append(parts, a.Description)
		default:
			parts = append(parts, a.Type)
		}
	}
	return ConsoleEntry{Level: p.Type, Text: strings.Join(parts, " ")}
}
