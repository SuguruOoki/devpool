package browser

import (
	"context"
	"fmt"
	"time"
)

// Renew は貸し出しの期限を今から lease_timeout_seconds 後に延ばす。MCP セッションのように
// 利用が続く貸し出しで、daemon がクライアントの活動を見て呼ぶ。終了した貸し出しなら false。
func (m *Manager) Renew(l *Lease) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if l == nil || l.state != leaseActive {
		return false
	}
	now := m.clock()
	l.expiresAt = now.Add(time.Duration(m.cfg.LeaseTimeoutSecond) * time.Second)
	m.lastActivity = now
	return true
}

// RequestRecycle は現在のブラウザに再生成の印を付ける（devpool browser recycle）。
// 貸し出しが無ければ今すぐ停止し、次の貸し出しで新しいブラウザを起動する。
// 貸し出し中なら全ての返却後に再生成する（実行中の検証は中断しない）。
func (m *Manager) RequestRecycle(reason string) (StopResult, error) {
	if reason == "" {
		reason = "requested by user"
	}
	m.mu.Lock()
	inst := m.inst
	if inst == nil || inst.stopping {
		m.mu.Unlock()
		return StopResult{Reason: "no running browser"}, nil
	}
	m.markRecycleLocked(inst, reason)
	busy := m.leasesOnLocked(inst)
	if busy > 0 {
		m.mu.Unlock()
		return StopResult{Reason: fmt.Sprintf("recycle after %d active lease(s) end", busy)}, ErrBusy
	}
	m.beginStopLocked(inst)
	m.mu.Unlock()
	return m.finishStop(inst, "recycle: "+reason, true), nil
}

// ForceStop は貸し出し中でも管理対象のブラウザを停止する（devpool browser stop --force）。
// 貸し出しは ErrStopped で終了し（ジョブは interrupted。成功としては数えない）、
// コンテキストを閉じてから Browser.close を期限付きで送り、残れば所有するプロセスグループだけを停止する。
// 管理対象外のブラウザには触れない。
func (m *Manager) ForceStop(reason string) StopResult {
	if reason == "" {
		reason = "requested by user"
	}
	m.mu.Lock()
	inst := m.inst
	if inst == nil || inst.stopping {
		m.mu.Unlock()
		return StopResult{Reason: "no running browser"}
	}
	m.beginStopLocked(inst)
	var victims []*Lease
	var ctxIDs []string
	for _, l := range m.leases {
		if l.inst == inst && m.claimEndLocked(l, ErrStopped) {
			victims = append(victims, l)
			if l.ContextID != "" {
				ctxIDs = append(ctxIDs, l.ContextID)
			}
		}
	}
	for _, l := range victims {
		m.emitLocked(Event{Kind: "lease-aborted", Level: "warn", InstanceID: inst.id, LeaseID: l.id, JobID: l.req.JobID,
			Message: fmt.Sprintf("%s lease %d stopped by user request", l.req.Purpose, l.id), Data: map[string]any{"result": "interrupted"}})
	}
	m.mu.Unlock()
	if inst.conn.Err() == nil && len(ctxIDs) > 0 {
		cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		for _, id := range ctxIDs {
			_, _ = inst.conn.Call(cctx, "Target.disposeBrowserContext", map[string]any{"browserContextId": id}, "")
		}
		cancel()
	}
	res := m.finishStop(inst, "force stop: "+reason, true)
	m.mu.Lock()
	for _, l := range victims {
		m.finishLeaseLocked(l)
	}
	m.broadcastLocked()
	m.mu.Unlock()
	return res
}

// InstanceAlive は管理対象のブラウザが起動中か（停止処理中は false）。
func (m *Manager) InstanceAlive() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.inst != nil && !m.inst.stopping
}

// Idle は起動中で貸し出しが無いか（型チェック前に止めてよいアイドルのブラウザか）。
func (m *Manager) Idle() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.inst != nil && !m.inst.stopping && m.leasesOnLocked(m.inst) == 0
}
