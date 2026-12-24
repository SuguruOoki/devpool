// Package cdp は Chrome DevTools Protocol（CDP）のクライアント。
//
// 接続は --remote-debugging-pipe を前提とする。Chrome はファイルディスクリプタ 3 から
// コマンドを読み、4 へ応答とイベントを書く。メッセージは NUL バイト（0x00）で終端された JSON。
// 管理ブラウザは TCP のデバッグポートを開かない。
//
// id の割り当て:
//   - Call が使う id は 1 以上 RawIDBase 未満（1〜2^30-1）に限る。
//   - SendRaw で送る（プロキシ層が転送する）メッセージの id は RawIDBase 以上 MaxID 以下に収めること。
//     範囲外の id を持つメッセージは SendRaw が拒否する。プロキシ層が複数のクライアントを束ねる場合は、
//     この範囲の中で id を付け替える（remap）責任を持つ（internal/cdpproxy の RangeAllocator(1<<30) と同じ取り決め）。
//   - Chrome は id を 32bit 符号付き整数として扱うため、上限は MaxID（2^31-1）。
//   - 受信した応答は id で振り分ける。RawIDBase 未満は Call へ、RawIDBase 以上は OnRaw の購読者へ渡す。
//
// バッファの上限:
//   - イベントと Call 以外の応答（プロキシ向け）は、上限付きのキュー（件数 Options.EventQueue と
//     合計バイト数 Options.MaxQueueBytes）を通して購読者へ配送する。購読者が遅くどちらかの上限を超えた場合は
//     最も古いメッセージを捨て、Dropped を数える（最新の 1 件は大きくても残す）。
//     件数だけの上限では、大きなメッセージ（プロキシ経由のスクリーンショットなど）が溜まると
//     件数 × 1 メッセージの上限まで膨らみうるため、バイト数でも抑える。
//   - Call の応答はキューを通さず、読み取りゴルーチンが直接渡す（購読者の中から Call してもデッドロックしない）。
//   - 1 メッセージの大きさは Options.MaxMessageBytes を上限とし、超えた場合は接続を切る。
package cdp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
)

const (
	// RawIDBase は SendRaw（プロキシ転送）が使う id の下限。Call は 1〜RawIDBase-1 を使う。
	RawIDBase int64 = 1 << 30
	// MaxID は Chrome が受け付ける id の上限（int32）。
	MaxID int64 = 1<<31 - 1

	// DefaultMaxMessageBytes は 1 メッセージの既定の上限（スクリーンショットの応答を想定）。
	DefaultMaxMessageBytes = 256 << 20
	// DefaultEventQueue はイベント配送キューの既定の長さ。
	DefaultEventQueue = 1024
	// DefaultMaxQueueBytes はイベント配送キューに溜めるメッセージの合計バイト数の既定の上限。
	DefaultMaxQueueBytes = 64 << 20
)

var (
	// ErrClosed は接続が閉じた（Close またはパイプの切断）。
	ErrClosed = errors.New("cdp: connection closed")
	// ErrIDRange は SendRaw のメッセージの id が Call 用の範囲に入っている（または範囲外）。
	ErrIDRange = fmt.Errorf("cdp: raw message id must be in [%d, %d]", RawIDBase, MaxID)
	// ErrMessageTooLarge は受信メッセージが上限を超えた。
	ErrMessageTooLarge = errors.New("cdp: message exceeds size limit")
)

// Event は CDP のイベント。SessionID はフラット化セッション（Target.attachToTarget flatten）の ID。
type Event struct {
	Method    string          `json:"method"`
	Params    json.RawMessage `json:"params,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
}

// Error は CDP が返したエラー応答。
type Error struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    string `json:"data,omitempty"`
}

func (e *Error) Error() string {
	if e.Data != "" {
		return fmt.Sprintf("cdp error %d: %s (%s)", e.Code, e.Message, e.Data)
	}
	return fmt.Sprintf("cdp error %d: %s", e.Code, e.Message)
}

// Options は接続の上限設定。0 の項目は既定値になる。
type Options struct {
	MaxMessageBytes int
	EventQueue      int
	MaxQueueBytes   int
}

// message は送受信する CDP メッセージ。
type message struct {
	ID        *int64          `json:"id,omitempty"`
	Method    string          `json:"method,omitempty"`
	Params    json.RawMessage `json:"params,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     *Error          `json:"error,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
}

type response struct {
	result json.RawMessage
	err    error
}

// queued は配送キューの要素。
type queued struct {
	raw     []byte // OnRaw の購読者がいるときだけ保持する
	ev      Event
	isEvent bool
	size    int // キューのバイト数の計算に使う大きさ
}

// Conn はパイプ上の CDP 接続。並行に使ってよい。
type Conn struct {
	w io.WriteCloser
	r io.ReadCloser

	maxMsg int
	qcap   int
	qmaxB  int

	wmu sync.Mutex

	nextID atomic.Int64

	mu       sync.Mutex
	pending  map[int64]chan response
	subs     map[int]func(Event)
	rawSubs  map[int]func([]byte)
	nextSub  int
	queue    []queued // リングバッファ
	qhead    int
	qlen     int
	qbytes   int
	dropped  uint64
	panicked uint64

	signal chan struct{} // キューに要素が入ったことを配送ゴルーチンへ伝える（容量 1）

	done      chan struct{}
	closeOnce sync.Once
	err       error
}

// NewPipeConn は w（Chrome の fd 3 へ書く側）と r（Chrome の fd 4 から読む側）で接続を作る。
func NewPipeConn(w io.WriteCloser, r io.ReadCloser) *Conn {
	return NewPipeConnWithOptions(w, r, Options{})
}

// NewPipeConnWithOptions は上限を指定して接続を作る。
func NewPipeConnWithOptions(w io.WriteCloser, r io.ReadCloser, opt Options) *Conn {
	if opt.MaxMessageBytes <= 0 {
		opt.MaxMessageBytes = DefaultMaxMessageBytes
	}
	if opt.EventQueue <= 0 {
		opt.EventQueue = DefaultEventQueue
	}
	if opt.MaxQueueBytes <= 0 {
		opt.MaxQueueBytes = DefaultMaxQueueBytes
	}
	c := &Conn{
		w:       w,
		r:       r,
		maxMsg:  opt.MaxMessageBytes,
		qcap:    opt.EventQueue,
		qmaxB:   opt.MaxQueueBytes,
		pending: map[int64]chan response{},
		subs:    map[int]func(Event){},
		rawSubs: map[int]func([]byte){},
		queue:   make([]queued, opt.EventQueue),
		signal:  make(chan struct{}, 1),
		done:    make(chan struct{}),
	}
	c.nextID.Store(0)
	go c.readLoop()
	go c.dispatchLoop()
	return c
}

// Done は接続が閉じた（Close・パイプ切断・プロトコル違反）ときに閉じる。
func (c *Conn) Done() <-chan struct{} { return c.done }

// Err は接続が閉じた理由。開いている間は nil。
func (c *Conn) Err() error {
	select {
	case <-c.done:
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.err
	default:
		return nil
	}
}

// Dropped はキューが満杯で捨てたメッセージの数。
func (c *Conn) Dropped() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dropped
}

// Close は接続を閉じる。保留中の Call は ErrClosed を返す。
func (c *Conn) Close() error {
	c.finish(ErrClosed)
	return nil
}

func (c *Conn) finish(err error) {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.err = err
		// done はロック内で閉じる。Call はロック内で done を確かめてから pending に登録するため、
		// 登録済みの Call は必ず下でエラーを受け取る。
		close(c.done)
		pending := c.pending
		c.pending = map[int64]chan response{}
		c.mu.Unlock()
		for _, ch := range pending {
			ch <- response{err: err}
		}
		_ = c.w.Close()
		_ = c.r.Close()
	})
}

func (c *Conn) allocID() int64 {
	for {
		id := c.nextID.Add(1)
		if id < RawIDBase {
			return id
		}
		// 実用上は到達しないが、溢れたら範囲の先頭に戻す
		c.nextID.CompareAndSwap(id, 0)
	}
}

// Call はコマンドを送り、応答を待つ。CDP がエラーを返した場合は *Error。
// ctx が終わった場合は待つのをやめる（後から届いた応答は捨てる）。
func (c *Conn) Call(ctx context.Context, method string, params any, sessionID string) (json.RawMessage, error) {
	if method == "" {
		return nil, errors.New("cdp: empty method")
	}
	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return nil, fmt.Errorf("cdp: marshal params for %s: %w", method, err)
		}
		rawParams = b
	}
	id := c.allocID()
	b, err := json.Marshal(message{ID: &id, Method: method, Params: rawParams, SessionID: sessionID})
	if err != nil {
		return nil, err
	}
	ch := make(chan response, 1)
	c.mu.Lock()
	select {
	case <-c.done:
		err := c.err
		c.mu.Unlock()
		return nil, err
	default:
	}
	c.pending[id] = ch
	c.mu.Unlock()

	if err := c.write(b); err != nil {
		c.removePending(id)
		return nil, err
	}
	select {
	case resp := <-ch:
		return resp.result, resp.err
	case <-ctx.Done():
		c.removePending(id)
		return nil, fmt.Errorf("cdp: %s: %w", method, ctx.Err())
	}
}

func (c *Conn) removePending(id int64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

func (c *Conn) write(b []byte) error {
	if bytes.IndexByte(b, 0) >= 0 {
		return errors.New("cdp: message contains NUL byte")
	}
	select {
	case <-c.done:
		return c.Err()
	default:
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	buf := make([]byte, 0, len(b)+1)
	buf = append(append(buf, b...), 0)
	if _, err := c.w.Write(buf); err != nil {
		c.finish(fmt.Errorf("cdp: write: %w", err))
		return c.Err()
	}
	return nil
}

// SendRaw はプロキシ層が転送するメッセージ（NUL 無しの JSON）をそのまま送る。
// id を持つ場合は RawIDBase 以上 MaxID 以下でなければならない（Call の id と衝突させないため）。
func (c *Conn) SendRaw(msg []byte) error {
	var probe struct {
		ID *int64 `json:"id"`
	}
	if err := json.Unmarshal(msg, &probe); err != nil {
		return fmt.Errorf("cdp: raw message is not JSON: %w", err)
	}
	if probe.ID != nil && (*probe.ID < RawIDBase || *probe.ID > MaxID) {
		return ErrIDRange
	}
	return c.write(msg)
}

// Subscribe はイベントの購読を登録し、解除関数を返す。
// コールバックは単一の配送ゴルーチンから順番に呼ばれる。長く止めるとキューが溢れてイベントが捨てられる。
// コールバックの中から Call してよい（応答は配送キューを通らない）。
func (c *Conn) Subscribe(fn func(Event)) (unsubscribe func()) {
	c.mu.Lock()
	c.nextSub++
	id := c.nextSub
	c.subs[id] = fn
	c.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			delete(c.subs, id)
			c.mu.Unlock()
		})
	}
}

// OnRaw は Call の応答以外のすべての受信メッセージ（イベントと、SendRaw で送った要求への応答）を
// 生の JSON（NUL 無し）で受け取る購読を登録する。プロキシ層向け。
// 渡されるバイト列はコールバックが所有してよい（再利用しない）。
func (c *Conn) OnRaw(fn func([]byte)) (unsubscribe func()) {
	c.mu.Lock()
	c.nextSub++
	id := c.nextSub
	c.rawSubs[id] = fn
	c.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			delete(c.rawSubs, id)
			c.mu.Unlock()
		})
	}
}

func (c *Conn) readLoop() {
	br := bufio.NewReaderSize(c.r, 64<<10)
	var buf []byte
	for {
		chunk, err := br.ReadSlice(0)
		if err == bufio.ErrBufferFull {
			buf = append(buf, chunk...)
			if len(buf) > c.maxMsg {
				c.finish(ErrMessageTooLarge)
				return
			}
			continue
		}
		if err != nil {
			if err == io.EOF {
				c.finish(fmt.Errorf("%w: pipe closed by peer", ErrClosed))
			} else {
				c.finish(fmt.Errorf("%w: read: %v", ErrClosed, err))
			}
			return
		}
		var msg []byte
		if len(buf) > 0 {
			buf = append(buf, chunk[:len(chunk)-1]...)
			msg = buf
			buf = nil
		} else {
			msg = append([]byte(nil), chunk[:len(chunk)-1]...)
		}
		if len(msg) > c.maxMsg {
			c.finish(ErrMessageTooLarge)
			return
		}
		if len(bytes.TrimSpace(msg)) == 0 {
			continue
		}
		c.handle(msg)
	}
}

func (c *Conn) handle(raw []byte) {
	var m message
	if err := json.Unmarshal(raw, &m); err != nil {
		// 壊れたメッセージは捨てる（接続は維持する）
		return
	}
	if m.ID != nil {
		id := *m.ID
		if id >= 1 && id < RawIDBase {
			c.mu.Lock()
			ch, ok := c.pending[id]
			delete(c.pending, id)
			c.mu.Unlock()
			if ok {
				if m.Error != nil {
					ch <- response{err: m.Error}
				} else {
					res := m.Result
					if res == nil {
						res = json.RawMessage("{}")
					}
					ch <- response{result: res}
				}
			}
			return
		}
		// プロキシ（SendRaw）向けの応答
		c.enqueue(queued{raw: raw})
		return
	}
	if m.Method != "" {
		c.enqueue(queued{raw: raw, ev: Event{Method: m.Method, Params: m.Params, SessionID: m.SessionID}, isEvent: true})
	}
}

func (c *Conn) enqueue(q queued) {
	c.mu.Lock()
	if len(c.rawSubs) == 0 {
		q.raw = nil
	}
	if q.isEvent && len(c.subs) == 0 {
		q.isEvent = false
		q.ev = Event{}
	}
	if q.raw == nil && !q.isEvent {
		// 受け取る購読者がいない
		c.mu.Unlock()
		return
	}
	q.size = len(q.raw) + len(q.ev.Params) + len(q.ev.Method) + len(q.ev.SessionID)
	if c.qlen == c.qcap {
		// 最も古いものを捨てる
		c.dropOldestLocked()
	}
	c.queue[(c.qhead+c.qlen)%c.qcap] = q
	c.qlen++
	c.qbytes += q.size
	for c.qbytes > c.qmaxB && c.qlen > 1 {
		// 合計バイト数の上限を超えた。最新の 1 件を残して古いものから捨てる
		c.dropOldestLocked()
	}
	c.mu.Unlock()
	select {
	case c.signal <- struct{}{}:
	default:
	}
}

// dropOldestLocked はキューの最も古い要素を捨てる。c.mu を保持して呼ぶ。
func (c *Conn) dropOldestLocked() {
	c.qbytes -= c.queue[c.qhead].size
	c.queue[c.qhead] = queued{}
	c.qhead = (c.qhead + 1) % c.qcap
	c.qlen--
	c.dropped++
}

func (c *Conn) dispatchLoop() {
	for {
		select {
		case <-c.signal:
		case <-c.done:
			return
		}
		for {
			c.mu.Lock()
			if c.qlen == 0 {
				c.mu.Unlock()
				break
			}
			q := c.queue[c.qhead]
			c.queue[c.qhead] = queued{}
			c.qhead = (c.qhead + 1) % c.qcap
			c.qlen--
			c.qbytes -= q.size
			var subs []func(Event)
			if q.isEvent {
				subs = make([]func(Event), 0, len(c.subs))
				for _, fn := range c.subs {
					subs = append(subs, fn)
				}
			}
			var raws []func([]byte)
			if q.raw != nil {
				raws = make([]func([]byte), 0, len(c.rawSubs))
				for _, fn := range c.rawSubs {
					raws = append(raws, fn)
				}
			}
			c.mu.Unlock()
			for _, fn := range subs {
				c.safeCall(func() { fn(q.ev) })
			}
			for i, fn := range raws {
				b := q.raw
				if i < len(raws)-1 {
					b = append([]byte(nil), q.raw...)
				}
				c.safeCall(func() { fn(b) })
			}
		}
	}
}

func (c *Conn) safeCall(f func()) {
	defer func() {
		if r := recover(); r != nil {
			c.mu.Lock()
			c.panicked++
			c.mu.Unlock()
		}
	}()
	f()
}

// Waiter は条件に合う最初のイベントを待つ。
type Waiter struct {
	c     *Conn
	ch    chan Event
	unsub func()
}

// Expect は条件に合うイベントの待ち受けを登録する。イベントを起こす操作の前に呼ぶこと
// （登録前に届いたイベントは拾えないため）。使い終わったら Cancel する。
func (c *Conn) Expect(match func(Event) bool) *Waiter {
	w := &Waiter{c: c, ch: make(chan Event, 1)}
	w.unsub = c.Subscribe(func(ev Event) {
		if match(ev) {
			select {
			case w.ch <- ev:
			default:
			}
		}
	})
	return w
}

// Wait は条件に合うイベント、ctx の終了、接続の切断のいずれかまで待つ。
func (w *Waiter) Wait(ctx context.Context) (Event, error) {
	defer w.Cancel()
	select {
	case ev := <-w.ch:
		return ev, nil
	case <-ctx.Done():
		return Event{}, ctx.Err()
	case <-w.c.done:
		// 切断と同時に届いていたイベントを優先する
		select {
		case ev := <-w.ch:
			return ev, nil
		default:
		}
		return Event{}, w.c.Err()
	}
}

// Cancel は待ち受けを解除する。
func (w *Waiter) Cancel() { w.unsub() }
