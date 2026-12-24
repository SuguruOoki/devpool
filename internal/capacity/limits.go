// Package capacity computes admission budgets without inspecting the host.
package capacity

import "time"

// Policy values are in MiB. Nil means automatic. A non-nil zero deliberately
// reserves nothing. Caps only reduce the scheduler's budget, never enlarge it.
type Policy struct {
	MaxMemoryMiB           int64
	ReserveMiB, DesktopMiB *int64
	MaxCPUs                int
}

// CPU contains host counts and the fraction busy, in thousandths of the
// machine, over a recent measurement window. Unknown counts are zero.
type CPU struct {
	Physical     int       `json:"physical"`
	Logical      int       `json:"logical"`
	Active       int       `json:"active"`
	BusyPermille int       `json:"busy_permille"`
	Measured     bool      `json:"measured"`
	At           time.Time `json:"at"`
}

// Limits is a complete snapshot. A calculated zero is a hard zero.
type Limits struct {
	PhysicalMiB   int64 `json:"physical_mib"`
	CapacityMiB   int64 `json:"capacity_mib"`
	ReserveMiB    int64 `json:"reserve_mib"`
	DesktopMiB    int64 `json:"desktop_mib"`
	NormalMiB     int64 `json:"normal_mib"`
	ExclusiveMiB  int64 `json:"exclusive_mib"`
	CPUs          int   `json:"cpus"`
	FreeCPUs      int   `json:"free_cpus"`
	TopologyKnown bool  `json:"topology_known"`
	LoadKnown     bool  `json:"load_known"`
}

// Calculate never assumes that an unknown host has allocatable memory.
// Normal and exclusive budgets round down once, after proportional deductions.
func Calculate(physicalMiB int64, cpu CPU, p Policy) Limits {
	m := max(0, physicalMiB)
	l := Limits{PhysicalMiB: m}
	if p.MaxMemoryMiB > 0 {
		m = min(m, p.MaxMemoryMiB)
	}
	l.CapacityMiB = m
	// Use eighths of a MiB to avoid rounding two proportional deductions up.
	// Explicitly cap arithmetic far above the supported physical range.
	m = min(m, 1<<48)
	r := min(m*8, min(int64(8192*8), max(int64(1024*8), m)))
	d := m * 2
	if p.ReserveMiB != nil {
		r = min(m, max(0, *p.ReserveMiB)) * 8
	}
	if p.DesktopMiB != nil {
		d = min(m, max(0, *p.DesktopMiB)) * 8
	}
	l.ReserveMiB = (r + 7) / 8
	l.DesktopMiB = (d + 7) / 8
	l.NormalMiB = max(0, m*8-r-d) / 8
	l.ExclusiveMiB = (m*8 - r) / 8
	c := cpu.Physical
	if cpu.Active > 0 && c > 0 {
		c = min(c, cpu.Active)
	}
	if cpu.Logical > 0 && c > 0 {
		c = min(c, cpu.Logical)
	}
	l.TopologyKnown = c > 0 && cpu.Active > 0
	if !l.TopologyKnown {
		c = 1
	}
	c = min(c, 1<<20)
	l.CPUs = max(1, c*3/4)
	if p.MaxCPUs > 0 {
		l.CPUs = min(l.CPUs, p.MaxCPUs)
	}
	l.LoadKnown = cpu.Measured && cpu.BusyPermille >= 0 && cpu.BusyPermille <= 1000
	// Missing load data permits one reservation, never unbounded starts.
	l.FreeCPUs = 1
	if l.LoadKnown {
		free := c * (1000 - cpu.BusyPermille) / 1000
		if cpu.BusyPermille < 750 {
			free = max(1, free)
		}
		if cpu.BusyPermille >= 900 {
			free = 0
		}
		l.FreeCPUs = min(l.CPUs, free)
	}
	return l
}

// Available subtracts real host use from the actual physical capacity.
// A smaller policy cap is already accounted for in NormalMiB/ExclusiveMiB.
func (l Limits) Available(usedMiB int64) int64 {
	if usedMiB < 0 {
		return 0
	}
	return max(0, l.PhysicalMiB-l.ReserveMiB-min(usedMiB, l.PhysicalMiB))
}
