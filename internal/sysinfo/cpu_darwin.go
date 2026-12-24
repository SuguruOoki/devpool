//go:build darwin && cgo

package sysinfo

/*
#include <sys/types.h>
#include <sys/sysctl.h>
#include <mach/mach.h>
#include <mach/mach_host.h>
#include <stdint.h>

typedef struct {
	int physical, logical, active, valid;
	uint32_t user, system, idle, nice;
} dp_host_cpu_reading;

static int dp_cpu_count(const char *name) {
	int n = 0;
	size_t size = sizeof(n);
	return sysctlbyname(name, &n, &size, NULL, 0) == 0 && size == sizeof(n) && n > 0 ? n : 0;
}

static dp_host_cpu_reading dp_cpu_read(void) {
	dp_host_cpu_reading v = {0};
	v.physical = dp_cpu_count("hw.physicalcpu");
	v.logical = dp_cpu_count("hw.logicalcpu");
	v.active = dp_cpu_count("hw.activecpu");
	mach_port_t host = mach_host_self();
	if (!MACH_PORT_VALID(host)) return v;
	host_cpu_load_info_data_t load;
	mach_msg_type_number_t count = HOST_CPU_LOAD_INFO_COUNT;
	kern_return_t rc = host_statistics(host, HOST_CPU_LOAD_INFO, (host_info_t)&load, &count);
	mach_port_deallocate(mach_task_self(), host);
	if (rc == KERN_SUCCESS && count == HOST_CPU_LOAD_INFO_COUNT) {
		v.valid = 1;
		v.user = load.cpu_ticks[CPU_STATE_USER];
		v.system = load.cpu_ticks[CPU_STATE_SYSTEM];
		v.idle = load.cpu_ticks[CPU_STATE_IDLE];
		v.nice = load.cpu_ticks[CPU_STATE_NICE];
	}
	return v;
}
*/
import "C"

import (
	"time"

	"github.com/SuguruOoki/devpool/internal/capacity"
)

// CPUMonitor uses host tick deltas, not a load average or the sum of all
// process percentages. Call Sample serially. A single sample has no rate.
type CPUMonitor struct {
	last  capacity.CPU
	ticks [4]uint32
	ok    bool
}

func (m *CPUMonitor) nativeSample() capacity.CPU {
	v := C.dp_cpu_read()
	return m.observe(capacity.CPU{Physical: int(v.physical), Logical: int(v.logical), Active: int(v.active), At: time.Now()},
		[4]uint32{uint32(v.user), uint32(v.system), uint32(v.nice), uint32(v.idle)}, v.valid != 0)
}

func (m *CPUMonitor) observe(cur capacity.CPU, ticks [4]uint32, valid bool) capacity.CPU {
	prev, old, ok := m.last, m.ticks, m.ok
	cur.BusyPermille, cur.Measured = 0, false
	m.last, m.ticks, m.ok = cur, ticks, valid
	dt := cur.At.Sub(prev.At)
	if !valid || !ok || dt < 100*time.Millisecond || dt > 6*time.Second || cur.Physical != prev.Physical ||
		cur.Logical != prev.Logical || cur.Active != prev.Active {
		return cur
	}
	var total, idle uint64
	for i, now := range ticks {
		// A wrap or reset discards one interval. Don't extrapolate from
		// counters that may have been reset during sleep.
		if now < old[i] {
			return cur
		}
		n := uint64(now - old[i])
		total += n
		if i == 3 {
			idle = n
		}
	}
	if total > 0 {
		cur.Measured = true
		cur.BusyPermille = int(((total-idle)*1000 + total - 1) / total)
	}
	return cur
}
