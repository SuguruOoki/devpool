//go:build darwin && cgo

package config

import "github.com/SuguruOoki/devpool/internal/sysinfo"

func physicalMiB() int64 { return int64(sysinfo.PhysicalMemory() >> 20) }
