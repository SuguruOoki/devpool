package scheduler

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
)

// TestMemoryBudget は通常予算の計算（実行中は max(ReservedMB, MeasuredMB) で計上）を確かめる。
func TestMemoryBudget(t *testing.T) {
	// 実行中: job 1（予約 4000）、job 2（予約 2000）。予算 10000。
	tests := []struct {
		name                 string
		measured1, measured2 int64
		candidate            int64
		wantStart            bool
		wantNeed             int64
	}{
		{name: "実測なしは予約で計上（ちょうど予算）", candidate: 4000, wantStart: true},
		{name: "実測なしは予約で計上（1MB 超過）", candidate: 4001, wantNeed: 1},
		{name: "実測が予約より小さければ予約で計上", measured1: 1000, measured2: 500, candidate: 4000, wantStart: true},
		{name: "実測が予約より小さくても空きは増えない", measured1: 1000, measured2: 500, candidate: 4001, wantNeed: 1},
		{name: "実測が予約を超えたら実測で計上", measured1: 1000, measured2: 3000, candidate: 3000, wantStart: true},
		{name: "実測が予約を超えたら実測で計上（超過）", measured1: 1000, measured2: 3000, candidate: 3001, wantNeed: 1},
		{name: "両方が予約を超えた", measured1: 5000, measured2: 3000, candidate: 2000, wantStart: true},
		{name: "両方が予約を超えた（不足 500）", measured1: 5000, measured2: 3000, candidate: 2500, wantNeed: 500},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.HeavyConcurrency = 0
			cfg.HeavyThresholdMB = 0
			s := New(cfg)
			res := normalRes(at(0))
			res.BudgetMB = 10000
			r1 := submit(t, s, mk(core.KindCustom, 4000), at(0))
			r2 := submit(t, s, mk(core.KindCustom, 2000), at(0))
			scheduleStarts(t, s, res, r1, r2)
			s.UpdateMeasured(r1, tt.measured1)
			s.UpdateMeasured(r2, tt.measured2)

			c := submit(t, s, mk(core.KindCustom, tt.candidate), at(time.Second))
			d := s.Schedule(res)
			if got := sameIDs(d.Start, []int64{c}); got != tt.wantStart {
				t.Fatalf("開始 = %v, want %v（WaitReason=%q）", d.Start, tt.wantStart, get(t, s, c).WaitReason)
			}
			if tt.wantStart {
				return
			}
			j := get(t, s, c)
			if j.NeedMB != tt.wantNeed {
				t.Fatalf("NeedMB = %d, want %d", j.NeedMB, tt.wantNeed)
			}
			used := max(4000, tt.measured1) + max(2000, tt.measured2)
			want := fmt.Sprintf("メモリ予算不足: 必要 %dMB / 空き %dMB（実行中: ", tt.candidate, 10000-used)
			if !strings.HasPrefix(j.WaitReason, want) {
				t.Fatalf("WaitReason = %q, want prefix %q", j.WaitReason, want)
			}
		})
	}
}

func TestMemoryBudgetCountsJobsStartedInSamePass(t *testing.T) {
	cfg := testConfig()
	cfg.HeavyConcurrency = 0
	cfg.HeavyThresholdMB = 0
	s := New(cfg)
	res := normalRes(at(0))
	res.BudgetMB = 10000
	a := submit(t, s, mk(core.KindCustom, 4000), at(0))
	b := submit(t, s, mk(core.KindCustom, 4000), at(0))
	c := submit(t, s, mk(core.KindCustom, 4000), at(0))
	d := submit(t, s, mk(core.KindCustom, 2000), at(0))
	scheduleStarts(t, s, res, a, b, d) // c は 12000 になるので待ち、d は収まるので追い越す
	wantReason(t, s, c, fmt.Sprintf("メモリ予算不足: 必要 4000MB / 空き 2000MB（実行中: job %d custom 4000MB, job %d custom 4000MB）", a, b))
}

// TestDynamicHeadroom は WARNING 時の動的な空きの見込みが実測分を二重に計上しないことを確かめる。
func TestDynamicHeadroom(t *testing.T) {
	// 実行中の重い処理（予約 4000）。Physical 24000 - 緊急予備 2000 - Used - 予約の未実測分 + 回収可能分。
	tests := []struct {
		name        string
		pressure    core.Pressure
		measured    int64
		used        int64
		reclaimable int64
		candidate   int64
		wantStart   bool
		wantNeed    int64
	}{
		{name: "実測 3000 は UsedMB に含まれるので未実測の 1000 だけ引く（24000-2000-15000-1000=6000）",
			pressure: core.PressureWarning, measured: 3000, used: 15000, candidate: 6000, wantStart: true},
		{name: "同上で 1MB 足りない", pressure: core.PressureWarning, measured: 3000, used: 15000, candidate: 6001, wantNeed: 1},
		{name: "実測 0 なら予約全体を引く（3000）", pressure: core.PressureWarning, used: 15000, candidate: 3000, wantStart: true},
		{name: "実測 0 で超過", pressure: core.PressureWarning, used: 15000, candidate: 3001, wantNeed: 1},
		{name: "実測が予約を超えたら何も引かない（7000）", pressure: core.PressureWarning, measured: 5000, used: 15000, candidate: 7000, wantStart: true},
		{name: "回収できるアイドル資源を足す（6500）", pressure: core.PressureWarning, measured: 3000, used: 15000, reclaimable: 500, candidate: 6500, wantStart: true},
		{name: "NORMAL では動的な確認をしない", pressure: core.PressureNormal, measured: 3000, used: 23000, candidate: 6001, wantStart: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.HeavyConcurrency = 2
			s := New(cfg)
			res := Resources{
				Now: at(0), Pressure: core.PressureNormal, PhysicalMB: 24000, EmergencyReserveMB: 2000,
				BudgetMB: 100000, ExclusiveBudgetMB: 200000, UsedMB: 10000,
			}
			run := submit(t, s, mk(core.KindTypecheckFull, 4000), at(0))
			scheduleStarts(t, s, res, run)
			s.UpdateMeasured(run, tt.measured)

			c := submit(t, s, mk(core.KindTypecheckSrc, tt.candidate), at(time.Second))
			res.Pressure, res.UsedMB, res.ReclaimableMB, res.Now = tt.pressure, tt.used, tt.reclaimable, at(time.Second)
			d := s.Schedule(res)
			if got := sameIDs(d.Start, []int64{c}); got != tt.wantStart {
				t.Fatalf("開始 = %v, want %v（WaitReason=%q）", d.Start, tt.wantStart, get(t, s, c).WaitReason)
			}
			if !tt.wantStart {
				wantReason(t, s, c, "メモリプレッシャー WARNING")
				if j := get(t, s, c); j.NeedMB != tt.wantNeed {
					t.Fatalf("NeedMB = %d, want %d", j.NeedMB, tt.wantNeed)
				}
			}
		})
	}
}

func TestWarningPressure(t *testing.T) {
	warn := func(now time.Time) Resources {
		r := normalRes(now)
		r.Pressure = core.PressureWarning
		r.UsedMB = 23000 // 空きの見込みはマイナス
		return r
	}
	t.Run("他に何も動いていなければ重い処理を 1 つだけ開始する", func(t *testing.T) {
		cfg := testConfig()
		cfg.HeavyConcurrency = 2
		s := New(cfg)
		h1 := submit(t, s, mk(core.KindTypecheckFull, 6000), at(0))
		h2 := submit(t, s, mk(core.KindTypecheckSrc, 3000), at(0))
		d := scheduleStarts(t, s, warn(at(0)), h1)
		wantReason(t, s, h2, "メモリプレッシャー WARNING")
		wantReason(t, s, h2, "他の管理対象が実行中")
		if !hasReclaim(d, ReclaimBrowserIdle) || !hasReclaim(d, ReclaimPreviewIdle) {
			t.Fatalf("待機中のジョブがあるのにアイドル資源の回収を求めていない: %v", d.Reclaim)
		}
		// 先の重い処理が終われば次の 1 つが開始する（前進の保証）
		s.Finish(h1, core.StateSucceeded, at(time.Minute))
		scheduleStarts(t, s, warn(at(time.Minute)), h2)
	})
	t.Run("常駐（preview）だけが動いているときも重い処理を開始する", func(t *testing.T) {
		s := New(testConfig())
		pv := submit(t, s, mk(core.KindPreview, 1500, longLived(false)), at(0))
		scheduleStarts(t, s, normalRes(at(0)), pv)
		h := submit(t, s, mk(core.KindTypecheckFull, 6000), at(0))
		scheduleStarts(t, s, warn(at(time.Second)), h)
	})
	t.Run("軽い処理は重い処理の実行中でも開始する", func(t *testing.T) {
		s := New(testConfig())
		h := submit(t, s, mk(core.KindTypecheckFull, 6000), at(0))
		scheduleStarts(t, s, warn(at(0)), h)
		l := submit(t, s, mk(core.KindLint, 500), at(time.Second))
		scheduleStarts(t, s, warn(at(time.Second)), l)
	})
	t.Run("同じ回で先に軽い処理が開始すれば、重い処理は空きの見込みを確認する", func(t *testing.T) {
		s := New(testConfig())
		h := submit(t, s, mk(core.KindTypecheckFull, 6000), at(0))
		l := submit(t, s, mk(core.KindLint, 500), at(0)) // lint(60) は typecheck(40) より先に評価される
		scheduleStarts(t, s, warn(at(0)), l)
		wantReason(t, s, h, "メモリプレッシャー WARNING")
	})
	t.Run("空きの見込みが足りれば重い処理を並べて開始する", func(t *testing.T) {
		cfg := testConfig()
		cfg.HeavyConcurrency = 2
		s := New(cfg)
		r := warn(at(0))
		r.UsedMB = 10000 // 24576-2048-10000 = 12528
		h1 := submit(t, s, mk(core.KindTypecheckFull, 4000), at(0))
		h2 := submit(t, s, mk(core.KindTypecheckSrc, 4000), at(0))
		scheduleStarts(t, s, r, h1, h2) // h1 の予約 4000 を引いても 8528 >= 4000
	})
	t.Run("待機中のジョブが無ければ回収を求めない", func(t *testing.T) {
		s := New(testConfig())
		d := s.Schedule(warn(at(0)))
		if len(d.Reclaim) != 0 {
			t.Fatalf("Reclaim = %v", d.Reclaim)
		}
	})
}

func TestCriticalPressure(t *testing.T) {
	cfg := testConfig()
	cfg.HeavyConcurrency = 5
	s := New(cfg)
	pinned := submit(t, s, mk(core.KindPreview, 800, longLived(true)), at(0))
	unpinned := submit(t, s, mk(core.KindPreview, 800, longLived(false)), at(0))
	lint := submit(t, s, mk(core.KindLint, 300), at(0))
	scheduleStarts(t, s, normalRes(at(0)), pinned, unpinned, lint)

	heavyJob := submit(t, s, mk(core.KindTypecheckFull, 2000), at(0)) // 20 分待ち（飢餓）
	big := submit(t, s, mk(core.KindCustom, 1024), at(20*time.Minute))
	browserTagged := submit(t, s, mk(core.KindLint, 200, tags("browser")), at(20*time.Minute))
	browserKind := submit(t, s, mk(core.KindBrowser, 300), at(20*time.Minute))
	newPreview := submit(t, s, mk(core.KindPreview, 500, longLived(false)), at(20*time.Minute))
	small := submit(t, s, mk(core.KindLightweight, 200), at(20*time.Minute))
	pinnedPreview := submit(t, s, mk(core.KindPreview, 500, longLived(true)), at(20*time.Minute))

	crit := normalRes(at(20 * time.Minute))
	crit.Pressure = core.PressureCritical
	d := s.Schedule(crit)
	// 小さいジョブは開始する（飢餓状態の重い処理があっても、CRITICAL の間は予約で止めない）
	if !sameIDs(d.Start, []int64{pinnedPreview, small}) {
		t.Fatalf("Start = %v, want [%d %d]", d.Start, pinnedPreview, small)
	}
	for _, id := range []int64{heavyJob, big, browserTagged, browserKind, newPreview} {
		wantState(t, s, id, core.StateQueued)
		wantReason(t, s, id, "メモリプレッシャー CRITICAL のため重い処理を停止中")
	}
	// 中断してよいのは pin されていない常駐だけ
	if !sameIDs(d.Preempt, []int64{unpinned}) {
		t.Fatalf("Preempt = %v, want [%d]（pin された job %d は含めない）", d.Preempt, unpinned, pinned)
	}
	if !hasReclaim(d, ReclaimBrowserIdle) || !hasReclaim(d, ReclaimPreviewIdle) {
		t.Fatalf("Reclaim = %v", d.Reclaim)
	}
	// NORMAL に戻れば重い処理も開始する
	s.Finish(unpinned, core.StateCanceled, at(21*time.Minute))
	d = s.Schedule(normalRes(at(21 * time.Minute)))
	found := false
	for _, id := range d.Start {
		if id == heavyJob {
			found = true
		}
	}
	if !found {
		t.Fatalf("NORMAL に戻っても重い処理が開始しない: %v / %q", d.Start, get(t, s, heavyJob).WaitReason)
	}
	if len(d.Preempt) != 0 {
		t.Fatalf("NORMAL で Preempt = %v", d.Preempt)
	}
}

func TestConflicts(t *testing.T) {
	tests := []struct {
		name       string
		running    Request
		candidate  Request
		wantStart  bool
		wantReason string
	}{
		{
			name:       "e2e の実行中は typecheck-full を開始しない",
			running:    mk(core.KindE2E, 1000),
			candidate:  mk(core.KindTypecheckFull, 1000),
			wantReason: "排他: e2e と typecheck-full は同時に実行しない（job 1）",
		},
		{
			name:       "typecheck-full の実行中は e2e を開始しない（順序に依らない）",
			running:    mk(core.KindTypecheckFull, 1000),
			candidate:  mk(core.KindE2E, 1000),
			wantReason: "排他: e2e と typecheck-full は同時に実行しない（job 1）",
		},
		{
			name:       "e2e を 2 つ同時に動かさない",
			running:    mk(core.KindE2E, 1000, worktree("/wt/a")),
			candidate:  mk(core.KindE2E, 1000, worktree("/wt/b")),
			wantReason: "排他: e2e と e2e は同時に実行しない（job 1）",
		},
		{
			name:       "タグでも排他する（e2e タグの custom）",
			running:    mk(core.KindE2E, 1000),
			candidate:  mk(core.KindCustom, 100, tags("e2e")),
			wantReason: "排他: e2e と e2e は同時に実行しない（job 1）",
		},
		{
			name:      "規則の無い組は同時に動かす",
			running:   mk(core.KindE2E, 1000),
			candidate: mk(core.KindLint, 100),
			wantStart: true,
		},
		{
			name:      "typecheck-full 同士は排他規則の対象外",
			running:   mk(core.KindTypecheckFull, 1000, worktree("/wt/a")),
			candidate: mk(core.KindTypecheckFull, 1000, worktree("/wt/b")),
			wantStart: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.HeavyConcurrency = 10
			s := New(cfg)
			r := submit(t, s, tt.running, at(0))
			scheduleStarts(t, s, normalRes(at(0)), r)
			c := submit(t, s, tt.candidate, at(time.Second))
			d := s.Schedule(normalRes(at(time.Second)))
			if got := sameIDs(d.Start, []int64{c}); got != tt.wantStart {
				t.Fatalf("開始 = %v, want %v（%q）", d.Start, tt.wantStart, get(t, s, c).WaitReason)
			}
			if !tt.wantStart {
				if got := get(t, s, c).WaitReason; got != tt.wantReason {
					t.Fatalf("WaitReason = %q, want %q", got, tt.wantReason)
				}
				// 実行中のジョブが終われば開始する
				s.Finish(r, core.StateSucceeded, at(time.Minute))
				scheduleStarts(t, s, normalRes(at(time.Minute)), c)
			}
		})
	}
}

func TestConflictsWithinSamePass(t *testing.T) {
	cfg := testConfig()
	cfg.HeavyConcurrency = 10
	s := New(cfg)
	a := submit(t, s, mk(core.KindE2E, 1000, worktree("/wt/a")), at(0))
	b := submit(t, s, mk(core.KindE2E, 1000, worktree("/wt/b")), at(0))
	c := submit(t, s, mk(core.KindTypecheckFull, 1000), at(0))
	scheduleStarts(t, s, normalRes(at(0)), a)
	wantReason(t, s, b, fmt.Sprintf("（job %d）", a))
	wantReason(t, s, c, "排他: e2e と typecheck-full")
}

func TestLocksAllOrNothing(t *testing.T) {
	cfg := testConfig()
	cfg.HeavyConcurrency = 0
	s := New(cfg)
	x := submit(t, s, mk(core.KindLint, 100, locks("sandbox:a")), at(0))
	scheduleStarts(t, s, normalRes(at(0)), x)

	// J は A と B の両方が必要。A が埋まっているので B も確保しない。
	j := submit(t, s, mk(core.KindLint, 100, prio(90), locks("sandbox:a", "sandbox:b")), at(time.Second))
	k := submit(t, s, mk(core.KindLint, 100, prio(10), locks("sandbox:b")), at(time.Second))
	scheduleStarts(t, s, normalRes(at(time.Second)), k) // J が B を握っていないので K は B を確保できる
	wantReason(t, s, j, fmt.Sprintf("ロック待ち: sandbox:a（job %d lint 100MB）", x))

	// A が空いても B は K が使用中。J は A も握らないので、A だけを使う M が開始できる。
	s.Finish(x, core.StateSucceeded, at(time.Minute))
	m := submit(t, s, mk(core.KindLint, 100, prio(5), locks("sandbox:a")), at(time.Minute))
	scheduleStarts(t, s, normalRes(at(time.Minute)), m)
	wantReason(t, s, j, fmt.Sprintf("ロック待ち: sandbox:b（job %d lint 100MB）", k))

	// 両方空けば J は A と B をまとめて確保する
	s.Finish(k, core.StateSucceeded, at(2*time.Minute))
	s.Finish(m, core.StateSucceeded, at(2*time.Minute))
	scheduleStarts(t, s, normalRes(at(2*time.Minute)), j)
	other := submit(t, s, mk(core.KindLint, 100, locks("sandbox:b")), at(2*time.Minute))
	scheduleStarts(t, s, normalRes(at(2*time.Minute)))
	wantReason(t, s, other, fmt.Sprintf("job %d", j))
}

func TestLockCapacityAndExternalHolds(t *testing.T) {
	t.Run("容量 2 のロックは 2 つまで", func(t *testing.T) {
		cfg := testConfig()
		cfg.HeavyConcurrency = 0
		cfg.LockCapacity = map[string]int{"browser": 2}
		s := New(cfg)
		a := submit(t, s, mk(core.KindLint, 100, locks("browser")), at(0))
		b := submit(t, s, mk(core.KindLint, 100, locks("browser", "browser")), at(0)) // 重複は 1 つとして数える
		c := submit(t, s, mk(core.KindLint, 100, locks("browser")), at(0))
		scheduleStarts(t, s, normalRes(at(0)), a, b)
		wantReason(t, s, c, "ロック待ち: browser")
	})
	t.Run("外部が保持するロックは待つ", func(t *testing.T) {
		s := New(testConfig())
		j := submit(t, s, mk(core.KindTypecheckFull, 2000, locks("heavy-task-lock")), at(0))
		res := normalRes(at(0))
		res.ExternalHolds = map[string]string{"heavy-task-lock": "管理対象外の BE typecheck（pid 123）が保持"}
		scheduleStarts(t, s, res)
		wantReason(t, s, j, "ロック待ち: heavy-task-lock（外部: 管理対象外の BE typecheck（pid 123）が保持）")
		res.ExternalHolds = nil
		scheduleStarts(t, s, res, j)
	})
	t.Run("常駐の preview が持つ Sandbox ロックなら preview の回収を求める", func(t *testing.T) {
		s := New(testConfig())
		pv := submit(t, s, mk(core.KindPreview, 1000, longLived(false), locks("sandbox:sample-api")), at(0))
		scheduleStarts(t, s, normalRes(at(0)), pv)
		j := submit(t, s, mk(core.KindSQLTest, 1000, locks("sandbox:sample-api")), at(0))
		d := scheduleStarts(t, s, normalRes(at(time.Second)))
		wantReason(t, s, j, fmt.Sprintf("ロック待ち: sandbox:sample-api（job %d preview 1000MB）", pv))
		if !hasReclaim(d, ReclaimPreviewIdle) {
			t.Fatalf("Reclaim = %v", d.Reclaim)
		}
	})
}

func TestLockCapacityLookup(t *testing.T) {
	s := New(Config{LockCapacity: map[string]int{"sandbox:": 2, "sandbox:big": 1, "browser": 3, "zero": 0}})
	tests := []struct {
		key  string
		want int
	}{
		{"sandbox:sample-api", 2}, // 接頭辞一致
		{"sandbox:big-repo", 1},   // 最長の接頭辞が優先
		{"sandbox:big", 1},        // 完全一致
		{"browser", 3},
		{"db:postgres", 1}, // 未設定は 1
		{"zero", 1},        // 1 未満の設定は 1
	}
	for _, tt := range tests {
		if got := s.lockCapacity(tt.key); got != tt.want {
			t.Errorf("lockCapacity(%q) = %d, want %d", tt.key, got, tt.want)
		}
	}
}

func TestKindConcurrency(t *testing.T) {
	cfg := testConfig()
	cfg.HeavyConcurrency = 0
	cfg.KindConcurrency = map[core.JobKind]int{core.KindLint: 2}
	s := New(cfg)
	a := submit(t, s, mk(core.KindLint, 100), at(0))
	b := submit(t, s, mk(core.KindLint, 100), at(0))
	c := submit(t, s, mk(core.KindLint, 100), at(0))
	other := submit(t, s, mk(core.KindLightweight, 100), at(0))
	scheduleStarts(t, s, normalRes(at(0)), other, a, b)
	wantReason(t, s, c, "種別 lint の同時実行数が上限（2）です")
}

func TestHeavyClassification(t *testing.T) {
	s := New(testConfig()) // HeavyThresholdMB 3000
	tests := []struct {
		name string
		req  Request
		want bool
	}{
		{"typecheck-full は種別で重い", mk(core.KindTypecheckFull, 100), true},
		{"unit-test は種別で重い", mk(core.KindUnitTest, 100), true},
		{"lint は軽い", mk(core.KindLint, 100), false},
		{"推定がしきい値以上なら重い", mk(core.KindLint, 3000), true},
		{"Heavy を明示すれば重い", mk(core.KindLint, 100, heavy), true},
		{"preview（常駐）は推定が大きくても重い処理に数えない", mk(core.KindPreview, 8000, longLived(false)), false},
		{"常駐でも Heavy を明示すれば重い", mk(core.KindPreview, 8000, longLived(false), heavy), true},
		{"常駐の e2e も明示が無ければ数えない", mk(core.KindE2E, 100, longLived(true)), false},
	}
	for _, tt := range tests {
		if got := s.isHeavy(tt.req); got != tt.want {
			t.Errorf("%s: isHeavy = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestExclusiveAutoMode(t *testing.T) {
	cfg := testConfig()
	cfg.HeavyConcurrency = 5
	s := New(cfg)
	gone := submit(t, s, mk(core.KindLightweight, 100), at(0))
	lint := submit(t, s, mk(core.KindLint, 1000), at(0))
	pv := submit(t, s, mk(core.KindPreview, 1500, longLived(false)), at(0))
	pinned := submit(t, s, mk(core.KindPreview, 1000, longLived(true)), at(0))
	scheduleStarts(t, s, normalRes(at(0)), pv, pinned, gone, lint) // preview(100) は ID 順
	s.Finish(gone, core.StateSucceeded, at(time.Second))

	// 推定 15000MB は通常予算 12000MB を超えるので自動で専有モード（専有予算 18000MB 以内）
	big := submit(t, s, mk(core.KindTypecheckFull, 15000), at(time.Second))
	small := submit(t, s, mk(core.KindLint, 200, prio(10)), at(2*time.Second))
	child := submit(t, s, mk(core.KindLightweight, 100, prio(5), parent(gone)), at(2*time.Second))
	d := s.Schedule(normalRes(at(3 * time.Second)))
	// 専有モードの待機中は追い越しを禁止する。ただし親を持つジョブは止めない。
	if !sameIDs(d.Start, []int64{child}) {
		t.Fatalf("Start = %v, want [%d]", d.Start, child)
	}
	if !hasReclaim(d, ReclaimExclusive) {
		t.Fatalf("pin されていない常駐があるのに Reclaim に exclusive が無い: %v", d.Reclaim)
	}
	jb := get(t, s, big)
	if !jb.NeedsExclusive || jb.Exclusive {
		t.Fatalf("NeedsExclusive=%v Exclusive=%v, want true/false（待機中）", jb.NeedsExclusive, jb.Exclusive)
	}
	wantReason(t, s, big, "専有モード待ち: 他の管理対象の停止を待っています")
	wantReason(t, s, big, fmt.Sprintf("job %d lint", lint))
	wantReason(t, s, big, fmt.Sprintf("job %d preview", pv))
	if strings.Contains(jb.WaitReason, fmt.Sprintf("job %d ", pinned)) {
		t.Fatalf("pin された常駐を待機の原因に含めている: %q", jb.WaitReason)
	}
	if got := get(t, s, small).WaitReason; got != fmt.Sprintf("専有モードの job %d の開始を待っています（追い越し禁止）", big) {
		t.Fatalf("small の WaitReason = %q", got)
	}

	// daemon が常駐を止め、lint と子が終わると専有モードで開始する（pin された preview は残ってよい）
	s.Finish(lint, core.StateSucceeded, at(time.Minute))
	s.Finish(pv, core.StateCanceled, at(time.Minute))
	s.Finish(child, core.StateSucceeded, at(time.Minute))
	d = scheduleStarts(t, s, normalRes(at(time.Minute)), big)
	if hasReclaim(d, ReclaimExclusive) {
		t.Fatalf("開始後も exclusive の回収を求めている: %v", d.Reclaim)
	}
	if jb := get(t, s, big); !jb.Exclusive || jb.ReservedMB != 15000 {
		t.Fatalf("Exclusive=%v ReservedMB=%d", jb.Exclusive, jb.ReservedMB)
	}
	wantReason(t, s, small, fmt.Sprintf("専有モードの job %d（typecheck-full）が実行中です", big))
	if got := s.Explain(big, normalRes(at(time.Minute))); !strings.Contains(got, "専有モードで実行中") {
		t.Fatalf("Explain = %q", got)
	}

	s.Finish(big, core.StateSucceeded, at(2*time.Minute))
	scheduleStarts(t, s, normalRes(at(2*time.Minute)), small)
}

func TestExclusiveBudgetMinusPinned(t *testing.T) {
	cfg := testConfig()
	s := New(cfg)
	pinned := submit(t, s, mk(core.KindPreview, 4000, longLived(true)), at(0))
	scheduleStarts(t, s, normalRes(at(0)), pinned)
	big := submit(t, s, mk(core.KindTypecheckFull, 15000), at(0))
	small := submit(t, s, mk(core.KindLint, 200, prio(10)), at(0))
	// 専有予算 18000 - pin された 4000 = 14000 < 15000。pin は止めないので待っても解消しない →
	// 予約で全体を止めず、小さいジョブは開始する。
	scheduleStarts(t, s, normalRes(at(time.Second)), small)
	want := fmt.Sprintf("専有予算不足: 必要 15000MB / 空き 14000MB（専有予算 18000MB、pin された常駐: job %d preview 4000MB）", pinned)
	if got := get(t, s, big).WaitReason; got != want {
		t.Fatalf("WaitReason = %q, want %q", got, want)
	}
	if got := get(t, s, big).NeedMB; got != 1000 {
		t.Fatalf("NeedMB = %d, want 1000", got)
	}
}

func TestExplicitExclusive(t *testing.T) {
	s := New(testConfig())
	l := submit(t, s, mk(core.KindLint, 100), at(0))
	scheduleStarts(t, s, normalRes(at(0)), l)
	e := submit(t, s, mk(core.KindLightweight, 500, exclusive), at(0))
	d := scheduleStarts(t, s, normalRes(at(time.Second)))
	if hasReclaim(d, ReclaimExclusive) {
		t.Fatalf("回収できる常駐が無いのに exclusive を求めた: %v", d.Reclaim)
	}
	wantReason(t, s, e, "専有モード待ち")
	s.Finish(l, core.StateSucceeded, at(time.Minute))
	scheduleStarts(t, s, normalRes(at(time.Minute)), e)
	if !get(t, s, e).Exclusive {
		t.Fatal("明示した専有モードで動いていない")
	}
}

func TestRejectOverExclusiveBudget(t *testing.T) {
	tests := []struct {
		name     string
		est      int64
		force    bool
		wantKind OutcomeKind
	}{
		{name: "専有予算を超えると拒否", est: 20000, wantKind: Rejected},
		{name: "専有予算ちょうどは受け付ける", est: 18000, wantKind: Enqueued},
		{name: "Force なら専有予算を超えても受け付ける", est: 20000, force: true, wantKind: Enqueued},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.BudgetMB, cfg.ExclusiveBudgetMB = 12000, 18000
			s := New(cfg)
			r := mk(core.KindTypecheckFull, tt.est)
			r.Force = tt.force
			out := s.Submit(r, at(0))
			if out.Kind != tt.wantKind {
				t.Fatalf("Outcome = %+v, want %s", out, tt.wantKind)
			}
			if out.Kind == Rejected {
				if !strings.Contains(out.Reason, "必要 20000 MiB / 専有予算 18000 MiB") || strings.Contains(out.Reason, "--force") || out.NeedMB != 2000 || out.JobID != 0 {
					t.Fatalf("Outcome = %+v", out)
				}
				return
			}
			// 何も動いていなければ専有モードで開始する
			scheduleStarts(t, s, normalRes(at(time.Second)), out.JobID)
			if !get(t, s, out.JobID).Exclusive {
				t.Fatal("通常予算を超えるジョブが専有モードで動いていない")
			}
		})
	}
}

func TestRejectOverExclusiveBudgetLearnedFromSchedule(t *testing.T) {
	s := New(testConfig()) // 予算は未設定
	id := submit(t, s, mk(core.KindTypecheckFull, 20000), at(0))
	d := s.Schedule(normalRes(at(0)))
	if !sameIDs(d.Rejected, []int64{id}) || len(d.Start) != 0 {
		t.Fatalf("Decision = %+v", d)
	}
	wantState(t, s, id, core.StateRejected)
	wantReason(t, s, id, "専有予算を超えています: 必要 20000 MiB / 専有予算 18000 MiB")
	// 以後の Submit は Schedule で分かった予算で即座に拒否する
	if out := s.Submit(mk(core.KindTypecheckFull, 20000), at(time.Second)); out.Kind != Rejected {
		t.Fatalf("Outcome = %+v", out)
	}
}

func TestForceStillRequiresExclusiveConditions(t *testing.T) {
	s := New(testConfig())
	l := submit(t, s, mk(core.KindLint, 100), at(0))
	scheduleStarts(t, s, normalRes(at(0)), l)
	f := submit(t, s, mk(core.KindTypecheckFull, 20000, force), at(0))
	scheduleStarts(t, s, normalRes(at(time.Second)))
	wantReason(t, s, f, "専有モード待ち")
	s.Finish(l, core.StateSucceeded, at(time.Minute))
	scheduleStarts(t, s, normalRes(at(time.Minute)), f)
}

// TestReclaimIdleForMemory はメモリ待ちのジョブがあり、回収できるアイドル資源があるときだけ回収を求めることを確かめる。
func TestReclaimIdleForMemory(t *testing.T) {
	tests := []struct {
		name        string
		reclaimable int64
		noQueue     bool
		want        []string
	}{
		{name: "回収できる資源が無ければ求めない", reclaimable: 0, want: nil},
		{name: "typecheck-full がメモリ待ちならアイドルのブラウザと preview の回収を求める", reclaimable: 1200,
			want: []string{ReclaimBrowserIdle, ReclaimPreviewIdle}},
		{name: "no-queue で拒否したジョブのためには求めない", reclaimable: 1200, noQueue: true, want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.HeavyConcurrency = 0
			s := New(cfg)
			run := submit(t, s, mk(core.KindCustom, 9000), at(0))
			scheduleStarts(t, s, normalRes(at(0)), run)
			r := mk(core.KindTypecheckFull, 6000)
			r.NoQueue = tt.noQueue
			id := submit(t, s, r, at(time.Second))
			res := normalRes(at(time.Second))
			res.ReclaimableMB = tt.reclaimable
			d := scheduleStarts(t, s, res)
			if len(d.Reclaim) != len(tt.want) {
				t.Fatalf("Reclaim = %v, want %v", d.Reclaim, tt.want)
			}
			for i := range tt.want {
				if d.Reclaim[i] != tt.want[i] {
					t.Fatalf("Reclaim = %v, want %v", d.Reclaim, tt.want)
				}
			}
			wantReason(t, s, id, "メモリ予算不足")
		})
	}
}

// ジョブ以外で実行中のもの（MCP セッションのブラウザ検証）とも排他規則を守る。
func TestExternalKindsConflict(t *testing.T) {
	cfg := testConfig()
	cfg.Conflicts = append(cfg.Conflicts, [2]string{"browser", "typecheck-full"})
	s := New(cfg)
	c := submit(t, s, mk(core.KindTypecheckFull, 1000), at(0))
	res := normalRes(at(0))
	res.ExternalKinds = map[string]string{"browser": "MCP セッション mcp-1 がブラウザで検証中"}
	d := s.Schedule(res)
	if len(d.Start) != 0 {
		t.Fatalf("MCP の検証中に typecheck-full を開始した: %v", d.Start)
	}
	want := "排他: browser と typecheck-full は同時に実行しない（MCP セッション mcp-1 がブラウザで検証中）"
	if got := get(t, s, c).WaitReason; got != want {
		t.Fatalf("WaitReason = %q, want %q", got, want)
	}
	// 規則の無い種別は外部の実行中の種別に影響されない
	l := submit(t, s, mk(core.KindLint, 100), at(time.Second))
	res.Now = at(time.Second)
	if d := s.Schedule(res); !sameIDs(d.Start, []int64{l}) {
		t.Fatalf("lint は開始するはず: %v", d.Start)
	}
	// 検証が終われば開始する
	scheduleStarts(t, s, normalRes(at(time.Minute)), c)
}
