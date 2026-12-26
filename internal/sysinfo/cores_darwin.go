package sysinfo

import (
	"fmt"
	"syscall"

	"github.com/SuguruOoki/devpool/internal/capacity"
	"github.com/SuguruOoki/devpool/internal/tune"
)

// Chip は CPU の名前。取得できなければ空。
func Chip() string {
	s, _ := syscall.Sysctl("machdep.cpu.brand_string")
	return s
}

// Cores は性能の高い順のコア構成。Intel Mac など、区別のない CPU では空。
func Cores() []tune.Core {
	out := []tune.Core{}
	n, _ := syscall.SysctlUint32("hw.nperflevels")
	for i := range min(n, 8) {
		name, _ := syscall.Sysctl(fmt.Sprintf("hw.perflevel%d.name", i))
		count, err := syscall.SysctlUint32(fmt.Sprintf("hw.perflevel%d.physicalcpu", i))
		if err != nil || count == 0 {
			return []tune.Core{}
		}
		out = append(out, tune.Core{Name: name, Count: int(count)})
	}
	return out
}

// CPUTopology はコア数だけを読む（負荷は測らない）。
func CPUTopology() capacity.CPU { return (&CPUMonitor{}).Sample() }
