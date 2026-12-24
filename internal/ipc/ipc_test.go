package ipc

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCallTimeoutNoReply(t *testing.T) {
	dir, err := os.MkdirTemp("", "dp-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "cli.sock")
	l, err := Listen(socket)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	// 接続は成功するが応答しない。設定のロックを保持したまま待ち続けない。
	err = CallTimeout(socket, Request{Op: "config"}, nil, 50*time.Millisecond)
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("want timeout, got %v", err)
	}
}
