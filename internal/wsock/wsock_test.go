package wsock

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// echoServer は受け取ったメッセージをそのまま返すサーバー。serverErr にサーバー側の読み込みエラーを流す。
func echoServer(t *testing.T, maxMsg int64) (*httptest.Server, chan error) {
	t.Helper()
	errCh := make(chan error, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := Upgrade(w, r, func(r *http.Request) bool { return r.Header.Get("Origin") != "http://evil.example" })
		if err != nil {
			return
		}
		if maxMsg > 0 {
			c.SetMaxMessageSize(maxMsg)
		}
		for {
			msg, err := c.ReadMessage()
			if err != nil {
				errCh <- err
				return
			}
			if err := c.WriteMessage(msg); err != nil {
				errCh <- err
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv, errCh
}

func wsURL(srv *httptest.Server) string { return "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws" }

func ctx5(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestEchoSizes(t *testing.T) {
	srv, _ := echoServer(t, 0)
	c, err := Dial(ctx5(t), wsURL(srv))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for _, n := range []int{0, 1, 125, 126, 65535, 65536, 300000, 2*readChunk + 3} {
		msg := bytes.Repeat([]byte("a"), n)
		if err := c.WriteMessage(msg); err != nil {
			t.Fatal(err)
		}
		got, err := c.ReadMessage()
		if err != nil {
			t.Fatalf("size %d: %v", n, err)
		}
		if !bytes.Equal(got, msg) {
			t.Fatalf("size %d: echo mismatch (got %d bytes)", n, len(got))
		}
	}
}

func TestConcurrentWrites(t *testing.T) {
	srv, _ := echoServer(t, 0)
	c, err := Dial(ctx5(t), wsURL(srv))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	const workers, per = 8, 50
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < per; i++ {
				if err := c.WriteMessage([]byte(fmt.Sprintf("w%d-%d-%s", w, i, strings.Repeat("x", 200+i)))); err != nil {
					t.Error(err)
					return
				}
			}
		}(w)
	}
	seen := map[string]bool{}
	for i := 0; i < workers*per; i++ {
		msg, err := c.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		seen[string(msg)] = true
	}
	wg.Wait()
	if len(seen) != workers*per {
		t.Fatalf("distinct messages = %d, want %d", len(seen), workers*per)
	}
}

func TestCheckRejects403(t *testing.T) {
	srv, _ := echoServer(t, 0)
	_, err := DialOptions{Header: http.Header{"Origin": {"http://evil.example"}}}.Dial(ctx5(t), wsURL(srv))
	var he *HandshakeError
	if !errors.As(err, &he) || he.StatusCode != http.StatusForbidden {
		t.Fatalf("err = %v, want 403 HandshakeError", err)
	}
}

// rawClient は手書きのフレームを送るためのテスト用クライアント。
type rawClient struct {
	nc   net.Conn
	br   *bufio.Reader
	resp *http.Response
}

func dialRaw(t *testing.T, srv *httptest.Server, extra string) *rawClient {
	t.Helper()
	nc, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { nc.Close() })
	_ = nc.SetDeadline(time.Now().Add(5 * time.Second))
	var kb [16]byte
	_, _ = rand.Read(kb[:])
	key := base64.StdEncoding.EncodeToString(kb[:])
	req := "GET /ws HTTP/1.1\r\nHost: " + strings.TrimPrefix(srv.URL, "http://") +
		"\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: " + key + "\r\n" + extra + "\r\n"
	if _, err := io.WriteString(nc, req); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(nc)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 101 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if resp.Header.Get("Sec-WebSocket-Accept") != acceptKey(key) {
		t.Fatal("bad accept")
	}
	return &rawClient{nc: nc, br: br, resp: resp}
}

func (r *rawClient) frame(t *testing.T, fin bool, op byte, payload []byte, masked bool) {
	t.Helper()
	b0 := op
	if fin {
		b0 |= 0x80
	}
	hdr := []byte{b0}
	mbit := byte(0)
	if masked {
		mbit = 0x80
	}
	switch {
	case len(payload) <= 125:
		hdr = append(hdr, mbit|byte(len(payload)))
	case len(payload) <= 0xFFFF:
		hdr = append(hdr, mbit|126, byte(len(payload)>>8), byte(len(payload)))
	default:
		var l [8]byte
		binary.BigEndian.PutUint64(l[:], uint64(len(payload)))
		hdr = append(hdr, mbit|127)
		hdr = append(hdr, l[:]...)
	}
	p := append([]byte(nil), payload...)
	if masked {
		key := [4]byte{1, 2, 3, 4}
		hdr = append(hdr, key[:]...)
		maskBytes(key, p)
	}
	if _, err := r.nc.Write(append(hdr, p...)); err != nil {
		t.Fatal(err)
	}
}

// readFrame はサーバーからのフレームを 1 つ読む。
func (r *rawClient) readFrame(t *testing.T) (byte, []byte) {
	t.Helper()
	var b [2]byte
	if _, err := io.ReadFull(r.br, b[:]); err != nil {
		t.Fatalf("read frame: %v", err)
	}
	if b[1]&0x80 != 0 {
		t.Fatal("server frame must not be masked")
	}
	l := int(b[1] & 0x7F)
	switch l {
	case 126:
		var e [2]byte
		_, _ = io.ReadFull(r.br, e[:])
		l = int(binary.BigEndian.Uint16(e[:]))
	case 127:
		var e [8]byte
		_, _ = io.ReadFull(r.br, e[:])
		l = int(binary.BigEndian.Uint64(e[:]))
	}
	p := make([]byte, l)
	if _, err := io.ReadFull(r.br, p); err != nil {
		t.Fatal(err)
	}
	return b[0] & 0x0F, p
}

func TestFragmentedWithInterleavedPing(t *testing.T) {
	srv, _ := echoServer(t, 0)
	rc := dialRaw(t, srv, "")
	rc.frame(t, false, opText, []byte("hel"), true)
	rc.frame(t, true, opPing, []byte("p1"), true)
	rc.frame(t, false, opContinuation, []byte("lo "), true)
	rc.frame(t, true, opContinuation, []byte("world"), true)
	op, p := rc.readFrame(t)
	if op != opPong || string(p) != "p1" {
		t.Fatalf("got op=%x payload=%q, want pong p1", op, p)
	}
	op, p = rc.readFrame(t)
	if op != opText || string(p) != "hello world" {
		t.Fatalf("got op=%x payload=%q", op, p)
	}
}

func expectClose(t *testing.T, rc *rawClient, errCh chan error, code int) {
	t.Helper()
	op, p := rc.readFrame(t)
	if op != opClose || len(p) < 2 || int(binary.BigEndian.Uint16(p)) != code {
		t.Fatalf("got op=%x payload=%v, want close %d", op, p, code)
	}
	select {
	case err := <-errCh:
		var ce *CloseError
		if !errors.As(err, &ce) || ce.Code != code {
			t.Fatalf("server err = %v, want CloseError %d", err, code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("server did not report error")
	}
}

func TestUnmaskedClientFrameRejected(t *testing.T) {
	srv, errCh := echoServer(t, 0)
	rc := dialRaw(t, srv, "")
	rc.frame(t, true, opText, []byte("hi"), false)
	expectClose(t, rc, errCh, CloseProtocolError)
}

func TestReservedBitsRejected(t *testing.T) {
	srv, errCh := echoServer(t, 0)
	rc := dialRaw(t, srv, "")
	rc.frame(t, true, opText|0x40, []byte("hi"), true) // RSV1（圧縮ビット）
	expectClose(t, rc, errCh, CloseProtocolError)
}

func TestMessageTooBig(t *testing.T) {
	srv, errCh := echoServer(t, 1024)
	rc := dialRaw(t, srv, "")
	rc.frame(t, false, opText, bytes.Repeat([]byte("a"), 800), true)
	rc.frame(t, true, opContinuation, bytes.Repeat([]byte("a"), 800), true)
	expectClose(t, rc, errCh, CloseMessageTooBig)
}

func TestInvalidUTF8(t *testing.T) {
	srv, errCh := echoServer(t, 0)
	rc := dialRaw(t, srv, "")
	rc.frame(t, true, opText, []byte{0xff, 0xfe}, true)
	expectClose(t, rc, errCh, CloseInvalidPayload)
}

func TestUnexpectedContinuation(t *testing.T) {
	srv, errCh := echoServer(t, 0)
	rc := dialRaw(t, srv, "")
	rc.frame(t, true, opContinuation, []byte("x"), true)
	expectClose(t, rc, errCh, CloseProtocolError)
}

func TestDeflateRefused(t *testing.T) {
	srv, _ := echoServer(t, 0)
	rc := dialRaw(t, srv, "Sec-WebSocket-Extensions: permessage-deflate; client_max_window_bits\r\n")
	if ext := rc.resp.Header.Get("Sec-WebSocket-Extensions"); ext != "" {
		t.Fatalf("server accepted extension %q", ext)
	}
	rc.frame(t, true, opText, []byte("plain"), true)
	op, p := rc.readFrame(t)
	if op != opText || string(p) != "plain" {
		t.Fatalf("got %x %q", op, p)
	}
}

func TestCloseHandshakeFromClient(t *testing.T) {
	srv, errCh := echoServer(t, 0)
	c, err := Dial(ctx5(t), wsURL(srv))
	if err != nil {
		t.Fatal(err)
	}
	// 読み込み中の goroutine がいる状態で Close し、サーバーの応答を受けて終わることを確認する。
	readDone := make(chan error, 1)
	go func() {
		_, err := c.ReadMessage()
		readDone <- err
	}()
	time.Sleep(50 * time.Millisecond)
	start := time.Now()
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 900*time.Millisecond {
		t.Fatalf("close took %v (server reply not observed)", d)
	}
	select {
	case err := <-errCh:
		var ce *CloseError
		if !errors.As(err, &ce) || ce.Code != CloseNormal {
			t.Fatalf("server err = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("server did not see close")
	}
	if err := <-readDone; err == nil {
		t.Fatal("reader should fail after close")
	}
	if err := c.WriteMessage([]byte("x")); !errors.Is(err, ErrClosed) {
		t.Fatalf("write after close = %v", err)
	}
}

func TestClientRejectsMaskedServerFrame(t *testing.T) {
	// サーバーがマスク付きフレームを送ったらクライアントは 1002 で切る。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj := w.(http.Hijacker)
		key := r.Header.Get("Sec-WebSocket-Key")
		nc, _, err := hj.Hijack()
		if err != nil {
			return
		}
		defer nc.Close()
		io.WriteString(nc, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: "+acceptKey(key)+"\r\n\r\n")
		nc.Write([]byte{0x81, 0x82, 1, 2, 3, 4, 'h' ^ 1, 'i' ^ 2})
		time.Sleep(500 * time.Millisecond)
	}))
	defer srv.Close()
	c, err := Dial(ctx5(t), wsURL(srv))
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.ReadMessage()
	var ce *CloseError
	if !errors.As(err, &ce) || ce.Code != CloseProtocolError {
		t.Fatalf("err = %v, want 1002", err)
	}
}

func TestServerPingClientAutoPong(t *testing.T) {
	gotPong := make(chan []byte, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := Upgrade(w, r, nil)
		if err != nil {
			return
		}
		// サーバー側から ping を送り、pong は ReadMessage 内で処理される（ここでは raw で確認できないので
		// クライアントが応答した後にテキストを送り返すことで疎通を確かめる）。
		if err := c.Ping([]byte("hb")); err != nil {
			return
		}
		msg, err := c.ReadMessage()
		if err == nil {
			gotPong <- msg
		}
		c.Close()
	}))
	defer srv.Close()
	c, err := Dial(ctx5(t), wsURL(srv))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	go func() {
		// ping を受けて自動で pong を返したあと、テキストを送る。
		time.Sleep(50 * time.Millisecond)
		_ = c.WriteMessage([]byte("after-ping"))
		_, _ = c.ReadMessage()
	}()
	select {
	case m := <-gotPong:
		if string(m) != "after-ping" {
			t.Fatalf("got %q", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timeout")
	}
}

func TestUpgradeRejectsBadRequests(t *testing.T) {
	srv, _ := echoServer(t, 0)
	// Upgrade ヘッダのない通常の GET は 400。
	resp, err := http.Get(srv.URL + "/ws")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	// バージョン違いは 426。
	req, _ := http.NewRequest("GET", srv.URL+"/ws", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "8")
	req.Header.Set("Sec-WebSocket-Key", base64.StdEncoding.EncodeToString(make([]byte, 16)))
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUpgradeRequired {
		t.Fatalf("status = %d", resp.StatusCode)
	}
}

// 回帰: 継続フレームの長さ表記が巨大（2^63-1）だと、上限判定の足し算が溢れて判定をすり抜け、
// make([]byte, 2^63-1) で panic していた。1009 で切断されることを確かめる。
func TestContinuationLengthOverflowRejected(t *testing.T) {
	srv, errCh := echoServer(t, 1024)
	rc := dialRaw(t, srv, "")
	rc.frame(t, false, opText, []byte("a"), true)
	hdr := []byte{opContinuation | 0x80, 0x80 | 127, 0x7F, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 1, 2, 3, 4}
	if _, err := rc.nc.Write(hdr); err != nil {
		t.Fatal(err)
	}
	expectClose(t, rc, errCh, CloseMessageTooBig)
}

// 回帰: 相手が受信を止めて書き込みが詰まっていると、Close が書き込みロックを取れずに戻らなかった。
// 詰まった書き込みを打ち切って、短時間で戻ることを確かめる。
func TestCloseDoesNotHangOnStuckWriter(t *testing.T) {
	a, b := net.Pipe() // 同期パイプ。b を読まないので a への書き込みは期限まで戻らない。
	t.Cleanup(func() { a.Close(); b.Close() })
	c := newConn(a, nil, false)
	writeErr := make(chan error, 1)
	go func() { writeErr <- c.WriteMessage(make([]byte, 64<<10)) }()
	time.Sleep(50 * time.Millisecond) // 書き込みが wmu を持ったまま詰まるのを待つ
	closed := make(chan struct{})
	start := time.Now()
	go func() {
		_ = c.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close hung while a write was blocked")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("Close took %v", d)
	}
	select {
	case err := <-writeErr:
		if err == nil {
			t.Fatal("blocked write should fail after Close")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("blocked write did not return")
	}
	if err := c.SetWriteDeadline(time.Now().Add(time.Hour)); !errors.Is(err, ErrClosed) {
		t.Fatalf("SetWriteDeadline after Close = %v", err)
	}
	if err := c.WriteMessage([]byte("x")); !errors.Is(err, ErrClosed) {
		t.Fatalf("write after Close = %v", err)
	}
}

// 回帰: 書き込みが詰まっている間にプロトコル違反を受けると、fail がクローズフレームを書こうとして
// 書き込みロックを待ち続け、ReadMessage が戻らなかった。
func TestProtocolErrorDoesNotHangOnStuckWriter(t *testing.T) {
	a, b := net.Pipe()
	t.Cleanup(func() { a.Close(); b.Close() })
	c := newConn(a, nil, false)
	go func() { _ = c.WriteMessage(make([]byte, 64<<10)) }() // b が読まないので詰まる
	time.Sleep(50 * time.Millisecond)
	go func() { _, _ = b.Write([]byte{0x81, 0x02, 'h', 'i'}) }() // マスクなし = クライアントの違反
	done := make(chan error, 1)
	go func() {
		_, err := c.ReadMessage()
		done <- err
	}()
	select {
	case err := <-done:
		var ce *CloseError
		if !errors.As(err, &ce) || ce.Code != CloseProtocolError {
			t.Fatalf("err = %v, want 1002", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ReadMessage hung on protocol error while a write was blocked")
	}
}
