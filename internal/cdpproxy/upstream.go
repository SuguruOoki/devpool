package cdpproxy

import (
	"math"
	"sync/atomic"
)

// Upstream は管理ブラウザへの 1 本の CDP 接続（daemon の --remote-debugging-pipe 接続）を抽象化する。
//
// 実装側の約束:
//   - Send は生の CDP メッセージ（JSON）をブラウザへ送る。id はプロキシが割り当て済み。複数 goroutine から呼ばれうる。
//   - Subscribe のコールバックには、ブラウザから届いたすべてのメッセージ（応答とイベント）を
//     受信順に、1 つの goroutine から直列に渡すこと。コールバックの中でブロックしてはならない
//     （Hub はコールバック内で Send を呼ばない）。Hub は渡された slice をクライアントへの送信キューに
//     そのまま積むことがあるので、実装はコールバック後にその slice を再利用・変更してはならない。
//   - Done はブラウザがいなくなった（クラッシュ・リサイクル・パイプ切断）ときに閉じる。
type Upstream interface {
	Send(msg []byte) error
	Subscribe(func(msg []byte)) (cancel func())
	Done() <-chan struct{}
}

// IDAllocator は上流（パイプ）に送るコマンド id を払い出す。
//
// 同じパイプを daemon 自身も使うため、id の範囲が重ならないようにする必要がある。
// 既定の RangeAllocator は DefaultIDBase（1<<30）から始まる。daemon 自身のコマンドは
// 1<<30 未満の id を使うこと。Hub は自分が払い出していない id の応答を黙って無視する。
type IDAllocator interface {
	NextID() int64
}

// DefaultIDBase は Hub が使う上流 id の開始値。daemon 自身は これ未満の id を使う。
const DefaultIDBase int64 = 1 << 30

// RangeAllocator は [base, math.MaxInt32] の範囲で単調増加する id を払い出す。
// Chrome は id を 32bit 整数として解釈するため、上限に達したら base に戻る
// （約 10 億件ごとの折り返しで、古い保留中 id と衝突する可能性は実用上ない）。
type RangeAllocator struct {
	base int64
	next atomic.Int64
}

// NewRangeAllocator は base から始まる払い出し器を作る。
func NewRangeAllocator(base int64) *RangeAllocator {
	if base <= 0 || base >= math.MaxInt32 {
		base = DefaultIDBase
	}
	a := &RangeAllocator{base: base}
	a.next.Store(base)
	return a
}

// NextID は次の id を返す。
func (a *RangeAllocator) NextID() int64 {
	for {
		cur := a.next.Load()
		nxt := cur + 1
		if nxt > math.MaxInt32 {
			nxt = a.base
		}
		if a.next.CompareAndSwap(cur, nxt) {
			return cur
		}
	}
}
