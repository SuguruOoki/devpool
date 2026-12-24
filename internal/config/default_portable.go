//go:build !darwin || !cgo

package config

// Without the native monitor no physical memory is assumed to exist.
func physicalMiB() int64 { return 0 }
