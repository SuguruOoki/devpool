package config

import (
	"encoding/json"
	"errors"
	"math"
	"strconv"

	"github.com/SuguruOoki/devpool/internal/capacity"
	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/yamlite"
)

// DefaultsFor is deterministic. The caller supplies the detected physical
// capacity reduced by any explicit cap. Explicit YAML values take precedence.
func DefaultsFor(m int64) Config {
	c := baseConfig()
	m = max(0, min(m, 1<<40))
	c.Resources.EmergencyReserveGB, c.Resources.DesktopBaselineGB = autoDeductions(m)
	c.Browser.Memory = browserFor(m)
	return c
}

func autoDeductions(m int64) (reserve, desktop float64) {
	n := float64(max(0, m))
	return min(n, max(1024.0, min(8192.0, n/8))) / 1024, n / 4096
}

// Scale soft and emergency browser thresholds for smaller budgets. Do not
// inflate the browser allowance or discount a job's measured peak on large Macs.
func browserFor(m int64) BrowserMemory {
	scale := func(base int64) int64 { return (base*max(12*1024, min(m, 24*1024)) + 24*1024 - 1) / (24 * 1024) }
	return BrowserMemory{TargetMB: scale(1500), WarningMB: scale(2000), RecycleMB: scale(3000), EmergencyMB: scale(4000), MonitorIntervalSeconds: 2}
}

// Read explicit settings over machine-sized defaults. Existing configurations
// with a partial browser threshold group retain the other legacy values.
func decodeFor(src []byte, detected int64) (Config, error) {
	parsed, err := yamlite.Parse(string(src))
	if err != nil {
		return Config{}, err
	}
	root, ok := parsed.(map[string]any)
	if !ok {
		return Config{}, errors.New("config: expected a mapping")
	}
	for _, k := range []string{"config_version", "resources", "logs", "agents", "browser"} {
		if v, present := root[k]; present && v == nil {
			return Config{}, errors.New("config: null is not supported for " + k)
		}
	}
	r, _ := root["resources"].(map[string]any)
	for _, k := range []string{"emergency_reserve_gb", "desktop_baseline_gb", "physical_memory_gb", "max_cpus"} {
		if v, present := r[k]; present && v == nil {
			return Config{}, errors.New("config: null is not supported for resources." + k)
		}
	}
	for _, k := range []string{"emergency_reserve_gb", "desktop_baseline_gb"} {
		if r[k] == "auto" {
			delete(r, k)
		}
	}
	b, err := json.Marshal(root)
	if err != nil {
		return Config{}, err
	}
	var capOnly struct {
		Resources struct {
			PhysicalMemoryGB Flex `json:"physical_memory_gb"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(b, &capOnly); err != nil {
		return Config{}, err
	}
	current := Config{Resources: Resources{PhysicalMemoryGB: capOnly.Resources.PhysicalMemoryGB}}
	c := DefaultsFor(current.PhysicalMB(detected))
	// Older files may explicitly set only pages/s (including zero to
	// disable). Do not mask that choice with the portable MiB/s default.
	pressure, _ := root["pressure"].(map[string]any)
	if _, hasPages := pressure["swapout_warn_pages_per_sec"]; hasPages {
		if _, hasRate := pressure["swapout_warn_mib_per_sec"]; !hasRate {
			c.Pressure.SwapoutWarnMiBPerSec = 0
		}
	}
	browser, _ := root["browser"].(map[string]any)
	group, _ := browser["memory"].(map[string]any)
	for _, k := range []string{"target_mb", "warning_mb", "recycle_mb", "emergency_mb"} {
		if _, ok := group[k]; ok {
			c.Browser.Memory = browserFor(24 * 1024)
			break
		}
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return Config{}, err
	}
	return c, nil
}

// defaultSource omits machine-dependent values. Copying a new file between
// Macs keeps automatic sizing. Explicit old settings are not rewritten.
func defaultSource() ([]byte, error) {
	b, err := json.Marshal(Default())
	if err != nil {
		return nil, err
	}
	var root map[string]any
	if err = json.Unmarshal(b, &root); err != nil {
		return nil, err
	}
	r := root["resources"].(map[string]any)
	delete(r, "emergency_reserve_gb")
	delete(r, "desktop_baseline_gb")
	group := root["browser"].(map[string]any)["memory"].(map[string]any)
	for _, k := range []string{"target_mb", "warning_mb", "recycle_mb", "emergency_mb"} {
		delete(group, k)
	}
	return yamlite.Marshal(root)
}

// PhysicalMB is a planning cap. A setting cannot manufacture physical RAM.
func (c Config) PhysicalMB(detected int64) int64 {
	if v, err := strconv.ParseFloat(string(c.Resources.PhysicalMemoryGB), 64); err == nil && v > 0 && v <= 1<<30 {
		return max(0, min(detected, int64(v*1024)))
	}
	return max(0, detected)
}

// MinBudgetMB constrains interactive reserve edits only. It is never a floor
// for available resources. A calculated zero means no jobs can start.
const MinBudgetMB int64 = 1024

func (c Config) ReserveMB() int64 { return int64(math.Ceil(c.Resources.EmergencyReserveGB * 1024)) }

func (c Config) Limits(detected int64, cpu capacity.CPU) capacity.Limits {
	m := c.PhysicalMB(detected)
	p := capacity.Policy{MaxMemoryMiB: m, MaxCPUs: c.Resources.MaxCPUs}
	reserve, base := autoDeductions(m)
	if c.Resources.EmergencyReserveGB != reserve {
		n := c.ReserveMB()
		p.ReserveMiB = &n
	}
	if c.Resources.DesktopBaselineGB != base {
		n := int64(math.Ceil(c.Resources.DesktopBaselineGB * 1024))
		p.DesktopMiB = &n
	}
	return capacity.Calculate(detected, cpu, p)
}

func (c Config) BudgetMB(m int64) int64          { return c.Limits(m, capacity.CPU{}).NormalMiB }
func (c Config) ExclusiveBudgetMB(m int64) int64 { return c.Limits(m, capacity.CPU{}).ExclusiveMiB }

// CPURequest is a reservation estimate. The number of tests never changes.
func (c Config) CPURequest(kind core.JobKind) int {
	n := max(1, c.CPUs[string(kind)])
	switch kind {
	case core.KindUnitTest:
		n = max(n, c.Resources.UnitTestWorkers)
	case core.KindSQLTest:
		n = max(n, c.Resources.SQLTestWorkers)
	}
	return n
}
