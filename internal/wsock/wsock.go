// Package wsock は RFC 6455 WebSocket の最小実装。
//
// 対応範囲:
//   - サーバー側のアップグレード（net/http の Hijack を使う）と、テスト用のクライアント接続（ws:// のみ）
//   - テキスト／バイナリフレーム、継続フレーム、ping/pong（ping には自動で pong を返す）、クローズハンドシェイク
//   - マスクの規則（クライアント→サーバーは必ずマスク、サーバー→クライアントはマスクしない。違反は 1002 で切断）
//   - 受信メッセージの最大サイズ（既定 64MB、SetMaxMessageSize で変更。超過は 1009 で切断）
//   - 拡張は一切受け入れない（permessage-deflate を要求されても応答に含めないので、相手は圧縮を使えない）
//
// 書き込みは goroutine 安全。読み込みは同時に 1 つの goroutine からだけ行う前提（内部でも直列化する）。
package wsock

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// DefaultMaxMessageSize は受信メッセージの既定上限（64MB）。
const DefaultMaxMessageSize int64 = 64 << 20

// closeWait は自分からクローズを送ったあと、相手のクローズ応答を待つ最大時間。
// Close 時に詰まっている書き込みを打ち切るまでの時間にも使う。
const closeWait = time.Second

// readChunk はフレームの payload を読むときに一度に確保する最大バイト数。
// ヘッダの長さ表記だけで上限いっぱいのメモリを確保させないよう、届いた分だけ伸ばす。
const readChunk = 1 << 20

const (
	opContinuation byte = 0x0
	opText         byte = 0x1
	opBinary       byte = 0x2
	opClose        byte = 0x8
	opPing         byte = 0x9
	opPong         byte = 0xA
)

// クローズコード（RFC 6455 7.4.1）。
const (
	CloseNormal          = 1000
	CloseGoingAway       = 1001
	CloseProtocolError   = 1002
	CloseUnsupportedData = 1003
	CloseNoStatus        = 1005
	CloseInvalidPayload  = 1007
	ClosePolicyViolation = 1008
	CloseMessageTooBig   = 1009
	CloseInternalError   = 1011
)

const acceptGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// ErrClosed は自分が既に閉じた接続への操作で返す。
var ErrClosed = errors.New("wsock: connection closed")

// CloseError は相手からクローズフレームを受け取った（またはプロトコル違反で切断した）ことを表す。
type CloseError struct {
	Code   int
	Reason string
}

func (e *CloseError) Error() string {
	if e.Reason == "" {
		return fmt.Sprintf("wsock: closed with code %d", e.Code)
	}
	return fmt.Sprintf("wsock: closed with code %d: %s", e.Code, e.Reason)
}

// HandshakeError はクライアント接続時にサーバーが 101 以外を返したことを表す。
type HandshakeError struct {
	StatusCode int
	Message    string
}

func (e *HandshakeError) Error() string {
	return fmt.Sprintf("wsock: handshake failed: status %d: %s", e.StatusCode, e.Message)
}

// Conn は 1 本の WebSocket 接続。
type Conn struct {
	nc       net.Conn
	br       *bufio.Reader
	isClient bool
	maxMsg   atomic.Int64

	readMu       sync.Mutex
	readerActive atomic.Int32

	wmu       sync.Mutex
	closeSent bool // wmu で保護
	// wbroken はフレームの途中で書き込みが失敗した（ストリームが壊れた）ことを表す。wmu で保護。
	wbroken bool
	// closing は Close が始まったことを表す。以後の通常の書き込みと期限の変更は受け付けない。
	closing atomic.Bool

	closeRecvOnce sync.Once
	closeRecv     chan struct{} // 相手のクローズフレームを受け取ったら閉じる
	closeOnce     sync.Once
	closed        atomic.Bool
}

func newConn(nc net.Conn, br *bufio.Reader, isClient bool) *Conn {
	if br == nil {
		br = bufio.NewReaderSize(nc, 32<<10)
	}
	c := &Conn{nc: nc, br: br, isClient: isClient, closeRecv: make(chan struct{})}
	c.maxMsg.Store(DefaultMaxMessageSize)
	return c
}

// SetMaxMessageSize は受信メッセージの上限バイト数を設定する（0 以下は既定値）。
func (c *Conn) SetMaxMessageSize(n int64) {
	if n <= 0 {
		n = DefaultMaxMessageSize
	}
	c.maxMsg.Store(n)
}

// SetReadDeadline は下位接続の読み込み期限を設定する。
func (c *Conn) SetReadDeadline(t time.Time) error { return c.nc.SetReadDeadline(t) }

// SetWriteDeadline は下位接続の書き込み期限を設定する。
// 書き込みと同じロックで直列化するので、ほかの goroutine の書き込み中は待たされる。
// Close が始まったあとは期限を変えない（Close が設定した打ち切り期限を延ばさないため）。
func (c *Conn) SetWriteDeadline(t time.Time) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.closing.Load() || c.closeSent || c.closed.Load() {
		return ErrClosed
	}
	return c.nc.SetWriteDeadline(t)
}

// RemoteAddr は相手のアドレス。
func (c *Conn) RemoteAddr() net.Addr { return c.nc.RemoteAddr() }

// LocalAddr は自分のアドレス。
func (c *Conn) LocalAddr() net.Addr { return c.nc.LocalAddr() }

type frameHeader struct {
	fin    bool
	rsv    byte
	op     byte
	masked bool
	length int64
	mask   [4]byte
}

func (c *Conn) readHeader() (frameHeader, error) {
	var h frameHeader
	var b [8]byte
	if _, err := io.ReadFull(c.br, b[:2]); err != nil {
		return h, err
	}
	h.fin = b[0]&0x80 != 0
	h.rsv = (b[0] >> 4) & 0x7
	h.op = b[0] & 0x0F
	h.masked = b[1]&0x80 != 0
	l := int64(b[1] & 0x7F)
	switch l {
	case 126:
		if _, err := io.ReadFull(c.br, b[:2]); err != nil {
			return h, err
		}
		l = int64(binary.BigEndian.Uint16(b[:2]))
	case 127:
		if _, err := io.ReadFull(c.br, b[:8]); err != nil {
			return h, err
		}
		u := binary.BigEndian.Uint64(b[:8])
		if u>>63 != 0 {
			return h, &CloseError{Code: CloseProtocolError, Reason: "invalid payload length"}
		}
		l = int64(u)
	}
	h.length = l
	if h.masked {
		if _, err := io.ReadFull(c.br, h.mask[:]); err != nil {
			return h, err
		}
	}
	return h, nil
}

func maskBytes(key [4]byte, p []byte) {
	for i := range p {
		p[i] ^= key[i&3]
	}
}

// ReadMessage は次のデータメッセージ（テキストまたはバイナリ）を返す。
// 制御フレームは内部で処理する（ping には pong を返し、クローズには応答してから *CloseError を返す）。
func (c *Conn) ReadMessage() ([]byte, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	c.readerActive.Add(1)
	defer c.readerActive.Add(-1)

	var msg []byte
	var msgOp byte
	inMsg := false
	for {
		h, err := c.readHeader()
		if err != nil {
			return nil, c.readFailed(err)
		}
		if h.rsv != 0 {
			return nil, c.fail(CloseProtocolError, "reserved bits set")
		}
		// サーバーはマスク付きのみ、クライアントはマスクなしのみ受け付ける。
		if h.masked == c.isClient {
			return nil, c.fail(CloseProtocolError, "invalid masking")
		}
		if h.op >= 0x8 {
			if !h.fin || h.length > 125 {
				return nil, c.fail(CloseProtocolError, "invalid control frame")
			}
			payload := make([]byte, h.length)
			if _, err := io.ReadFull(c.br, payload); err != nil {
				return nil, c.readFailed(err)
			}
			if h.masked {
				maskBytes(h.mask, payload)
			}
			switch h.op {
			case opPing:
				if err := c.writeFrame(opPong, payload); err != nil && !errors.Is(err, ErrClosed) {
					return nil, c.readFailed(err)
				}
			case opPong:
				// 応答不要。
			case opClose:
				return nil, c.handleClose(payload)
			default:
				return nil, c.fail(CloseProtocolError, "unknown control opcode")
			}
			continue
		}
		switch h.op {
		case opText, opBinary:
			if inMsg {
				return nil, c.fail(CloseProtocolError, "expected continuation frame")
			}
			inMsg = true
			msgOp = h.op
		case opContinuation:
			if !inMsg {
				return nil, c.fail(CloseProtocolError, "unexpected continuation frame")
			}
		default:
			return nil, c.fail(CloseProtocolError, "unknown data opcode")
		}
		// len(msg) は常に上限以下なので、引き算の形にすれば h.length が巨大（最大 2^63-1）でも溢れない。
		if h.length > c.maxMsg.Load()-int64(len(msg)) {
			return nil, c.fail(CloseMessageTooBig, "message too big")
		}
		start := len(msg)
		for remaining := h.length; remaining > 0; {
			n := remaining
			if n > readChunk {
				n = readChunk
			}
			msg = append(msg, make([]byte, n)...)
			if _, err := io.ReadFull(c.br, msg[len(msg)-int(n):]); err != nil {
				return nil, c.readFailed(err)
			}
			remaining -= n
		}
		if h.masked {
			maskBytes(h.mask, msg[start:])
		}
		if h.fin {
			if msgOp == opText && !utf8.Valid(msg) {
				return nil, c.fail(CloseInvalidPayload, "invalid utf-8")
			}
			if msg == nil {
				msg = []byte{}
			}
			return msg, nil
		}
	}
}

// readFailed は読み込みエラーを整理して返す（プロトコル違反なら相手に通知して閉じる）。
func (c *Conn) readFailed(err error) error {
	var ce *CloseError
	if errors.As(err, &ce) {
		return c.fail(ce.Code, ce.Reason)
	}
	if c.closed.Load() {
		return ErrClosed
	}
	c.closeNow()
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return io.EOF
	}
	return err
}

// fail はクローズフレームを送ってから接続を閉じ、*CloseError を返す。
func (c *Conn) fail(code int, reason string) error {
	c.beginClose()
	_ = c.writeClose(code, reason)
	c.closeNow()
	return &CloseError{Code: code, Reason: reason}
}

func (c *Conn) handleClose(payload []byte) error {
	c.closeRecvOnce.Do(func() { close(c.closeRecv) })
	code := CloseNoStatus
	reason := ""
	switch {
	case len(payload) == 1:
		return c.fail(CloseProtocolError, "invalid close payload")
	case len(payload) >= 2:
		code = int(binary.BigEndian.Uint16(payload[:2]))
		reason = string(payload[2:])
		if !utf8.ValidString(reason) {
			return c.fail(CloseProtocolError, "invalid close reason")
		}
		if !validCloseCode(code) {
			return c.fail(CloseProtocolError, "invalid close code")
		}
	}
	// 相手からのクローズには同じコードで応答する（自分が先に送っていれば送らない）。
	reply := code
	if reply == CloseNoStatus {
		reply = CloseNormal
	}
	c.beginClose()
	_ = c.writeClose(reply, "")
	c.closeNow()
	return &CloseError{Code: code, Reason: reason}
}

func validCloseCode(code int) bool {
	switch {
	case code >= 3000 && code <= 4999:
		return true
	case code == 1000, code == 1001, code == 1002, code == 1003, code == 1007, code == 1008,
		code == 1009, code == 1010, code == 1011:
		return true
	}
	return false
}

// WriteMessage はテキストメッセージを 1 フレームで送る（goroutine 安全）。
func (c *Conn) WriteMessage(p []byte) error { return c.writeFrame(opText, p) }

// WriteBinary はバイナリメッセージを 1 フレームで送る（goroutine 安全）。
func (c *Conn) WriteBinary(p []byte) error { return c.writeFrame(opBinary, p) }

// Ping は ping フレームを送る（payload は 125 バイト以下）。
func (c *Conn) Ping(payload []byte) error {
	if len(payload) > 125 {
		return errors.New("wsock: ping payload too long")
	}
	return c.writeFrame(opPing, payload)
}

func (c *Conn) writeFrame(op byte, p []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.closeSent || c.closed.Load() || c.closing.Load() || c.wbroken {
		return ErrClosed
	}
	err := c.writeFrameLocked(op, p)
	if err != nil {
		c.wbroken = true
	}
	return err
}

func (c *Conn) writeFrameLocked(op byte, p []byte) error {
	var hdr [14]byte
	hdr[0] = 0x80 | op
	n := 2
	l := len(p)
	switch {
	case l <= 125:
		hdr[1] = byte(l)
	case l <= 0xFFFF:
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(l))
		n = 4
	default:
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(l))
		n = 10
	}
	if !c.isClient {
		bufs := net.Buffers{hdr[:n], p}
		_, err := bufs.WriteTo(c.nc)
		return err
	}
	// クライアントは毎フレーム新しいマスクキーでマスクする（呼び出し元の slice は書き換えない）。
	hdr[1] |= 0x80
	var key [4]byte
	if _, err := rand.Read(key[:]); err != nil {
		return err
	}
	copy(hdr[n:n+4], key[:])
	n += 4
	buf := make([]byte, n+l)
	copy(buf, hdr[:n])
	copy(buf[n:], p)
	maskBytes(key, buf[n:])
	_, err := c.nc.Write(buf)
	return err
}

func (c *Conn) writeClose(code int, reason string) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.closeSent || c.closed.Load() {
		return nil
	}
	c.closeSent = true
	if c.wbroken {
		// 前の書き込みがフレームの途中で失敗している。続けてクローズフレームを書いても相手は解釈できない。
		return ErrClosed
	}
	if len(reason) > 123 {
		reason = reason[:123]
	}
	payload := make([]byte, 2+len(reason))
	binary.BigEndian.PutUint16(payload, uint16(code))
	copy(payload[2:], reason)
	_ = c.nc.SetWriteDeadline(time.Now().Add(closeWait))
	err := c.writeFrameLocked(opClose, payload)
	if err != nil {
		c.wbroken = true
	}
	return err
}

// beginClose はクローズを始める印を立て、書き込み期限を closeWait 後に縮める。
// 先に closing を立ててから期限を縮めるので、相手の受信停止で詰まっている書き込みは closeWait で失敗して
// wmu を手放し、以後の書き込みと SetWriteDeadline は closing を見て何もしない（期限を延ばされない）。
func (c *Conn) beginClose() {
	c.closing.Store(true)
	_ = c.nc.SetWriteDeadline(time.Now().Add(closeWait))
}

func (c *Conn) closeNow() {
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		_ = c.nc.Close()
	})
}

// Close は正常終了（1000）のクローズフレームを送って接続を閉じる。
// 読み込み中の goroutine がいる場合は、相手のクローズ応答を最大 1 秒待ってから下位接続を閉じる。
// 相手が受信を止めていて書き込みが詰まっていても、その書き込みを最大 1 秒で打ち切って戻る。
func (c *Conn) Close() error { return c.CloseWithCode(CloseNormal, "") }

// CloseWithCode は指定コードでクローズする。
func (c *Conn) CloseWithCode(code int, reason string) error {
	if c.closed.Load() {
		return nil
	}
	c.beginClose()
	if err := c.writeClose(code, reason); err != nil {
		// クローズフレームを送れなかったので、相手の応答は来ない。
		c.closeNow()
		return nil
	}
	if c.readerActive.Load() > 0 {
		t := time.NewTimer(closeWait)
		select {
		case <-c.closeRecv:
		case <-t.C:
		}
		t.Stop()
	}
	c.closeNow()
	return nil
}

func headerHasToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

func acceptKey(key string) string {
	sum := sha1.Sum([]byte(key + acceptGUID))
	return base64.StdEncoding.EncodeToString(sum[:])
}

// Upgrade は HTTP リクエストを WebSocket にアップグレードする。
// check が false を返したら 403 を返す（Origin の検査などに使う）。拡張とサブプロトコルは受け入れない。
// 失敗時は HTTP 応答を書いたうえでエラーを返す。
func Upgrade(w http.ResponseWriter, r *http.Request, check func(*http.Request) bool) (*Conn, error) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return nil, errors.New("wsock: method not GET")
	}
	if !headerHasToken(r.Header, "Connection", "upgrade") || !headerHasToken(r.Header, "Upgrade", "websocket") {
		http.Error(w, "websocket upgrade required", http.StatusBadRequest)
		return nil, errors.New("wsock: not a websocket upgrade request")
	}
	if r.Header.Get("Sec-WebSocket-Version") != "13" {
		w.Header().Set("Sec-WebSocket-Version", "13")
		http.Error(w, "unsupported websocket version", http.StatusUpgradeRequired)
		return nil, errors.New("wsock: unsupported version")
	}
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if raw, err := base64.StdEncoding.DecodeString(key); err != nil || len(raw) != 16 {
		http.Error(w, "invalid Sec-WebSocket-Key", http.StatusBadRequest)
		return nil, errors.New("wsock: invalid key")
	}
	if check != nil && !check(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return nil, errors.New("wsock: request rejected by check")
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijack not supported", http.StatusInternalServerError)
		return nil, errors.New("wsock: response writer does not support hijack")
	}
	nc, brw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	_ = nc.SetDeadline(time.Time{})
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + acceptKey(key) + "\r\n\r\n"
	_ = nc.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if _, err := nc.Write([]byte(resp)); err != nil {
		_ = nc.Close()
		return nil, err
	}
	_ = nc.SetWriteDeadline(time.Time{})
	return newConn(nc, brw.Reader, false), nil
}

// DialOptions はクライアント接続の設定。
type DialOptions struct {
	// Header は追加のリクエストヘッダ（Origin や Host の上書きなど、テスト用）。
	Header http.Header
	// MaxMessageSize は受信メッセージの上限（0 は既定値）。
	MaxMessageSize int64
}

// Dial は ws:// の URL に接続する。
func Dial(ctx context.Context, rawURL string) (*Conn, error) {
	return DialOptions{}.Dial(ctx, rawURL)
}

// Dial は設定付きで ws:// の URL に接続する。
func (o DialOptions) Dial(ctx context.Context, rawURL string) (*Conn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "ws" {
		return nil, fmt.Errorf("wsock: unsupported scheme %q (ws only)", u.Scheme)
	}
	hostport := u.Host
	if u.Port() == "" {
		hostport = net.JoinHostPort(u.Hostname(), "80")
	}
	var d net.Dialer
	nc, err := d.DialContext(ctx, "tcp", hostport)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = nc.Close()
		}
	}()
	if dl, has := ctx.Deadline(); has {
		_ = nc.SetDeadline(dl)
	} else {
		_ = nc.SetDeadline(time.Now().Add(30 * time.Second))
	}
	var kb [16]byte
	if _, err := rand.Read(kb[:]); err != nil {
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(kb[:])
	path := u.RequestURI()
	host := u.Host
	if o.Header != nil && o.Header.Get("Host") != "" {
		host = o.Header.Get("Host")
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "GET %s HTTP/1.1\r\n", path)
	fmt.Fprintf(&sb, "Host: %s\r\n", host)
	sb.WriteString("Upgrade: websocket\r\nConnection: Upgrade\r\n")
	fmt.Fprintf(&sb, "Sec-WebSocket-Key: %s\r\n", key)
	sb.WriteString("Sec-WebSocket-Version: 13\r\n")
	for k, vs := range o.Header {
		if strings.EqualFold(k, "Host") {
			continue
		}
		for _, v := range vs {
			fmt.Fprintf(&sb, "%s: %s\r\n", k, v)
		}
	}
	sb.WriteString("\r\n")
	if _, err := io.WriteString(nc, sb.String()); err != nil {
		return nil, err
	}
	br := bufio.NewReaderSize(nc, 32<<10)
	req := &http.Request{Method: http.MethodGet, URL: u}
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		_ = resp.Body.Close()
		return nil, &HandshakeError{StatusCode: resp.StatusCode, Message: strings.TrimSpace(string(body))}
	}
	if !headerHasToken(resp.Header, "Upgrade", "websocket") || !headerHasToken(resp.Header, "Connection", "upgrade") {
		return nil, errors.New("wsock: invalid upgrade response headers")
	}
	if resp.Header.Get("Sec-WebSocket-Accept") != acceptKey(key) {
		return nil, errors.New("wsock: invalid Sec-WebSocket-Accept")
	}
	if resp.Header.Get("Sec-WebSocket-Extensions") != "" {
		return nil, errors.New("wsock: server negotiated an extension that was not offered")
	}
	_ = nc.SetDeadline(time.Time{})
	c := newConn(nc, br, true)
	if o.MaxMessageSize > 0 {
		c.SetMaxMessageSize(o.MaxMessageSize)
	}
	ok = true
	return c, nil
}
