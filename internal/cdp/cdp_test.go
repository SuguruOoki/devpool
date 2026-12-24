package cdp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakePeer は Chrome 側を模したテスト用の相手。NUL 終端の JSON を読み、handler の返す応答を書く。
type fakePeer struct {
	in  *io.PipeReader // Conn → peer
	out *io.PipeWriter // peer → Conn
	wmu sync.Mutex
}

type peerMsg struct {
	ID        *int64          `json:"id,omitempty"`
	Method    string          `json:"method,omitempty"`
	Params    json.RawMessage `json:"params,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
}

func newPair(t *testing.T, opt Options, handler func(p *fakePeer, m peerMsg)) (*Conn, *fakePeer) {
	t.Helper()
	r1, w1 := io.Pipe()
	r2, w2 := io.Pipe()
	p := &fakePeer{in: r1, out: w2}
	c := NewPipeConnWithOptions(w1, r2, opt)
	go func() {
		br := bufio.NewReader(r1)
		for {
			b, err := br.ReadBytes(0)
			if err != nil {
				return
			}
			var m peerMsg
			if err := json.Unmarshal(b[:len(b)-1], &m); err != nil {
				continue
			}
			if handler != nil {
				handler(p, m)
			}
		}
	}()
	t.Cleanup(func() {
		c.Close()
		w2.Close()
		r1.Close()
	})
	return c, p
}

func (p *fakePeer) send(v any) {
	b, _ := json.Marshal(v)
	p.sendRaw(b)
}

func (p *fakePeer) sendRaw(b []byte) {
	p.wmu.Lock()
	defer p.wmu.Unlock()
	_, _ = p.out.Write(append(append([]byte(nil), b...), 0))
}

func echoHandler(p *fakePeer, m peerMsg) {
	switch m.Method {
	case "Browser.getVersion":
		p.send(map[string]any{"id": *m.ID, "result": map[string]any{"product": "Fake/1"}})
	case "Fail":
		p.send(map[string]any{"id": *m.ID, "error": map[string]any{"code": -32000, "message": "boom"}})
	case "Echo":
		p.send(map[string]any{"id": *m.ID, "result": map[string]any{"params": m.Params, "session": m.SessionID}})
	case "Emit":
		p.send(map[string]any{"method": "Test.event", "params": map[string]any{"n": 1}, "sessionId": "S1"})
		p.send(map[string]any{"id": *m.ID, "result": map[string]any{}})
	case "Hang":
		// 応答しない
	default:
		if m.ID != nil {
			p.send(map[string]any{"id": *m.ID, "result": map[string]any{"method": m.Method}})
		}
	}
}

func TestCallResultAndError(t *testing.T) {
	c, _ := newPair(t, Options{}, echoHandler)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := c.Call(ctx, "Browser.getVersion", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	var v struct{ Product string }
	if err := json.Unmarshal(res, &v); err != nil || v.Product != "Fake/1" {
		t.Fatalf("unexpected result %s err=%v", res, err)
	}
	_, err = c.Call(ctx, "Fail", nil, "")
	var ce *Error
	if !errors.As(err, &ce) || ce.Code != -32000 || ce.Message != "boom" {
		t.Fatalf("expected *Error, got %v", err)
	}
	res, err = c.Call(ctx, "Echo", map[string]int{"x": 1}, "SESS")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(res), `"session":"SESS"`) || !strings.Contains(string(res), `"x":1`) {
		t.Fatalf("echo mismatch: %s", res)
	}
}

func TestCallIDsAreInReservedRange(t *testing.T) {
	var minID, maxID atomic.Int64
	minID.Store(1 << 62)
	c, _ := newPair(t, Options{}, func(p *fakePeer, m peerMsg) {
		if m.ID != nil && *m.ID < minID.Load() {
			minID.Store(*m.ID)
		}
		if m.ID != nil && *m.ID > maxID.Load() {
			maxID.Store(*m.ID)
		}
		echoHandler(p, m)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for i := 0; i < 5; i++ {
		if _, err := c.Call(ctx, "X", nil, ""); err != nil {
			t.Fatal(err)
		}
	}
	if minID.Load() < 1 || maxID.Load() >= RawIDBase {
		t.Fatalf("call ids [%d, %d] outside [1, RawIDBase)", minID.Load(), maxID.Load())
	}
}

func TestEventsSubscribeAndUnsubscribe(t *testing.T) {
	c, _ := newPair(t, Options{}, echoHandler)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got := make(chan Event, 4)
	unsub := c.Subscribe(func(ev Event) { got <- ev })
	if _, err := c.Call(ctx, "Emit", nil, ""); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-got:
		if ev.Method != "Test.event" || ev.SessionID != "S1" || !strings.Contains(string(ev.Params), `"n":1`) {
			t.Fatalf("bad event %+v", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("event not delivered")
	}
	unsub()
	if _, err := c.Call(ctx, "Emit", nil, ""); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-got:
		t.Fatalf("event after unsubscribe: %+v", ev)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestExpectWaiter(t *testing.T) {
	c, _ := newPair(t, Options{}, echoHandler)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	w := c.Expect(func(ev Event) bool { return ev.Method == "Test.event" })
	if _, err := c.Call(ctx, "Emit", nil, ""); err != nil {
		t.Fatal(err)
	}
	ev, err := w.Wait(ctx)
	if err != nil || ev.Method != "Test.event" {
		t.Fatalf("wait: %+v %v", ev, err)
	}
	w2 := c.Expect(func(ev Event) bool { return ev.Method == "Never" })
	short, cancel2 := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel2()
	if _, err := w2.Wait(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline, got %v", err)
	}
}

// 購読者の中から Call してもデッドロックしない（応答は配送キューを通らない）。
func TestCallFromSubscriber(t *testing.T) {
	c, _ := newPair(t, Options{}, echoHandler)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	var once sync.Once
	c.Subscribe(func(ev Event) {
		once.Do(func() {
			_, err := c.Call(ctx, "Browser.getVersion", nil, "")
			done <- err
		})
	})
	if _, err := c.Call(ctx, "Emit", nil, ""); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("deadlock: call from subscriber did not complete")
	}
}

func TestRawCoexistsWithCall(t *testing.T) {
	c, _ := newPair(t, Options{}, echoHandler)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	raws := make(chan string, 16)
	c.OnRaw(func(b []byte) { raws <- string(b) })

	// Call 用の範囲の id は拒否する
	if err := c.SendRaw([]byte(`{"id":5,"method":"X"}`)); !errors.Is(err, ErrIDRange) {
		t.Fatalf("expected ErrIDRange, got %v", err)
	}
	if err := c.SendRaw([]byte(`{"id":2147483648,"method":"X"}`)); !errors.Is(err, ErrIDRange) {
		t.Fatalf("expected ErrIDRange for id > MaxID, got %v", err)
	}
	if err := c.SendRaw([]byte(`not json`)); err == nil {
		t.Fatal("expected error for non-JSON")
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			if _, err := c.Call(ctx, "Echo", map[string]int{"i": i}, ""); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	if err := c.SendRaw([]byte(`{"id":1073741829,"method":"Raw.thing","params":{}}`)); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case s := <-raws:
			if strings.Contains(s, `"id":1073741829`) && strings.Contains(s, `Raw.thing`) {
				return
			}
			if strings.Contains(s, `"params":{"i"`) {
				t.Fatalf("call response leaked to raw subscriber: %s", s)
			}
		case <-deadline:
			t.Fatal("raw response not delivered")
		}
	}
}

func TestDoneOnPipeBreak(t *testing.T) {
	c, p := newPair(t, Options{}, echoHandler)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	errc := make(chan error, 1)
	go func() {
		_, err := c.Call(ctx, "Hang", nil, "")
		errc <- err
	}()
	time.Sleep(50 * time.Millisecond)
	p.out.Close() // Chrome の終了を模す
	select {
	case <-c.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("Done not closed after pipe break")
	}
	select {
	case err := <-errc:
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("expected ErrClosed, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("pending call not failed")
	}
	if c.Err() == nil {
		t.Fatal("Err should be set")
	}
	if _, err := c.Call(ctx, "X", nil, ""); err == nil {
		t.Fatal("call after close should fail")
	}
}

func TestCallContextCancel(t *testing.T) {
	c, _ := newPair(t, Options{}, echoHandler)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := c.Call(ctx, "Hang", nil, "")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline, got %v", err)
	}
	c.mu.Lock()
	n := len(c.pending)
	c.mu.Unlock()
	if n != 0 {
		t.Fatalf("pending not cleaned: %d", n)
	}
}

func TestBoundedEventQueue(t *testing.T) {
	c, p := newPair(t, Options{EventQueue: 8}, echoHandler)
	block := make(chan struct{})
	var delivered atomic.Int64
	c.Subscribe(func(ev Event) {
		<-block
		delivered.Add(1)
	})
	for i := 0; i < 200; i++ {
		p.send(map[string]any{"method": "Flood.event", "params": map[string]any{"i": i}})
	}
	// 読み取りゴルーチンが処理し終えるのを待つ
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := c.Call(ctx, "Browser.getVersion", nil, ""); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	qlen := c.qlen
	c.mu.Unlock()
	if qlen > 8 {
		t.Fatalf("queue exceeded bound: %d", qlen)
	}
	if c.Dropped() == 0 {
		t.Fatal("expected dropped events")
	}
	close(block)
	time.Sleep(100 * time.Millisecond)
	if delivered.Load() > 10 {
		t.Fatalf("delivered more than bound+1: %d", delivered.Load())
	}
}

func TestMessageTooLarge(t *testing.T) {
	c, p := newPair(t, Options{MaxMessageBytes: 1024}, echoHandler)
	big := `{"method":"Big","params":{"s":"` + strings.Repeat("a", 200<<10) + `"}}`
	go p.sendRaw([]byte(big))
	select {
	case <-c.Done():
		if !errors.Is(c.Err(), ErrMessageTooLarge) {
			t.Fatalf("expected ErrMessageTooLarge, got %v", c.Err())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("connection not closed on oversized message")
	}
}

func TestSubscriberPanicDoesNotKillDispatcher(t *testing.T) {
	c, _ := newPair(t, Options{}, echoHandler)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c.Subscribe(func(ev Event) { panic("boom") })
	got := make(chan struct{}, 4)
	c.Subscribe(func(ev Event) { got <- struct{}{} })
	for i := 0; i < 2; i++ {
		if _, err := c.Call(ctx, "Emit", nil, ""); err != nil {
			t.Fatal(err)
		}
		select {
		case <-got:
		case <-time.After(2 * time.Second):
			t.Fatal("dispatcher stopped after panic")
		}
	}
}

// 件数の上限に達していなくても、合計バイト数の上限を超えたら古いものから捨てる
// （大きなメッセージが件数 × 1 メッセージの上限まで溜まらない）。
func TestEventQueueByteBound(t *testing.T) {
	const maxBytes = 64 << 10
	c, p := newPair(t, Options{EventQueue: 1024, MaxQueueBytes: maxBytes}, echoHandler)
	block := make(chan struct{})
	var delivered atomic.Int64
	c.Subscribe(func(ev Event) {
		<-block
		delivered.Add(1)
	})
	big := strings.Repeat("x", 16<<10)
	for i := 0; i < 64; i++ {
		p.send(map[string]any{"method": "Big.event", "params": map[string]any{"i": i, "pad": big}})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := c.Call(ctx, "Browser.getVersion", nil, ""); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	qlen, qbytes := c.qlen, c.qbytes
	c.mu.Unlock()
	if qbytes > maxBytes {
		t.Fatalf("queued bytes %d exceed bound %d (len %d)", qbytes, maxBytes, qlen)
	}
	if qlen >= 64 || c.Dropped() == 0 {
		t.Fatalf("expected drops by byte bound: len=%d dropped=%d", qlen, c.Dropped())
	}
	close(block)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		n, b := c.qlen, c.qbytes
		c.mu.Unlock()
		if n == 0 {
			if b != 0 {
				t.Fatalf("byte accounting drifted: %d bytes with empty queue", b)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("queue not drained")
}
