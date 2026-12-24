package semaphore

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestTryAcquireRelease(t *testing.T) {
	type step struct {
		op        string // "try" / "release" / "cap"
		w         int64
		wantOK    bool
		wantUsed  int64
		wantAvail int64
	}
	tests := []struct {
		name  string
		cap   int64
		steps []step
	}{
		{
			name: "予算内なら確保でき、超えると失敗する",
			cap:  10,
			steps: []step{
				{op: "try", w: 4, wantOK: true, wantUsed: 4, wantAvail: 6},
				{op: "try", w: 6, wantOK: true, wantUsed: 10, wantAvail: 0},
				{op: "try", w: 1, wantOK: false, wantUsed: 10, wantAvail: 0},
				{op: "release", w: 6, wantUsed: 4, wantAvail: 6},
				{op: "try", w: 7, wantOK: false, wantUsed: 4, wantAvail: 6},
				{op: "try", w: 6, wantOK: true, wantUsed: 10, wantAvail: 0},
			},
		},
		{
			name: "重み 0 は常に成功し何も消費しない",
			cap:  0,
			steps: []step{
				{op: "try", w: 0, wantOK: true, wantUsed: 0, wantAvail: 0},
				{op: "try", w: 1, wantOK: false, wantUsed: 0, wantAvail: 0},
			},
		},
		{
			name: "容量を使用量より小さくしても確保済みは維持し、新規は待たせる",
			cap:  10,
			steps: []step{
				{op: "try", w: 8, wantOK: true, wantUsed: 8, wantAvail: 2},
				{op: "cap", w: 5, wantUsed: 8, wantAvail: 0},
				{op: "try", w: 1, wantOK: false, wantUsed: 8, wantAvail: 0},
				{op: "release", w: 4, wantUsed: 4, wantAvail: 1},
				{op: "try", w: 1, wantOK: true, wantUsed: 5, wantAvail: 0},
				{op: "cap", w: 20, wantUsed: 5, wantAvail: 15},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := New(tt.cap)
			for i, st := range tt.steps {
				switch st.op {
				case "try":
					if got := s.TryAcquire(st.w); got != st.wantOK {
						t.Fatalf("step %d: TryAcquire(%d) = %v, want %v", i, st.w, got, st.wantOK)
					}
				case "release":
					s.Release(st.w)
				case "cap":
					s.SetCapacity(st.w)
				}
				if got := s.Used(); got != st.wantUsed {
					t.Fatalf("step %d: Used() = %d, want %d", i, got, st.wantUsed)
				}
				if got := s.Available(); got != st.wantAvail {
					t.Fatalf("step %d: Available() = %d, want %d", i, got, st.wantAvail)
				}
			}
		})
	}
}

func TestReleaseTooMuchPanics(t *testing.T) {
	s := New(10)
	s.TryAcquire(3)
	defer func() {
		if recover() == nil {
			t.Fatal("確保量を超える Release で panic しなかった")
		}
	}()
	s.Release(4)
}

// waitUntil は条件が満たされるまで短い間隔で確認する（最大 2 秒）。
func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("条件が満たされないままタイムアウトした")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestAcquireFIFO(t *testing.T) {
	s := New(10)
	if !s.TryAcquire(10) {
		t.Fatal("初回の確保に失敗")
	}
	ctx := context.Background()
	var mu sync.Mutex
	var order []int
	var wg sync.WaitGroup
	// 大きい要求（8）を先に並べ、後から小さい要求（1）を並べる。
	weights := []int64{8, 1, 1}
	for i, w := range weights {
		wg.Add(1)
		go func(i int, w int64) {
			defer wg.Done()
			if err := s.Acquire(ctx, w); err != nil {
				t.Errorf("Acquire: %v", err)
				return
			}
			mu.Lock()
			order = append(order, i)
			mu.Unlock()
		}(i, w)
		// 待機列に入った順序を確定させる。
		waitUntil(t, func() bool { return s.Waiting() == i+1 })
	}
	// 待機者がいる間は TryAcquire も追い越せない。
	s.Release(2)
	if s.TryAcquire(1) {
		t.Fatal("待機者がいるのに TryAcquire が追い越した")
	}
	// 2 空いても先頭（8）が入れないので誰も起きない。
	time.Sleep(5 * time.Millisecond)
	mu.Lock()
	if len(order) != 0 {
		t.Fatalf("先頭が確保できないのに後続が起きた: %v", order)
	}
	mu.Unlock()
	// 空きを 1 つずつ増やし、待機列の先頭から順に確保されることを確かめる。
	// （起きた goroutine の実行順は不定なので、1 人ずつ起きる状況を作って順序を確定させる）
	got := func() []int {
		mu.Lock()
		defer mu.Unlock()
		return append([]int(nil), order...)
	}
	s.Release(6) // 空き 8: 先頭（8）だけが入れる。後続の 1 は空き 0 で入れない
	waitUntil(t, func() bool { return len(got()) == 1 })
	if o := got(); o[0] != 0 || s.Waiting() != 2 {
		t.Fatalf("1 人目: order=%v waiting=%d, want [0] / 2", o, s.Waiting())
	}
	s.Release(1) // 空き 1: 2 番目に並んだ要求が入る
	waitUntil(t, func() bool { return len(got()) == 2 })
	if o := got(); o[1] != 1 {
		t.Fatalf("2 人目: order=%v, want [0 1]", o)
	}
	s.Release(1)
	wg.Wait()
	if o := got(); len(o) != 3 || o[2] != 2 {
		t.Fatalf("確保の順序 = %v, want [0 1 2]", o)
	}
	if s.Used() != 10 {
		t.Fatalf("Used = %d, want 10", s.Used())
	}
}

func TestAcquireCancelUnblocksFollowers(t *testing.T) {
	s := New(10)
	s.TryAcquire(5)
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- s.Acquire(ctx, 8) }() // 先頭: 入れない
	waitUntil(t, func() bool { return s.Waiting() == 1 })
	okCh := make(chan error, 1)
	go func() { okCh <- s.Acquire(context.Background(), 3) }() // 後続: 先頭が抜ければ入れる
	waitUntil(t, func() bool { return s.Waiting() == 2 })

	cancel()
	if err := <-errCh; err != context.Canceled {
		t.Fatalf("取り消した Acquire の戻り値 = %v, want context.Canceled", err)
	}
	select {
	case err := <-okCh:
		if err != nil {
			t.Fatalf("後続の Acquire: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("先頭の取り消し後も後続が起きない")
	}
	if s.Used() != 8 {
		t.Fatalf("Used = %d, want 8（取り消した分は確保されない）", s.Used())
	}
}

func TestAcquireAlreadyCanceled(t *testing.T) {
	s := New(10)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.Acquire(ctx, 1); err == nil {
		t.Fatal("終了済みの ctx で確保できてしまった")
	}
	if s.Used() != 0 {
		t.Fatalf("Used = %d, want 0", s.Used())
	}
}

func TestAcquireWaitsForCapacityIncrease(t *testing.T) {
	s := New(4)
	done := make(chan error, 1)
	go func() { done <- s.Acquire(context.Background(), 6) }()
	waitUntil(t, func() bool { return s.Waiting() == 1 })
	s.SetCapacity(6)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("容量を増やしても起きない")
	}
}

// TestConcurrentUse は多数の goroutine から同時に使っても使用量が容量を超えないことを確かめる（-race 前提）。
func TestConcurrentUse(t *testing.T) {
	const capacity = 100
	s := New(capacity)
	var inUse atomic.Int64
	var violations atomic.Int64
	var wg sync.WaitGroup
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			w := int64(g%7 + 1)
			for i := 0; i < 200; i++ {
				var ok bool
				if i%2 == 0 {
					ok = s.TryAcquire(w)
				} else {
					ok = s.Acquire(ctx, w) == nil
				}
				if !ok {
					continue
				}
				if v := inUse.Add(w); v > capacity {
					violations.Add(1)
				}
				_ = s.Available()
				inUse.Add(-w)
				s.Release(w)
			}
		}(g)
	}
	// 容量の変更も並行して行う。
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			s.SetCapacity(capacity - int64(i%3))
			time.Sleep(50 * time.Microsecond)
		}
		s.SetCapacity(capacity)
	}()
	wg.Wait()
	if violations.Load() != 0 {
		t.Fatalf("容量超過が %d 回発生", violations.Load())
	}
	if s.Used() != 0 || s.Waiting() != 0 {
		t.Fatalf("終了後に Used=%d Waiting=%d", s.Used(), s.Waiting())
	}
}
