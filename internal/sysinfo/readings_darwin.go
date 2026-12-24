//go:build darwin && cgo

package sysinfo

import (
	"github.com/SuguruOoki/devpool/internal/capacity"
	"github.com/SuguruOoki/devpool/internal/core"
)

// These calls always use native measurements. Only the separate integration
// test build replaces this entire file with a synthetic Mac via go -overlay.
func PhysicalMemory() uint64                                        { return nativePhysicalMemory() }
func MemorySnapshot() (core.MemorySnapshot, core.SwapSample, error) { return nativeMemorySnapshot() }
func (m *CPUMonitor) Sample() capacity.CPU                          { return m.nativeSample() }
