package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/SuguruOoki/devpool/internal/capacity"
	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/scan"
	"github.com/SuguruOoki/devpool/internal/sysinfo"
	"github.com/SuguruOoki/devpool/internal/worktree"
)

func diagnosticDir(f *flags) (string, error) {
	dir := f.s("cwd")
	if f.has("cwd") && dir == "" {
		return "", fmt.Errorf("--cwd に対象のディレクトリが必要です")
	}
	if dir == "" {
		return os.Getwd()
	}
	return filepath.Abs(config.ExpandHome(dir))
}

type diagnosis struct {
	CPU          capacity.CPU         `json:"cpu"`
	Limits       capacity.Limits      `json:"limits"`
	ReadOnly     bool                 `json:"read_only"`
	Architecture string               `json:"architecture"`
	CPUs         int                  `json:"logical_cpus"`
	Project      string               `json:"project,omitempty"`
	Root         string               `json:"root,omitempty"`
	Issue        string               `json:"target_issue,omitempty"`
	Commands     []string             `json:"commands"`
	Memory       *core.MemorySnapshot `json:"memory"`
	Pressure     string               `json:"kernel_pressure"`
	Reserve      int64                `json:"reserve_mib"`
	Method       string               `json:"estimator"`
	Browsers     []scan.Observation   `json:"browsers"`
}

// No startDaemon, APFS probe, project scripts or browser/agent CLI calls here.
func readOnlyDoctor(f *flags) int {
	cwd, err := diagnosticDir(f)
	if err != nil || len(f.pos) > 0 || f.hadDD {
		errorf("使い方: devpool doctor --read-only [--cwd PATH] [--json]")
		return exitUsage
	}
	p := pathsOrDie()
	cfg, err := config.Load(p)
	if err != nil {
		errorf("設定ファイルを読めません")
		return exitUsage
	}
	projects, err := config.LoadProjects(p)
	if err != nil {
		errorf("プロジェクト設定を読めません")
		return exitUsage
	}
	d := diagnosis{ReadOnly: true, Architecture: runtime.GOARCH, CPUs: runtime.NumCPU(), Commands: []string{"doctor --read-only", "status", "swap"}, Pressure: "unknown", Reserve: cfg.ReserveMB(),
		Method: "min(物理 − app − wired − 圧縮, free + min(inactive, file-backed − speculative) / 2)。free に speculative を再加算しません"}
	d.CPU = readCPU()
	d.Limits = cfg.Limits(int64(sysinfo.PhysicalMemory()>>20), d.CPU)
	wt, proj, err := worktree.Route(cwd, projects)
	if err != nil {
		d.Issue = "Git の作業ディレクトリを確認できません。devpool run は登録せずに利用できます"
	} else if proj == nil {
		d.Issue = "未登録のリポジトリです。devpool project templates で設定例を確認できます"
	} else {
		d.Project, d.Root = proj.Name, wt.Root
		d.Commands = append(d.Commands, "project list", "recommend")
	}
	if s, sw, err := sysinfo.MemorySnapshot(); err == nil {
		d.Memory = &s
		s.Swap = &core.SwapReport{At: sw.At, PageBytes: sw.PageBytes, Source: "read_only", Usage: sw.Usage}
		s.Pressure = core.Pressure(-1)
		if name, ok := map[int]string{1: "normal", 2: "warning", 4: "critical"}[s.KernelLevel]; ok {
			d.Pressure = name
			s.Pressure = core.ParsePressure(name)
		}
		if sw.Usage == nil {
			s.SwapUsedMB, s.SwapTotalMB = -1, -1
		}
	}
	if ps, err := sysinfo.NewSampler().ProcessTable(sysinfo.Options{OnlyUID: os.Getuid(), WithArgs: true}); err == nil {
		d.Browsers = scan.Observe(ps)
	}
	if f.b("json") {
		printJSON(d)
		return exitOK
	}
	fmt.Printf("読み取り専用  macOS %s  論理 CPU %d\n", d.Architecture, d.CPUs)
	fmt.Println(cpuLine(d.CPU, d.Limits))
	if d.Issue != "" {
		fmt.Println(d.Issue)
	} else {
		fmt.Printf("プロジェクト %s  Worktree %s\n", d.Project, d.Root)
	}
	for _, cmd := range d.Commands {
		fmt.Println("  devpool", cmd)
	}
	fmt.Printf("カーネルのメモリプレッシャー %s  予備 %d MiB\n", d.Pressure, d.Reserve)
	if m := d.Memory; m != nil {
		swap := "unknown"
		if m.Swap != nil && m.Swap.Usage != nil {
			swap = fmt.Sprintf("%.1f MiB", m.Swap.Usage.UsedMiB)
		}
		fmt.Printf("物理 %d MiB  検証用推定 %d MiB（予備控除前）  圧縮 %d MiB  swap %s\n%s\n", m.PhysicalMB, m.VerificationMB, m.CompressedMB, swap, d.Method)
	}
	fmt.Println("ブラウザと制御プロセス（観測のみ。Orca はアプリ全体。共有ページの重複を含む）")
	if d.Browsers == nil {
		fmt.Println("  取得不能")
	}
	for _, b := range d.Browsers {
		mem := "unknown"
		if b.MemoryMiB != nil {
			mem = fmt.Sprintf("%.0f MiB", *b.MemoryMiB)
			if !b.FootprintOnly {
				mem += "（RSS 含む）"
			}
		}
		if b.Warning {
			mem += " 警告"
		}
		fmt.Printf("  %s pid=%d  親=%d  起動元=%s  子孫=%d  %s\n", b.Product, b.PID, b.PPID, b.Origin, b.Descendants, mem)
	}
	return exitOK
}
