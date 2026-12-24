//go:build darwin && cgo

package sysinfo

import (
	"github.com/SuguruOoki/devpool/internal/capacity"
	"testing"
	"time"
)

func TestCPUIntervals(t *testing.T) {
	m := new(CPUMonitor)
	v := capacity.CPU{Physical: 4, Logical: 8, Active: 8, At: time.Unix(100, 0)}
	try := func(sec int, counts [4]uint32, ok bool, want int) {
		t.Helper()
		v.At = v.At.Add(time.Duration(sec) * time.Second)
		u := m.observe(v, counts, ok)
		if u.Measured != (want >= 0) || want >= 0 && u.BusyPermille != want {
			t.Fatal(sec, counts, u, want)
		}
	}
	a := [4]uint32{5, 10, 2, 3}
	try(1, a, true, -1)
	try(2, [4]uint32{25, 15, 2, 78}, true, 250)
	try(2, [4]uint32{25, 15, 2, 178}, true, 0)
	try(2, [4]uint32{25, 15, 2, 178}, true, -1)
	try(1, a, true, -1)
	try(1, [4]uint32{5, 10, 3, 3}, true, 1000)
	try(10, [4]uint32{5, 10, 4, 3}, true, -1)
	try(1, a, false, -1)
	try(1, a, true, -1)
	v.Active = 4
	try(1, [4]uint32{5, 10, 2, 88}, true, -1)
}

func TestHostCPUSmoke(t *testing.T) {
	var m CPUMonitor
	a := m.Sample()
	if a.Measured || a.At.IsZero() || a.Physical < 0 || a.Logical < 0 || a.Active < 0 {
		t.Fatal(a)
	}
	time.Sleep(250 * time.Millisecond)
	b := m.Sample()
	if b.BusyPermille < 0 || b.BusyPermille > 1000 || b.At.Before(a.At) {
		t.Fatal(b)
	}
	t.Logf("physical=%d logical=%d active=%d load_known=%t busy_permille=%d", b.Physical, b.Logical, b.Active, b.Measured, b.BusyPermille)
}
