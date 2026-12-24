package sysinfo

import (
	"os"
	"testing"
)

func BenchmarkProcessTable(b *testing.B) {
	s := NewSampler()
	opt := Options{OnlyUID: os.Getuid()}
	b.ReportAllocs()
	var n int
	for b.Loop() {
		ps, err := s.ProcessTable(opt)
		if err != nil || len(ps) == 0 {
			b.Fatal(err)
		}
		n += len(ps)
	}
	b.ReportMetric(float64(n)/float64(b.N), "procs/op")
}

func TestPathBufferCopies(t *testing.T) {
	var buf pathBuffer
	copy(buf[:], "first-path\x00")
	first, err := buf.value()
	if err != nil {
		t.Fatal(err)
	}
	copy(buf[:], "next\x00")
	second, err := buf.value()
	if err != nil || first != "first-path" || second != "next" {
		t.Fatalf("aliased path buffers %q %q %v", first, second, err)
	}
	for i := range buf {
		buf[i] = 'a'
	}
	if _, err := buf.value(); err == nil {
		t.Fatal("expected error on unterminated path")
	}
	// The previous PID may have left a longer path in this buffer.
	exe, err := buf.path(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	cwd, err := buf.cwd(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for want, got := range map[string]string{self: exe, ".": cwd} {
		expected, err1 := os.Stat(want)
		actual, err2 := os.Stat(got)
		if err1 != nil || err2 != nil || !os.SameFile(expected, actual) {
			t.Fatalf("path after reuse: want %q got %q (%v, %v)", want, got, err1, err2)
		}
	}
}
