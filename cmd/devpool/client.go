package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/ipc"
	"github.com/SuguruOoki/devpool/internal/paths"
)

// 終了コード（core と同じ値）。
const (
	exitOK          = core.ExitOK
	exitUsage       = core.ExitUsage
	exitUnavailable = core.ExitUnavailable
	exitInternal    = core.ExitInternal
)

func pathsOrDie() paths.Paths {
	if err := paths.ValidateHome(); err != nil {
		errorf("%s", err)
		os.Exit(exitUsage)
	}
	return paths.Resolve()
}

func errorf(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "devpool: "+format+"\n", a...)
}

func info(quiet bool, format string, a ...any) {
	if quiet {
		return
	}
	fmt.Fprintf(os.Stderr, "[devpool] "+format+"\n", a...)
}

// daemonEnv は daemon に引き継ぐ環境変数。エージェントのマーカーや devpool のジョブ変数は渡さない
// （daemon が起動するブラウザなどが特定のエージェントのものと誤認されないようにする）。
func daemonEnv() []string {
	keep := map[string]bool{"HOME": true, "USER": true, "LOGNAME": true, "TMPDIR": true, "LANG": true, "LC_ALL": true,
		"PATH": true, "SHELL": true, core.EnvHome: true, "XDG_CONFIG_HOME": true, "XDG_DATA_HOME": true, "XDG_CACHE_HOME": true,
		"DOCKER_HOST": true}
	var out []string
	for _, e := range os.Environ() {
		k, _, _ := strings.Cut(e, "=")
		if keep[k] {
			out = append(out, e)
		}
	}
	return out
}

// startDaemon は daemon を新しいセッションでバックグラウンド起動し、応答するまで待つ。
func startDaemon(p paths.Paths) error {
	self, err := selfBinary()
	if err != nil {
		return err
	}
	if err := p.EnsureAll(); err != nil {
		return err
	}
	cmd := exec.Command(self, "daemon", "run")
	// macOS で pnpm リンクから起動した場合も子は CLI として動かす。
	// argv[0] が pnpm のままだと shimMain に再入し、daemon が立ち上がらない。
	cmd.Args[0] = "devpool"
	cmd.Env = daemonEnv()
	cmd.Dir = p.Data
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	devnull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer devnull.Close()
	logf, err := os.OpenFile(p.DaemonLog(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer logf.Close()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = devnull, logf, logf
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if ping(p) == nil {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("daemon が応答しません（ログ: %s）", p.DaemonLog())
}

func ping(p paths.Paths) error {
	var out map[string]any
	return ipc.Call(p.Socket(), ipc.Request{Op: "ping", Version: ipc.ProtocolVersion}, &out)
}

// ensureDaemon は daemon に接続できることを確かめ、無ければ起動する。
func ensureDaemon(p paths.Paths) error {
	if ping(p) == nil {
		return nil
	}
	return startDaemon(p)
}

// call は 1 往復の要求。daemon が無ければ起動する。
func call(op string, params any, out any) error {
	p := pathsOrDie()
	if err := ensureDaemon(p); err != nil {
		return err
	}
	req := ipc.Request{Op: op, Version: ipc.ProtocolVersion}
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		req.Params = b
	}
	return ipc.Call(p.Socket(), req, out)
}

// callReq は Request を指定して 1 往復する。
func callReq(req ipc.Request, out any) error {
	p := pathsOrDie()
	if err := ensureDaemon(p); err != nil {
		return err
	}
	req.Version = ipc.ProtocolVersion
	return ipc.Call(p.Socket(), req, out)
}

func remoteCode(err error, def int) int {
	var re *ipc.RemoteError
	if errors.As(err, &re) && re.Code != 0 {
		return re.Code
	}
	return def
}

func printJSON(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

// streamOpts はジョブの出力の受け方。
type streamOpts struct {
	quiet  bool
	json   bool
	async  bool
	stdout io.Writer
	stderr io.Writer
	// onChild は daemon が「親ジョブの資源で直接実行せよ」と返したときに呼ぶ（戻り値が終了コード）。
	onChild func() int
}

// jobOutcome はジョブの最終結果。
type jobOutcome struct {
	JobID   int64  `json:"job_id"`
	Code    int    `json:"exit_code"`
	State   string `json:"state"`
	Message string `json:"message,omitempty"`
}

type jobRead struct {
	event ipc.Event
	err   error
}

// Keep EOF behind the output and terminal event it followed. An async
// submitter can leave while the receive queue is full. Closing done and
// the connection releases the reader in either case.
func jobReads(conn *ipc.Conn, done <-chan struct{}) <-chan jobRead {
	reads := make(chan jobRead, 256)
	go func() {
		defer close(reads)
		for {
			var ev ipc.Event
			err := conn.Recv(&ev)
			select {
			case reads <- jobRead{event: ev, err: err}:
			case <-done:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return reads
}

// streamJob は要求を送り、終了まで出力を中継して終了コードを返す。
// Ctrl-C（SIGINT）などを受けたらジョブを取り消し、終了を待つ。
func streamJob(req ipc.Request, o streamOpts) int {
	p := pathsOrDie()
	if err := ensureDaemon(p); err != nil {
		errorf("daemon に接続できません: %v", err)
		return exitUnavailable
	}
	conn, err := ipc.Dial(p.Socket(), 3*time.Second)
	if err != nil {
		errorf("daemon に接続できません: %v", err)
		return exitUnavailable
	}
	defer conn.Close()
	req.Version = ipc.ProtocolVersion
	if err := conn.Send(req); err != nil {
		errorf("送信に失敗しました: %v", err)
		return exitInternal
	}
	if o.stdout == nil {
		o.stdout = os.Stdout
	}
	if o.stderr == nil {
		o.stderr = os.Stderr
	}
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigs)
	done := make(chan struct{})
	defer close(done)
	reads := jobReads(conn, done)
	var jobID int64
	cancelRequested := false
	var cancelDeadline <-chan time.Time
	finish := func(out jobOutcome) int {
		if o.json {
			printJSON(out)
		}
		return out.Code
	}
	for {
		select {
		case s := <-sigs:
			if req.Op == "logs" {
				return core.ExitCanceled
			}
			if req.Op == "service.start" {
				// Each foreground wrapper owns just its connection. The
				// daemon stops the process after the last lease is gone.
				info(o.quiet, "%v を受けたため job %d の利用を終了します", s, jobID)
				return core.ExitCanceled
			}
			if cancelRequested {
				errorf("強制終了します（job %d の停止は daemon が続けます）", jobID)
				return core.ExitCanceled
			}
			cancelRequested = true
			if jobID != 0 {
				info(o.quiet, "%v を受けたため job %d を取り消しています…", s, jobID)
				_ = callReq(ipc.Request{Op: "cancel", JobID: jobID}, nil)
			}
			cancelDeadline = time.After(20 * time.Second)
		case <-cancelDeadline:
			errorf("取り消しの完了を待てませんでした（job %d）", jobID)
			return core.ExitCanceled
		case read := <-reads:
			if read.err != nil {
				if cancelRequested {
					return core.ExitCanceled
				}
				errorf("daemon との接続が切れました: %v（job %d の結果は devpool result %d で確認できます）", read.err, jobID, jobID)
				return exitInternal
			}
			ev := read.event
			switch ev.Type {
			case ipc.EvAccepted:
				jobID = ev.JobID
				if cancelRequested {
					_ = callReq(ipc.Request{Op: "cancel", JobID: jobID}, nil)
				}
				if o.async {
					if o.json {
						printJSON(map[string]any{"job_id": jobID, "state": "queued", "message": ev.Message})
					} else {
						fmt.Fprintf(o.stdout, "%d\n", jobID)
						info(o.quiet, "%s。結果: devpool result %d --wait", ev.Message, jobID)
					}
					return exitOK
				}
				info(o.quiet, "%s", ev.Message)
			case ipc.EvAttached:
				if jobID == 0 {
					jobID = ev.JobID
				}
				info(o.quiet, "%s", ev.Message)
				if o.async {
					if o.json {
						printJSON(map[string]any{"job_id": ev.JobID, "state": "attached", "message": ev.Message})
					} else {
						fmt.Fprintf(o.stdout, "%d\n", ev.JobID)
					}
					return exitOK
				}
			case ipc.EvQueued, ipc.EvPreparing, ipc.EvStarted, ipc.EvNotice:
				if ev.Message != "" {
					info(o.quiet, "%s", ev.Message)
				}
			case ipc.EvOutput:
				w := o.stdout
				if ev.Stream == "stderr" || o.json {
					w = o.stderr
				}
				_, _ = w.Write(ev.Data)
			case ipc.EvExit:
				if ev.State == string(core.StateSkipped) {
					info(false, "job %d: %s", ev.JobID, ev.Message) // 合格と取り違えないよう --quiet でも知らせる
				} else if ev.Message != "" && ev.State != string(core.StateSucceeded) && ev.State != string(core.StateFailed) {
					info(o.quiet, "job %d: %s（%s）", ev.JobID, ev.Message, ev.State)
				} else if ev.State == string(core.StateFailed) && ev.Message != "" {
					info(o.quiet, "job %d: %s", ev.JobID, ev.Message)
				}
				return finish(jobOutcome{JobID: ev.JobID, Code: ev.Code, State: ev.State, Message: ev.Message})
			case ipc.EvSuperseded:
				info(false, "job %d: %s", ev.JobID, ev.Message)
				return finish(jobOutcome{JobID: ev.JobID, Code: core.ExitSuperseded, State: ev.State, Message: ev.Message})
			case ipc.EvRejected:
				errorf("%s", ev.Message)
				code := ev.Code
				if code == 0 {
					code = core.ExitTempFail
				}
				return finish(jobOutcome{JobID: ev.JobID, Code: code, State: ev.State, Message: ev.Message})
			case ipc.EvError:
				errorf("%s", ev.Message)
				code := ev.Code
				if code == 0 {
					code = exitInternal
				}
				return code
			case ipc.EvResult:
				var m map[string]any
				_ = json.Unmarshal(ev.Payload, &m)
				if child, _ := m["child"].(bool); child && o.onChild != nil {
					return o.onChild()
				}
				if dry, _ := m["dry_run"].(bool); dry {
					if o.json {
						printJSON(m)
					} else {
						fmt.Fprintf(o.stdout, "dry-run: %s %s（%v / %v）\n", m["kind"], m["command"], m["mode"], m["project"])
					}
					return exitOK
				}
				if o.json {
					printJSON(m)
				}
				return exitOK
			}
		}
	}
}

// execDirect はコマンドを devpool を通さずに実行する（親ジョブの内側・フォールバック）。
// 現在のプロセスを置き換えるため、終了コードとシグナルはそのまま元のコマンドのものになる。
func execDirect(argv []string, env []string) int {
	path := argv[0]
	if !strings.Contains(path, "/") {
		lp, err := exec.LookPath(path)
		if err != nil {
			errorf("コマンドが見つかりません: %s", path)
			return 127
		}
		path = lp
	}
	err := syscall.Exec(path, argv, env)
	errorf("起動に失敗しました: %v", err)
	return 126
}
