package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/daemon"
	"github.com/SuguruOoki/devpool/internal/ipc"
	"github.com/SuguruOoki/devpool/internal/pressure"
	"github.com/SuguruOoki/devpool/internal/sysinfo"
)

const swapUsage = `devpool swap [--watch [--interval 秒] [--count 件数]] [--json]

  devpool swap                         最新の使用量・増減・ピーク・IN/OUT
  devpool swap --watch                 継続表示（Ctrl-C で終了）
  devpool swap --watch --interval 1    macOS から直接、1 秒ごとに計測
  devpool swap --watch --json          新しい計測ごとに JSON を 1 行ずつ出力
  devpool events --kind swap           daemon が記録した通知、警告、回復

IN は読み戻し、OUT は書き出しのページ数を MiB/秒に換算した値です。
増減とピークは直近最大 5 分の観測区間です。容量だけを理由にジョブを止めません。
旧 daemon または停止中は CLI が直接計測します。直接計測はイベントや設定に影響しません。
`

// localSwap は daemon がスワップの集計に対応していない場合や、表示専用の
// 監視間隔が指定されたときに使う。設定は読み取るだけで、ログも残さない。
type localSwap struct {
	monitor     pressure.SwapMonitor
	cfg         pressure.Config
	initialized bool
}

func (l *localSwap) read(interval time.Duration) (*core.SwapReport, error) {
	if !l.initialized {
		cfg, err := config.Load(pathsOrDie())
		if err != nil {
			return nil, err
		}
		l.cfg = daemon.PressureConfig(cfg.Pressure)
		l.initialized = true
	}
	r := l.monitor.Observe(sysinfo.ReadSwap(), l.cfg, interval)
	r.Source = "local"
	return &r, nil
}

// readDaemonSwap はプロセス表やプロジェクト情報を収集しない軽量の問い合わせ。
func readDaemonSwap() (*core.SwapReport, error) {
	var r *core.SwapReport
	err := ipc.CallTimeout(pathsOrDie().Socket(), ipc.Request{Op: "swap", Version: ipc.ProtocolVersion}, &r, 3*time.Second)
	var remote *ipc.RemoteError
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) || (errors.As(err, &remote) && remote.Code == exitUsage) {
		return nil, nil
	}
	return r, err
}

func cmdSwap(args []string) int {
	f := parseFlags(args, []string{"watch"}, []string{"interval", "count"})
	if f.err != nil {
		errorf("%v", f.err)
		return exitUsage
	}
	if f.b("help") {
		fmt.Print(swapUsage)
		return exitOK
	}
	watch := f.b("watch")
	interval, err := f.i("interval", 2)
	count, cerr := f.i("count", 0)
	if err != nil || cerr != nil || interval < 1 || interval > 86400 || (f.has("count") && count < 1) || (!watch && (f.has("interval") || f.has("count"))) || len(f.pos) != 0 || f.hadDD {
		errorf("使い方: devpool swap [--watch [--interval 1〜86400] [--count 正の整数]] [--json]")
		return exitUsage
	}
	for k := range f.bools {
		if k != "watch" && k != "help" && k != "json" {
			errorf("swap では --%s を指定できません", k)
			return exitUsage
		}
	}
	for k := range f.values {
		if k != "interval" && k != "count" {
			errorf("swap では --%s を指定できません", k)
			return exitUsage
		}
	}
	delay := time.Duration(interval) * time.Second
	direct := f.has("interval")
	var local localSwap
	var last time.Time
	var lastHeader string
	enc := json.NewEncoder(os.Stdout)
	for n := 0; ; {
		var r *core.SwapReport
		if !direct {
			r, err = readDaemonSwap()
			if err == nil && r == nil {
				direct = true
			}
		}
		if direct {
			r, err = local.read(delay)
			if err == nil && !watch && r.PageBytes > 0 {
				// 初回の表示でも 2 回の実測から速度を求める。
				time.Sleep(time.Second)
				r, err = local.read(delay)
			}
		}
		if err != nil {
			errorf("スワップの監視に失敗しました: %v", err)
			return exitUnavailable
		}
		if !r.At.Equal(last) {
			if f.b("json") {
				if err := enc.Encode(r); err != nil {
					return exitInternal
				}
			} else {
				source := "daemon"
				if direct {
					source = "CLI 直接計測（履歴に記録しません）"
				}
				header := source + "  " + swapThresholdText(r)
				if header != lastHeader {
					fmt.Println(header)
					lastHeader = header
				}
				fmt.Printf("%s  %s\n", r.At.Local().Format("15:04:05"), swapLine(r))
			}
			n++
			last = r.At
		}
		if !watch || n == count {
			return exitOK
		}
		time.Sleep(delay)
	}
}

func swapThresholdText(r *core.SwapReport) string {
	var lines []string
	if r.WarnOutMiBPerSec > 0 {
		lines = append(lines, fmt.Sprintf("OUT %g MiB/s", r.WarnOutMiBPerSec))
	}
	if r.WarnUsedMiB > 0 {
		unit := fmt.Sprintf("%g MiB", r.WarnUsedMiB)
		if r.WarnUsedMiB >= 1024 && r.WarnUsedMiB == float64(int64(r.WarnUsedMiB)) {
			unit = memorySize(int64(r.WarnUsedMiB))
		}
		lines = append(lines, "使用量 "+unit)
	}
	if len(lines) == 0 {
		return "スワップ通知基準なし"
	}
	return "通知基準  " + strings.Join(lines, "  ")
}

func swapUsageText(u *core.SwapUsage) string {
	if u == nil {
		return "使用量不明"
	}
	return fmt.Sprintf("%.2f / %.2f GiB", u.UsedMiB/1024, u.TotalMiB/1024)
}

func memorySwapLine(m core.MemorySnapshot) string {
	if m.Swap != nil {
		return swapLine(m.Swap)
	}
	// 旧 daemon は IN と集計期間を持たない。OUT は返された単位で表示する。
	if m.At.IsZero() {
		return "スワップ 計測中"
	}
	usage := "使用量不明"
	if m.SwapTotalMB > 0 {
		usage = swapUsageText(&core.SwapUsage{UsedMiB: float64(m.SwapUsedMB), TotalMiB: float64(m.SwapTotalMB)})
	}
	return fmt.Sprintf("スワップ %s  OUT %.0f pages/s（IN と増減は devpool swap）", usage, m.SwapOutsPerSec)
}

func rateText(v float64) string {
	if v > 0 && v < 0.01 {
		return "<0.01"
	}
	return fmt.Sprintf("%.2f", v)
}

func swapLine(r *core.SwapReport) string {
	if r == nil {
		return "スワップ 計測値なし"
	}
	fields := []string{"スワップ " + swapUsageText(r.Usage)}
	if r.UsageHigh && r.Usage != nil {
		fields = append(fields, "使用量通知中")
	}
	if r.Rates != nil {
		fields = append(fields, fmt.Sprintf("IN %s / OUT %s MiB/s（%.1f秒平均）", rateText(r.Rates.InMiBPerSec), rateText(r.Rates.OutMiBPerSec), r.Rates.Seconds))
	} else if r.PageBytes == 0 {
		fields = append(fields, "IN / OUT 取得不能")
	} else {
		fields = append(fields, "IN / OUT 計測中")
	}
	switch {
	case r.OutWarning:
		fields = append(fields, "OUT 警告中")
	case r.Rates != nil && r.WarnOutMiBPerSec > 0 && r.Rates.OutMiBPerSec >= r.WarnOutMiBPerSec:
		fields = append(fields, "OUT 基準以上")
	}
	if t := r.Trend; t != nil {
		fields = append(fields, fmt.Sprintf("直近%.0f秒 %+.1f MiB  ピーク %.2f GiB", t.Seconds, t.ChangeMiB, t.PeakMiB/1024))
	}
	return strings.Join(fields, "  ")
}
