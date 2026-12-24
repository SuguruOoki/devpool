package main

import (
	"errors"
	"io"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/ipc"
	"github.com/SuguruOoki/devpool/internal/paths"
)

// A closed listener is not sufficient to allow an immediate restart.
func TestStopWaitsForDaemonLock(t *testing.T) {
	t.Setenv("DEVPOOL_HOME", t.TempDir())
	p := paths.Resolve()
	if l, err := lockStoppedDaemon(p, 0); err != nil || l != nil {
		t.Fatalf("uninitialized home: %v %v", l, err)
	}
	if _, err := os.Stat(p.Run); !os.IsNotExist(err) {
		t.Fatal("stop created state")
	}
	if err := os.MkdirAll(p.Run, 0700); err != nil {
		t.Fatal(err)
	}
	owner, err := os.OpenFile(p.DaemonLock(), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := syscall.Flock(int(owner.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if l, err := lockStoppedDaemon(p, 0); l != nil || !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("stopped before lock release: %v %v", l, err)
	}
	released := make(chan error, 1)
	ready := make(chan struct{})
	go func() {
		time.Sleep(80 * time.Millisecond)
		close(ready)
		released <- syscall.Flock(int(owner.Fd()), syscall.LOCK_UN)
	}()
	code := cmdDown(nil)
	select {
	case <-ready:
	default:
		t.Error("down returned before shutdown finished")
	}
	if err = <-released; err != nil || code != exitOK {
		t.Fatalf("release: %v, down: %d", err, code)
	}
	l, err := lockStoppedDaemon(p, 0)
	if l == nil || err != nil {
		t.Fatalf("could not restart: %v", err)
	}
	l.Close()
	if err := os.Rename(p.DaemonLock(), p.DaemonLock()+".other"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(p.DaemonLock()+".other", p.DaemonLock()); err != nil {
		t.Fatal(err)
	}
	if l, err := lockStoppedDaemon(p, 0); l != nil || err == nil {
		t.Fatal("followed an unexpected lock link")
	}
}

func TestJobReadsKeepFinalEventBeforeEOF(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	done := make(chan struct{})
	defer close(done)
	reads := jobReads(ipc.Wrap(a), done)
	server := ipc.Wrap(b)
	if err := server.Send(ipc.Event{Type: ipc.EvOutput, Data: []byte("hello")}); err != nil {
		t.Fatal(err)
	}
	if err := server.Send(ipc.Event{Type: ipc.EvExit, Code: 6}); err != nil {
		t.Fatal(err)
	}
	server.Close()
	if r := <-reads; r.err != nil || r.event.Type != ipc.EvOutput || string(r.event.Data) != "hello" {
		t.Fatal("output lost")
	}
	if r := <-reads; r.err != nil || r.event.Type != ipc.EvExit || r.event.Code != 6 {
		t.Fatal("exit code lost")
	}
	if r := <-reads; !errors.Is(r.err, io.EOF) {
		t.Fatal("missing EOF")
	}
	if _, ok := <-reads; ok {
		t.Fatal("reader did not finish")
	}
}
