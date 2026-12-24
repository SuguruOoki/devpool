package browser

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/procmgr"
)

// これらのテストはテストバイナリ自身を偽の Chrome として procmgr で起動する（実ブラウザは使わない）。
// 所有権・プロセスグループ・停止の経路を実際のプロセスで確かめる。

func reexecManager(t *testing.T, extraEnv []string, mod func(*Options)) (*Manager, string) {
	t.Helper()
	cfg := testConfig(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Executables = map[string]string{EngineChromium: self}
	dataDir := filepath.Join(t.TempDir(), "browser")
	opts := Options{
		ManualMonitor: true, CloseTimeout: 2 * time.Second, TerminateGrace: time.Second,
		ResponsiveTimeout: 2 * time.Second, CleanupTimeout: 5 * time.Second, PollInterval: 20 * time.Millisecond,
		Env: append([]string{"DEVPOOL_FAKE_CHROME=1", "HOME=" + t.TempDir()}, extraEnv...),
	}
	if mod != nil {
		mod(&opts)
	}
	m := NewManager(cfg, dataDir, filepath.Join(t.TempDir(), "artifacts"), opts)
	t.Cleanup(func() { m.Close() })
	return m, dataDir
}

func waitFor(t *testing.T, d time.Duration, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return cond()
}

func TestDefaultLauncherFlagsOwnershipAndClose(t *testing.T) {
	argsFile := filepath.Join(t.TempDir(), "args.txt")
	m, dataDir := reexecManager(t, []string{"DEVPOOL_FAKE_CHROME_ARGS=" + argsFile, "DEVPOOL_FAKE_CHROME_CHILD=1"}, nil)
	ctx := ctxT(t, 20*time.Second)
	l, err := m.Acquire(ctx, LeaseRequest{JobID: 1})
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(string(b), "\n")
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--remote-debugging-pipe") || !strings.Contains(joined, "--user-data-dir="+filepath.Join(dataDir, profilePrefix)) ||
		!strings.Contains(joined, "--headless=new") || args[len(args)-1] != "about:blank" {
		t.Fatalf("unexpected args: %v", args)
	}
	for _, a := range args {
		if bad, why := ForbiddenFlag(a); bad {
			t.Fatalf("forbidden flag %s (%s)", a, why)
		}
	}
	owner, ok := m.Ownership()
	if !ok || owner.Token == "" || owner.Role != RoleBrowser || !procmgr.Verify(owner) {
		t.Fatalf("ownership not verifiable: %+v", owner)
	}
	// 子孫（renderer 相当）も所有物として見える
	if !waitFor(t, 5*time.Second, func() bool { return len(procmgr.Members(owner)) >= 2 }) {
		t.Fatalf("members: %v", procmgr.Members(owner))
	}
	// 既定のサンプラーで種別ごとの内訳が取れる
	m.Tick(ctx)
	st := m.Status()
	types := map[string]bool{}
	for _, p := range st.Processes {
		types[p.Type] = true
		if p.FootprintMB <= 0 {
			t.Errorf("non-positive footprint for %+v", p)
		}
	}
	if !types["browser"] || !types["renderer"] || st.MemoryMB <= 0 {
		t.Fatalf("process breakdown: %+v", st.Processes)
	}
	if err := m.Release(ctx, l, LeaseResult{Success: true}); err != nil {
		t.Fatal(err)
	}
	m.Close()
	if ms := procmgr.Members(owner); len(ms) != 0 {
		t.Fatalf("owned processes remain after Close: %+v", ms)
	}
	if procmgr.Verify(owner) {
		t.Fatal("browser leader still alive after Close")
	}
	if dirs := profileDirs(t, dataDir); len(dirs) != 0 {
		t.Fatalf("profile not removed: %v", dirs)
	}
	hist := m.History()
	if len(hist) != 1 || !hist[0].Released {
		t.Fatalf("history: %+v", hist)
	}
}

func TestEmergencyTerminatesOnlyOwnedProcesses(t *testing.T) {
	// 管理外のプロセス（このテストが起動した sleep）を、ブラウザの子孫であるかのように報告させる
	other := exec.Command("sleep", "30")
	if err := other.Start(); err != nil {
		t.Skipf("cannot start sleep: %v", err)
	}
	otherDone := make(chan struct{})
	go func() { _ = other.Wait(); close(otherDone) }()
	t.Cleanup(func() {
		_ = other.Process.Kill() // このテストが起動したプロセスだけを止める
		<-otherDone
	})

	fs := &fakeSampler{}
	fs.set(5000)
	fs.extra = []ProcessSample{{PID: other.Process.Pid, Type: "renderer", FootprintMB: 100}}
	m, dataDir := reexecManager(t, []string{"DEVPOOL_FAKE_CHROME_IGNORE_CLOSE=1", "DEVPOOL_FAKE_CHROME_CHILD=1"}, func(o *Options) {
		o.Sampler = func(root int) ([]ProcessSample, error) {
			s, _ := fs.sample(root)
			return s, nil
		}
	})
	ctx := ctxT(t, 20*time.Second)
	fs.set(500)
	l, err := m.Acquire(ctx, LeaseRequest{JobID: 1, Purpose: PurposeJob})
	if err != nil {
		t.Fatal(err)
	}
	owner, _ := m.Ownership()
	if !waitFor(t, 5*time.Second, func() bool { return len(procmgr.Members(owner)) >= 2 }) {
		t.Fatalf("members: %v", procmgr.Members(owner))
	}
	fs.set(5000)
	m.Tick(ctx)
	select {
	case <-l.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("lease not aborted")
	}
	if !errors.Is(l.Err(), ErrResourceExhausted) || l.Outcome() != core.StateResourceExhausted {
		t.Fatalf("err=%v", l.Err())
	}
	if ms := procmgr.Members(owner); len(ms) != 0 {
		t.Fatalf("owned processes remain: %+v", ms)
	}
	select {
	case <-otherDone:
		t.Fatal("unowned process was killed")
	default:
	}
	if dirs := profileDirs(t, dataDir); len(dirs) != 0 {
		t.Fatalf("profile not removed: %v", dirs)
	}
	if st := m.Status(); st.State != StateCooldown {
		t.Fatalf("state = %s", st.State)
	}
}

func TestRecoverStaleTerminatesOwnedAndRemovesProfiles(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "browser")
	staleProfile := filepath.Join(dataDir, profilePrefix+"stale")
	if err := os.MkdirAll(staleProfile, 0o700); err != nil {
		t.Fatal(err)
	}
	notOurs := filepath.Join(dataDir, "keep-me")
	os.MkdirAll(notOurs, 0o700)
	self, _ := os.Executable()
	// 前回の daemon が起動したブラウザを模す
	prevProfile := filepath.Join(dataDir, profilePrefix+"prev")
	os.MkdirAll(prevProfile, 0o700)
	proc, err := DefaultLauncher().Launch(context.Background(), LaunchSpec{
		InstanceID: 1, Engine: EngineChromium, Headless: true, Executable: self,
		Args: []string{"--remote-debugging-pipe"}, ProfileDir: prevProfile,
		Env: browserEnv([]string{"DEVPOOL_FAKE_CHROME=1", "HOME=" + t.TempDir()}),
	})
	if err != nil {
		t.Fatal(err)
	}
	owner := proc.Ownership()
	t.Cleanup(func() { proc.Terminate(time.Second) })
	if !waitFor(t, 3*time.Second, func() bool { return procmgr.Verify(owner) }) {
		t.Fatal("fake browser not verifiable")
	}

	cfg := testConfig(t)
	m := NewManager(cfg, dataDir, t.TempDir(), Options{ManualMonitor: true, TerminateGrace: time.Second})
	t.Cleanup(func() { m.Close() })
	incomplete := core.Ownership{PID: os.Getpid(), Role: RoleBrowser} // トークン無し: 触らない
	otherRole := core.Ownership{PID: os.Getpid(), Role: "preview", Token: "x", StartTime: time.Now()}
	rep := m.RecoverStale([]core.Ownership{owner, incomplete, otherRole})
	if len(rep.Terminated) != 1 || rep.Terminated[0] != owner.PID {
		t.Fatalf("report: %+v", rep)
	}
	if len(rep.Skipped) < 2 {
		t.Fatalf("expected skipped records: %+v", rep)
	}
	if !waitFor(t, 3*time.Second, func() bool { return len(procmgr.Members(owner)) == 0 }) {
		t.Fatalf("stale browser still running: %v", procmgr.Members(owner))
	}
	if dirs := profileDirs(t, dataDir); len(dirs) != 0 {
		t.Fatalf("stale profiles remain: %v", dirs)
	}
	if _, err := os.Stat(notOurs); err != nil {
		t.Fatal("non-profile dir removed")
	}
	// 2 回目は既に存在しない
	rep2 := m.RecoverStale([]core.Ownership{owner})
	if rep2.Gone != 1 || len(rep2.Terminated) != 0 {
		t.Fatalf("second report: %+v", rep2)
	}
}
