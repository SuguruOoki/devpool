package scheduler

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
)

func TestPriorityQueueOrdering(t *testing.T) {
	cfg := testConfig()
	cfg.AgingStep = 0 // 並び順だけを確かめる
	s := New(cfg)
	a := submit(t, s, mk(core.KindTypecheckFull, 100, prio(40)), at(0))
	b := submit(t, s, mk(core.KindLightweight, 100, prio(80)), at(time.Second))
	c := submit(t, s, mk(core.KindTypecheckFull, 100, prio(40)), at(0)) // a と同点・同時刻 → ID 順
	d := submit(t, s, mk(core.KindLint, 100), at(2*time.Second))        // 既定の優先度 60
	e := submit(t, s, mk(core.KindLightweight, 100, prio(80)), at(0))   // b と同点で古い

	want := []int64{e, b, d, a, c}
	var got []int64
	for _, j := range s.Queued() {
		got = append(got, j.ID)
	}
	if !sameIDs(got, want) {
		t.Fatalf("Queued の順序 = %v, want %v", got, want)
	}
	if p := get(t, s, d).EffPriority; p != float64(core.DefaultPriority(core.KindLint)) {
		t.Fatalf("Priority 0 の実効優先度 = %v, want 種別の既定値 %d", p, core.DefaultPriority(core.KindLint))
	}

	// 重い処理 1 つずつ: e(軽) b(軽) d(軽) は同時に開始し、重い a → c の順に 1 つずつ。
	res := normalRes(at(3 * time.Second))
	scheduleStarts(t, s, res, e, b, d, a)
	jobs := s.Jobs()
	if len(jobs) != 5 || jobs[0].ID != c || jobs[0].State != core.StateQueued {
		t.Fatalf("Jobs は待機中を先に返す: %+v", jobs)
	}
	for _, j := range jobs[1:] {
		if j.State != core.StateRunning {
			t.Fatalf("Jobs の後半は実行中のはず: %+v", j)
		}
	}
	s.Finish(a, core.StateSucceeded, at(4*time.Second))
	scheduleStarts(t, s, normalRes(at(4*time.Second)), c)
}

func TestAgingLiftsOldLowPriorityJob(t *testing.T) {
	// 古い低優先度（40, 0 分に投入）と新しい高優先度（80, 投入直後）。AgingStep 5 / 1 分。
	tests := []struct {
		name      string
		schedAt   time.Duration
		wantFirst string
	}{
		{name: "7 分 59 秒: 40+35=75 < 80 → 新しい方", schedAt: 7*time.Minute + 59*time.Second, wantFirst: "new"},
		{name: "8 分: 40+40=80 で同点 → 古い方（EnqueuedAt）", schedAt: 8 * time.Minute, wantFirst: "old"},
		{name: "9 分: 40+45=85 > 80 → 古い方", schedAt: 9 * time.Minute, wantFirst: "old"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := New(testConfig())
			old := submit(t, s, mk(core.KindTypecheckFull, 2000, prio(40), worktree("/wt/a")), at(0))
			nw := submit(t, s, mk(core.KindTypecheckSrc, 2000, prio(80), worktree("/wt/b")), at(tt.schedAt))
			d := s.Schedule(normalRes(at(tt.schedAt)))
			want := map[string]int64{"old": old, "new": nw}[tt.wantFirst]
			if !sameIDs(d.Start, []int64{want}) {
				t.Fatalf("Start = %v, want [%d]（old=%v new=%v）", d.Start, want,
					get(t, s, old).EffPriority, get(t, s, nw).EffPriority)
			}
		})
	}
}

func TestStarvationPrevention(t *testing.T) {
	t.Run("先頭が StarvationAfter 待ったら追い越し（バックフィル）を止める", func(t *testing.T) {
		cfg := testConfig()
		cfg.HeavyConcurrency = 0
		cfg.HeavyThresholdMB = 0
		s := New(cfg)
		res := func(d time.Duration) Resources {
			r := normalRes(at(d))
			r.BudgetMB = 10000
			return r
		}
		run := submit(t, s, mk(core.KindCustom, 6000), at(0))
		scheduleStarts(t, s, res(0), run)

		head := submit(t, s, mk(core.KindLint, 6000, prio(100)), at(0))
		small1 := submit(t, s, mk(core.KindLint, 1000, prio(10)), at(time.Minute))
		// 先頭はメモリ不足。まだ飢餓ではないので小さいジョブは追い越して開始できる。
		scheduleStarts(t, s, res(time.Minute), small1)
		wantReason(t, s, head, "メモリ予算不足")

		small2 := submit(t, s, mk(core.KindLint, 1000, prio(10)), at(10*time.Minute))
		scheduleStarts(t, s, res(10*time.Minute))
		wantState(t, s, small2, core.StateQueued)
		if got := get(t, s, small2).WaitReason; got != fmt.Sprintf("優先度の高い job %d の実行を待っています（飢餓防止）", head) {
			t.Fatalf("WaitReason = %q", got)
		}
		// 資源が空いたら先頭が開始し、収まる後続も同じ回で開始する。
		s.Finish(run, core.StateSucceeded, at(11*time.Minute))
		s.Finish(small1, core.StateSucceeded, at(11*time.Minute))
		scheduleStarts(t, s, res(11*time.Minute), head, small2)
	})

	t.Run("ロック待ちの飢餓は同じロックを使うジョブだけを止める", func(t *testing.T) {
		cfg := testConfig()
		cfg.HeavyConcurrency = 0
		s := New(cfg)
		holder := submit(t, s, mk(core.KindLint, 100, locks("sandbox:be")), at(0))
		scheduleStarts(t, s, normalRes(at(0)), holder)
		head := submit(t, s, mk(core.KindLint, 100, prio(90), locks("sandbox:be", "sandbox:fe")), at(0))
		scheduleStarts(t, s, normalRes(at(time.Second)))
		wantReason(t, s, head, "ロック待ち: sandbox:be")

		// 飢餓状態になってから、同じロック（sandbox:fe）を使うジョブと無関係なジョブが来る。
		same := submit(t, s, mk(core.KindLint, 100, prio(10), locks("sandbox:fe")), at(11*time.Minute))
		other := submit(t, s, mk(core.KindLint, 100, prio(10), locks("sandbox:x")), at(11*time.Minute))
		scheduleStarts(t, s, normalRes(at(11*time.Minute)), other)
		wantReason(t, s, same, fmt.Sprintf("優先度の高い job %d", head))
	})

	t.Run("pin された常駐が予算を占めて収まらない場合は予約で全体を止めない", func(t *testing.T) {
		cfg := testConfig()
		cfg.HeavyConcurrency = 0
		cfg.HeavyThresholdMB = 0
		s := New(cfg)
		pv := submit(t, s, mk(core.KindPreview, 5000, longLived(true)), at(0))
		scheduleStarts(t, s, normalRes(at(0)), pv)
		head := submit(t, s, mk(core.KindLint, 8000, prio(90)), at(0)) // 12000-5000=7000 に収まらない
		small := submit(t, s, mk(core.KindLint, 500, prio(10)), at(20*time.Minute))
		scheduleStarts(t, s, normalRes(at(20*time.Minute)), small)
		wantReason(t, s, head, "メモリ予算不足: 必要 8000MB / 空き 7000MB（実行中: job 1 preview 5000MB）")
	})
}

func TestLatestWins(t *testing.T) {
	type sub struct {
		kind   core.JobKind
		latest string
		flight string
		scope  string
		at     time.Duration
	}
	tests := []struct {
		name           string
		startFirst     bool // 最初のジョブを実行中にしてから 2 つ目を投入する
		subs           []sub
		wantSuperseded map[int][]int // 投入の添字 → 置換した投入の添字
		wantStates     []core.JobState
	}{
		{
			name: "同じ LatestKey で別スナップショットなら古い方を置換",
			subs: []sub{
				{kind: core.KindTypecheckFull, latest: "be|typecheck|all", flight: "snapA", at: 0},
				{kind: core.KindTypecheckFull, latest: "be|typecheck|all", flight: "snapB", at: time.Minute},
			},
			wantSuperseded: map[int][]int{1: {0}},
			wantStates:     []core.JobState{core.StateSuperseded, core.StateQueued},
		},
		{
			name: "Scope が違えば（LatestKey が違えば）置換しない",
			subs: []sub{
				{kind: core.KindUnitTest, latest: "be|unit|src/a", flight: "snapA-a", scope: "src/a", at: 0},
				{kind: core.KindUnitTest, latest: "be|unit|src/b", flight: "snapB-b", scope: "src/b", at: time.Minute},
			},
			wantStates: []core.JobState{core.StateQueued, core.StateQueued},
		},
		{
			name: "LatestKey が空なら置換しない",
			subs: []sub{
				{kind: core.KindLint, flight: "a", at: 0},
				{kind: core.KindLint, flight: "b", at: time.Minute},
			},
			wantStates: []core.JobState{core.StateQueued, core.StateQueued},
		},
		{
			name:       "実行中のジョブは置換しない",
			startFirst: true,
			subs: []sub{
				{kind: core.KindTypecheckFull, latest: "k", flight: "snapA", at: 0},
				{kind: core.KindTypecheckFull, latest: "k", flight: "snapB", at: time.Minute},
			},
			wantStates: []core.JobState{core.StateRunning, core.StateQueued},
		},
		{
			name: "連続して置換しても最初の EnqueuedAt を引き継ぐ",
			subs: []sub{
				{kind: core.KindBuild, latest: "k", flight: "s1", at: 0},
				{kind: core.KindBuild, latest: "k", flight: "s2", at: time.Minute},
				{kind: core.KindBuild, latest: "k", flight: "s3", at: 2 * time.Minute},
			},
			wantSuperseded: map[int][]int{1: {0}, 2: {1}},
			wantStates:     []core.JobState{core.StateSuperseded, core.StateSuperseded, core.StateQueued},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := New(testConfig())
			var ids []int64
			for i, sb := range tt.subs {
				out := s.Submit(mk(sb.kind, 2000, latest(sb.latest), flight(sb.flight), scope(sb.scope)), at(sb.at))
				if out.Kind != Enqueued {
					t.Fatalf("submit %d: %+v", i, out)
				}
				ids = append(ids, out.JobID)
				var want []int64
				for _, k := range tt.wantSuperseded[i] {
					want = append(want, ids[k])
				}
				if !sameIDs(out.Superseded, want) {
					t.Fatalf("submit %d: Superseded = %v, want %v", i, out.Superseded, want)
				}
				if i == 0 && tt.startFirst {
					scheduleStarts(t, s, normalRes(at(sb.at)), ids[0])
				}
			}
			for i, want := range tt.wantStates {
				wantState(t, s, ids[i], want)
			}
			// 置換された側は置換先を指し、新しい側は最初の EnqueuedAt を引き継ぐ。
			for newer, olds := range tt.wantSuperseded {
				for _, o := range olds {
					if got := get(t, s, ids[o]).SupersededBy; got != ids[newer] {
						t.Fatalf("job %d の SupersededBy = %d, want %d", ids[o], got, ids[newer])
					}
				}
				if got := get(t, s, ids[newer]).EnqueuedAt; !got.Equal(at(tt.subs[0].at)) {
					t.Fatalf("job %d の EnqueuedAt = %v, want 最初の投入時刻 %v", ids[newer], got, at(tt.subs[0].at))
				}
			}
		})
	}
}

func TestLatestWinsKeepsAgingAndStarvation(t *testing.T) {
	s := New(testConfig())
	first := submit(t, s, mk(core.KindTypecheckFull, 2000, latest("k"), flight("s1")), at(0))
	out := s.Submit(mk(core.KindTypecheckFull, 2000, latest("k"), flight("s2")), at(9*time.Minute))
	if out.Kind != Enqueued || !sameIDs(out.Superseded, []int64{first}) {
		t.Fatalf("out = %+v", out)
	}
	j := get(t, s, out.JobID)
	if j.EffPriority != 40+5*9 {
		t.Fatalf("EffPriority = %v, want 85（待ち時間を引き継ぐ）", j.EffPriority)
	}
}

func TestSingleflight(t *testing.T) {
	t.Run("待機中のジョブに相乗りする", func(t *testing.T) {
		s := New(testConfig())
		id := submit(t, s, mk(core.KindTypecheckFull, 2000, flight("snap1|typecheck")), at(0))
		for i := 0; i < 2; i++ {
			out := s.Submit(mk(core.KindTypecheckFull, 2000, flight("snap1|typecheck")), at(time.Second))
			if out.Kind != Attached || out.JobID != id {
				t.Fatalf("out = %+v, want attached to %d", out, id)
			}
		}
		if got := get(t, s, id).Attached; got != 3 {
			t.Fatalf("Attached = %d, want 3（依頼元 + 相乗り 2）", got)
		}
		if n := len(s.Queued()); n != 1 {
			t.Fatalf("待機中のジョブ数 = %d, want 1", n)
		}
	})
	t.Run("実行中のジョブに相乗りする", func(t *testing.T) {
		s := New(testConfig())
		id := submit(t, s, mk(core.KindTypecheckFull, 2000, flight("f")), at(0))
		scheduleStarts(t, s, normalRes(at(0)), id)
		out := s.Submit(mk(core.KindTypecheckFull, 2000, flight("f")), at(time.Second))
		if out.Kind != Attached || out.JobID != id {
			t.Fatalf("out = %+v", out)
		}
	})
	t.Run("終了したジョブには相乗りしない", func(t *testing.T) {
		s := New(testConfig())
		id := submit(t, s, mk(core.KindTypecheckFull, 2000, flight("f")), at(0))
		scheduleStarts(t, s, normalRes(at(0)), id)
		s.Finish(id, core.StateSucceeded, at(time.Minute))
		out := s.Submit(mk(core.KindTypecheckFull, 2000, flight("f")), at(2*time.Minute))
		if out.Kind != Enqueued || out.JobID == id {
			t.Fatalf("out = %+v, want 新しいジョブ", out)
		}
	})
	t.Run("FlightKey が空なら相乗りしない", func(t *testing.T) {
		s := New(testConfig())
		a := submit(t, s, mk(core.KindLint, 100), at(0))
		b := submit(t, s, mk(core.KindLint, 100), at(0))
		if a == b {
			t.Fatal("空の FlightKey で相乗りした")
		}
	})
	t.Run("Attach と Detach で待機者数を数える", func(t *testing.T) {
		s := New(testConfig())
		id := submit(t, s, mk(core.KindLint, 100, flight("f")), at(0))
		if !s.Attach(id) {
			t.Fatal("Attach に失敗")
		}
		if n := s.Detach(id); n != 1 {
			t.Fatalf("Detach = %d, want 1", n)
		}
		if n := s.Detach(id); n != 0 {
			t.Fatalf("Detach = %d, want 0", n)
		}
		if n := s.Detach(id); n != 0 {
			t.Fatalf("0 未満にならない: Detach = %d", n)
		}
		if n := s.Detach(999); n != -1 {
			t.Fatalf("未知のジョブの Detach = %d, want -1", n)
		}
		s.Cancel(id, at(time.Second))
		if s.Attach(id) {
			t.Fatal("終了したジョブに Attach できてしまった")
		}
	})
}

func TestCancelQueued(t *testing.T) {
	s := New(testConfig())
	run := submit(t, s, mk(core.KindTypecheckFull, 2000), at(0))
	q := submit(t, s, mk(core.KindTypecheckSrc, 2000), at(0))
	scheduleStarts(t, s, normalRes(at(0)), run)

	if !s.Cancel(q, at(time.Second)) {
		t.Fatal("待機中のジョブを取り消せない")
	}
	wantState(t, s, q, core.StateCanceled)
	if got := get(t, s, q).FinishedAt; !got.Equal(at(time.Second)) {
		t.Fatalf("FinishedAt = %v", got)
	}
	if s.Cancel(q, at(2*time.Second)) {
		t.Fatal("取り消し済みを再度取り消せた")
	}
	if s.Cancel(run, at(2*time.Second)) {
		t.Fatal("実行中のジョブを Cancel で取り消せた（daemon が止めて Finish する）")
	}
	if s.Cancel(12345, at(2*time.Second)) {
		t.Fatal("未知のジョブを取り消せた")
	}
	s.Finish(run, core.StateSucceeded, at(3*time.Second))
	scheduleStarts(t, s, normalRes(at(3*time.Second))) // 取り消したジョブは開始しない
}

func TestFinish(t *testing.T) {
	t.Run("終了でメモリとロックを解放する", func(t *testing.T) {
		cfg := testConfig()
		cfg.HeavyConcurrency = 0
		cfg.HeavyThresholdMB = 0
		s := New(cfg)
		res := normalRes(at(0))
		res.BudgetMB = 8000
		a := submit(t, s, mk(core.KindCustom, 5000, locks("sandbox:be")), at(0))
		scheduleStarts(t, s, res, a)
		b := submit(t, s, mk(core.KindCustom, 5000), at(0))                     // メモリ待ち
		c := submit(t, s, mk(core.KindCustom, 100, locks("sandbox:be")), at(0)) // ロック待ち
		scheduleStarts(t, s, res)
		wantReason(t, s, b, "メモリ予算不足")
		wantReason(t, s, c, fmt.Sprintf("ロック待ち: sandbox:be（job %d custom 5000MB）", a))

		s.Finish(a, core.StateFailed, at(time.Minute))
		wantState(t, s, a, core.StateFailed)
		res.Now = at(time.Minute)
		scheduleStarts(t, s, res, b, c)
	})
	t.Run("終了状態でない state や終了済みのジョブには何もしない", func(t *testing.T) {
		s := New(testConfig())
		a := submit(t, s, mk(core.KindLint, 100), at(0))
		scheduleStarts(t, s, normalRes(at(0)), a)
		s.Finish(a, core.StateRunning, at(time.Second))
		wantState(t, s, a, core.StateRunning)
		s.Finish(a, core.StateSucceeded, at(2*time.Second))
		s.Finish(a, core.StateFailed, at(3*time.Second))
		wantState(t, s, a, core.StateSucceeded)
		if got := get(t, s, a).FinishedAt; !got.Equal(at(2 * time.Second)) {
			t.Fatalf("FinishedAt = %v", got)
		}
		s.Finish(999, core.StateFailed, at(4*time.Second)) // 未知のジョブでも panic しない
	})
	t.Run("待機中のジョブも終了状態にできる", func(t *testing.T) {
		s := New(testConfig())
		a := submit(t, s, mk(core.KindLint, 100), at(0))
		s.Finish(a, core.StateInterrupted, at(time.Second))
		wantState(t, s, a, core.StateInterrupted)
		if len(s.Queued()) != 0 {
			t.Fatal("終了したジョブが待機中に残っている")
		}
	})
	t.Run("UpdateMeasured は実行中だけに効き、ピークを記録する", func(t *testing.T) {
		s := New(testConfig())
		a := submit(t, s, mk(core.KindLint, 100), at(0))
		s.UpdateMeasured(a, 500) // 待機中は無視
		if get(t, s, a).MeasuredMB != 0 {
			t.Fatal("待機中に実測が入った")
		}
		scheduleStarts(t, s, normalRes(at(0)), a)
		s.UpdateMeasured(a, 800)
		s.UpdateMeasured(a, 300)
		j := get(t, s, a)
		if j.MeasuredMB != 300 || j.PeakMB != 800 || j.ReservedMB != 100 {
			t.Fatalf("Measured=%d Peak=%d Reserved=%d", j.MeasuredMB, j.PeakMB, j.ReservedMB)
		}
	})
}

// TestHeavyConcurrencyFiveWorktrees は 5 つの Worktree から同時に重い処理を投入しても、
// 同時に動く重い処理は 1 つだけで、全て投入順に実行されることを確かめる（-race 前提）。
func TestHeavyConcurrencyFiveWorktrees(t *testing.T) {
	s := New(testConfig())
	const n = 5
	ids := make([]int64, n)
	var submitted sync.WaitGroup
	var wg sync.WaitGroup
	var mu sync.Mutex
	var order []int64
	violation := make(chan string, 16)

	// 実行中の重い処理を見張る（いつ見ても 1 つ以下）
	stop := make(chan struct{})
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		for {
			select {
			case <-stop:
				return
			default:
			}
			heavyRunning := 0
			for _, j := range s.Running() {
				if j.Heavy {
					heavyRunning++
				}
			}
			if heavyRunning > 1 {
				violation <- fmt.Sprintf("重い処理が %d 個同時に実行中", heavyRunning)
				return
			}
			time.Sleep(50 * time.Microsecond)
		}
	}()

	submitted.Add(n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			wt := fmt.Sprintf("/wt/agent-%d", i)
			r := mk(core.KindTypecheckFull, 2500, worktree(wt),
				flight(wt+"|snap|typecheck-full"), latest(wt+"|typecheck-full|all"))
			out := s.Submit(r, at(time.Duration(i)*time.Millisecond))
			if out.Kind != Enqueued {
				violation <- fmt.Sprintf("submit %d: %+v", i, out)
				submitted.Done()
				return
			}
			ids[i] = out.JobID
			submitted.Done()
			submitted.Wait() // 全員が投入してからスケジュールを始める

			deadline := time.Now().Add(10 * time.Second)
			for time.Now().Before(deadline) {
				s.Schedule(normalRes(at(time.Second)))
				j, _ := s.Get(out.JobID)
				if j.State == core.StateRunning {
					// 次の重い処理は Finish まで開始しないので、記録順 = 開始順
					mu.Lock()
					order = append(order, out.JobID)
					mu.Unlock()
					s.Finish(out.JobID, core.StateSucceeded, at(2*time.Second))
					return
				}
				time.Sleep(100 * time.Microsecond)
			}
			violation <- fmt.Sprintf("job %d が開始されないまま時間切れ", out.JobID)
		}(i)
	}
	wg.Wait()
	close(stop)
	<-watcherDone
	close(violation)
	for v := range violation {
		t.Error(v)
	}
	if t.Failed() {
		return
	}
	// 同じ優先度なので投入時刻（Worktree の添字）の順に実行される
	if !sameIDs(order, ids) {
		t.Fatalf("実行順 = %v, want 投入順 %v", order, ids)
	}
	if len(s.Jobs()) != 0 {
		t.Fatalf("未完了のジョブが残っている: %+v", s.Jobs())
	}
}

func TestChildJob(t *testing.T) {
	t.Run("親が実行中なら Child を返しキューに入れない", func(t *testing.T) {
		s := New(testConfig())
		p := submit(t, s, mk(core.KindE2E, 2000), at(0))
		scheduleStarts(t, s, normalRes(at(0)), p)
		// 重い処理の枠は親が使っているが、子は親の資源で動くので待たせない（デッドロック防止）
		out := s.Submit(mk(core.KindTypecheckFull, 4000, parent(p)), at(time.Second))
		if out.Kind != Child || out.JobID != p {
			t.Fatalf("out = %+v, want child of %d", out, p)
		}
		if len(s.Jobs()) != 1 {
			t.Fatalf("子のジョブが作られた: %+v", s.Jobs())
		}
	})
	t.Run("親が待機中なら通常どおり待ち、親の開始と同時に親の資源で開始する", func(t *testing.T) {
		s := New(testConfig())
		p := submit(t, s, mk(core.KindE2E, 2000, prio(90)), at(0))
		c := submit(t, s, mk(core.KindTypecheckFull, 4000, parent(p), prio(10)), at(0))
		other := submit(t, s, mk(core.KindTypecheckSrc, 2000, prio(5)), at(0))
		scheduleStarts(t, s, normalRes(at(time.Second)), p, c)
		if !get(t, s, c).UnderParent || get(t, s, c).ReservedMB != 0 {
			t.Fatalf("子は親の資源で動く: %+v", get(t, s, c))
		}
		// 子は重い処理の枠に数えないが、親が枠を使っているので other は待つ
		wantReason(t, s, other, "重い処理の同時実行数が上限（1）です")
	})
	t.Run("親が終了済みなら通常のジョブとして扱う", func(t *testing.T) {
		s := New(testConfig())
		p := submit(t, s, mk(core.KindLint, 100), at(0))
		scheduleStarts(t, s, normalRes(at(0)), p)
		s.Finish(p, core.StateSucceeded, at(time.Second))
		out := s.Submit(mk(core.KindLint, 100, parent(p)), at(2*time.Second))
		if out.Kind != Enqueued {
			t.Fatalf("out = %+v", out)
		}
	})
}

func TestMaxQueue(t *testing.T) {
	cfg := testConfig()
	cfg.MaxQueue = 2
	s := New(cfg)
	a := submit(t, s, mk(core.KindLint, 100, flight("a"), latest("la")), at(0))
	submit(t, s, mk(core.KindLint, 100, flight("b")), at(0))
	out := s.Submit(mk(core.KindLint, 100, flight("c")), at(time.Second))
	if out.Kind != Rejected || !strings.Contains(out.Reason, "queue full") || out.JobID != 0 {
		t.Fatalf("out = %+v, want rejected（queue full）", out)
	}
	// 相乗りは新しいジョブを作らないので満杯でも受け付ける
	if out := s.Submit(mk(core.KindLint, 100, flight("a")), at(time.Second)); out.Kind != Attached {
		t.Fatalf("満杯時の相乗り: %+v", out)
	}
	// Latest Wins で古いジョブを置き換える要求は待機数が増えないので受け付ける
	out = s.Submit(mk(core.KindLint, 100, flight("a2"), latest("la")), at(time.Second))
	if out.Kind != Enqueued || !sameIDs(out.Superseded, []int64{a}) {
		t.Fatalf("満杯時の置換: %+v", out)
	}
	if len(s.Queued()) != 2 {
		t.Fatalf("待機数 = %d, want 2", len(s.Queued()))
	}
}

func TestNoQueue(t *testing.T) {
	s := New(testConfig())
	run := submit(t, s, mk(core.KindTypecheckFull, 2000), at(0))
	ok := submit(t, s, mk(core.KindLint, 100, noQueue), at(0))
	ng := submit(t, s, mk(core.KindTypecheckSrc, 2000, noQueue), at(0))
	d := scheduleStarts(t, s, normalRes(at(0)), ok, run) // lint(60) が typecheck(40) より先
	if !sameIDs(d.Rejected, []int64{ng}) {
		t.Fatalf("Rejected = %v, want [%d]", d.Rejected, ng)
	}
	wantState(t, s, ng, core.StateRejected)
	wantReason(t, s, ng, "no-queue")
	wantReason(t, s, ng, "重い処理の同時実行数が上限")
	if !strings.Contains(s.Explain(ng, normalRes(at(0))), "重い処理の同時実行数") {
		t.Fatalf("拒否したジョブの Explain に理由が無い: %q", s.Explain(ng, normalRes(at(0))))
	}
	// 拒否は確定した状態なので、資源が空いても開始しない
	s.Finish(run, core.StateSucceeded, at(time.Second))
	scheduleStarts(t, s, normalRes(at(time.Second)))
}

func TestExplain(t *testing.T) {
	cfg := testConfig()
	cfg.HeavyConcurrency = 0
	cfg.HeavyThresholdMB = 0
	s := New(cfg)
	res := normalRes(at(0))
	res.BudgetMB = 10000
	big := submit(t, s, mk(core.KindTypecheckFull, 8000), at(0))
	scheduleStarts(t, s, res, big)
	q := submit(t, s, mk(core.KindTypecheckFull, 6000), at(time.Second))
	want := fmt.Sprintf("メモリ予算不足: 必要 6000MB / 空き 2000MB（実行中: job %d typecheck-full 8000MB）", big)
	if got := s.Explain(q, res); got != want {
		t.Fatalf("Explain = %q, want %q", got, want)
	}
	// Explain は状態を変えない。予算が足りる仮定なら開始できると答えるが、ジョブは待機のまま。
	roomy := res
	roomy.BudgetMB = 15000
	if got := s.Explain(q, roomy); !strings.Contains(got, "次のスケジュールで開始できます") {
		t.Fatalf("Explain = %q", got)
	}
	wantState(t, s, q, core.StateQueued)
	if got := s.Explain(big, res); !strings.Contains(got, "実行中") {
		t.Fatalf("実行中の Explain = %q", got)
	}
	if got := s.Explain(424242, res); !strings.Contains(got, "見つかりません") {
		t.Fatalf("未知のジョブの Explain = %q", got)
	}
	nw := submit(t, s, mk(core.KindLint, 100, latest("k"), flight("1")), at(time.Second))
	nw2 := submit(t, s, mk(core.KindLint, 100, latest("k"), flight("2")), at(time.Second))
	if got := s.Explain(nw, res); !strings.Contains(got, fmt.Sprintf("job %d に置き換えられました", nw2)) {
		t.Fatalf("置換されたジョブの Explain = %q", got)
	}
}

// TestConcurrentAccess は多数の goroutine から同時に操作しても不変条件が保たれることを確かめる（-race 前提）。
func TestConcurrentAccess(t *testing.T) {
	cfg := testConfig()
	cfg.KindConcurrency = map[core.JobKind]int{core.KindLint: 2}
	s := New(cfg)
	kinds := []core.JobKind{core.KindTypecheckFull, core.KindLint, core.KindLightweight, core.KindE2E, core.KindUnitTest}
	var wg sync.WaitGroup
	errCh := make(chan string, 64)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 60; i++ {
				now := at(time.Duration(g*1000+i) * time.Second)
				k := kinds[(g+i)%len(kinds)]
				out := s.Submit(mk(k, int64(200+(i%5)*700),
					flight(fmt.Sprintf("f%d", i%7)), latest(fmt.Sprintf("l%d", (g+i)%5)),
					locks(fmt.Sprintf("sandbox:%d", i%3))), now)
				s.Schedule(normalRes(now))
				heavyRunning, lintRunning := 0, 0
				used := int64(0)
				for _, j := range s.Running() {
					if j.Heavy {
						heavyRunning++
					}
					if j.Req.Kind == core.KindLint {
						lintRunning++
					}
					used += max(j.ReservedMB, j.MeasuredMB)
					if i%4 == 0 {
						s.UpdateMeasured(j.ID, j.ReservedMB/2)
					}
					if (i+int(j.ID))%3 == 0 {
						s.Finish(j.ID, core.StateSucceeded, now)
					}
				}
				if heavyRunning > 1 || lintRunning > 2 {
					errCh <- fmt.Sprintf("同時実行数の超過: heavy=%d lint=%d", heavyRunning, lintRunning)
				}
				if used > 12000 {
					errCh <- fmt.Sprintf("通常予算の超過: %dMB", used)
				}
				if out.Kind == Enqueued && i%5 == 0 {
					s.Cancel(out.JobID, now)
				}
				if out.Kind == Attached {
					s.Detach(out.JobID)
				}
				_ = s.Explain(out.JobID, normalRes(now))
				_ = s.Jobs()
				_ = s.Queued()
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Error(e)
	}
}

func TestPrune(t *testing.T) {
	s := New(testConfig())
	a := submit(t, s, mk(core.KindLint, 100), at(0))
	b := submit(t, s, mk(core.KindLint, 100), at(0))
	s.Cancel(a, at(time.Minute))
	if n := s.Prune(at(2 * time.Minute)); n != 1 {
		t.Fatalf("Prune = %d, want 1", n)
	}
	if _, ok := s.Get(a); ok {
		t.Fatal("削除したジョブが残っている")
	}
	if _, ok := s.Get(b); !ok {
		t.Fatal("待機中のジョブまで削除した")
	}
}
