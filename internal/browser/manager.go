package browser

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/SuguruOoki/devpool/internal/cdp"
)

// ---- 貸し出し（Acquire） ----

// Acquire はブラウザコンテキストを 1 つ貸し出す。条件が整うまで ctx の範囲で待つ。
//
// 待つ条件: max_concurrent_jobs（Purpose "job"）・max_contexts に達している、メモリが Warning 以上、
// 再起動待ち、緊急停止後のクールダウン、インスタンスの起動・停止中、別の種類（engine, headless）への切り替え待ち。
// browser.enabled=false の場合は待たずに ErrDisabled を返す。
//
// 貸し出しごとに Target.createBrowserContext で新しいコンテキストを作る（Cookie・localStorage・sessionStorage・
// IndexedDB・Service Worker・HTTP キャッシュ・権限はコンテキストごとに分かれる）。
// 呼び出し側は必ず Release する（defer で呼ぶこと）。Release しなくても lease_timeout_seconds で回収される。
func (m *Manager) Acquire(ctx context.Context, req LeaseRequest) (*Lease, error) {
	if !m.cfg.Enabled {
		return nil, ErrDisabled
	}
	req, ident, err := m.normalizeRequest(req)
	if err != nil {
		return nil, err
	}
	exe, err := ResolveExecutableWith(ident.engine, ident.headless, ResolveOptions{Overrides: m.cfg.Executables, AllowChrome: m.opts.AllowChrome})
	if err != nil {
		return nil, err
	}

	l := &Lease{m: m, req: req, done: make(chan struct{})}
	var we *waitEntry
	identRegistered := false
	defer func() {
		m.mu.Lock()
		if we != nil {
			delete(m.waiters, we)
		}
		if identRegistered {
			m.identWaiters[ident]--
			if m.identWaiters[ident] <= 0 {
				delete(m.identWaiters, ident)
			}
		}
		m.mu.Unlock()
	}()

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if m.opts.BeforeAcquire != nil {
			if err := m.opts.BeforeAcquire(); err != nil {
				return nil, err
			}
		}
		m.mu.Lock()
		if pending := m.unreleased; pending != nil {
			m.mu.Unlock()
			if err := m.confirmRelease(pending); err != nil {
				return nil, err
			}
			continue
		}
		act, reason, err := m.admitLocked(req, ident, &identRegistered)
		if err != nil {
			m.mu.Unlock()
			return nil, err
		}
		switch act {
		case actWait:
			if we == nil {
				we = &waitEntry{info: WaitInfo{JobID: req.JobID, Purpose: req.Purpose, Since: m.clock()}}
				m.waiters[we] = struct{}{}
			}
			if we.info.Reason != reason {
				we.info.Reason = reason
				m.emitLocked(Event{Kind: "lease-waiting", JobID: req.JobID, Message: "waiting for browser lease: " + reason})
			}
			ch := m.changed
			m.mu.Unlock()
			t := time.NewTimer(m.opts.PollInterval)
			select {
			case <-ctx.Done():
				t.Stop()
				return nil, fmt.Errorf("browser: acquire canceled while waiting (%s): %w", reason, ctx.Err())
			case <-ch:
			case <-t.C:
			}
			t.Stop()
			continue
		case actStop:
			inst := m.inst
			m.beginStopLocked(inst)
			m.mu.Unlock()
			m.finishStop(inst, reason, true)
			continue
		case actLaunch:
			m.reserveLocked(l, nil)
			m.launching = true
			m.mu.Unlock()
			inst, lerr := m.launch(ident, exe, "lease for job "+fmt.Sprint(req.JobID))
			m.mu.Lock()
			m.launching = false
			if lerr != nil {
				m.dropReservationLocked(l)
				m.broadcastLocked()
				m.mu.Unlock()
				return nil, lerr
			}
			if m.closed {
				// 起動中に Close された。停止中として数えてから止める（Close はこの停止の完了を待つ）。
				// 既に watch がクラッシュの後始末を始めていれば、そちらに任せる。
				m.dropReservationLocked(l)
				if inst.stopping {
					m.broadcastLocked()
					m.mu.Unlock()
					return nil, ErrClosed
				}
				m.beginStopLocked(inst)
				m.mu.Unlock()
				m.finishStop(inst, "manager closed during launch", true)
				return nil, ErrClosed
			}
			if inst.stopping {
				// 起動直後に異常終了した（watch が既に後始末を始めている）。現在のインスタンスにはしない
				m.dropReservationLocked(l)
				m.broadcastLocked()
				m.mu.Unlock()
				return nil, fmt.Errorf("%w: exited right after launch", ErrBrowserCrashed)
			}
			m.inst = inst
			l.inst = inst
			m.lastActivity = m.clock()
			m.broadcastLocked()
			m.mu.Unlock()
		case actAdmit:
			m.reserveLocked(l, m.inst)
			m.mu.Unlock()
		}
		break
	}

	if err := m.setupLease(ctx, l); err != nil {
		m.abandonLease(l, err)
		m.mu.Lock()
		cause := l.err
		m.mu.Unlock()
		if cause != nil {
			return nil, cause
		}
		if l.inst != nil && l.inst.conn.Err() != nil {
			return nil, fmt.Errorf("%w: %v", ErrBrowserCrashed, err)
		}
		return nil, err
	}

	m.mu.Lock()
	if l.state != leasePending {
		// 準備中に緊急停止・クラッシュ・Close で終了した
		cause := l.err
		m.mu.Unlock()
		<-l.done
		if cause == nil {
			cause = ErrLeaseEnded
		}
		return nil, cause
	}
	now := m.clock()
	l.state = leaseActive
	l.grantedAt = now
	l.expiresAt = now.Add(time.Duration(m.cfg.LeaseTimeoutSecond) * time.Second)
	m.lastActivity = now
	inst := l.inst
	m.emitLocked(Event{Kind: "lease-granted", InstanceID: inst.id, LeaseID: l.id, JobID: req.JobID,
		Message: fmt.Sprintf("lease %d granted (context %s, %d page(s), purpose %s)", l.id, l.ContextID, len(l.pages), req.Purpose)})
	m.broadcastLocked()
	m.mu.Unlock()
	m.recordPhase(ctx, inst, l, PhaseBeforeJob, false)
	return l, nil
}

type admitAction int

const (
	actWait admitAction = iota
	actAdmit
	actLaunch
	actStop
)

func (m *Manager) normalizeRequest(req LeaseRequest) (LeaseRequest, identity, error) {
	if req.Engine == "" {
		req.Engine = m.cfg.Engine
		req.Headless = m.cfg.Headless
	}
	if req.Purpose == "" {
		req.Purpose = PurposeJob
	}
	if req.Purpose != PurposeJob && req.Purpose != PurposeMCP {
		return req, identity{}, fmt.Errorf("browser: unknown lease purpose %q (want job or mcp)", req.Purpose)
	}
	if req.Bare {
		req.Pages = 0
	} else if req.Pages == 0 {
		req.Pages = 1
	}
	if req.Pages < 0 || req.Pages > m.cfg.MaxPagesPerContext || (!req.Bare && req.Pages == 0) {
		return req, identity{}, fmt.Errorf("browser: pages must be between 1 and max_pages_per_context (%d), got %d", m.cfg.MaxPagesPerContext, req.Pages)
	}
	return req, identity{engine: req.Engine, headless: req.Headless}, nil
}

// admitLocked は今すぐ貸し出せるかを判定する。待つ場合は理由を返す。
func (m *Manager) admitLocked(req LeaseRequest, ident identity, identRegistered *bool) (admitAction, string, error) {
	if m.closed {
		return 0, "", ErrClosed
	}
	now := m.clock()
	if now.Before(m.cooldownUntil) {
		return actWait, fmt.Sprintf("cooldown after emergency stop until %s", m.cooldownUntil.Format(time.RFC3339)), nil
	}
	if m.emergency {
		return actWait, "emergency stop in progress", nil
	}
	if m.launching || m.stopping > 0 {
		return actWait, "browser instance is starting or stopping", nil
	}
	inst := m.inst
	if inst != nil && inst.conn.Err() != nil {
		// 接続が切れている（watch がまもなく後始末する）。後始末が終わるまで待つ
		return actWait, "browser exited; cleaning up", nil
	}
	if inst != nil {
		busy := m.leasesOnLocked(inst)
		if inst.memState >= memWarning {
			if busy == 0 {
				return actStop, fmt.Sprintf("memory %.0fMB >= warning %dMB while idle", inst.lastTotal, m.cfg.Memory.WarningMB), nil
			}
			return actWait, fmt.Sprintf("browser memory %.0fMB >= warning %dMB; new leases suspended", inst.lastTotal, m.cfg.Memory.WarningMB), nil
		}
		if inst.recycle {
			if busy == 0 {
				return actStop, "recycle: " + strings.Join(inst.recycleReasons, "; "), nil
			}
			return actWait, "browser recycle pending (" + strings.Join(inst.recycleReasons, "; ") + ")", nil
		}
	}
	if req.Purpose == PurposeJob {
		jobs := 0
		for _, l := range m.leases {
			if l.req.Purpose == PurposeJob {
				jobs++
			}
		}
		if jobs >= m.cfg.MaxConcurrentJobs {
			return actWait, fmt.Sprintf("max_concurrent_jobs reached (%d/%d)", jobs, m.cfg.MaxConcurrentJobs), nil
		}
	}
	if len(m.leases) >= m.cfg.MaxContexts {
		return actWait, fmt.Sprintf("max_contexts reached (%d/%d)", len(m.leases), m.cfg.MaxContexts), nil
	}
	if inst != nil && inst.ident != ident {
		if !*identRegistered {
			*identRegistered = true
			m.identWaiters[ident]++
		}
		if m.leasesOnLocked(inst) == 0 {
			return actStop, fmt.Sprintf("switch browser from %s to %s", inst.ident, ident), nil
		}
		return actWait, fmt.Sprintf("waiting for current browser (%s) to become idle to switch to %s", inst.ident, ident), nil
	}
	if inst != nil {
		// 別の種類への切り替えを待つ要求がある間は、現在の種類の新しい貸し出しを止める（切り替えの飢餓を防ぐ）
		for id, n := range m.identWaiters {
			if n > 0 && id != inst.ident {
				return actWait, fmt.Sprintf("switch to %s pending", id), nil
			}
		}
		return actAdmit, "", nil
	}
	return actLaunch, "", nil
}

func (m *Manager) reserveLocked(l *Lease, inst *instance) {
	m.nextLeaseID++
	l.id = m.nextLeaseID
	l.inst = inst
	l.state = leasePending
	m.leases[l.id] = l
}

func (m *Manager) dropReservationLocked(l *Lease) {
	if l.state == leasePending || l.state == leaseEnding {
		l.state = leaseEnded
		delete(m.leases, l.id)
		select {
		case <-l.done:
		default:
			close(l.done)
		}
	}
}

// claimEndLocked は貸し出しの終了処理を引き受ける。既に誰かが終了処理中・終了済みなら false。
func (m *Manager) claimEndLocked(l *Lease, cause error) bool {
	if l.state != leasePending && l.state != leaseActive {
		return false
	}
	l.state = leaseEnding
	if cause != nil && l.err == nil {
		l.err = cause
	}
	return true
}

// finishLeaseLocked は貸し出しを終了済みにして一覧から外す。
func (m *Manager) finishLeaseLocked(l *Lease) {
	if l.state == leaseEnded {
		return
	}
	l.state = leaseEnded
	delete(m.leases, l.id)
	if inst := l.inst; inst != nil {
		for s, owner := range inst.sessions {
			if owner == l {
				delete(inst.sessions, s)
			}
		}
		for t, owner := range inst.targets {
			if owner == l {
				delete(inst.targets, t)
			}
		}
	}
	m.lastActivity = m.clock()
	close(l.done)
	m.broadcastLocked()
}

// setupLease はコンテキストとページを作る。
func (m *Manager) setupLease(ctx context.Context, l *Lease) error {
	if l.req.Bare {
		return nil
	}
	inst := l.inst
	conn := inst.conn
	sctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, err := conn.Call(sctx, "Target.createBrowserContext", map[string]any{"disposeOnDetach": true}, "")
	if err != nil {
		return fmt.Errorf("browser: create context: %w", err)
	}
	var cr struct {
		BrowserContextID string `json:"browserContextId"`
	}
	if err := json.Unmarshal(res, &cr); err != nil || cr.BrowserContextID == "" {
		return fmt.Errorf("browser: create context: bad response %s", truncate(string(res), 200))
	}
	m.mu.Lock()
	l.ContextID = cr.BrowserContextID
	m.mu.Unlock()

	dl := map[string]any{"behavior": "deny", "browserContextId": l.ContextID}
	if l.req.Downloads {
		dir, err := l.artifactDir()
		if err != nil {
			return err
		}
		dl = map[string]any{"behavior": "allowAndName", "browserContextId": l.ContextID, "downloadPath": dir, "eventsEnabled": false}
	}
	if _, err := conn.Call(sctx, "Browser.setDownloadBehavior", dl, ""); err != nil {
		return fmt.Errorf("browser: set download behavior: %w", err)
	}
	for i := 0; i < l.req.Pages; i++ {
		if _, err := l.openPage(sctx); err != nil {
			return err
		}
	}
	return nil
}

// abandonLease は準備に失敗した貸し出しの後始末をする（作りかけのコンテキストを閉じる）。
func (m *Manager) abandonLease(l *Lease, cause error) {
	m.mu.Lock()
	claimed := m.claimEndLocked(l, nil)
	ctxID := l.ContextID
	inst := l.inst
	m.mu.Unlock()
	if !claimed {
		// 緊急停止などが終了処理を引き受けた
		<-l.done
		return
	}
	if inst != nil && ctxID != "" && inst.conn.Err() == nil {
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, _ = inst.conn.Call(cctx, "Target.disposeBrowserContext", map[string]any{"browserContextId": ctxID}, "")
		cancel()
	}
	m.mu.Lock()
	m.emitLocked(Event{Kind: "lease-setup-failed", Level: "warn", LeaseID: l.id, JobID: l.req.JobID, Message: "lease setup failed: " + cause.Error()})
	m.finishLeaseLocked(l)
	m.mu.Unlock()
}

// ---- 起動と停止 ----

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// launch はブラウザを起動し、接続を確かめる（m.mu を保持せずに呼ぶ）。
func (m *Manager) launch(ident identity, exe, why string) (*instance, error) {
	if err := os.MkdirAll(m.dataDir, 0o700); err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.nextInstID++
	id := m.nextInstID
	m.mu.Unlock()
	profile := filepath.Join(m.dataDir, profilePrefix+randHex(8))
	if err := os.Mkdir(profile, 0o700); err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.liveProfiles[profile] = true
	m.mu.Unlock()
	args, err := BuildArgs(ident.engine, ident.headless, profile, m.opts.ExtraArgs)
	if err != nil {
		_ = m.removeProfile(profile)
		return nil, err
	}
	lctx, cancel := context.WithTimeout(context.Background(), m.opts.LaunchTimeout)
	defer cancel()
	proc, err := m.launcher.Launch(lctx, LaunchSpec{
		InstanceID: id, Engine: ident.engine, Headless: ident.headless, Executable: exe,
		Args: args, ProfileDir: profile, Env: browserEnv(m.opts.Env),
	})
	if err != nil {
		_ = m.removeProfile(profile)
		m.emit(Event{Kind: "launch-failed", Level: "error", InstanceID: id, Message: err.Error()})
		return nil, err
	}
	conn := proc.Conn()
	fail := func(stage string, err error) (*instance, error) {
		tail := readTail(filepath.Join(profile, "devpool-browser.log"), 2048)
		conn.Close()
		remaining := proc.Terminate(m.opts.TerminateGrace)
		_ = m.removeProfile(profile)
		msg := fmt.Sprintf("browser: launch %s (%s): %s: %v", ident, exe, stage, err)
		if tail != "" {
			msg += "; browser output: " + truncate(tail, 1024)
		}
		m.emit(Event{Kind: "launch-failed", Level: "error", InstanceID: id, Message: msg, Data: map[string]any{"remaining_pids": remaining}})
		return nil, errors.New(msg)
	}
	res, err := conn.Call(lctx, "Browser.getVersion", nil, "")
	if err != nil {
		return fail("Browser.getVersion", err)
	}
	var ver struct {
		Product string `json:"product"`
	}
	_ = json.Unmarshal(res, &ver)
	if _, err := conn.Call(lctx, "Target.setDiscoverTargets", map[string]any{"discover": true}, ""); err != nil {
		return fail("Target.setDiscoverTargets", err)
	}
	inst := &instance{
		id: id, ident: ident, exe: exe, proc: proc, conn: conn, profileDir: profile,
		launchedAt: m.clock(), version: ver.Product, baseline: map[string]bool{},
		stopCh: make(chan struct{}), sessions: map[string]*Lease{}, targets: map[string]*Lease{},
	}
	if infos, err := getTargets(lctx, conn); err == nil {
		for _, t := range infos {
			inst.baseline[t.TargetID] = true
		}
	}
	inst.record = &InstanceRecord{
		ID: id, Engine: ident.engine, Headless: ident.headless, Executable: exe, Version: ver.Product,
		PID: proc.PID(), LaunchedAt: inst.launchedAt, LaunchReason: why,
	}
	inst.unsub = conn.Subscribe(func(ev cdp.Event) { m.onBrowserEvent(inst, ev) })
	go m.watch(inst)
	m.emit(Event{Kind: "launch", InstanceID: id, Message: fmt.Sprintf("browser launched: %s %s pid=%d (%s)", ident, ver.Product, proc.PID(), why),
		Data: map[string]any{"pid": proc.PID(), "pgid": proc.Ownership().PGID, "executable": exe}})
	m.recordPhase(lctx, inst, nil, PhaseLaunch, false)
	return inst, nil
}

const profilePrefix = "profile-"

// removeProfile は dataDir 直下の devpool のプロファイルだけを削除する。
func (m *Manager) removeProfile(dir string) error {
	if dir == "" {
		return nil
	}
	m.mu.Lock()
	delete(m.liveProfiles, dir)
	m.mu.Unlock()
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	base, err := filepath.Abs(m.dataDir)
	if err != nil {
		return err
	}
	if filepath.Dir(abs) != base || !strings.HasPrefix(filepath.Base(abs), profilePrefix) {
		return fmt.Errorf("browser: refusing to remove %s (not a devpool profile under %s)", abs, base)
	}
	return os.RemoveAll(abs)
}

// beginStopLocked はインスタンスを現在のものから外し、停止中として数える。
func (m *Manager) beginStopLocked(inst *instance) {
	if inst == nil || inst.stopping {
		return
	}
	inst.stopping = true
	if m.inst == inst {
		m.inst = nil
	}
	m.stopping++
	m.broadcastLocked()
}

// finishStop はインスタンスを停止し、停止中の数を戻す（m.mu を保持せずに呼ぶ）。
func (m *Manager) finishStop(inst *instance, reason string, graceful bool) StopResult {
	res := m.shutdown(inst, reason, graceful)
	m.mu.Lock()
	if !res.Released {
		m.unreleased = inst
	}
	m.stopping--
	m.broadcastLocked()
	m.mu.Unlock()
	return res
}

// shutdown は Browser.close → 終了待ち → 所有プロセスだけを停止 → プロファイル削除 → 解放の確認を行う。
func (m *Manager) shutdown(inst *instance, reason string, graceful bool) StopResult {
	inst.stopOnce.Do(func() { close(inst.stopCh) })
	res := StopResult{Stopped: true, Reason: reason}
	m.mu.Lock()
	res.FreedMB = inst.lastTotal
	m.mu.Unlock()
	// Browser.close の応答待ちと終了待ちは同じ期限（CloseTimeout）を共有する。
	// 別々に待つと、応答しないブラウザで強制停止まで最大 2 倍待つことになる。
	deadline := time.Now().Add(m.opts.CloseTimeout)
	if graceful && inst.conn.Err() == nil {
		cctx, cancel := context.WithDeadline(context.Background(), deadline)
		_, _ = inst.conn.Call(cctx, "Browser.close", nil, "")
		cancel()
	}
	wait := time.NewTimer(max(time.Until(deadline), 0))
	select {
	case <-inst.proc.Done():
	case <-wait.C:
	}
	wait.Stop()
	remaining := inst.proc.Members()
	leaderDone := false
	select {
	case <-inst.proc.Done():
		leaderDone = true
	default:
	}
	if !leaderDone || len(remaining) > 0 {
		remaining = inst.proc.Terminate(m.opts.TerminateGrace)
	}
	inst.conn.Close()
	if inst.unsub != nil {
		inst.unsub()
	}
	profileErr := m.removeProfile(inst.profileDir)
	res.RemainingPIDs = remaining
	select {
	case <-inst.proc.Done():
		res.Released = len(remaining) == 0
	default:
		res.Released = false
	}
	assessment := m.detector.Assess()
	m.detector.Reset()

	m.mu.Lock()
	rec := inst.record
	if rec != nil {
		rec.StoppedAt = m.clock()
		rec.StopReason = reason
		rec.ReuseCount = inst.reuse
		rec.PeakMB = inst.peak
		rec.LastMB = inst.lastTotal
		rec.Released = res.Released
		rec.RemainingPIDs = remaining
		a := assessment
		rec.Leak = &a
		m.history = append(m.history, *rec)
		if len(m.history) > maxHistory {
			m.history = append([]InstanceRecord(nil), m.history[len(m.history)-maxHistory:]...)
		}
	}
	m.lastAssessment = assessment
	level := "info"
	msg := fmt.Sprintf("browser stopped (%s); memory released", reason)
	if !res.Released {
		level = "error"
		msg = fmt.Sprintf("browser stopped (%s) but owned processes remain: %v", reason, remaining)
	}
	data := map[string]any{"released": res.Released, "freed_mb": res.FreedMB}
	if profileErr != nil {
		data["profile_error"] = profileErr.Error()
	}
	m.emitLocked(Event{Kind: "stop", Level: level, InstanceID: inst.id, Message: msg, Data: data})
	m.mu.Unlock()
	return res
}

// confirmRelease only checks an earlier managed process. It never sends a
// signal and does not look up processes by name or by an unverified PID.
func (m *Manager) confirmRelease(inst *instance) error {
	select {
	case <-inst.proc.Done():
	default:
		return ErrUnreleased
	}
	if len(inst.proc.Members()) > 0 {
		return ErrUnreleased
	}
	m.mu.Lock()
	if m.unreleased == inst {
		m.unreleased = nil
		m.broadcastLocked()
	}
	m.mu.Unlock()
	return nil
}

// DrainIdle waits for any concurrent shutdown. A manager without a current
// instance can still have a previous browser in the process of exiting.
// An active lease is never interrupted.
func (m *Manager) DrainIdle(ctx context.Context) (StopResult, error) {
	for {
		if err := ctx.Err(); err != nil {
			return StopResult{}, err
		}
		m.mu.Lock()
		if m.stopping != 0 || m.launching {
			ch := m.changed
			m.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return StopResult{}, ctx.Err()
			}
		}
		if pending := m.unreleased; pending != nil {
			m.mu.Unlock()
			if err := m.confirmRelease(pending); err != nil {
				return StopResult{}, err
			}
			continue
		}
		inst := m.inst
		if inst == nil {
			m.mu.Unlock()
			return StopResult{Released: true}, nil
		}
		if m.leasesOnLocked(inst) > 0 {
			m.mu.Unlock()
			return StopResult{}, ErrBusy
		}
		m.beginStopLocked(inst)
		m.mu.Unlock()
		res := m.finishStop(inst, "reclaim: heavy job", true)
		if !res.Released {
			return res, ErrUnreleased
		}
		return res, nil
	}
}

// StopIdleNow は貸し出しが無ければブラウザを今すぐ停止し、メモリの解放（プロセスが残っていないこと）を確かめる。
// スケジューラの "browser-idle" 回収で使う。貸し出し中なら ErrBusy。
func (m *Manager) StopIdleNow() (StopResult, error) {
	m.mu.Lock()
	inst := m.inst
	if inst == nil {
		m.mu.Unlock()
		return StopResult{Reason: "no running browser"}, nil
	}
	if m.leasesOnLocked(inst) > 0 {
		m.mu.Unlock()
		return StopResult{Reason: "active leases"}, ErrBusy
	}
	m.beginStopLocked(inst)
	m.mu.Unlock()
	return m.finishStop(inst, "reclaim: browser-idle", true), nil
}

// watch はブラウザの予期しない終了（パイプの切断・プロセスの終了）を検知する。
func (m *Manager) watch(inst *instance) {
	select {
	case <-inst.stopCh:
		return
	case <-inst.conn.Done():
	case <-inst.proc.Done():
	}
	m.handleCrash(inst)
}

// handleCrash は貸し出しを失敗（クラッシュ）として終了し、残りのプロセスとプロファイルを片付ける。
// 次の Acquire は新しいインスタンスを起動する。
func (m *Manager) handleCrash(inst *instance) {
	m.mu.Lock()
	if inst.stopping {
		m.mu.Unlock()
		return
	}
	m.beginStopLocked(inst)
	var victims []*Lease
	for _, l := range m.leases {
		if l.inst == inst && m.claimEndLocked(l, ErrBrowserCrashed) {
			victims = append(victims, l)
		}
	}
	m.emitLocked(Event{Kind: "browser-crash", Level: "error", InstanceID: inst.id,
		Message: fmt.Sprintf("browser exited unexpectedly; %d lease(s) failed", len(victims))})
	for _, l := range victims {
		m.emitLocked(Event{Kind: "lease-failed", Level: "error", InstanceID: inst.id, LeaseID: l.id, JobID: l.req.JobID, Message: "lease failed: browser crashed"})
	}
	m.mu.Unlock()
	m.finishStop(inst, "crash", false)
	m.mu.Lock()
	for _, l := range victims {
		m.finishLeaseLocked(l)
	}
	m.mu.Unlock()
}

// ---- 返却（Release） ----

// Release は貸し出しを返却する。ctx の取り消し・期限切れに関係なく後始末は必ず行う
// （CDP の操作は内部の期限 CleanupTimeout で打ち切る）。
//
// 手順: 失敗時のスクリーンショット（artifacts.screenshot）→ 全ページを閉じる → 閉じ残しのページを確認 →
// Target.disposeBrowserContext → コンテキストのターゲットが残っていないことを確認（残ればリークとして記録し再起動対象にする）→
// SettleSeconds 待って settled メモリを測りリーク検知器へ → 再利用回数を増やし、再利用か再起動かを決める。
//
// 既に回収・中断された貸し出しでは後始末を繰り返さず、その理由（ErrLeaseExpired・ErrResourceExhausted など）を返す。
//
// 注意:
//   - Release は SettleSeconds（既定 3 秒）だけ戻らない。daemon は必要なら別のゴルーチンで呼ぶ。
//   - 他の貸し出しが同時に動いている場合、settled 値にはその分のメモリも含まれる（区別せずリーク検知器へ渡す）。
//   - ページのリーク・コンテキストのリークを見つけた場合は error を返し、インスタンスを再起動対象にする
//     （後始末自体は完了している）。
func (m *Manager) Release(ctx context.Context, l *Lease, result LeaseResult) error {
	if l == nil {
		return nil
	}
	m.mu.Lock()
	if !m.claimEndLocked(l, nil) {
		m.mu.Unlock()
		select {
		case <-l.done:
		case <-ctx.Done():
		}
		if err := l.Err(); err != nil {
			return err
		}
		return ErrLeaseEnded
	}
	m.mu.Unlock()
	return m.cleanupLease(l, result, "release")
}

// Reap は期限（lease_timeout_seconds）を過ぎた貸し出しを回収し、回収した貸し出しの ID を返す。
// 回収は Release と同じ後始末を行い、イベントで報告する。後始末が終わるまで戻らない。
// 監視ループ（Tick）は後始末の完了を待たない（startReap）。
func (m *Manager) Reap() []int64 {
	ids, wait := m.startReap()
	wait()
	return ids
}

// startReap は期限切れの貸し出しの終了処理を引き受け（Err は即座に ErrLeaseExpired になる）、
// 後始末を別のゴルーチンで始める。返り値の関数で後始末の完了を待てる。
// Tick が後始末（ページを閉じる CDP 操作と SettleSeconds の待ち）で止まると、その間メモリの監視
// （Emergency の検知）が止まるため、Tick からは待たずに呼ぶ。
func (m *Manager) startReap() ([]int64, func()) {
	now := m.clock()
	m.mu.Lock()
	var expired []*Lease
	for _, l := range m.leases {
		if l.state == leaseActive && !l.expiresAt.IsZero() && !now.Before(l.expiresAt) {
			if m.claimEndLocked(l, ErrLeaseExpired) {
				expired = append(expired, l)
			}
		}
	}
	for _, l := range expired {
		m.emitLocked(Event{Kind: "lease-expired", Level: "warn", LeaseID: l.id, JobID: l.req.JobID,
			Message: fmt.Sprintf("lease %d expired after %ds; cleaning up", l.id, m.cfg.LeaseTimeoutSecond)})
	}
	m.reaping += len(expired)
	m.mu.Unlock()
	ids := make([]int64, 0, len(expired))
	var wg sync.WaitGroup
	for _, l := range expired {
		ids = append(ids, l.id)
		wg.Add(1)
		go func(l *Lease) {
			defer wg.Done()
			defer func() {
				m.mu.Lock()
				m.reaping--
				m.broadcastLocked()
				m.mu.Unlock()
			}()
			_ = m.cleanupLease(l, LeaseResult{Success: false}, "expired")
		}(l)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids, wg.Wait
}

// cleanupLease は貸し出しの後始末をする。終了処理を引き受けた側だけが呼ぶ。
func (m *Manager) cleanupLease(l *Lease, result LeaseResult, why string) (retErr error) {
	inst := l.inst
	finished := false
	defer func() {
		if r := recover(); r != nil {
			retErr = fmt.Errorf("browser: panic during lease cleanup: %v", r)
		}
		if !finished {
			m.mu.Lock()
			if inst != nil {
				m.markRecycleLocked(inst, "lease cleanup did not complete")
			}
			m.finishLeaseLocked(l)
			m.mu.Unlock()
		}
	}()
	m.mu.Lock()
	current := inst != nil && m.inst == inst && !inst.stopping
	m.mu.Unlock()

	var problems []string
	if current && inst.conn.Err() == nil {
		problems = m.closeLeaseTargets(l, result)
	}

	settledMB := -1.0
	if current {
		if s := m.cfg.Leak.SettleSeconds; s > 0 {
			t := time.NewTimer(time.Duration(s) * time.Second)
			select {
			case <-t.C:
			case <-m.stopLoop:
			case <-inst.stopCh:
			}
			t.Stop()
		}
		settledMB = m.recordPhase(context.Background(), inst, l, PhaseSettled, false)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	still := inst != nil && m.inst == inst && !inst.stopping
	var stopReason string
	if still {
		inst.reuse++
		now := m.clock()
		if settledMB >= 0 {
			m.detector.AddSettled(l.req.JobID, settledMB, now)
			if inst.record != nil {
				inst.record.Settled = append(inst.record.Settled, SettledRecord{JobID: l.req.JobID, MB: settledMB, At: now})
				if len(inst.record.Settled) > maxSettledRec {
					inst.record.Settled = append([]SettledRecord(nil), inst.record.Settled[len(inst.record.Settled)-maxSettledRec:]...)
				}
			}
			a := m.detector.Assess()
			m.lastAssessment = a
			m.applyAssessmentLocked(inst, a)
		}
		for _, p := range problems {
			m.markRecycleLocked(inst, p)
		}
		m.applyRecycleRulesLocked(inst, now)
	}
	data := map[string]any{"success": result.Success, "non_idempotent": result.NonIdempotent, "why": why}
	if settledMB >= 0 {
		data["settled_mb"] = settledMB
	}
	if len(problems) > 0 {
		data["problems"] = problems
	}
	var iid int64
	if inst != nil {
		iid = inst.id
	}
	m.emitLocked(Event{Kind: "lease-released", InstanceID: iid, LeaseID: l.id, JobID: l.req.JobID,
		Message: fmt.Sprintf("lease %d released (%s)", l.id, why), Data: data})
	finished = true
	m.finishLeaseLocked(l)
	if still && inst.recycle && m.leasesOnLocked(inst) == 0 {
		stopReason = "recycle: " + strings.Join(inst.recycleReasons, "; ")
		m.beginStopLocked(inst)
	}
	if stopReason != "" {
		m.mu.Unlock()
		m.finishStop(inst, stopReason, true)
		m.mu.Lock()
	}
	if len(problems) > 0 {
		return fmt.Errorf("browser: lease %d cleanup: %s", l.id, strings.Join(problems, "; "))
	}
	return nil
}

// closeLeaseTargets はページとコンテキストを閉じ、閉じ残しを確かめる。見つかった問題を返す。
func (m *Manager) closeLeaseTargets(l *Lease, result LeaseResult) (problems []string) {
	inst := l.inst
	conn := inst.conn
	cctx, cancel := context.WithTimeout(context.Background(), m.opts.CleanupTimeout)
	defer cancel()

	policy := m.cfg.Artifacts.Screenshot
	if policy == "always" || (policy == "on-failure" && !result.Success) {
		if path, err := l.failureScreenshot(cctx); err == nil && path != "" {
			m.emit(Event{Kind: "screenshot", LeaseID: l.id, JobID: l.req.JobID, Message: "screenshot saved: " + path, Data: map[string]any{"path": path}})
		}
	}

	pages := l.Pages()
	l.mu.Lock()
	extra := make([]string, 0, len(l.popups))
	for t := range l.popups {
		extra = append(extra, t)
	}
	l.mu.Unlock()
	tracked := map[string]bool{}
	for _, p := range pages {
		tracked[p.TargetID] = true
	}
	for _, t := range extra {
		tracked[t] = true
	}
	for t := range tracked {
		if _, err := conn.Call(cctx, "Target.closeTarget", map[string]any{"targetId": t}, ""); err != nil && !isNoTarget(err) {
			problems = append(problems, fmt.Sprintf("close target %s: %v", t, err))
		}
	}
	m.recordPhase(cctx, inst, l, PhaseAfterPageClose, false)

	ctxID := l.ContextID
	if ctxID == "" {
		return problems
	}
	// 閉じ残し（貸し出しが作っていないページ）の確認。ポップアップ（opener が貸し出しのページ）は追跡済み。
	if infos, err := getTargets(cctx, conn); err == nil {
		var leaked []string
		for _, t := range infos {
			if t.BrowserContextID == ctxID && t.Type == "page" && !tracked[t.TargetID] {
				leaked = append(leaked, t.TargetID)
			}
		}
		if len(leaked) > 0 {
			msg := fmt.Sprintf("page leak: %d untracked page(s) left open in context %s", len(leaked), ctxID)
			problems = append(problems, msg)
			m.emit(Event{Kind: "page-leak", Level: "warn", InstanceID: inst.id, LeaseID: l.id, JobID: l.req.JobID, Message: msg, Data: map[string]any{"targets": leaked}})
		}
	} else {
		problems = append(problems, "get targets before dispose: "+err.Error())
	}

	if _, err := conn.Call(cctx, "Target.disposeBrowserContext", map[string]any{"browserContextId": ctxID}, ""); err != nil {
		problems = append(problems, "dispose context: "+err.Error())
	}
	m.recordPhase(cctx, inst, l, PhaseAfterContextClose, false)

	// 破棄の確認
	if infos, err := getTargets(cctx, conn); err == nil {
		var left []string
		for _, t := range infos {
			if t.BrowserContextID == ctxID {
				left = append(left, t.TargetID)
			}
		}
		if len(left) > 0 {
			msg := fmt.Sprintf("context leak: %d target(s) remain in disposed context %s", len(left), ctxID)
			problems = append(problems, msg)
			m.emit(Event{Kind: "context-leak", Level: "warn", InstanceID: inst.id, LeaseID: l.id, JobID: l.req.JobID, Message: msg, Data: map[string]any{"targets": left}})
		}
		// 他に貸し出しが無ければ、どのコンテキストにも属さないページ（既定コンテキストの孤児）も確認する
		m.mu.Lock()
		others := map[string]bool{}
		alone := true
		for _, o := range m.leases {
			if o != l && o.inst == inst {
				alone = false
				if o.ContextID != "" {
					others[o.ContextID] = true
				}
			}
		}
		m.mu.Unlock()
		if alone {
			var orphans []string
			for _, t := range infos {
				if t.Type == "page" && !inst.baseline[t.TargetID] && !others[t.BrowserContextID] && t.BrowserContextID != ctxID {
					orphans = append(orphans, t.TargetID)
				}
			}
			if len(orphans) > 0 {
				msg := fmt.Sprintf("page leak: %d orphan page(s) outside any lease context", len(orphans))
				problems = append(problems, msg)
				m.emit(Event{Kind: "page-leak", Level: "warn", InstanceID: inst.id, LeaseID: l.id, Message: msg, Data: map[string]any{"targets": orphans}})
			}
		}
	} else {
		problems = append(problems, "get targets after dispose: "+err.Error())
	}
	if res, err := conn.Call(cctx, "Target.getBrowserContexts", nil, ""); err == nil {
		var bc struct {
			IDs []string `json:"browserContextIds"`
		}
		if json.Unmarshal(res, &bc) == nil {
			for _, id := range bc.IDs {
				if id == ctxID {
					msg := fmt.Sprintf("context leak: context %s still exists after dispose", ctxID)
					problems = append(problems, msg)
					m.emit(Event{Kind: "context-leak", Level: "warn", InstanceID: inst.id, LeaseID: l.id, Message: msg})
				}
			}
		}
	}
	return problems
}

type targetInfo struct {
	TargetID         string `json:"targetId"`
	Type             string `json:"type"`
	URL              string `json:"url"`
	BrowserContextID string `json:"browserContextId"`
	OpenerID         string `json:"openerId"`
	Attached         bool   `json:"attached"`
}

func getTargets(ctx context.Context, conn *cdp.Conn) ([]targetInfo, error) {
	res, err := conn.Call(ctx, "Target.getTargets", nil, "")
	if err != nil {
		return nil, err
	}
	var r struct {
		TargetInfos []targetInfo `json:"targetInfos"`
	}
	if err := json.Unmarshal(res, &r); err != nil {
		return nil, err
	}
	return r.TargetInfos, nil
}

func isNoTarget(err error) bool {
	var ce *cdp.Error
	if errors.As(err, &ce) {
		msg := strings.ToLower(ce.Message)
		return strings.Contains(msg, "no target") || strings.Contains(msg, "not found")
	}
	return false
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func sortLeaseInfos(v []LeaseInfo) {
	sort.Slice(v, func(i, j int) bool { return v[i].ID < v[j].ID })
}
