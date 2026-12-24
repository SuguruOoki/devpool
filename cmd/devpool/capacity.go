package main

import (
	"fmt"
	"time"

	"github.com/SuguruOoki/devpool/internal/capacity"
	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/sysinfo"
)

func readCPU() capacity.CPU {
	var m sysinfo.CPUMonitor
	return sampleCPU(m.Sample, time.Sleep)
}

// Consecutive reads can report the same host counters. Retry for at most
// one second, retaining the distinction between unknown and measured zero.
func sampleCPU(sample func() capacity.CPU, wait func(time.Duration)) capacity.CPU {
	v := sample()
	for i := 0; i < 4 && !v.Measured; i++ {
		wait(250 * time.Millisecond)
		v = sample()
	}
	return v
}

func cpuLine(cpu capacity.CPU, l capacity.Limits) string {
	val := func(i int) string {
		if i < 1 {
			return "不明"
		}
		return fmt.Sprint(i)
	}
	load := "不明"
	if l.LoadKnown && cpu.Measured {
		load = fmt.Sprintf("%.1f%%", float64(cpu.BusyPermille)/10)
	}
	return fmt.Sprintf("CPU 物理 %s  論理 %s  有効 %s  負荷 %s  予算 %d 枠  負荷考慮後 %d 枠（予約控除前）", val(cpu.Physical), val(cpu.Logical), val(cpu.Active), load, l.CPUs, l.FreeCPUs)
}

// cmdCapacity is read-only. It neither starts nor contacts a daemon.
func cmdCapacity(f *flags) int {
	if f.b("help") {
		fmt.Println("devpool config capacity [--json]  ファイル上の設定と自動値を比較（変更なし）")
		return exitOK
	}
	if len(f.pos) != 1 || f.hadDD || f.b("reset") || len(f.values) > 0 {
		return exitUsage
	}
	cfg, raw, err := config.LoadSource(pathsOrDie())
	if err != nil {
		errorf("設定の読み込みに失敗しました: %v", err)
		return exitUsage
	}
	cpu := readCPU()
	m := int64(sysinfo.PhysicalMemory() >> 20)
	current := cfg.Limits(m, cpu)
	auto := config.DefaultsFor(current.CapacityMiB)
	auto.Resources.PhysicalMemoryGB = cfg.Resources.PhysicalMemoryGB
	defaults := auto.Limits(m, cpu)
	automatic := config.AutomaticReserve(raw)
	if f.b("json") {
		printJSON(map[string]any{
			"read_only": true, "cpu": cpu, "configured": current, "automatic": defaults,
			"automatic_reserve": automatic, "configured_browser": cfg.Browser.Memory,
			"automatic_browser": auto.Browser.Memory, "cpu_slots": cfg.CPUs,
		})
		return exitOK
	}
	fmt.Printf("読み取り専用  物理 %d MiB  計算対象 %d MiB  予備は自動 %t\n", m, current.CapacityMiB, automatic)
	if m == 0 {
		fmt.Println("物理容量は未取得です。計測できるまで新規の開始を保留します。")
	}
	fmt.Println(cpuLine(cpu, current))
	fmt.Println("               予備    常駐     通常     専有   CPU   ブラウザ警告 / 再生成 / 緊急（MiB）")
	row := func(label string, l capacity.Limits, b config.BrowserMemory) {
		fmt.Printf("%s %7d %7d %8d %8d %5d        %d / %d / %d\n", label, l.ReserveMiB, l.DesktopMiB, l.NormalMiB, l.ExclusiveMiB, l.CPUs, b.WarningMB, b.RecycleMB, b.EmergencyMB)
	}
	row("設定値  ", current, cfg.Browser.Memory)
	row("自動計算", defaults, auto.Browser.Memory)
	fmt.Println("ファイル上の設定と、容量上限を維持して自動計算した場合の比較です。稼働中の値は status で確認できます。")
	return exitOK
}
