package scheduler

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
)

// category は待機の原因の種類。予約（追い越し禁止）の範囲を決めるのに使う。
type category int

const (
	catNone             category = iota
	catReject                    // 専有予算超過など、待っても実行できない（拒否）
	catExclusiveRunning          // 他のジョブが専有モードで実行中
	catPressure                  // メモリプレッシャー CRITICAL
	catExclusive                 // 専有モードの条件（他の管理対象の停止）待ち
	catExclusiveBudget           // 専有予算不足（pin された常駐が残っている）
	catHeavy                     // 重い処理の同時実行数
	catKind                      // 種別ごとの同時実行数
	catConflict                  // 排他規則
	catLock                      // ロック
	catMemory                    // 通常予算
	catHeadroom                  // WARNING 時の動的な空きの見込み
	catReserved                  // 上位のジョブの予約（飢餓防止・専有モード）
	catCPU
	catUnavailable
)

// block は 1 つのジョブが開始できない理由。
type block struct {
	cat     category
	code    string
	needCPU int
	reason  string
	needMB  int64
	reclaim []string
	// reservable は待てば解消しうる原因か。常駐（LongLived）だけが原因のときは false にし、
	// 飢餓防止の予約で他のジョブ全体を無期限に止めないようにする。
	reservable bool
}

// entry は資源を使っている（または今回の計画で開始する）ジョブ。親の資源で動く子ジョブは含めない。
type entry struct {
	job       *Job
	tags      []string
	locks     []string
	heavy     bool
	longLived bool
	pinned    bool
	exclusive bool
	memMB     int64 // max(ReservedMB, MeasuredMB)
	pendingMB int64 // max(0, ReservedMB - MeasuredMB): まだ UsedMB に現れていない予約分
}

// reservation は開始できない上位ジョブによる追い越し禁止。
type reservation struct {
	job       *Job
	cat       category
	starving  bool
	exclusive bool
}

// planResult は 1 回の計画の結果（状態は変更しない）。
type planResult struct {
	now         time.Time
	start       []int64
	exclusive   map[int64]bool // 開始・待機するジョブが専有モードを必要とするか
	underParent map[int64]bool
	waiting     map[int64]block
	rejected    []int64
	rejectWhy   map[int64]string
	rejectBlock map[int64]block
	effPrio     map[int64]float64
	reclaim     map[string]bool
	preempt     []int64
}

type planner struct {
	s       *Scheduler
	res     Resources
	budget  int64
	excl    int64
	entries []entry
}

// oldestFirst promotes overdue work without reordering younger requests.
func (s *Scheduler) oldestFirst(queued []*Job, now time.Time) {
	// With live budgets, prevent an unbounded stream of high-priority
	// arrivals from jumping ahead of older, already-starved requests.
	if s.cfg.StarvationAfter > 0 {
		sort.SliceStable(queued, func(i, k int) bool {
			a, b := queued[i], queued[k]
			old := now.Sub(a.EnqueuedAt) >= s.cfg.StarvationAfter
			other := now.Sub(b.EnqueuedAt) >= s.cfg.StarvationAfter
			if old != other {
				return old
			}
			if !old {
				return false
			}
			return a.EnqueuedAt.Before(b.EnqueuedAt) || a.EnqueuedAt.Equal(b.EnqueuedAt) && a.ID < b.ID
		})
	}
}

// plan は現在の状態と資源状況から開始するジョブを決める。s.mu を保持して呼ぶ。状態は変更しない。
func (s *Scheduler) plan(res Resources) *planResult {
	now := res.Now
	if now.IsZero() {
		now = s.lastNow
	}
	p := &planner{s: s, res: res, budget: res.BudgetMB, excl: res.ExclusiveBudgetMB}
	if l := res.Limits; l != nil {
		p.budget, p.excl = l.NormalMiB, l.ExclusiveMiB
	}
	if res.Limits == nil && p.budget <= 0 {
		p.budget = s.budgetMB
	}
	if res.Limits == nil && p.excl <= 0 {
		p.excl = s.exclusiveBudgetMB
	}
	r := &planResult{
		now:         now,
		exclusive:   map[int64]bool{},
		underParent: map[int64]bool{},
		waiting:     map[int64]block{},
		rejectWhy:   map[int64]string{},
		rejectBlock: map[int64]block{},
		effPrio:     map[int64]float64{},
		reclaim:     map[string]bool{},
	}

	running := s.runningJobs()
	runningSet := map[int64]bool{}
	for _, j := range running {
		runningSet[j.ID] = true
		if j.UnderParent {
			continue
		}
		p.entries = append(p.entries, entry{
			job:       j,
			tags:      jobTags(j),
			locks:     dedupe(j.Req.Locks),
			heavy:     j.Heavy,
			longLived: j.Req.LongLived,
			pinned:    j.Req.Pinned,
			exclusive: j.Exclusive,
			memMB:     max(j.ReservedMB, j.MeasuredMB),
			pendingMB: max(0, j.ReservedMB-j.MeasuredMB),
		})
	}

	// CRITICAL: pin されていない常駐は安全に止めてよい。アイドルの資源も回収を求める。
	if res.Pressure == core.PressureCritical || res.VerificationState == "critical" {
		for _, j := range running {
			if (j.Req.LongLived && !j.Req.Pinned && res.Pressure == core.PressureCritical) || (j.Req.Verification && res.VerificationState == "critical") || (j.Req.ManagedServer && !j.Req.Pinned && res.VerificationState == "critical") {
				r.preempt = append(r.preempt, j.ID)
			}
		}
		r.reclaim[ReclaimBrowserIdle] = true
		r.reclaim[ReclaimPreviewIdle] = true
	}

	var queued []*Job
	for _, j := range s.jobs {
		if j.State == core.StateQueued {
			queued = append(queued, j)
			r.effPrio[j.ID] = s.effPriority(j, now)
		}
	}
	sortByPriority(queued, func(j *Job) float64 { return r.effPrio[j.ID] })
	if res.Limits != nil {
		s.oldestFirst(queued, now)
	}

	var reservations []reservation
	for _, j := range queued {
		// 親が実行中（今回開始するものを含む）の子は、親の資源でそのまま開始する。
		if j.Req.ParentJob != 0 && runningSet[j.Req.ParentJob] {
			r.start = append(r.start, j.ID)
			r.underParent[j.ID] = true
			runningSet[j.ID] = true
			continue
		}
		needExcl := needsExclusive(j.Req, p.budget, p.excl)
		if res.Limits != nil && j.Req.EstimateMB > p.budget {
			needExcl = true
		}
		r.exclusive[j.ID] = needExcl

		ok, b := p.admit(j, needExcl)
		if ok {
			for _, rv := range reservations {
				if p.competes(j, rv) {
					ok, b = false, reservedBlock(rv)
					break
				}
			}
		}
		if ok {
			r.start = append(r.start, j.ID)
			runningSet[j.ID] = true
			p.add(j, needExcl)
			continue
		}
		if b.cat == catReject || j.Req.NoQueue {
			why := b.reason
			if b.cat != catReject {
				why = "すぐに開始できないため拒否しました（no-queue）: " + b.reason
			}
			r.rejected = append(r.rejected, j.ID)
			r.rejectWhy[j.ID] = why
			r.rejectBlock[j.ID] = b
			continue
		}
		r.waiting[j.ID] = b
		for _, k := range b.reclaim {
			r.reclaim[k] = true
		}
		starving := s.cfg.StarvationAfter > 0 && now.Sub(j.EnqueuedAt) >= s.cfg.StarvationAfter
		if (starving || needExcl) && b.reservable {
			switch b.cat {
			case catPressure, catReserved, catExclusiveRunning, catReject:
				// CRITICAL の間は小さいジョブを止めない。他の原因は予約しない。
			default:
				reservations = append(reservations, reservation{job: j, cat: b.cat, starving: starving, exclusive: needExcl})
			}
		}
	}

	// WARNING: 待っているジョブがあればアイドルの資源の回収を求める。
	if (res.Pressure == core.PressureWarning || res.VerificationState == "warning") && len(r.waiting) > 0 {
		r.reclaim[ReclaimBrowserIdle] = true
		r.reclaim[ReclaimPreviewIdle] = true
	}
	return r
}

// add は今回の計画で開始するジョブを資源の計上に加える。
func (p *planner) add(j *Job, exclusive bool) {
	est := max(j.Req.EstimateMB, 0)
	p.entries = append(p.entries, entry{
		job:       j,
		tags:      jobTags(j),
		locks:     dedupe(j.Req.Locks),
		heavy:     j.Heavy,
		longLived: j.Req.LongLived,
		pinned:    j.Req.Pinned,
		exclusive: exclusive,
		memMB:     est,
		pendingMB: est,
	})
}

// admit はジョブ j が今の（計画中の）資源状況で開始できるかを判定する。
// 理由の優先順は、待っても解消しないもの・全体に効くものから順に並べている。
func (p *planner) admit(j *Job, needExcl bool) (bool, block) {
	est := max(j.Req.EstimateMB, 0)
	tags := jobTags(j)
	res := p.res

	if b := p.impossible(j); b.cat != catNone {
		return false, b
	}

	if j.Req.ManagedServer {
		if res.VerificationState != "normal" || res.Pressure != core.PressureNormal {
			return false, block{cat: catPressure, reason: "開発サーバーを保留中（メモリ " + res.VerificationState + "）"}
		}
		// Only count actually available memory. Do not spend an idle
		// browser's reservation until its termination has been observed.
		head, known := p.headroom()
		head -= res.ReclaimableMB
		if !known || head < est {
			return false, block{cat: catHeadroom, reason: fmt.Sprintf("開発サーバーの予算不足（必要 %d MiB / 予備と未消費予約を除く残り %d MiB）", est, max(0, head)), needMB: est - max(0, head), reclaim: []string{ReclaimBrowserIdle, ReclaimPreviewIdle}}
		}
	}
	if j.Req.Verification {
		if res.VerificationState != "normal" {
			return false, block{cat: catPressure, reason: "定型検証を保留中（メモリ " + res.VerificationState + "）"}
		}
		if res.VerificationHold != "" {
			return false, block{cat: catConflict, reason: res.VerificationHold}
		}
		head := res.VerificationMB - res.EmergencyReserveMB
		for _, e := range p.entries {
			head -= e.pendingMB
		}
		if head < est {
			return false, block{cat: catHeadroom, reason: fmt.Sprintf("検証用の予算不足（必要 %d MiB / 予備と未消費予約を除く残り %d MiB）", est, max(head, 0)), needMB: est - max(head, 0)}
		}
	}

	// 他のジョブが専有モードで実行中
	if res.ExternalExclusive {
		return false, block{cat: catExclusiveRunning, reason: "専有モードの外部貸し出しが実行中です"}
	}
	for _, e := range p.entries {
		if e.exclusive {
			return false, block{
				cat:    catExclusiveRunning,
				reason: fmt.Sprintf("専有モードの job %d（%s）が実行中です", e.job.ID, e.job.Req.Kind),
			}
		}
	}

	// 専有予算を超える（Submit 後に予算が下がった場合など）
	if !j.Req.Force && p.excl > 0 && est > p.excl {
		return false, block{cat: catReject, reason: overExclusiveReason(est, p.excl), needMB: est - p.excl}
	}

	// メモリプレッシャー CRITICAL
	if res.Pressure == core.PressureCritical {
		var what string
		switch {
		case j.Heavy:
			what = "重い処理"
		case est >= LargeJobMB:
			what = fmt.Sprintf("推定 %dMB", est)
		case usesBrowser(j, tags):
			what = "ブラウザを使う処理"
		case j.Req.LongLived && !j.Req.Pinned:
			what = "pin されていない常駐（開始してもすぐ中断対象になる）"
		}
		if what != "" {
			return false, block{
				cat:        catPressure,
				reason:     fmt.Sprintf("メモリプレッシャー CRITICAL のため重い処理を停止中（%s）", what),
				reservable: true,
			}
		}
	}

	// 専有モード: 他の管理対象（pin された常駐以外）が止まるまで待つ
	if needExcl {
		if res.ExternalReservedMB > 0 || res.ExternalCPUs > 0 {
			return false, block{cat: catExclusive, reason: "専有モード待ち: 実行中の外部貸し出しが返却されるまで待ちます"}
		}
		var others []entry
		unpinnedLL := false
		for _, e := range p.entries {
			if e.longLived && e.pinned {
				continue
			}
			others = append(others, e)
			if e.longLived {
				unpinnedLL = true
			}
		}
		if len(others) > 0 {
			b := block{
				cat:        catExclusive,
				reason:     "専有モード待ち: 他の管理対象の停止を待っています（実行中: " + listEntries(others, false) + "）",
				reservable: true,
			}
			if unpinnedLL || res.ReclaimableMB > 0 {
				b.reclaim = []string{ReclaimExclusive}
			}
			return false, b
		}
	}

	// 重い処理の同時実行数
	if j.Heavy && p.s.cfg.HeavyConcurrency > 0 {
		var holders []entry
		limit := p.s.cfg.HeavyConcurrency
		if j.Req.Verification {
			limit = 1
		}
		for _, e := range p.entries {
			if e.heavy {
				holders = append(holders, e)
				if e.job.Req.Verification {
					limit = 1
				}
			}
		}
		if res.ExternalHeavy > 0 && len(holders)+res.ExternalHeavy >= limit {
			reason := fmt.Sprintf("重い処理の同時実行数が上限（%d、外部貸し出し %d）です", limit, res.ExternalHeavy)
			if why := res.ExternalKinds[string(core.KindBrowser)]; why != "" {
				reason += "（" + why + "）"
			}
			return false, block{cat: catHeavy, reason: reason}
		}
		if len(holders) >= limit {
			return false, block{
				cat: catHeavy,
				reason: fmt.Sprintf("重い処理の同時実行数が上限（%d）です（実行中: %s）",
					limit, listEntries(holders, false)),
				reservable: !allLongLived(holders),
			}
		}
	}

	// 種別ごとの同時実行数
	if limit := p.s.cfg.KindConcurrency[j.Req.Kind]; limit > 0 {
		var holders []entry
		for _, e := range p.entries {
			if sameKindPool(e.job.Req, j.Req) {
				holders = append(holders, e)
			}
		}
		if len(holders) >= limit {
			return false, block{
				cat: catKind,
				reason: fmt.Sprintf("種別 %s の同時実行数が上限（%d）です（実行中: %s）",
					j.Req.Kind, limit, listEntries(holders, false)),
				reservable: !allLongLived(holders),
			}
		}
	}

	// 排他規則
	for _, e := range p.entries {
		if pair, ok := p.s.conflictPair(tags, e.tags); ok {
			b := block{
				cat:        catConflict,
				reason:     fmt.Sprintf("排他: %s と %s は同時に実行しない（job %d）", pair[0], pair[1], e.job.ID),
				reservable: !e.longLived,
			}
			if e.longLived && !e.pinned {
				b.reclaim = []string{idleReclaimFor(e)}
			}
			return false, b
		}
	}
	// ジョブ以外で実行中のもの（MCP セッションのブラウザ検証など）との排他
	if len(res.ExternalKinds) > 0 {
		keys := make([]string, 0, len(res.ExternalKinds))
		for k := range res.ExternalKinds {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if pair, ok := p.s.conflictPair(tags, []string{k}); ok {
				return false, block{
					cat:    catConflict,
					reason: fmt.Sprintf("排他: %s と %s は同時に実行しない（%s）", pair[0], pair[1], res.ExternalKinds[k]),
				}
			}
		}
	}

	// ロック（全か無か: 1 つでも空いていなければ何も確保しない）
	if locks := dedupe(j.Req.Locks); len(locks) > 0 {
		var msgs []string
		var reclaim []string
		reservable := true
		for _, k := range locks {
			if why, ok := res.ExternalHolds[k]; ok {
				msgs = append(msgs, fmt.Sprintf("%s（外部: %s）", k, why))
				continue
			}
			capacity := p.s.lockCapacity(k)
			var holders []entry
			for _, e := range p.entries {
				if contains(e.locks, k) {
					holders = append(holders, e)
				}
			}
			if len(holders) < capacity {
				continue
			}
			msgs = append(msgs, fmt.Sprintf("%s（%s）", k, listEntries(holders, true)))
			if allLongLived(holders) {
				reservable = false
			}
			for _, e := range holders {
				if e.longLived && !e.pinned {
					reclaim = append(reclaim, idleReclaimFor(e))
				}
			}
			if strings.HasPrefix(k, "browser") && res.ReclaimableMB > 0 {
				reclaim = append(reclaim, ReclaimBrowserIdle)
			}
		}
		if len(msgs) > 0 {
			return false, block{
				cat:        catLock,
				reason:     "ロック待ち: " + strings.Join(msgs, "、"),
				reclaim:    reclaim,
				reservable: reservable,
			}
		}
	}

	if b := p.liveLimits(j, needExcl); b.cat != catNone {
		return false, b
	}

	// メモリ予算
	if needExcl {
		// ここに来た時点で残っているのは pin された常駐だけ。
		if !j.Req.Force && p.excl > 0 {
			var pinned int64
			for _, e := range p.entries {
				pinned += e.memMB
			}
			if avail := p.excl - pinned; est > avail {
				return false, block{
					cat: catExclusiveBudget,
					reason: fmt.Sprintf("専有予算不足: 必要 %dMB / 空き %dMB（専有予算 %dMB、pin された常駐: %s）",
						est, max(avail, 0), p.excl, listEntries(p.entries, true)),
					needMB: est - max(avail, 0),
				}
			}
		}
	} else if p.budget > 0 {
		var used, longLivedMB int64
		for _, e := range p.entries {
			used += e.memMB
			if e.longLived {
				longLivedMB += e.memMB
			}
		}
		if used+est > p.budget {
			free := max(p.budget-used, 0)
			running := "実行中のジョブなし"
			if len(p.entries) > 0 {
				running = "実行中: " + listEntries(byMemDesc(p.entries), true)
			}
			b := block{
				cat:    catMemory,
				reason: fmt.Sprintf("メモリ予算不足: 必要 %dMB / 空き %dMB（%s）", est, free, running),
				needMB: est - free,
				// 常駐が残ったままでは収まらないなら、予約で全体を止めない
				reservable: est <= p.budget-longLivedMB,
			}
			if res.ReclaimableMB > 0 {
				b.reclaim = []string{ReclaimBrowserIdle, ReclaimPreviewIdle}
			}
			return false, b
		}
	}

	// メモリプレッシャー WARNING: 重い処理は動的な空きの見込みを確認する。
	// ただし他の管理対象（常駐以外）が何も動いていなければ 1 つは開始する（前進を保証し、積み上がりを防ぐ）。
	if res.Limits == nil && res.Pressure == core.PressureWarning && j.Heavy {
		othersRunning := false
		for _, e := range p.entries {
			if !e.longLived {
				othersRunning = true
				break
			}
		}
		if othersRunning {
			head, known := p.headroom()
			if !known || head < est {
				b := block{
					cat:        catHeadroom,
					reservable: true,
					reclaim:    []string{ReclaimBrowserIdle, ReclaimPreviewIdle},
				}
				if known {
					b.reason = fmt.Sprintf("メモリプレッシャー WARNING: 空きの見込み %dMB / 必要 %dMB（他の管理対象が実行中のため重い処理を待機）", head, est)
					b.needMB = est - max(head, 0)
				} else {
					b.reason = "メモリプレッシャー WARNING: 物理メモリ量が不明なため、他の管理対象の終了を待って重い処理を開始します"
				}
				return false, b
			}
		}
	}
	return true, block{}
}

// headroom は動的な空きの見込み。
// = PhysicalMB - EmergencyReserveMB - UsedMB - Σ(実行中: max(0, ReservedMB - MeasuredMB)) + ReclaimableMB
// 実測分はすでに UsedMB に含まれるので、予約のうちまだ現れていない分だけを差し引く（二重計上しない）。
func (p *planner) headroom() (int64, bool) {
	if p.res.PhysicalMB <= 0 {
		return 0, false
	}
	var pending int64
	for _, e := range p.entries {
		pending += e.pendingMB
	}
	return p.res.PhysicalMB - p.res.EmergencyReserveMB - p.res.UsedMB - pending + p.res.ReclaimableMB, true
}

// competes は下位のジョブ j を開始すると予約中のジョブ rv の開始が遅れるか。
// メモリ・専有モードが原因なら全ジョブが競合する。重い処理・種別・ロック・排他が原因なら、
// 同じ資源を使うジョブだけが競合する（無関係な軽いジョブまで止めない）。親を持つジョブは止めない。
// 専有モードの rv は、どんな原因で待っていても全ジョブが競合する（他のジョブが 1 つでも動けば
// 専有モードの条件を満たせなくなり、開始が遅れるため。例: 外部が保持するロックの解放待ち）。
func (p *planner) competes(j *Job, rv reservation) bool {
	if j.Req.ParentJob != 0 {
		return false
	}
	if rv.exclusive {
		return true
	}
	switch rv.cat {
	case catHeavy:
		return j.Heavy
	case catKind:
		return sameKindPool(j.Req, rv.job.Req)
	case catConflict, catLock:
		for _, k := range dedupe(j.Req.Locks) {
			if contains(rv.job.Req.Locks, k) {
				return true
			}
		}
		_, conflict := p.s.conflictPair(jobTags(j), jobTags(rv.job))
		return conflict
	}
	return true
}

func sameKindPool(a, b Request) bool {
	return a.Kind == b.Kind
}

func reservedBlock(rv reservation) block {
	reason := fmt.Sprintf("優先度の高い job %d の実行を待っています（飢餓防止）", rv.job.ID)
	if rv.exclusive && !rv.starving {
		reason = fmt.Sprintf("専有モードの job %d の開始を待っています（追い越し禁止）", rv.job.ID)
	}
	return block{cat: catReserved, reason: reason}
}

// conflictPair は a と b のタグの間に排他規則があればその組を返す。
func (s *Scheduler) conflictPair(a, b []string) ([2]string, bool) {
	for _, x := range a {
		m := s.conflicts[x]
		if m == nil {
			continue
		}
		for _, y := range b {
			if pair, ok := m[y]; ok {
				return pair, true
			}
		}
	}
	return [2]string{}, false
}

// lockCapacity はロックの容量。完全一致、なければ最長の接頭辞一致、なければ 1。1 未満の設定は 1 とみなす。
func (s *Scheduler) lockCapacity(key string) int {
	if c, ok := s.cfg.LockCapacity[key]; ok {
		return max(c, 1)
	}
	best, capacity := -1, 1
	for k, c := range s.cfg.LockCapacity {
		if strings.HasPrefix(key, k) && len(k) > best {
			best, capacity = len(k), c
		}
	}
	return max(capacity, 1)
}

// Schedule は待機中のジョブのうち今すぐ開始するものを決め、running にする。
// 残りの待機中ジョブの WaitReason / NeedMB / EffPriority / NeedsExclusive を更新する。
func (s *Scheduler) Schedule(res Resources) Decision {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !res.Now.IsZero() {
		s.observe(res.Now)
	}
	if res.BudgetMB > 0 {
		s.budgetMB = res.BudgetMB
	}
	if res.ExclusiveBudgetMB > 0 {
		s.exclusiveBudgetMB = res.ExclusiveBudgetMB
	}
	if res.Limits != nil {
		s.budgetMB, s.exclusiveBudgetMB = res.Limits.NormalMiB, res.Limits.ExclusiveMiB
	}
	s.liveOrder = res.Limits != nil
	r := s.plan(res)
	now := r.now

	for id, prio := range r.effPrio {
		s.jobs[id].EffPriority = prio
	}
	for _, id := range r.start {
		j := s.jobs[id]
		j.State = core.StateRunning
		j.StartedAt = now
		j.WaitReason = ""
		j.WaitCode = ""
		j.NeedCPUs = 0
		j.NeedMB = 0
		j.MeasuredMB = 0
		if r.underParent[id] {
			j.UnderParent = true
			j.ReservedMB = 0
			j.Exclusive = false
		} else {
			j.ReservedMB = max(j.Req.EstimateMB, 0)
			j.Exclusive = r.exclusive[id]
			j.NeedsExclusive = r.exclusive[id]
		}
	}
	for _, id := range r.rejected {
		j := s.jobs[id]
		j.State = core.StateRejected
		j.FinishedAt = now
		j.WaitReason = r.rejectWhy[id]
		b := r.rejectBlock[id]
		j.WaitCode, j.NeedMB, j.NeedCPUs = b.reasonCode(), b.needMB, b.needCPU
	}
	for id, b := range r.waiting {
		j := s.jobs[id]
		j.WaitReason = b.reason
		j.WaitCode, j.NeedCPUs = b.reasonCode(), b.needCPU
		j.NeedMB = b.needMB
		j.NeedsExclusive = r.exclusive[id]
	}

	d := Decision{Start: r.start, Preempt: r.preempt, Rejected: r.rejected}
	for _, k := range []string{ReclaimBrowserIdle, ReclaimPreviewIdle, ReclaimExclusive} {
		if r.reclaim[k] {
			d.Reclaim = append(d.Reclaim, k)
		}
	}
	return d
}

// Explain は待機中のジョブが実行されていない理由を返す（状態は変更しない）。
func (s *Scheduler) Explain(id int64, res Resources) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok {
		return fmt.Sprintf("job %d は見つかりません", id)
	}
	switch j.State {
	case core.StateRunning:
		if j.UnderParent {
			return fmt.Sprintf("job %d は親 job %d の資源で実行中です", id, j.Req.ParentJob)
		}
		if j.Exclusive {
			return fmt.Sprintf("job %d は専有モードで実行中です", id)
		}
		return fmt.Sprintf("job %d は実行中です", id)
	case core.StateQueued:
	case core.StateSuperseded:
		return fmt.Sprintf("job %d は新しい要求 job %d に置き換えられました", id, j.SupersededBy)
	default:
		if j.WaitReason != "" {
			return fmt.Sprintf("job %d は終了しています（%s）: %s", id, j.State, j.WaitReason)
		}
		return fmt.Sprintf("job %d は終了しています（%s）", id, j.State)
	}
	r := s.plan(res)
	if contains64(r.start, id) {
		return fmt.Sprintf("job %d は次のスケジュールで開始できます", id)
	}
	if why, ok := r.rejectWhy[id]; ok {
		return why
	}
	if b, ok := r.waiting[id]; ok {
		return b.reason
	}
	return j.WaitReason
}

// jobTags includes the CLI kind only for requests that use implicit tags.
func jobTags(j *Job) []string {
	if j.Req.ExplicitTags {
		return dedupe(j.Req.Tags)
	}
	out := []string{string(j.Req.Kind)}
	for _, t := range j.Req.Tags {
		if t != "" && !contains(out, t) {
			out = append(out, t)
		}
	}
	return out
}

func usesBrowser(j *Job, tags []string) bool {
	return j.Req.Kind.UsesBrowser() || contains(tags, "browser")
}

// idleReclaimFor は常駐ジョブを止めてもらうための回収の種類。
func idleReclaimFor(e entry) string {
	if e.job.Req.Kind == core.KindBrowser || contains(e.tags, "browser") {
		return ReclaimBrowserIdle
	}
	return ReclaimPreviewIdle
}

func allLongLived(es []entry) bool {
	for _, e := range es {
		if !e.longLived {
			return false
		}
	}
	return len(es) > 0
}

// listEntries は「job 12 typecheck-full 8000MB」の形で最大 3 件を並べる。
func listEntries(es []entry, withMem bool) string {
	const maxShown = 3
	var parts []string
	for i, e := range es {
		if i == maxShown {
			parts = append(parts, fmt.Sprintf("ほか %d 件", len(es)-maxShown))
			break
		}
		s := fmt.Sprintf("job %d %s", e.job.ID, e.job.Req.Kind)
		if withMem {
			s += fmt.Sprintf(" %dMB", e.memMB)
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, ", ")
}

// byMemDesc はメモリの多い順に並べた複製を返す。
func byMemDesc(es []entry) []entry {
	out := append([]entry(nil), es...)
	sort.SliceStable(out, func(a, b int) bool { return out[a].memMB > out[b].memMB })
	return out
}

func dedupe(xs []string) []string {
	var out []string
	for _, x := range xs {
		if x != "" && !contains(out, x) {
			out = append(out, x)
		}
	}
	return out
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func contains64(xs []int64, x int64) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}
