package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/daemon"
)

const serverFixtureProject = `name: {{NAME}}
match:
  git_common_dirs: [{{GITDIR}}]
default_mode: inplace
kinds:
  preview:
    estimate_mb: 32
`

// A local loopback listener stands in for pnpm and node.
const serverFixturePython = `import os, socket, sys, subprocess, time
if os.environ.get('DEVPOOL_ACTIVE')!='1':
    print("pass",os.environ.get('DEVPOOL_SHIM_DEPTH','-'),*sys.argv[1:])
    sys.exit(23)
port = int(os.environ['FIXTURE_PORT'])
with open(os.environ['FIXTURE_LOG'],'a') as f:
    f.write(str(os.getpid())+' '+str(port)+'\n')
print("NEVER_LOG_THIS_LINE",flush=True)
if os.environ.get('FIXTURE_FAIL'): sys.exit(17)
if os.environ.get('FIXTURE_HANG'): time.sleep(40); sys.exit(18)
if os.environ.get('FIXTURE_CHILD'):
    c=subprocess.Popen(['/bin/sleep','40'])
    with open(os.environ['FIXTURE_LOG']+'.child','w') as f: f.write(str(c.pid))
with socket.socket() as s:
    s.setsockopt(socket.SOL_SOCKET,socket.SO_REUSEADDR,1)
    s.bind(('127.0.0.1',port))
    s.listen(8)
    s.settimeout(30)
    while True:
        c,_=s.accept()
        with c:
            c.settimeout(25)
            c.recv(1)
`

type serverFixture struct {
	*env
	shims, real, log string
	fe               repo
}

func makeServerFixture(t *testing.T, idle int) *serverFixture {
	e := newEnv(t)
	f := &serverFixture{env: e, shims: filepath.Join(e.home, "share/shims"), real: filepath.Join(e.home, "bin"), log: filepath.Join(e.home, "launches")}
	f.fe = e.newRepo("front", 2, serverFixtureProject+"server_profile: vite\n")
	cfg := strings.Replace(testConfig, "emergency_reserve_gb: 3", "emergency_reserve_gb: 0.01", 1)
	cfg += fmt.Sprintf("preview:\n  idle_timeout_seconds: %d\n  start_timeout_seconds: 8\n  stop_grace_seconds: 1\n", idle)
	write(t, filepath.Join(e.home, "config/config.yaml"), cfg)
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(e.home, "dummy.py")
	write(t, script, serverFixturePython)
	for _, name := range []string{"node", "pnpm"} {
		command := filepath.Join(f.real, name)
		write(t, command, fmt.Sprintf("#!/bin/sh\nexec %q -I -u %q \"$@\"\n", python, script))
		if err := os.Chmod(command, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if out, code := e.run("", "up"); code != 0 {
		t.Fatal(out)
	}
	return f
}

func fixturePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func (f *serverFixture) extra(port int, session string) []string {
	return []string{"PATH=" + f.shims + ":" + f.real + ":/usr/bin:/bin:/usr/sbin:/sbin", "HOME=" + f.root, "FIXTURE_PORT=" + strconv.Itoa(port), "FIXTURE_LOG=" + f.log, "CODEX_THREAD_ID=" + session, "SECRET_FOR_TEST=NEVER_LOG_THIS_LINE"}
}

func (f *serverFixture) command(dir string, extra []string, command string) *exec.Cmd {
	t := f.t
	argv := strings.Fields(command)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, filepath.Join(f.shims, argv[0]), argv[1:]...)
	cmd.Dir = dir
	cmd.Env = f.baseEnv(extra...)
	return cmd
}

type serverClient struct {
	cmd  *exec.Cmd
	buf  *bytes.Buffer
	done chan int
}

func (f *serverFixture) launch(dir string, extra []string, command string) *serverClient {
	f.t.Helper()
	c := &serverClient{cmd: f.command(dir, extra, command), buf: &bytes.Buffer{}, done: make(chan int, 1)}
	c.cmd.Stdout = &syncWriter{b: c.buf}
	c.cmd.Stderr = c.cmd.Stdout
	if err := c.cmd.Start(); err != nil {
		f.t.Fatal(err)
	}
	go func() { c.done <- exitCode(c.cmd) }()
	f.t.Cleanup(func() {
		if f.t.Failed() {
			f.t.Logf("wrapper output %.700s", readBuf(c.buf))
		}
	})
	return c
}
func (c *serverClient) wait(t *testing.T, code int) {
	t.Helper()
	select {
	case got := <-c.done:
		if got != code {
			t.Fatalf("exit %d want %d: %s", got, code, readBuf(c.buf))
		}
	case <-time.After(13 * time.Second):
		t.Fatalf("server wrapper did not exit: %s", readBuf(c.buf))
	}
}
func (f *serverFixture) views() []daemon.ServerView {
	out, code := f.run("", "servers", "--json")
	var v []daemon.ServerView
	if code != 0 || json.Unmarshal([]byte(out), &v) != nil {
		f.t.Fatal("servers", code, out)
	}
	return v
}
func (f *serverFixture) waitServer(n int, cond func([]daemon.ServerView) bool) []daemon.ServerView {
	f.t.Helper()
	var got []daemon.ServerView
	deadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) {
		got = f.views()
		if len(got) == n && (cond == nil || cond(got)) {
			return got
		}
		time.Sleep(100 * time.Millisecond)
	}
	f.t.Fatalf("expected %d matching servers: %+v", n, got)
	return nil
}
func TestServiceFiveLeases(t *testing.T) {
	f := makeServerFixture(t, 25)
	port := fixturePort(t)
	dir := f.fe.wts[0]
	hash := treeHash(t, f.fe.main)
	command := fmt.Sprintf("pnpm exec vite --host 127.0.0.1 --port %d --strictPort", port)
	var clients []*serverClient
	for i := 0; i < 5; i++ {
		env := append(f.extra(port, fmt.Sprintf("session-long-prefix-%d", i)), "FIXTURE_CHILD=1")
		clients = append(clients, f.launch(dir, env, command))
	}
	v := f.waitServer(1, func(v []daemon.ServerView) bool { return v[0].State == "listening" && v[0].Leases == 5 })[0]
	if v.Role != "vite" || !v.Watch || v.Port != port {
		t.Fatal(v)
	}
	log, err := os.ReadFile(f.log)
	if err != nil || bytes.Count(log, []byte("\n")) != 1 {
		t.Fatal("duplicate launches", string(log), err)
	}
	child, _ := os.ReadFile(f.log + ".child")
	pid, _ := strconv.Atoi(string(child))
	if pid <= 1 || !alive(pid) {
		t.Fatal("expected dummy child")
	}
	if out, code := f.runEnv(dir, f.extra(port, "session-long-prefix-0"), "release"); code != 0 {
		t.Fatal(out)
	}
	clients[0].wait(t, core.ExitCanceled)
	f.waitServer(1, func(v []daemon.ServerView) bool { return v[0].Leases == 4 })
	if err := clients[1].cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	clients[1].wait(t, core.ExitCanceled)
	for i := 2; i < 4; i++ {
		if err := clients[i].cmd.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		clients[i].wait(t, -1)
	}
	f.waitServer(1, func(v []daemon.ServerView) bool { return v[0].Leases == 1 && v[0].State == "listening" })
	if !alive(pid) {
		t.Fatal("one subscriber stopped another subscriber's server")
	}
	f.launch(f.fe.wts[1], f.extra(port, "different"), command).wait(t, core.ExitTempFail)
	f.launch(dir, append(f.extra(port, "other"), "API_OVERRIDE=x"), command).wait(t, core.ExitTempFail)
	for _, op := range []string{"history", "status", "servers"} {
		out, code := f.run("", op, "--json")
		if code != 0 || strings.Contains(out, "NEVER_LOG_THIS_LINE") || strings.Contains(out, "session-long-prefix-") {
			t.Fatalf("%s leaked environment/identity or failed", op)
		}
	}
	if err := clients[4].cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	clients[4].wait(t, -1)
	f.waitServer(0, nil)
	waitFor(t, 4*time.Second, func() bool { return !alive(pid) }, "watcher child reaped")
	if hash != treeHash(t, f.fe.main) {
		t.Fatal("Git metadata changed")
	}
	for _, file := range []string{"state.db", "state.db-wal"} {
		data, _ := os.ReadFile(filepath.Join(f.home, "share", file))
		if bytes.Contains(data, []byte("NEVER_LOG_THIS_LINE")) || bytes.Contains(data, []byte("session-long-prefix-")) {
			t.Fatal("private data persisted", file)
		}
	}
}

func TestServiceIdleAndFailures(t *testing.T) {
	f := makeServerFixture(t, 3)
	dir := f.fe.main
	port := fixturePort(t)
	env := f.extra(port, "idle")
	cli := fmt.Sprintf("pnpm exec vite --port %d --strictPort", port)
	c := f.launch(dir, env, cli)
	f.waitServer(1, func(v []daemon.ServerView) bool { return v[0].State == "listening" })
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	conn, err := net.DialTimeout("tcp4", addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	f.waitServer(1, func(v []daemon.ServerView) bool { return v[0].State == "connected" })
	select {
	case <-time.After(3500 * time.Millisecond):
	case code := <-c.done:
		t.Fatal("active inbound client interrupted", code)
	}
	conn.Close()
	c.wait(t, core.ExitCanceled)
	if !strings.Contains(readBuf(c.buf), "idle") {
		t.Fatal("missing idle reason", readBuf(c.buf))
	}
	f.waitServer(0, nil)
	f.launch(dir, append(env, "FIXTURE_FAIL=1"), cli).wait(t, 17)
	f.waitServer(0, nil)
	f.launch(dir, append(env, "FIXTURE_HANG=1"), cli).wait(t, core.ExitTimeout)
	f.waitServer(0, nil)
	l, err := net.Listen("tcp4", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	f.launch(dir, env, cli).wait(t, core.ExitTempFail)
	check, err := net.DialTimeout("tcp4", addr, time.Second)
	if err != nil {
		t.Fatal("unmanaged listener was affected", err)
	}
	check.Close()
}

func TestServiceRecheckAfterQueue(t *testing.T) {
	f := makeServerFixture(t, 20)
	port := fixturePort(t)
	dir := f.fe.wts[0]
	// Hold a conflicting local job without generating artificial pressure.
	marker := filepath.Join(f.home, "busy")
	hold, b := f.start(dir, nil, "run", "--kind", "typecheck-full", "--", "/bin/sh", "-c", "touch \"$1\"; exec /bin/sleep 20", "fixture", marker)
	waitFor(t, 5*time.Second, func() bool { _, err := os.Stat(marker); return err == nil }, "full typecheck fixture")
	w := f.launch(dir, f.extra(port, "queued"), fmt.Sprintf("pnpm exec vite --port %d --strictPort", port))
	f.waitServer(1, func(v []daemon.ServerView) bool {
		return v[0].State == "queued" && strings.Contains(v[0].WaitReason, "preview:watch")
	})
	write(t, filepath.Join(dir, ".env.local"), "TEST_FLAG=changed\n")
	if err := hold.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	if code := exitCode(hold); code != core.ExitCanceled {
		t.Fatal("hold", code, readBuf(b))
	}
	w.wait(t, core.ExitTempFail)
	if _, err := os.Stat(f.log); !os.IsNotExist(err) {
		t.Fatal("ran with stale environment")
	}
	if !strings.Contains(readBuf(w.buf), "待機中に") {
		t.Fatal(readBuf(w.buf))
	}
}

func TestServiceManualPreview(t *testing.T) {
	f := makeServerFixture(t, 25)
	port := fixturePort(t)
	dir := f.fe.main
	if out, code := f.run("", "down"); code != 0 {
		t.Fatal(out)
	}
	cfg := fmt.Sprintf("server_profile: vite\npreview:\n  command: [%s]\n  port: %d\n  watch: true\n", filepath.Join(f.real, "pnpm"), port)
	base := strings.NewReplacer("{{NAME}}", "front", "{{GITDIR}}", filepath.Join(dir, ".git")).Replace(serverFixtureProject)
	write(t, filepath.Join(f.home, "config/projects/front.yaml"), base+cfg)
	// The manual preview has its own default environment and log. Only the
	// dummy in this test gets this command; no pnpm or package install.
	script := filepath.Join(f.home, "dummy.py")
	write(t, script, strings.Replace(serverFixturePython, "NEVER_LOG_THIS_LINE", "fixture OK", 1))
	env := f.extra(port, "preview-agent")
	if out, code := f.runEnv(dir, env, "preview", "--quiet", "--json"); code != 0 || !strings.Contains(out, "ready") {
		b, _ := os.ReadFile(filepath.Join(f.home, "share/logs/daemon.log"))
		t.Fatalf("preview %d %s %.1500s", code, out, b)
	}
	if out, code := f.run(dir, "run", "--kind", "typecheck-full", "--no-queue", "--", "/usr/bin/true"); code != core.ExitTempFail || !strings.Contains(out, "preview:watch") {
		t.Fatal("manual watch exclusion missing", code, out)
	}
	other := fixturePort(t)
	f.launch(dir, f.extra(other, "second"), fmt.Sprintf("pnpm exec vite --port %d", other)).wait(t, core.ExitTempFail)
	for _, args := range [][]string{{"preview", "--pin"}, {"preview", "--list"}, {"preview", "--unpin"}, {"release"}, {"preview", "--stop"}} {
		if out, code := f.runEnv(dir, env, args...); code != 0 {
			t.Fatal(args, code, out)
		}
	}
	waitFor(t, 4*time.Second, func() bool {
		lines := f.history()
		for _, v := range lines {
			if v.Kind == "preview" && v.State == "canceled" {
				return true
			}
		}
		return false
	}, "manual preview exit")
}

func TestServiceExplicitRunShares(t *testing.T) {
	f := makeServerFixture(t, 20)
	port := fixturePort(t)
	dir := f.fe.main
	args := []string{"run", "--", "pnpm", "exec", "vite", "--port", strconv.Itoa(port)}
	cli, b := f.start(dir, f.extra(port, "manual-request"), args...)
	f.waitServer(1, func(v []daemon.ServerView) bool { return v[0].State == "listening" })
	other := f.launch(dir, f.extra(port, "second-request"), strings.Join(args[2:], " "))
	f.waitServer(1, func(v []daemon.ServerView) bool { return v[0].Leases == 2 })
	if err := cli.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	if code := exitCode(cli); code != core.ExitCanceled {
		t.Fatal(code, readBuf(b))
	}
	f.waitServer(1, func(v []daemon.ServerView) bool { return v[0].Leases == 1 })
	if out, code := f.runEnv(dir, f.extra(port, "second-request"), "release"); code != 0 {
		t.Fatal(out)
	}
	other.wait(t, core.ExitCanceled)
	f.waitServer(0, nil)
	if out, code := f.runEnv(dir, f.extra(port, "dry"), append([]string{"run", "--dry-run", "--json"}, args[1:]...)...); code != 0 || !strings.Contains(out, "dry_run") || !strings.Contains(out, "preview") {
		t.Fatal("dry run", code, out)
	}
	if launches, _ := os.ReadFile(f.log); bytes.Count(launches, []byte("\n")) != 1 {
		t.Fatal("explicit and automatic requests diverged", string(launches))
	}
}

// Optional offline smoke test. Select the explicitly installed Node binary,
// never a version manager or a toolchain that can trigger a download.
