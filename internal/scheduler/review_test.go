package scheduler

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
)

// TestRequestIDUsedAsJobID は呼び出し側（daemon）が割り当てた ID をそのままジョブ ID に使い、
// Outcome・Decision・Superseded の ID が daemon の記録と一致することを確かめる。
func TestRequestIDUsedAsJobID(t *testing.T) {
	s := New(testConfig())
	withID := func(id int64) opt { return func(r *Request) { r.ID = id } }

	out := s.Submit(mk(core.KindLint, 100, withID(101), flight("f1"), latest("k")), at(0))
	if out.Kind != Enqueued || out.JobID != 101 {
		t.Fatalf("out = %+v, want enqueued job 101", out)
	}
	if j := get(t, s, 101); j.ID != 101 || j.Req.ID != 101 {
		t.Fatalf("job = %+v", j)
	}
	// 相乗りは呼び出し側の ID のジョブを返す
	if out := s.Submit(mk(core.KindLint, 100, withID(102), flight("f1")), at(0)); out.Kind != Attached || out.JobID != 101 {
		t.Fatalf("相乗り: %+v", out)
	}
	// Latest Wins の置換も呼び出し側の ID で返す
	out = s.Submit(mk(core.KindLint, 100, withID(103), flight("f2"), latest("k")), at(0))
	if out.Kind != Enqueued || out.JobID != 103 || !sameIDs(out.Superseded, []int64{101}) {
		t.Fatalf("置換: %+v", out)
	}
	if got := get(t, s, 101).SupersededBy; got != 103 {
		t.Fatalf("SupersededBy = %d, want 103", got)
	}
	// ID の重複は拒否し、置換などの副作用も起こさない
	out = s.Submit(mk(core.KindLint, 100, withID(103), flight("f3"), latest("k")), at(0))
	if out.Kind != Rejected || out.JobID != 0 || !strings.Contains(out.Reason, "重複") {
		t.Fatalf("重複: %+v", out)
	}
	wantState(t, s, 103, core.StateQueued)
	// ID 0 は採番し、呼び出し側の ID と衝突しない
	auto := submit(t, s, mk(core.KindLint, 100), at(0))
	if auto <= 103 {
		t.Fatalf("採番した ID = %d, want > 103", auto)
	}
	scheduleStarts(t, s, normalRes(at(time.Second)), 103, auto)
}

// TestSetConfig は設定の差し替えで同時実行数・排他規則・重い処理の判定が変わり、
// ジョブと既知の予算は保持されることを確かめる。
func TestSetConfig(t *testing.T) {
	s := New(testConfig()) // HeavyConcurrency 1, HeavyThresholdMB 3000
	h1 := submit(t, s, mk(core.KindTypecheckFull, 2000), at(0))
	h2 := submit(t, s, mk(core.KindTypecheckSrc, 2000), at(0))
	big := submit(t, s, mk(core.KindCustom, 2500), at(0)) // しきい値 3000 未満なので軽い
	scheduleStarts(t, s, normalRes(at(0)), h1, big)
	wantReason(t, s, h2, "重い処理の同時実行数が上限（1）です")

	cfg := testConfig()
	cfg.HeavyConcurrency = 2
	cfg.HeavyThresholdMB = 1000
	cfg.Conflicts = [][2]string{{"typecheck-full", "typecheck-src"}}
	s.SetConfig(cfg)
	// 渡した設定をあとから書き換えても影響しない（複製して保持する）
	cfg.Conflicts[0] = [2]string{"x", "y"}

	// 実行中のジョブの Heavy は開始時のまま（2500MB は新しいしきい値 1000MB 以上でも数え直さない）
	if get(t, s, big).Heavy {
		t.Fatal("実行中のジョブの Heavy が変わった")
	}
	// 重い処理の枠は 2 になったが、新しい排他規則で待つ
	scheduleStarts(t, s, normalRes(at(time.Second)))
	wantReason(t, s, h2, fmt.Sprintf("排他: typecheck-full と typecheck-src は同時に実行しない（job %d）", h1))

	// 予算 0 の Config は直近の Schedule で分かった予算を消さない
	if out := s.Submit(mk(core.KindTypecheckFull, 20000), at(2*time.Second)); out.Kind != Rejected {
		t.Fatalf("専有予算（Schedule で取得済み）による拒否が効かない: %+v", out)
	}
}

// TestSetConfigRecomputesQueuedHeavy は設定の差し替えで待機中のジョブの Heavy を計算し直すことを確かめる。
func TestSetConfigRecomputesQueuedHeavy(t *testing.T) {
	s := New(testConfig())
	q := submit(t, s, mk(core.KindLint, 1500), at(0))
	if get(t, s, q).Heavy {
		t.Fatal("しきい値 3000MB 未満なのに重い")
	}
	cfg := testConfig()
	cfg.HeavyThresholdMB = 1000
	s.SetConfig(cfg)
	if !get(t, s, q).Heavy {
		t.Fatal("待機中のジョブの Heavy が新しいしきい値で更新されていない")
	}
}

// TestExclusiveHeadBlocksBackfillWhileWaitingForExternalLock は、専有モードのジョブが外部の保持する
// ロックの解放を待っている間も、下位のジョブを追い越しで開始しないことを確かめる
// （開始すると専有モードの条件を満たせなくなり、さらに待たされる）。親を持つジョブは止めない。
func TestExclusiveHeadBlocksBackfillWhileWaitingForExternalLock(t *testing.T) {
	s := New(testConfig())
	e := submit(t, s, mk(core.KindTypecheckFull, 2000, exclusive, locks("heavy:be"), prio(90)), at(0))
	l := submit(t, s, mk(core.KindLint, 100, prio(10)), at(0))
	child := submit(t, s, mk(core.KindLightweight, 100, prio(5), parent(999)), at(0))
	res := normalRes(at(time.Second))
	res.ExternalHolds = map[string]string{"heavy:be": "管理対象外の BE typecheck が保持"}
	scheduleStarts(t, s, res, child)
	wantReason(t, s, e, "ロック待ち: heavy:be（外部: 管理対象外の BE typecheck が保持）")
	if got := get(t, s, l).WaitReason; got != fmt.Sprintf("専有モードの job %d の開始を待っています（追い越し禁止）", e) {
		t.Fatalf("lint の WaitReason = %q", got)
	}

	// 外部のロックと子が解放されれば専有モードで開始し、lint はその終了を待つ
	s.Finish(child, core.StateSucceeded, at(time.Minute))
	res = normalRes(at(time.Minute))
	scheduleStarts(t, s, res, e)
	if !get(t, s, e).Exclusive {
		t.Fatal("専有モードで動いていない")
	}
	wantReason(t, s, l, fmt.Sprintf("専有モードの job %d（typecheck-full）が実行中です", e))
}

// TestQueuedReflectsAging は Queued / Jobs / Get の実効優先度と並びが、Schedule を呼ばなくても
// 最新の時刻での aging を反映し、実際のスケジュール順と一致することを確かめる。
func TestQueuedReflectsAging(t *testing.T) {
	s := New(testConfig()) // AgingStep 5 / 1 分
	old := submit(t, s, mk(core.KindTypecheckFull, 100, prio(40)), at(0))
	nw := submit(t, s, mk(core.KindLint, 100, prio(80)), at(9*time.Minute))
	q := s.Queued()
	if len(q) != 2 || q[0].ID != old || q[0].EffPriority != 85 || q[1].ID != nw || q[1].EffPriority != 80 {
		t.Fatalf("Queued = [%d %v] [%d %v], want 古い job %d（85）が先", q[0].ID, q[0].EffPriority, q[1].ID, q[1].EffPriority, old)
	}
	if got := get(t, s, old).EffPriority; got != 85 {
		t.Fatalf("Get の EffPriority = %v, want 85", got)
	}
	if js := s.Jobs(); js[0].ID != old {
		t.Fatalf("Jobs の先頭 = %d, want %d", js[0].ID, old)
	}
	// Cancel など他の操作で時刻が進んでも更新する
	extra := submit(t, s, mk(core.KindLint, 100, prio(1)), at(9*time.Minute))
	s.Cancel(extra, at(11*time.Minute))
	if got := get(t, s, old).EffPriority; got != 95 {
		t.Fatalf("Cancel 後の EffPriority = %v, want 95（11 分）", got)
	}
	// 実際の開始順と一致する（重い処理は 1 つずつだが lint は軽いので両方開始。順序は old が先）
	scheduleStarts(t, s, normalRes(at(11*time.Minute)), old, nw)
}

// TestForceUsesExclusiveModeWithoutNormalBudget は、通常予算が未知で専有予算だけが分かっているときも、
// Force で専有予算を超えるジョブを専有モードで実行することを確かめる。
func TestForceUsesExclusiveModeWithoutNormalBudget(t *testing.T) {
	cfg := testConfig()
	cfg.ExclusiveBudgetMB = 18000
	s := New(cfg)
	l := submit(t, s, mk(core.KindLint, 100), at(0))
	scheduleStarts(t, s, Resources{Now: at(0)}, l)
	f := submit(t, s, mk(core.KindTypecheckFull, 20000, force), at(0))
	if !get(t, s, f).NeedsExclusive {
		t.Fatal("専有予算を超える Force のジョブが NeedsExclusive になっていない")
	}
	scheduleStarts(t, s, Resources{Now: at(time.Second)})
	wantReason(t, s, f, "専有モード待ち")
	s.Finish(l, core.StateSucceeded, at(time.Minute))
	scheduleStarts(t, s, Resources{Now: at(time.Minute)}, f)
	if !get(t, s, f).Exclusive {
		t.Fatal("専有モードで動いていない")
	}
}
