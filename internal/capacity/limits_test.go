package capacity

import "testing"

func TestBudgetAllMemorySizes(t *testing.T) {
	var last Limits
	for m := int64(0); m <= 1<<20; m++ {
		l := Calculate(m, CPU{}, Policy{})
		if l.NormalMiB < last.NormalMiB || l.ExclusiveMiB < last.ExclusiveMiB || l.NormalMiB > l.ExclusiveMiB || l.ExclusiveMiB > m || l.Available(m) != 0 {
			t.Fatalf("non-monotone or unsafe budget at %d: %+v", m, l)
		}
		last = l
	}
	for _, tc := range []struct{ gib, normal, exclusive int64 }{{4, 2048, 3072}, {8, 5120, 7168}, {16, 10240, 14336}, {18, 11520, 16128}, {24, 15360, 21504}, {32, 20480, 28672}, {64, 40960, 57344}, {128, 90112, 122880}} {
		l := Calculate(tc.gib*1024, CPU{}, Policy{})
		if l.NormalMiB != tc.normal || l.ExclusiveMiB != tc.exclusive {
			t.Fatal(tc, l)
		}
	}
}

func TestCPUFallbackAndLoad(t *testing.T) {
	for _, tc := range []struct {
		p, l, a, busy, slots, free int
		known                      bool
	}{
		{0, 0, 0, 0, 1, 1, false}, {0, 4, 4, 0, 1, 1, false}, {8, 8, 0, 0, 1, 1, false},
		{1, 1, 1, 100, 1, 1, true}, {1, 1, 1, 930, 1, 0, true}, {2, 4, 4, 0, 1, 1, true},
		{8, 8, 8, 500, 6, 4, true}, {16, 16, 16, 920, 12, 0, true}, {15, 15, 15, 0, 11, 11, true}, {16, 32, 4, 0, 3, 3, true},
	} {
		l := Calculate(8192, CPU{Physical: tc.p, Logical: tc.l, Active: tc.a, Measured: true, BusyPermille: tc.busy}, Policy{})
		if l.CPUs != tc.slots || l.FreeCPUs != tc.free || l.TopologyKnown != tc.known {
			t.Fatal(tc, l)
		}
	}
}
