package sysinfo

import (
	"os"
	"testing"
)

func TestSelfInfo(t *testing.T) {
	b, err := GetBasic(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if b.PPID != os.Getppid() {
		t.Fatalf("ppid %d != %d", b.PPID, os.Getppid())
	}
	u, err := GetUsage(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if u.FootprintBytes == 0 {
		t.Fatal("zero footprint")
	}
	args, env, err := GetArgsEnv(os.Getpid())
	if err != nil || len(args) == 0 || len(env) == 0 {
		t.Fatalf("args=%v envlen=%d err=%v", args, len(env), err)
	}
	cwd, err := GetCwd(os.Getpid())
	wd, _ := os.Getwd()
	if err != nil || cwd != wd {
		t.Fatalf("cwd %q vs %q err=%v", cwd, wd, err)
	}
	if _, err := GetBasic(999999); err == nil {
		t.Fatal("expected error for missing pid")
	}
}

func TestMemorySnapshot(t *testing.T) {
	s, sw, err := MemorySnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if s.PhysicalMB < 1024 || s.UsedMB <= 0 || s.KernelLevel == 0 {
		t.Fatalf("bad snapshot %+v", s)
	}
	if sw.PageBytes == 0 || !sw.At.Equal(s.At) || (sw.Usage != nil && s.SwapUsedMB != int64(sw.Usage.UsedMiB)) {
		t.Fatalf("bad swap counters %+v", sw)
	}
	t.Logf("snapshot %+v", s)
}

func TestProcessTable(t *testing.T) {
	smp := NewSampler()
	tab, err := smp.ProcessTable(Options{OnlyUID: os.Getuid(), WithCwd: true})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, p := range tab {
		if p.PID == os.Getpid() {
			found = true
			if p.FootprintMB <= 0 {
				t.Fatal("no footprint for self")
			}
		}
	}
	if !found {
		t.Fatal("self not in table")
	}
	t.Logf("%d processes", len(tab))
}
