package config

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/yamlite"
)

var reserveSize = regexp.MustCompile(`(?i)^([0-9]+(?:\.[0-9]+)?|\.[0-9]+) *(gib|gb|g|mib|mb|m|%)?$`)

// ParseReserveMB は CLI の容量指定をスケジューラと同じ MiB 単位に変換する。
// 割合は設定時の値から一度だけ換算し、従来どおり数値の GiB で保存する。
func ParseReserveMB(size string, physicalMB int64) (int64, error) {
	if physicalMB < MinBudgetMB {
		return 0, fmt.Errorf("メモリ容量を確認できません。resources.physical_memory_gb を確認してください")
	}
	m := reserveSize.FindStringSubmatch(strings.TrimSpace(size))
	if m == nil {
		return 0, fmt.Errorf("予備は 0 以上の容量または割合で指定してください（例 4GiB、512MiB、15%%）")
	}
	n, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, fmt.Errorf("予備の数値が大きすぎます")
	}
	switch strings.ToLower(m[2]) {
	case "mib", "mb", "m":
	case "%":
		n = n * float64(physicalMB) / 100
	default:
		n *= 1024
	}
	// 予備を指定より減らさず、専有予算の下限で予備が削られる入力も拒む。
	n = math.Ceil(n)
	if n > float64(physicalMB-MinBudgetMB) {
		return 0, fmt.Errorf("予備の上限は %d MiB です（計算対象 %d MiB のうち、専有予算に最低 %d MiB 必要です）", physicalMB-MinBudgetMB, physicalMB, MinBudgetMB)
	}
	return int64(n), nil
}

// EditReserve は保存前に設定としての読み直しまで行う。dry-run でも同じ検証を通す。
func EditReserve(src []byte, reserveMB int64) ([]byte, error) {
	gb := float64(reserveMB) / 1024
	edited, err := yamlite.SetNumber(src, "resources", "emergency_reserve_gb", gb)
	if err != nil {
		return nil, err
	}
	cfg, err := decodeFor(edited, physicalMiB())
	if err != nil {
		return nil, err
	}
	if cfg.Resources.EmergencyReserveGB != gb {
		return nil, fmt.Errorf("resources.emergency_reserve_gb の書き換えを確認できません")
	}
	return edited, cfg.Validate()
}

// AutomaticReserve distinguishes a missing or automatic value from a fixed
// reservation that happens to have the same size as today's default.
func AutomaticReserve(src []byte) bool {
	v, err := yamlite.Parse(string(src))
	if err != nil {
		return false
	}
	root, _ := v.(map[string]any)
	r, _ := root["resources"].(map[string]any)
	k := r["emergency_reserve_gb"]
	return k == nil || k == "auto"
}

func ResetReserve(src []byte, detected int64) ([]byte, error) {
	if AutomaticReserve(src) {
		return nil, nil
	}
	edited, err := yamlite.SetAuto(src, "resources", "emergency_reserve_gb")
	if err != nil {
		return nil, err
	}
	c, err := decodeFor(edited, detected)
	if err != nil {
		return nil, err
	}
	if !AutomaticReserve(edited) || c.ReserveMB() != DefaultsFor(c.PhysicalMB(detected)).ReserveMB() {
		return nil, fmt.Errorf("自動設定の反映を確認できません")
	}
	return edited, c.Validate()
}

// EditEstimate は種別の初期予測だけを書き換え、設定として読み直して確かめる。
func EditEstimate(src []byte, kind core.JobKind, mb int64) ([]byte, error) {
	edited, err := yamlite.SetNumber(src, "estimates_mb", string(kind), float64(mb))
	if err != nil {
		return nil, err
	}
	cfg, err := decodeFor(edited, physicalMiB())
	if err != nil {
		return nil, err
	}
	if cfg.EstimateMB(kind) != mb {
		return nil, fmt.Errorf("estimates_mb.%s の書き換えを確認できません", kind)
	}
	return edited, cfg.Validate()
}
