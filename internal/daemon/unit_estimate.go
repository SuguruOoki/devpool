package daemon

import (
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/SuguruOoki/devpool/internal/cachekey"
	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/estimator"
	"github.com/SuguruOoki/devpool/internal/store"
)

var (
	unitFilter = regexp.MustCompile(`^--filter=(?:@[a-zA-Z0-9_-]+/)?[a-zA-Z0-9_-]+$`)
	unitFile   = regexp.MustCompile(`^(?:\./)?[a-zA-Z0-9_@][a-zA-Z0-9_./@-]*\.(?:test|spec)\.[jt]sx?$`)
)

// unitFilePrefix recognizes only the simple, unquoted subset of the pnpm
// shim's normalized scope. No shell parsing or expansion. A directory, glob,
// custom config, extra option or ambiguous selector keeps the general prior.
// The package filter and runner are separated without persisting their names.
func unitFilePrefix(scope string) string {
	parts := strings.Fields(scope)
	var filter string
	if len(parts) > 0 && unitFilter.MatchString(parts[0]) {
		filter, parts = parts[0], parts[1:]
	}
	runner := "test"
	switch {
	case len(parts) > 0 && parts[0] == "test":
		parts = parts[1:]
	case len(parts) > 1 && parts[0] == "exec" && parts[1] == "vitest":
		runner, parts = "vitest", parts[2:]
	default:
		return ""
	}
	run, single, files := false, false, 0
	for _, arg := range parts {
		switch {
		case arg == "--run" || runner == "vitest" && arg == "run":
			run = true
		case arg == "--maxWorkers=1":
			single = true
		case arg == "--no-file-parallelism":
			continue
		case unitFile.MatchString(arg) && !strings.Contains(arg, ".."):
			files++
		default:
			return ""
		}
	}
	if !run || !single || files < 1 || files > 3 {
		return ""
	}
	return "unit-files-v1:" + cachekey.BytesHash([]byte(runner+"\x00"+filter)) + ":"
}

// Only the in-place pnpm shim supplies this form of scope. In particular,
// CLI --scope, sandbox setup, SQL tests and verification are not comparable.
func unitGroup(rec store.JobRecord, cfg config.Config, kc config.KindConfig, argv []string) string {
	if rec.Project == "" || rec.Kind != core.KindUnitTest || rec.Mode != core.ModeInPlace ||
		rec.Source != "shim" || rec.Command != "pnpm" || rec.Cold || cfg.Resources.UnitTestWorkers != 1 ||
		len(argv) < 2 || !filepath.IsAbs(rec.Worktree) || filepath.IsAbs(relOrAbs(rec.Worktree, rec.Cwd)) {
		return ""
	}
	if n, ok := kc.Env["VITEST_MAX_WORKERS"]; ok && n != "1" {
		return ""
	}
	// Normalization discards global options such as -C and --workspace-root.
	// Do not mix packages when the working directory may have been redirected.
	group := unitFilePrefix(rec.Scope)
	if group == "" || unitFilePrefix(strings.Join(argv[1:], " ")) != group {
		return ""
	}
	return group
}

// A short failure is not evidence that a test fits. Require successful
// measurements, but keep large failures as a floor. Never lower the estimate
// after a matching resource exhaustion or if the group is uncertain.
func unitFileEstimate(rows []store.UnitPeak, group string, general []int64, cfg config.SchedulerConfig) (int64, string) {
	return groupEstimate("unit-files", rows, func(scope string) bool {
		return group != "" && (strings.HasPrefix(scope, group) || unitFilePrefix(scope) == group)
	}, general, cfg)
}

// groupEstimate は、match に合う実測の最大値と全体の中央値の大きい方に係数を掛ける。
func groupEstimate(label string, rows []store.UnitPeak, match func(string) bool, general []int64, cfg config.SchedulerConfig) (int64, string) {
	if len(general) == 0 || math.IsNaN(cfg.SafetyFactor) || math.IsInf(cfg.SafetyFactor, 0) {
		return 0, ""
	}
	var peak int64
	success := 0
	for _, row := range rows {
		// Older shims persisted normalized scopes. Opaque, unclassified
		// digests cannot be assigned to a file group.
		if !match(row.Scope) {
			continue
		}
		if row.State == core.StateResourceExhausted {
			return 0, ""
		}
		if row.State == core.StateSucceeded && row.PeakMB > 0 {
			success++
		}
		peak = max(peak, row.PeakMB)
	}
	if success < max(5, cfg.MinSamples) {
		return 0, ""
	}
	median := estimator.Percentile(general, 50)
	factor := max(1, cfg.SafetyFactor)
	mb := estimator.WithSafetyFactor(max(peak, median), factor)
	return mb, fmt.Sprintf("%s(ok=%d,max=%d,p50=%d)*%g", label, success, peak, median, factor)
}
