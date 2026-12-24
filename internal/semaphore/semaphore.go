// Package semaphore は重み付きセマフォ（例: メモリ MB を重みとする予算管理）を提供する。
//
// TryAcquire は即時に確保できるかだけを判定し、Acquire は FIFO の順で待機する。
// 待機中の要求がある間は TryAcquire も失敗させ、後から来た小さい要求が
// 先に待っている大きい要求を追い越し続ける（飢餓）ことを防ぐ。
package semaphore

import (
	"container/list"
	"context"
	"fmt"
	"sync"
)

// Weighted は重み付きセマフォ。ゼロ値は容量 0 として使える。複数の goroutine から同時に使ってよい。
type Weighted struct {
	mu       sync.Mutex
	capacity int64
	used     int64
	waiters  list.List // 要素は *waiter（FIFO）
}

type waiter struct {
	w     int64
	ready chan struct{} // 確保できたら close する
}

// New は容量 capacity のセマフォを作る。
func New(capacity int64) *Weighted {
	return &Weighted{capacity: capacity}
}

// TryAcquire は重み w をすぐに確保できれば確保して true を返す。
// 先に待っている Acquire がある場合は FIFO を守るため false を返す。
// w が 0 以下の場合は何も確保せず true を返す（負の値は panic）。
func (s *Weighted) TryAcquire(w int64) bool {
	if w < 0 {
		panic(fmt.Sprintf("semaphore: negative weight %d", w))
	}
	if w == 0 {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.waiters.Len() == 0 && s.capacity-s.used >= w {
		s.used += w
		return true
	}
	return false
}

// Acquire は重み w を確保できるまで FIFO の順で待つ。
// ctx が終了した場合は何も確保せずに ctx.Err() を返す。
// w が容量を超えていても、SetCapacity で容量が増えるまで待ち続ける。
func (s *Weighted) Acquire(ctx context.Context, w int64) error {
	if w < 0 {
		panic(fmt.Sprintf("semaphore: negative weight %d", w))
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if w == 0 {
		return nil
	}
	s.mu.Lock()
	if s.waiters.Len() == 0 && s.capacity-s.used >= w {
		s.used += w
		s.mu.Unlock()
		return nil
	}
	wt := &waiter{w: w, ready: make(chan struct{})}
	elem := s.waiters.PushBack(wt)
	s.mu.Unlock()

	select {
	case <-wt.ready:
		return nil
	case <-ctx.Done():
		s.mu.Lock()
		select {
		case <-wt.ready:
			// 取り消しと同時に確保できていた。確保しなかったことにして返却する。
			s.used -= w
			s.notifyLocked()
		default:
			isFront := s.waiters.Front() == elem
			s.waiters.Remove(elem)
			// 先頭が抜けたことで後続が確保できるようになる場合がある。
			if isFront {
				s.notifyLocked()
			}
		}
		s.mu.Unlock()
		return ctx.Err()
	}
}

// Release は重み w を返却する。確保量を超える返却は panic する（呼び出し側の誤り）。
func (s *Weighted) Release(w int64) {
	if w < 0 {
		panic(fmt.Sprintf("semaphore: negative weight %d", w))
	}
	if w == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if w > s.used {
		panic(fmt.Sprintf("semaphore: released %d but only %d held", w, s.used))
	}
	s.used -= w
	s.notifyLocked()
}

// SetCapacity は容量を変更する。使用量より小さくしても確保済みの分は取り消さず、
// 使用量が新しい容量を下回るまで新しい確保を待たせる。
func (s *Weighted) SetCapacity(c int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.capacity = c
	s.notifyLocked()
}

// Capacity は現在の容量を返す。
func (s *Weighted) Capacity() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.capacity
}

// Available は今すぐ確保できる残量を返す（容量を下回る使用量のときは 0）。
func (s *Weighted) Available() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.capacity <= s.used {
		return 0
	}
	return s.capacity - s.used
}

// Used は確保済みの重みの合計を返す。
func (s *Weighted) Used() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.used
}

// Waiting は Acquire で待機中の要求数を返す。
func (s *Weighted) Waiting() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.waiters.Len()
}

// notifyLocked は先頭から順に確保できる待機者を起こす。先頭が確保できなければそこで止める（FIFO）。
// s.mu を保持した状態で呼ぶ。
func (s *Weighted) notifyLocked() {
	for {
		front := s.waiters.Front()
		if front == nil {
			return
		}
		wt := front.Value.(*waiter)
		if s.capacity-s.used < wt.w {
			return
		}
		s.used += wt.w
		s.waiters.Remove(front)
		close(wt.ready)
	}
}
