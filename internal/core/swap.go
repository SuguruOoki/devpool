package core

import "time"

// SwapSample は macOS の累計カウンターと、その時点の使用量。2 つの取得経路は独立している。
// PageBytes が 0 ならカウンター不明。Usage が nil なら容量不明。0 バイトの実測と区別する。
type SwapSample struct {
	At                time.Time
	PageBytes         uint64
	PagesIn, PagesOut uint64
	Usage             *SwapUsage
}

type SwapUsage struct {
	UsedMiB  float64 `json:"used_mib"`
	TotalMiB float64 `json:"total_mib"`
}

type SwapRates struct {
	Seconds        float64 `json:"seconds"`
	InMiBPerSec    float64 `json:"in_mib_per_sec"`
	OutMiBPerSec   float64 `json:"out_mib_per_sec"`
	OutPagesPerSec float64 `json:"out_pages_per_sec"`
}

// SwapTrend は観測できた区間での使用量の純増減とピーク。入出力速度とは別に扱う。
type SwapTrend struct {
	Seconds   float64 `json:"seconds"`
	ChangeMiB float64 `json:"change_mib"`
	PeakMiB   float64 `json:"peak_mib"`
}

// SwapReport は 1 回分の読み取り専用の集計。取得不能・初回の差分は JSON で null。
type SwapReport struct {
	At               time.Time  `json:"at"`
	Source           string     `json:"source"`
	PageBytes        uint64     `json:"page_bytes"`
	Usage            *SwapUsage `json:"usage"`
	Rates            *SwapRates `json:"rates"`
	Trend            *SwapTrend `json:"trend"`
	WarnOutMiBPerSec float64    `json:"warn_out_mib_per_sec"`
	WarnUsedMiB      float64    `json:"warn_used_mib"`
	OutWarning       bool       `json:"out_warning"`
	UsageHigh        bool       `json:"usage_high"`
}
