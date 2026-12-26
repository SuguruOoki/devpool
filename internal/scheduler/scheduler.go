package scheduler

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
)

// heavyKinds は種別だけで重い処理とみなす種別。
// core.JobKind.IsHeavy は browser も含むが、browser は CRITICAL 時の停止とロックで制御するため含めない。
var heavyKinds = map[core.JobKind]bool{
	core.KindTypecheckFull: true,
	core.KindTypecheckSrc:  true,
	core.KindBuild:         true,
	core.KindE2E:           true,
	core.KindSQLTest:       true,
	core.KindUnitTest:      true,
}

// LargeJobMB は CRITICAL 時に開始しない推定メモリの下限。
const LargeJobMB int64 = 1024

// 回収の種類（Decision.Reclaim の値）。
const (
	ReclaimBrowserIdle = "browser-idle"
	ReclaimPreviewIdle = "preview-idle"
	ReclaimExclusive   = "exclusive"
)

// Scheduler はジョブのキューと実行中の資源を管理する。複数の goroutine から同時に使ってよい。
// 時刻は引数でだけ受け取る（決定的）。
type Scheduler struct {
	mu        sync.Mutex
	cfg       Config
	conflicts map[string]map[string][2]string // タグ → 相手のタグ → 設定上の組（表示用）
	nextID    int64
	jobs      map[int64]*Job

	budgetMB          int64 // 直近に分かった通常予算
	exclusiveBudgetMB int64 // 直近に分かった専有予算
	lastNow           time.Time
	liveOrder         bool
}

// New はスケジューラを作る。Config の map とスライスは複製して保持する。
func New(cfg Config) *Scheduler {
	c, conf := normalizeConfig(cfg)
	return &Scheduler{
		cfg:               c,
		conflicts:         conf,
		jobs:              map[int64]*Job{},
		budgetMB:          cfg.BudgetMB,
		exclusiveBudgetMB: cfg.ExclusiveBudgetMB,
	}
}

// normalizeConfig は Config の map とスライスを複製し、排他規則の索引を作る。
func normalizeConfig(cfg Config) (Config, map[string]map[string][2]string) {
	c := cfg
	c.KindConcurrency = make(map[core.JobKind]int, len(cfg.KindConcurrency))
	for k, v := range cfg.KindConcurrency {
		c.KindConcurrency[k] = v
	}
	c.LockCapacity = make(map[string]int, len(cfg.LockCapacity))
	for k, v := range cfg.LockCapacity {
		c.LockCapacity[k] = v
	}
	c.Conflicts = slices.Clone(cfg.Conflicts)
	conf := map[string]map[string][2]string{}
	add := func(a, b string, pair [2]string) {
		if conf[a] == nil {
			conf[a] = map[string][2]string{}
		}
		conf[a][b] = pair
	}
	for _, p := range c.Conflicts {
		if p[0] == "" || p[1] == "" {
			continue
		}
		add(p[0], p[1], p)
		add(p[1], p[0], p)
	}
	return c, conf
}

// SetConfig は設定を差し替える（daemon の設定再読み込み用）。ジョブの状態は保持する。
// 待機中のジョブの Heavy と実効優先度は新しい設定で計算し直す。実行中のジョブの Heavy は開始時のまま。
// Config.BudgetMB / ExclusiveBudgetMB は 0 より大きい場合だけ反映する（直近の Schedule で分かった値を消さない）。
func (s *Scheduler) SetConfig(cfg Config) {
	c, conf := normalizeConfig(cfg)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg = c
	s.conflicts = conf
	if cfg.BudgetMB > 0 {
		s.budgetMB = cfg.BudgetMB
	}
	if cfg.ExclusiveBudgetMB > 0 {
		s.exclusiveBudgetMB = cfg.ExclusiveBudgetMB
	}
	for _, j := range s.jobs {
		if j.State == core.StateQueued {
			j.Heavy = s.isHeavy(j.Req)
			j.NeedsExclusive = needsExclusive(j.Req, s.budgetMB, s.exclusiveBudgetMB)
			j.EffPriority = s.effPriority(j, s.lastNow)
		}
	}
}

// UpdateBudgets は Submit の拒否判定に使う予算を更新する（0 以下の値は無視）。
// Schedule も Resources の予算で同じ値を更新する。
func (s *Scheduler) UpdateBudgets(budgetMB, exclusiveBudgetMB int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if budgetMB > 0 {
		s.budgetMB = budgetMB
	}
	if exclusiveBudgetMB > 0 {
		s.exclusiveBudgetMB = exclusiveBudgetMB
	}
}

// Submit は実行要求を受け付ける。資源の確保はせず、開始は Schedule が決める。
//
// 判定の順序:
//  1. ParentJob が実行中なら Child（キューに入れない）
//  2. 同じ FlightKey の待機中・実行中ジョブがあれば Attached（相乗り）
//  3. EstimateMB が専有予算を超え、Force でなければ Rejected
//  4. 待機数が MaxQueue 以上なら Rejected（Latest Wins で置換される分は差し引く）
//  5. 同じ LatestKey の待機中ジョブを Superseded にし、新しいジョブは古い方の EnqueuedAt を引き継ぐ
//
// ジョブ ID は Request.ID（0 以外）をそのまま使い、0 なら採番する。既存のジョブと重複する ID は
// Rejected（置換などの副作用は起こさない）。
//
// Rejected の場合はジョブを作らない（JobID は 0）。Outcome.NeedMB は不足量（必要量 - 予算）。
// 新しいジョブの Attached は依頼元を含めた待機者数として 1 から始まる。
func (s *Scheduler) Submit(req Request, now time.Time) Outcome {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.observe(now)
	req = cloneRequest(req)
	if req.EstimateMB < 0 {
		req.EstimateMB = 0
	}

	// 1. 親ジョブの資源で即時実行（親子のデッドロックを防ぐ）
	if req.ParentJob != 0 {
		if p, ok := s.jobs[req.ParentJob]; ok && p.State == core.StateRunning {
			return Outcome{Kind: Child, JobID: p.ID}
		}
	}

	// 2. Singleflight
	if req.FlightKey != "" {
		var hit *Job
		for _, j := range s.sortedJobs() {
			if j.Req.FlightKey != req.FlightKey || (j.State != core.StateQueued && j.State != core.StateRunning) {
				continue
			}
			// 実行中を優先し、同じ状態なら古い ID
			if hit == nil || (j.State == core.StateRunning && hit.State != core.StateRunning) {
				hit = j
			}
		}
		if hit != nil {
			hit.Attached++
			return Outcome{Kind: Attached, JobID: hit.ID}
		}
	}

	// 3. 専有予算を超える要求は backpressure で拒否
	if !req.DeferCapacity && !req.Force && s.exclusiveBudgetMB > 0 && req.EstimateMB > s.exclusiveBudgetMB {
		return Outcome{
			Code:   CodeCapacity,
			Kind:   Rejected,
			Reason: overExclusiveReason(req.EstimateMB, s.exclusiveBudgetMB),
			NeedMB: req.EstimateMB - s.exclusiveBudgetMB,
		}
	}

	// Latest Wins の対象（待機中のみ。実行中は置換しない）
	var superseded []*Job
	if req.LatestKey != "" {
		for _, j := range s.sortedJobs() {
			if j.State == core.StateQueued && j.Req.LatestKey == req.LatestKey &&
				(req.FlightKey == "" || j.Req.FlightKey != req.FlightKey) {
				superseded = append(superseded, j)
			}
		}
	}

	// 4. キューの上限
	if s.cfg.MaxQueue > 0 {
		queued := 0
		for _, j := range s.jobs {
			if j.State == core.StateQueued {
				queued++
			}
		}
		if queued-len(superseded) >= s.cfg.MaxQueue {
			return Outcome{
				Code:   CodeQueueFull,
				Kind:   Rejected,
				Reason: fmt.Sprintf("キューが満杯です（queue full）: 待機中 %d 件 / 上限 %d 件", queued, s.cfg.MaxQueue),
			}
		}
	}

	// ジョブ ID: 呼び出し側の ID（daemon の記録と一致させる）、なければ採番する。
	id := req.ID
	if id != 0 {
		if _, dup := s.jobs[id]; dup {
			return Outcome{
				Code:   "duplicate_id",
				Kind:   Rejected,
				Reason: fmt.Sprintf("job %d はすでに登録されています（ID の重複）", id),
			}
		}
		if id > s.nextID {
			s.nextID = id // 以後の採番と衝突させない
		}
	} else {
		s.nextID++
		id = s.nextID
	}
	j := &Job{
		ID:         id,
		Req:        req,
		State:      core.StateQueued,
		EnqueuedAt: now,
		Attached:   1,
		WaitReason: "スケジュール待ち",
		WaitCode:   CodeQueued,
	}
	j.Heavy = s.isHeavy(req)
	j.NeedsExclusive = needsExclusive(req, s.budgetMB, s.exclusiveBudgetMB)

	// 5. Latest Wins
	var ids []int64
	for _, old := range superseded {
		old.State = core.StateSuperseded
		old.SupersededBy = j.ID
		old.WaitCode = ""
		old.FinishedAt = now
		old.WaitReason = fmt.Sprintf("新しい要求 job %d に置き換えられました", j.ID)
		old.NeedMB = 0
		if old.EnqueuedAt.Before(j.EnqueuedAt) {
			j.EnqueuedAt = old.EnqueuedAt // 待ち時間（aging・飢餓防止）を引き継ぐ
		}
		ids = append(ids, old.ID)
	}
	// 他の待機中ジョブと同じ基準時刻（引数で受け取った最新の時刻）で計算する。
	j.EffPriority = s.effPriority(j, s.lastNow)
	s.jobs[j.ID] = j
	return Outcome{Kind: Enqueued, JobID: j.ID, Superseded: ids}
}

// Finish は待機中または実行中のジョブを終了状態にし、資源を解放する。
// 終了状態でない state、未知のジョブ、終了済みのジョブには何もしない。
func (s *Scheduler) Finish(id int64, state core.JobState, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.observe(now)
	j, ok := s.jobs[id]
	if !ok || j.State.Terminal() || !state.Terminal() {
		return
	}
	j.State = state
	j.FinishedAt = now
	j.NeedMB = 0
	if state != core.StateRejected {
		j.WaitReason = ""
		j.WaitCode = ""
		j.NeedCPUs = 0
	}
}

// Cancel は待機中のジョブを取り消す。実行中のジョブは daemon が止めてから Finish を呼ぶ。
func (s *Scheduler) Cancel(id int64, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.observe(now)
	j, ok := s.jobs[id]
	if !ok || j.State != core.StateQueued {
		return false
	}
	j.State = core.StateCanceled
	j.FinishedAt = now
	j.WaitReason = ""
	j.WaitCode = ""
	j.NeedCPUs = 0
	j.NeedMB = 0
	return true
}

// Relax は待機中のジョブから重い検査を外し、軽い処理として扱う。待機中でなければ false。
func (s *Scheduler) Relax(id, estimateMB int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok || j.State != core.StateQueued {
		return false
	}
	j.Req.Kind = core.KindLightweight
	j.Req.EstimateMB = min(j.Req.EstimateMB, estimateMB)
	j.Req.Heavy = false
	j.Req.FlightKey = "" // 検査を省略しない同じ要求を相乗りさせない
	var locks []string
	for _, l := range j.Req.Locks {
		if !strings.HasPrefix(l, "heavy:") {
			locks = append(locks, l)
		}
	}
	j.Req.Locks = locks
	j.Heavy = s.isHeavy(j.Req)
	j.NeedsExclusive = needsExclusive(j.Req, s.budgetMB, s.exclusiveBudgetMB)
	return true
}

// Attach は待機中・実行中のジョブの待機者数（Attached）を 1 増やす。
func (s *Scheduler) Attach(id int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok || j.State.Terminal() {
		return false
	}
	j.Attached++
	return true
}

// Detach は待機者数を 1 減らし（0 未満にはしない）、残りの数を返す。未知のジョブなら -1。
// 0 になったら daemon は猶予の後に取り消してよい。
func (s *Scheduler) Detach(id int64) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok {
		return -1
	}
	if j.Attached > 0 {
		j.Attached--
	}
	return j.Attached
}

// SetPreviewPinned propagates changes made after submission to the scheduler.
func (s *Scheduler) SetPreviewPinned(id int64, pinned bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j := s.jobs[id]; j != nil && j.Req.Kind == core.KindPreview && j.Req.LongLived && !j.Req.ManagedServer {
		j.Req.Pinned = pinned
	}
}

// UpdateMeasured は実行中ジョブの実測メモリ（MB）を更新する。
func (s *Scheduler) UpdateMeasured(id int64, mb int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok || j.State != core.StateRunning || mb < 0 {
		return
	}
	j.MeasuredMB = mb
	if mb > j.PeakMB {
		j.PeakMB = mb
	}
}

// UpdateCPU records only whole cores already reflected in host utilization.
// Rounding down avoids returning an unobserved reservation to the pool.
func (s *Scheduler) UpdateCPU(id int64, cpus int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j := s.jobs[id]; j != nil && j.State == core.StateRunning && cpus >= 0 {
		j.MeasuredCPUs = cpus
	}
}

// Forget removes only a terminal record. IDs are never recycled.
func (s *Scheduler) Forget(id int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j := s.jobs[id]; j != nil && j.State.Terminal() {
		delete(s.jobs, id)
		return true
	}
	return false
}

// Get はジョブの複製を返す。
func (s *Scheduler) Get(id int64) (Job, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok {
		return Job{}, false
	}
	return cloneJob(j), true
}

// Jobs は待機中（実効優先度の降順）に続けて実行中（開始順）のジョブを返す。終了したジョブは含まない。
func (s *Scheduler) Jobs() []Job {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append(s.queuedLocked(), s.runningLocked()...)
}

// Running は実行中のジョブを開始順に返す。
func (s *Scheduler) Running() []Job {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runningLocked()
}

// Queued は待機中のジョブを実効優先度の降順（同点は古い順、ID 順）に返す。
// 実効優先度は、これまでに引数で受け取った最新の時刻（Submit / Finish / Cancel の now、Schedule の Resources.Now）での値。
func (s *Scheduler) Queued() []Job {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.queuedLocked()
}

// Prune は before より前に終了したジョブの記録を削除し、削除した件数を返す（長時間動く daemon 用）。
func (s *Scheduler) Prune(before time.Time) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for id, j := range s.jobs {
		if j.State.Terminal() && j.FinishedAt.Before(before) {
			delete(s.jobs, id)
			n++
		}
	}
	return n
}

func (s *Scheduler) queuedLocked() []Job {
	var q []*Job
	for _, j := range s.jobs {
		if j.State == core.StateQueued {
			q = append(q, j)
		}
	}
	sortByPriority(q, func(j *Job) float64 { return j.EffPriority })
	if s.liveOrder {
		s.oldestFirst(q, s.lastNow)
	}
	out := make([]Job, 0, len(q))
	for _, j := range q {
		out = append(out, cloneJob(j))
	}
	return out
}

func (s *Scheduler) runningLocked() []Job {
	r := s.runningJobs()
	out := make([]Job, 0, len(r))
	for _, j := range r {
		out = append(out, cloneJob(j))
	}
	return out
}

// runningJobs は実行中のジョブを開始順（同時刻は ID 順）に返す。
func (s *Scheduler) runningJobs() []*Job {
	var r []*Job
	for _, j := range s.jobs {
		if j.State == core.StateRunning {
			r = append(r, j)
		}
	}
	sort.Slice(r, func(a, b int) bool {
		if !r[a].StartedAt.Equal(r[b].StartedAt) {
			return r[a].StartedAt.Before(r[b].StartedAt)
		}
		return r[a].ID < r[b].ID
	})
	return r
}

// sortedJobs は全ジョブを ID 順に返す（map の走査順に依存しないため）。
func (s *Scheduler) sortedJobs() []*Job {
	out := make([]*Job, 0, len(s.jobs))
	for _, j := range s.jobs {
		out = append(out, j)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out
}

// sortByPriority は実効優先度の降順、同点は EnqueuedAt の古い順、さらに ID の小さい順に並べる。
func sortByPriority(q []*Job, prio func(*Job) float64) {
	sort.SliceStable(q, func(a, b int) bool {
		pa, pb := prio(q[a]), prio(q[b])
		if pa != pb {
			return pa > pb
		}
		if !q[a].EnqueuedAt.Equal(q[b].EnqueuedAt) {
			return q[a].EnqueuedAt.Before(q[b].EnqueuedAt)
		}
		return q[a].ID < q[b].ID
	})
}

// observe は引数で受け取った最新の時刻を記録する（Resources.Now が空のときの代わりに使う）。
// 時刻が進んだら待機中ジョブの実効優先度（aging）を更新し、Queued / Jobs / Get の並びと値を
// 実際のスケジュール順と一致させる。
func (s *Scheduler) observe(now time.Time) {
	if !now.After(s.lastNow) {
		return
	}
	s.lastNow = now
	for _, j := range s.jobs {
		if j.State == core.StateQueued {
			j.EffPriority = s.effPriority(j, now)
		}
	}
}

// needsExclusive は専有モードで実行する必要があるか。明示の要求、通常予算の超過、
// または（Force で受け付けた）専有予算の超過。通常予算が未知でも Force の巨大なジョブは専有モードにする。
func needsExclusive(r Request, budgetMB, exclusiveBudgetMB int64) bool {
	est := max(r.EstimateMB, 0)
	return r.Exclusive ||
		(budgetMB > 0 && est > budgetMB) ||
		(exclusiveBudgetMB > 0 && est > exclusiveBudgetMB)
}

// isHeavy は重い処理として数えるか。LongLived は Heavy を明示した場合だけ数える。
func (s *Scheduler) isHeavy(r Request) bool {
	if r.Heavy {
		return true
	}
	if r.LongLived {
		return false
	}
	if s.cfg.HeavyThresholdMB > 0 && r.EstimateMB >= s.cfg.HeavyThresholdMB {
		return true
	}
	return heavyKinds[r.Kind]
}

// basePriority は Request.Priority（0 なら種別の既定値）。
func basePriority(r Request) int {
	if r.Priority != 0 {
		return r.Priority
	}
	return core.DefaultPriority(r.Kind)
}

// effPriority = 基本優先度 + AgingStep × floor(待ち時間 / AgingInterval)。
func (s *Scheduler) effPriority(j *Job, now time.Time) float64 {
	if j.Req.Verification && now.Sub(j.EnqueuedAt) >= 120*time.Second {
		return 1e6 + now.Sub(j.EnqueuedAt).Seconds()
	}
	p := float64(basePriority(j.Req))
	if s.cfg.AgingInterval > 0 && s.cfg.AgingStep != 0 {
		if wait := now.Sub(j.EnqueuedAt); wait > 0 {
			p += s.cfg.AgingStep * float64(wait/s.cfg.AgingInterval)
		}
	}
	return p
}

func cloneRequest(r Request) Request {
	r.Tags = slices.Clone(r.Tags)
	r.Locks = slices.Clone(r.Locks)
	return r
}

func cloneJob(j *Job) Job {
	c := *j
	c.Req = cloneRequest(j.Req)
	return c
}

func overExclusiveReason(need, budget int64) string {
	return fmt.Sprintf("専有予算を超えています: 必要 %d MiB / 専有予算 %d MiB。見積もりと予備の設定を確認してください", need, budget)
}
