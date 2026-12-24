// Package ipc は CLI と daemon の間の Unix Domain Socket 上のプロトコルを定義する。
// 1 行 1 メッセージの JSON（改行区切り）。管理用 API はネットワークに公開しない。
package ipc

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Request は CLI から daemon への要求。
type Request struct {
	Op      string          `json:"op"`
	JobID   int64           `json:"job_id,omitempty"`
	Submit  *SubmitRequest  `json:"submit,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Wait    bool            `json:"wait,omitempty"`
	Follow  bool            `json:"follow,omitempty"`
	Limit   int             `json:"limit,omitempty"`
	Version string          `json:"version,omitempty"`
}

// SubmitRequest はジョブの投入。Env は依頼元の環境変数で、秘密情報を含みうるため
// daemon はログ・永続化に書かない（実行するプロセスに渡すだけ）。
type SubmitRequest struct {
	Cwd        string            `json:"cwd"`
	Argv       []string          `json:"argv"`           // 空なら Kind の既定コマンド（プロジェクト設定）を使う
	Args       []string          `json:"args,omitempty"` // Kind の既定コマンドに追加する引数
	Env        []string          `json:"env"`
	Kind       string            `json:"kind"`
	Mode       string            `json:"mode,omitempty"`
	Cold       bool              `json:"cold,omitempty"`
	Priority   int               `json:"priority,omitempty"`
	TimeoutSec int               `json:"timeout_sec,omitempty"`
	Exclusive  bool              `json:"exclusive,omitempty"`
	Force      bool              `json:"force,omitempty"`
	NoQueue    bool              `json:"no_queue,omitempty"`
	Async      bool              `json:"async,omitempty"`
	DryRun     bool              `json:"dry_run,omitempty"`
	Agent      string            `json:"agent,omitempty"`
	Session    string            `json:"session,omitempty"`
	ParentJob  int64             `json:"parent_job,omitempty"`
	Scope      string            `json:"scope,omitempty"`
	Label      string            `json:"label,omitempty"`
	Source     string            `json:"source,omitempty"` // cli / shim / hook / mcp
	Human      bool              `json:"human,omitempty"`  // 人間が明示的に要求した（優先度を上げる）
	Pin        bool              `json:"pin,omitempty"`
	Headed     bool              `json:"headed,omitempty"`
	Browser    string            `json:"browser,omitempty"`
	URL        string            `json:"url,omitempty"`
	Extra      map[string]string `json:"extra,omitempty"`
}

// Event は daemon から CLI への通知。
type Event struct {
	Type    string          `json:"type"`
	JobID   int64           `json:"job_id,omitempty"`
	Stream  string          `json:"stream,omitempty"` // stdout / stderr
	Data    []byte          `json:"data,omitempty"`   // 出力のバイト列（JSON では base64）
	Code    int             `json:"code,omitempty"`
	State   string          `json:"state,omitempty"`
	Message string          `json:"message,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// イベントの種類。
const (
	EvAccepted   = "accepted"  // ジョブ ID が決まった
	EvAttached   = "attached"  // Singleflight で既存ジョブに相乗り
	EvQueued     = "queued"    // 待機中（Message に理由）
	EvPreparing  = "preparing" // スナップショット・同期・依存関係
	EvStarted    = "started"
	EvOutput     = "output"
	EvExit       = "exit"       // Code・State が最終結果
	EvSuperseded = "superseded" // 新しい要求に置換された（Message に置換先）
	EvRejected   = "rejected"   // backpressure
	EvError      = "error"
	EvResult     = "result" // 汎用の応答（Payload）
	EvNotice     = "notice" // 警告などの通知
)

// Conn は 1 本の接続。書き込みはゴルーチン安全。
type Conn struct {
	c   net.Conn
	r   *bufio.Reader
	wmu sync.Mutex
}

// Wrap は net.Conn を包む。
func Wrap(c net.Conn) *Conn { return &Conn{c: c, r: bufio.NewReaderSize(c, 64*1024)} }

// Send は 1 メッセージを書く。
func (c *Conn) Send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_ = c.c.SetWriteDeadline(time.Now().Add(30 * time.Second))
	_, err = c.c.Write(b)
	return err
}

// maxLine は 1 メッセージの上限（環境変数の全量を含む投入に足りる大きさ）。
const maxLine = 16 << 20

// Recv は 1 メッセージを読む。
func (c *Conn) Recv(v any) error {
	line, err := readLine(c.r)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(line, v); err != nil {
		return err
	}
	return nil
}

func readLine(r *bufio.Reader) ([]byte, error) {
	var buf []byte
	for {
		chunk, isPrefix, err := r.ReadLine()
		if err != nil {
			return nil, err
		}
		buf = append(buf, chunk...)
		if len(buf) > maxLine {
			return nil, errors.New("ipc: message too large")
		}
		if !isPrefix {
			return buf, nil
		}
	}
}

// Close は接続を閉じる。
func (c *Conn) Close() error { return c.c.Close() }

// Raw は元の接続。
func (c *Conn) Raw() net.Conn { return c.c }

// Dial は daemon に接続する。
func Dial(socket string, timeout time.Duration) (*Conn, error) {
	c, err := net.DialTimeout("unix", socket, timeout)
	if err != nil {
		return nil, err
	}
	if !SameUser(c) {
		c.Close()
		return nil, errors.New("ipc: socket owner mismatch")
	}
	return Wrap(c), nil
}

// Listen はソケットを作る。親ディレクトリは 0700、ソケットは 0600 にする。
// 古いソケットファイルは、接続できない（daemon がいない）場合だけ削除する。
func Listen(socket string) (net.Listener, error) {
	if len(socket) >= 104 {
		return nil, errors.New("ipc: socket path too long")
	}
	dir := filepath.Dir(socket)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	// devpool 専用のディレクトリだけを 0700 にする（共有の一時ディレクトリの権限は変えない。ソケット自体は 0600）
	if filepath.Clean(dir) != filepath.Clean(os.TempDir()) {
		if err := os.Chmod(dir, 0o700); err != nil {
			return nil, err
		}
	}
	if fi, err := os.Lstat(socket); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return nil, errors.New("ipc: refusing to replace a non-socket")
		}
		if c, err := net.DialTimeout("unix", socket, 300*time.Millisecond); err == nil {
			c.Close()
			return nil, fmt.Errorf("another daemon is listening on %s", socket)
		}
		if err := os.Remove(socket); err != nil {
			return nil, err
		}
	}
	l, err := net.Listen("unix", socket)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(socket, 0o600); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

// Call は 1 往復の要求を送り、最初の EvResult / EvError を返す。
func Call(socket string, req Request, out any) error {
	return CallTimeout(socket, req, out, 0)
}

// CallTimeout は応答待ちの時間に上限を設ける。0 なら制限しない。
func CallTimeout(socket string, req Request, out any, timeout time.Duration) error {
	c, err := Dial(socket, 2*time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	if err := c.Send(req); err != nil {
		return err
	}
	if timeout > 0 {
		if err := c.Raw().SetReadDeadline(time.Now().Add(timeout)); err != nil {
			return err
		}
	}
	for {
		var ev Event
		if err := c.Recv(&ev); err != nil {
			return err
		}
		switch ev.Type {
		case EvResult:
			if out != nil && len(ev.Payload) > 0 {
				return json.Unmarshal(ev.Payload, out)
			}
			return nil
		case EvError:
			return &RemoteError{Message: ev.Message, Code: ev.Code}
		}
	}
}

// RemoteError は daemon が返したエラー。
type RemoteError struct {
	Message string
	Code    int
}

func (e *RemoteError) Error() string { return e.Message }

// Result は EvResult イベントを作る。
func Result(v any) Event {
	b, err := json.Marshal(v)
	if err != nil {
		return Event{Type: EvError, Message: err.Error()}
	}
	return Event{Type: EvResult, Payload: b}
}

// ProtocolVersion はプロトコルの版。CLI と daemon で異なる場合は再起動を促す。
const ProtocolVersion = "1"
