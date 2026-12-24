package procmgr

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
)

func TestStartExitCodeAndOwnership(t *testing.T) {
	var out bytes.Buffer
	p, err := Start(Spec{Argv: []string{"/bin/sh", "-c", "echo $" + core.EnvOwnerToken + "; exit 7"}, Env: os.Environ(), Stdout: &out, Role: "job", RefID: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if code := p.ExitCode(); code != 7 {
		t.Fatalf("exit code %d", code)
	}
	if !p.WaitOutput(2 * time.Second) {
		t.Fatal("output transfer timed out")
	}
	if strings.TrimSpace(out.String()) != p.Owner.Token {
		t.Fatal("token not passed to child")
	}
	if p.Owner.PGID != p.Owner.PID {
		t.Fatalf("expected new process group, pgid=%d pid=%d", p.Owner.PGID, p.Owner.PID)
	}
	if Verify(p.Owner) {
		t.Fatal("exited process must not verify")
	}
}

func TestVerifyRejectsPIDReuse(t *testing.T) {
	p, err := Start(Spec{Argv: []string{"/bin/sleep", "5"}, Env: os.Environ(), Role: "job"})
	if err != nil {
		t.Fatal(err)
	}
	defer TerminateProc(p, time.Second)
	if !Verify(p.Owner) {
		t.Fatal("live owned process should verify")
	}
	// 開始時刻が違う記録（PID 再利用を模擬）は一致しない
	fake := p.Owner
	fake.StartTime = fake.StartTime.Add(-time.Hour)
	if Verify(fake) {
		t.Fatal("different start time must not verify")
	}
	// 開始時刻の無い記録は一致しない（PID 再利用を排除できない）
	fake = p.Owner
	fake.StartTime = time.Time{}
	if Verify(fake) {
		t.Fatal("record without start time must not verify")
	}
	fake = p.Owner
	fake.PGID++
	if Verify(fake) {
		t.Fatal("different process group must not verify")
	}
}

// 環境変数が読めるプロセス（このテストバイナリ自身）では、トークンの不一致も検出する。
func TestVerifyTokenWhenEnvReadable(t *testing.T) {
	p, err := Start(Spec{Argv: []string{os.Args[0], "-test.run=TestHelperSleep"}, Env: append(os.Environ(), "DEVPOOL_HELPER_SLEEP=1")})
	if err != nil {
		t.Fatal(err)
	}
	defer TerminateProc(p, time.Second)
	time.Sleep(300 * time.Millisecond)
	if !Verify(p.Owner) {
		t.Fatal("should verify")
	}
	fake := p.Owner
	fake.Token = "deadbeef"
	if Verify(fake) {
		t.Fatal("different token must not verify when env is readable")
	}
	if res := Terminate(fake, 10*time.Millisecond); len(res.Signaled) != 0 || res.Skipped == "" || !Verify(p.Owner) {
		t.Fatal("identity mismatch must also prevent individual signals", res)
	}
}

func TestHelperSleep(t *testing.T) {
	if os.Getenv("DEVPOOL_HELPER_SLEEP") != "1" {
		t.Skip("helper")
	}
	time.Sleep(10 * time.Second)
}

func TestTerminateKillsTreeIncludingSetsid(t *testing.T) {
	// 子が別グループ（setsid 相当）に逃げても、トークンで見つけて止める
	script := `sleep 30 & /usr/bin/perl -e 'use POSIX; setsid(); exec "sleep", "31"' & wait`
	p, err := Start(Spec{Argv: []string{"/bin/sh", "-c", script}, Env: os.Environ(), Role: "job"})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && len(Members(p.Owner)) < 3 {
		time.Sleep(50 * time.Millisecond)
	}
	ms := Members(p.Owner)
	if len(ms) < 3 {
		t.Fatalf("expected >=3 members, got %d", len(ms))
	}
	res := TerminateProc(p, 2*time.Second)
	if len(res.Remaining) != 0 {
		t.Fatalf("remaining processes: %v", res.Remaining)
	}
	if left := Members(p.Owner); len(left) != 0 {
		t.Fatalf("members left: %v", left)
	}
}

func TestTerminateDoesNotTouchUnmanaged(t *testing.T) {
	// devpool 以外が起動したプロセス（トークンなし）
	other := exec.Command("/bin/sleep", "10")
	other.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Process.Kill(); _, _ = other.Process.Wait() }()
	// 所有権の記録を偽造しても（トークン不一致）停止しない
	fake := core.Ownership{PID: other.Process.Pid, PGID: other.Process.Pid, Token: NewToken(), Role: "job"}
	// 開始時刻の無い記録は何にも一致しない
	if res := Terminate(fake, 200*time.Millisecond); res.Skipped == "" {
		t.Fatalf("must skip record without start time: %+v", res)
	}
	// 開始時刻が異なる記録（PID 再利用を模擬）も停止しない
	fake.StartTime = time.Now().Add(-time.Hour)
	res := Terminate(fake, 200*time.Millisecond)
	if res.Skipped == "" || len(res.Signaled) != 0 {
		t.Fatalf("must skip unmanaged process: %+v", res)
	}
	if err := other.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("unmanaged process was killed: %v", err)
	}
}

func TestWaitContext(t *testing.T) {
	p, err := Start(Spec{Argv: []string{"/bin/sleep", "5"}, Env: os.Environ()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := p.Wait(ctx); err == nil {
		t.Fatal("expected timeout")
	}
	TerminateProc(p, time.Second)
	if code := p.ExitCode(); code != 128+int(syscall.SIGTERM) {
		t.Fatalf("exit code after SIGTERM = %d", code)
	}
}

// pidAlive は PID と開始時刻が一致するプロセスが生きているか。
func pidAlive(p core.ProcInfo) bool {
	return Verify(core.Ownership{PID: p.PID, StartTime: p.StartTime})
}

// リーダーが先に終了しても、同じグループに残ったバックグラウンドの子と、
// そこから setsid で抜けた孫まで回収する（macOS 26 では環境変数のトークンを読めない）。
func TestAdoptGroupAfterLeaderExit(t *testing.T) {
	script := `( /usr/bin/perl -e 'use POSIX; setsid(); exec "sleep", "35"' & sleep 36 ) >/dev/null 2>&1 & echo ok`
	p, err := Start(Spec{Argv: []string{"/bin/sh", "-c", script}, Env: os.Environ(), Role: "job"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("leader did not exit")
	}
	// 孫が setsid するまで少し待つ
	var adopted []core.ProcInfo
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		adopted = p.AdoptGroup()
		if len(adopted) >= 3 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(adopted) < 3 {
		TerminateProc(p, time.Second)
		t.Fatalf("adopted %d processes, want >=3: %+v", len(adopted), adopted)
	}
	res := TerminateProc(p, 2*time.Second)
	if len(res.Remaining) != 0 {
		t.Fatalf("remaining: %v", res.Remaining)
	}
	for _, a := range adopted {
		if pidAlive(a) {
			t.Errorf("pid %d (%s) still alive", a.PID, a.Name)
		}
	}
}

// 出力のパイプを継承した子孫が残っていても、リーダーの終了を検知でき、
// 回収後に出力のコピーが終わる。
func TestLeaderExitNotBlockedByInheritedPipe(t *testing.T) {
	var buf bytes.Buffer
	p, err := Start(Spec{Argv: []string{"/bin/sh", "-c", "sleep 34 & echo hi"}, Env: os.Environ(), Stdout: &buf, Stderr: &buf, Role: "job"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.Done():
	case <-time.After(3 * time.Second):
		TerminateProc(p, time.Second)
		t.Fatal("leader exit was not observed while a child held the stdout pipe")
	}
	if code := p.ExitCode(); code != 0 {
		t.Errorf("exit code %d", code)
	}
	res := TerminateProc(p, 2*time.Second)
	if len(res.Remaining) != 0 {
		t.Fatalf("remaining: %v", res.Remaining)
	}
	if !p.WaitOutput(2 * time.Second) {
		t.Error("output copy did not finish after the child was reaped")
	}
	if !strings.Contains(buf.String(), "hi") {
		t.Errorf("output = %q", buf.String())
	}
}
