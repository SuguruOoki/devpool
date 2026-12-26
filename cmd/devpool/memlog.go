package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/SuguruOoki/devpool/internal/memlog"
)

// parseAgo は 7d / 12h / 30m を「今からどれだけ前か」に変換する。
func parseAgo(v string) (time.Duration, error) {
	var d time.Duration
	var err error
	if n, ok := strings.CutSuffix(v, "d"); ok {
		var days float64
		days, err = strconv.ParseFloat(n, 64)
		d = time.Duration(days * 24 * float64(time.Hour))
	} else {
		d, err = time.ParseDuration(v)
	}
	if err != nil || d < 0 || d > 366*24*time.Hour {
		return 0, fmt.Errorf("期間は 7d、12h、30m の形で指定してください: %s", v)
	}
	return d, nil
}

func memoryPeriod(f *flags, def string) (map[string]time.Time, error) {
	since, until := def, "0h"
	if f.has("since") {
		since = f.s("since")
	}
	if f.has("until") {
		until = f.s("until")
	}
	a, err := parseAgo(since)
	if err != nil {
		return nil, err
	}
	b, err := parseAgo(until)
	if err != nil {
		return nil, err
	}
	if a <= b {
		return nil, fmt.Errorf("--since は --until より前にしてください")
	}
	now := time.Now()
	return map[string]time.Time{"since": now.Add(-a), "until": now.Add(-b)}, nil
}

// cmdMemorySamples は記録を 1 行 1 件の JSON で出す。
func cmdMemorySamples(args []string) int {
	f := parseFlags(args, nil, []string{"since", "until"})
	if f.err != nil {
		errorf("%v", f.err)
		return exitUsage
	}
	p, err := memoryPeriod(f, "24h")
	if err == nil && p["until"].Sub(p["since"]) > 7*24*time.Hour {
		err = fmt.Errorf("samples で一度に出せるのは 7 日分までです。--since と --until で区切ってください")
	}
	if err != nil {
		errorf("%v", err)
		return exitUsage
	}
	var out []memlog.Sample
	if err := call("memory-samples", p, &out); err != nil {
		errorf("%v", err)
		return remoteCode(err, exitUnavailable)
	}
	enc := json.NewEncoder(os.Stdout)
	for _, s := range out {
		if err := enc.Encode(s); err != nil {
			return exitInternal
		}
	}
	return exitOK
}

// cmdMemoryReport は配分を見直すための集計を出す。設定は変えない。
func cmdMemoryReport(args []string) int {
	f := parseFlags(args, nil, []string{"since", "until"})
	if f.err != nil {
		errorf("%v", f.err)
		return exitUsage
	}
	p, err := memoryPeriod(f, "7d")
	if err != nil {
		errorf("%v", err)
		return exitUsage
	}
	var r memlog.Report
	if err := call("memory-report", p, &r); err != nil {
		errorf("%v", err)
		return remoteCode(err, exitUnavailable)
	}
	if f.b("json") {
		printJSON(r)
		return exitOK
	}
	fmt.Printf("期間 %s 〜 %s  メモリの記録 %d 分 / ジョブ %d 件\n", r.Since.Format("01-02 15:04"), r.Until.Format("01-02 15:04"), r.Coverage.RecordedMinutes, r.Coverage.Jobs)
	if r.Coverage.Samples > 0 {
		fmt.Printf("使用量 中央値 %s / P95 %s  空きの最小 %s\n", mb(r.Machine.UsedMB.P50), mb(r.Machine.UsedMB.P95), mb(r.Machine.MinAvailableMB))
	}
	fmt.Println("\nジョブの予測と実測:")
	t := tw(os.Stdout)
	fmt.Fprintln(t, "  PROJECT\tKIND\tMODE\t件数\tピーク中央値\tP95\t最新の予測\t待機P95\t未実行のまま時間切れ")
	for i, k := range r.JobKinds {
		if i == 15 {
			break
		}
		fmt.Fprintf(t, "  %s\t%s\t%s\t%d\t%s\t%s\t%s\t%s\t%d\n", truncate(k.Project, 24), k.Kind, k.Mode, k.Runs, mb(k.PeakMB.P50), mb(k.PeakMB.P95), mb(k.LatestEstimateMB),
			time.Duration(k.WaitSec.P95)*time.Second, k.NeverStarted)
	}
	t.Flush()
	if len(r.Apps) > 0 {
		fmt.Println("\nアプリ別（中央値 / P95）:")
		t = tw(os.Stdout)
		for i, a := range r.Apps {
			if i == 10 {
				break
			}
			fmt.Fprintf(t, "  %s\t%s\t%s\n", a.Name, mb(a.MB.P50), mb(a.MB.P95))
		}
		t.Flush()
	}
	if len(r.WaitMinutes) > 0 {
		fmt.Println("\n待機理由（延べ分）:")
		t = tw(os.Stdout)
		for i, w := range r.WaitMinutes {
			if i == 10 {
				break
			}
			fmt.Fprintf(t, "  %s\t%s\t%.0f\n", w.Code, w.Kind, w.Minutes)
		}
		t.Flush()
	}
	fmt.Println("\n調整の候補（自動では変更しない）:")
	for _, x := range r.Findings {
		fmt.Printf("  [%s] %s: %s\n", x.Code, x.Target, x.Evidence)
		if x.Proposed != nil {
			fmt.Printf("    %s: %v → %v\n", x.Setting, x.Current, x.Proposed)
		}
		fmt.Printf("    注意: %s\n", x.Tradeoff)
	}
	if len(r.Findings) == 0 {
		fmt.Println("  なし（記録が足りない場合もある）")
	}
	fmt.Println("\nAI に渡すときは devpool memory report --json を使う。")
	return exitOK
}
