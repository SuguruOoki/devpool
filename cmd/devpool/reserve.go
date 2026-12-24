package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"

	"github.com/SuguruOoki/devpool/internal/capacity"
	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/ipc"
	"github.com/SuguruOoki/devpool/internal/paths"
	"github.com/SuguruOoki/devpool/internal/snapshot"
	"github.com/SuguruOoki/devpool/internal/sysinfo"
)

const reserveUsage = `devpool config reserve [容量|割合|--reset] [--dry-run] [--json]

  devpool config reserve               現在の予備とジョブ予算を確認
  devpool config reserve 4GB --dry-run 変更前後を比較（保存しない）
  devpool config reserve 4GB           予備を 4 GiB に設定
  devpool config reserve 15%           現在の計算対象容量の 15% を固定値で保存
  devpool config reserve --reset       予備だけを容量連動の自動設定に戻す

単位なし・GB・GiB は GiB、MB・MiB は MiB。小数も指定でき、1 MiB 単位で切り上げます。
予備は通常・専有の両方のジョブ予算から差し引きます。OS の空き容量は保証しません。
`

type memoryBudget struct {
	PhysicalMB        int64 `json:"physical_mb"`
	ReserveMB         int64 `json:"reserve_mb"`
	DesktopBaselineMB int64 `json:"desktop_baseline_mb"`
	BudgetMB          int64 `json:"budget_mb"`
	ExclusiveBudgetMB int64 `json:"exclusive_budget_mb"`
}

func budgetFor(c config.Config, detected int64) memoryBudget {
	l := c.Limits(detected, capacity.CPU{})
	return memoryBudget{PhysicalMB: l.CapacityMiB, ReserveMB: l.ReserveMiB, DesktopBaselineMB: l.DesktopMiB, BudgetMB: l.NormalMiB, ExclusiveBudgetMB: l.ExclusiveMiB}
}

type reserveReport struct {
	Automatic bool `json:"automatic"`
	memoryBudget
	Previous *memoryBudget `json:"previous,omitempty"`
	Active   *memoryBudget `json:"active,omitempty"` // daemon が起動中のみ
	DryRun   bool          `json:"dry_run"`
	Changed  bool          `json:"changed"` // ファイルを変更した
	Reloaded bool          `json:"reloaded"`
	Backup   string        `json:"backup,omitempty"`
}

func cmdReserve(f *flags) int {
	if f.b("help") {
		fmt.Print(reserveUsage)
		return exitOK
	}
	for opt := range f.bools {
		switch opt {
		case "reset", "json", "dry-run", "help":
		default:
			errorf("config reserve では --%s を指定できません", opt)
			return exitUsage
		}
	}
	reset := f.b("reset")
	if len(f.pos) > 2 || reset && len(f.pos) > 1 || f.hadDD || len(f.values) != 0 {
		errorf("%s", reserveUsage)
		return exitUsage
	}
	set := len(f.pos) == 2 || reset
	apply := set && !f.b("dry-run")
	var size string
	if set && !reset {
		size = f.pos[1]
	}
	p := pathsOrDie()
	detected := int64(sysinfo.PhysicalMemory() >> 20)
	if apply {
		// config.yaml は rename で入れ替わるので、親ディレクトリをロックする。
		// ロックを待った CLI は直前の更新後の値を読み取る。参照と dry-run は待たない。
		if _, err := os.Stat(p.Config); errors.Is(err, os.ErrNotExist) {
			if _, err := config.ParseReserveMB(size, detected); !reset && err != nil {
				errorf("%v", err)
				return exitUsage
			}
			if err := os.MkdirAll(p.Config, 0o700); err != nil {
				errorf("%v", err)
				return exitInternal
			}
		}
		dir, err := os.Open(p.Config)
		if err != nil {
			errorf("%v", err)
			return exitInternal
		}
		defer dir.Close()
		if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX); err != nil {
			errorf("設定のロックを取得できません: %v", err)
			return exitInternal
		}
	}
	cfg, raw, err := config.LoadSource(p)
	if err != nil {
		errorf("%v", err)
		return exitUsage
	}
	current := budgetFor(cfg, detected)
	rep := reserveReport{memoryBudget: current, Automatic: config.AutomaticReserve(raw), DryRun: f.b("dry-run")}
	var edited []byte
	if set {
		rep.Previous = &current
		if reset {
			cfg.Resources.EmergencyReserveGB = config.DefaultsFor(current.PhysicalMB).Resources.EmergencyReserveGB
			edited, err = config.ResetReserve(raw, detected)
		} else {
			var n int64
			n, err = config.ParseReserveMB(size, current.PhysicalMB)
			if err == nil {
				fixed := float64(n) / 1024
				if rep.Automatic || cfg.Resources.EmergencyReserveGB != fixed {
					edited, err = config.EditReserve(raw, n)
				}
				cfg.Resources.EmergencyReserveGB = fixed
			}
		}
		if err != nil {
			errorf("%v", err)
			return exitUsage
		}
		rep.Automatic = reset
		rep.memoryBudget = budgetFor(cfg, detected)
	}
	rep.Active, err = activeBudget(p, detected, apply)
	if err != nil {
		errorf("daemon の設定を確認できません: %v", err)
		return exitUnavailable
	}
	if apply {
		if rep.Active != nil && rep.Active.PhysicalMB != current.PhysicalMB {
			errorf("daemon と設定ファイルの計算対象容量が異なるため、保存を中止しました。resources.physical_memory_gb を確認してください")
			return exitUsage
		}
		rep.Backup, err = saveReserve(p.ConfigFile(), raw, edited)
		if err != nil {
			errorf("予備を保存できません: %v", err)
			return exitInternal
		}
		rep.Changed = edited != nil
		if rep.Active != nil && rep.Active.ReserveMB != rep.ReserveMB {
			err = ipc.CallTimeout(p.Socket(), ipc.Request{Op: "reload", Version: ipc.ProtocolVersion, Params: []byte(`{"reserve_only":true}`)}, nil, 5*time.Second)
			if err == nil {
				rep.Active, err = activeBudget(p, detected, true)
			}
			if err != nil || rep.Active == nil || rep.Active.ReserveMB != rep.ReserveMB {
				if err != nil {
					errorf("%v", err)
				}
				errorf("ファイル上の予備は %s です。daemon への反映を確認できません。同じコマンドで再試行できます", memorySize(rep.ReserveMB))
				return exitUnavailable
			}
			rep.Reloaded = true
		}
	}
	if f.b("json") {
		printJSON(rep)
	} else {
		rep.print()
	}
	return exitOK
}

// activeBudget は設定を読み取るだけで daemon を起動しない。
func activeBudget(p paths.Paths, detected int64, writing bool) (*memoryBudget, error) {
	var v struct {
		Config struct {
			Version   int              `json:"config_version"`
			Resources config.Resources `json:"resources"`
		} `json:"config"`
		Paths paths.Paths `json:"paths"`
	}
	err := ipc.CallTimeout(p.Socket(), ipc.Request{Op: "config", Version: ipc.ProtocolVersion}, &v, 5*time.Second)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if v.Paths.Config != p.Config {
		return nil, fmt.Errorf("CLI と daemon が異なる設定ディレクトリを参照しています")
	}
	if writing && v.Config.Version != config.FileVersion {
		return nil, fmt.Errorf("daemon の設定形式が一致しないため保存を中止しました。daemon と CLI の版を合わせてください")
	}
	b := budgetFor(config.Config{Resources: v.Config.Resources}, detected)
	return &b, nil
}

// saveReserve は通常ファイルだけを対象にし、読み取り後に外部で編集されていれば中止する。
// edited が nil の場合も、再読み込みの前に同じ設定であることを確かめる。
func saveReserve(path string, raw, edited []byte) (string, error) {
	st, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if st != nil && !st.Mode().IsRegular() {
		return "", fmt.Errorf("%s は通常ファイルではありません", path)
	}
	check := func() error {
		b, err := os.ReadFile(path)
		if raw == nil && errors.Is(err, os.ErrNotExist) || raw != nil && err == nil && bytes.Equal(b, raw) {
			return nil
		}
		return fmt.Errorf("読み取り後に設定ファイルが変更されたため中止しました。再実行してください")
	}
	if err := check(); err != nil || edited == nil {
		return "", err
	}
	var backup string
	mode := os.FileMode(0o600)
	if st != nil {
		mode = st.Mode().Perm()
		backup, err = config.BackupFile(path)
		if err != nil {
			return "", err
		}
		if err := check(); err != nil {
			return "", err
		}
	}
	return backup, snapshot.WriteFileAtomic(path, edited, mode)
}

func memorySize(mib int64) string {
	if mib%128 == 0 {
		return fmt.Sprintf("%g GiB", float64(mib)/1024)
	}
	return fmt.Sprintf("%d MiB", mib)
}

func (r reserveReport) print() {
	fmt.Printf("計算対象 %s  常駐アプリの想定 %s\n", memorySize(r.PhysicalMB), memorySize(r.DesktopBaselineMB))
	row := func(title string, b memoryBudget) {
		fmt.Printf("%s  予備 %s  通常予算 %s  専有予算 %s\n", title, memorySize(b.ReserveMB), memorySize(b.BudgetMB), memorySize(b.ExclusiveBudgetMB))
	}
	if r.Previous == nil && r.Active != nil && *r.Active == r.memoryBudget {
		row("適用中", r.memoryBudget)
	} else if r.Previous == nil {
		row("設定値", r.memoryBudget)
	} else {
		row("変更前", *r.Previous)
		row("変更後", r.memoryBudget)
	}
	switch {
	case r.DryRun:
		fmt.Println("dry-run のため保存・反映はしていません。")
	case r.Reloaded:
		fmt.Println("daemon に反映しました。待機中と新規のジョブに適用します。")
	case r.Active == nil:
		fmt.Println("daemon は停止中です。次回起動時に設定を読み込みます。")
	case r.Previous != nil && !r.Changed && *r.Active == r.memoryBudget:
		fmt.Println("設定と適用中の値は同じです。変更はありません。")
	}
	if r.Active != nil && *r.Active != r.memoryBudget && !(r.DryRun && r.Previous != nil && *r.Active == *r.Previous) {
		row("適用中", *r.Active)
	}
	if r.Automatic {
		fmt.Println("予備は容量に応じて自動計算します。")
	}
	if r.BudgetMB == 0 {
		fmt.Println("通常予算は 0 MiB です。専有予算と実際の余裕の両方を満たす処理だけが開始できます。")
	}
	if r.Backup != "" {
		fmt.Println("変更前の設定を保存しました。", r.Backup)
	}
}
