package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/SuguruOoki/devpool/internal/browser"
	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/daemon"
	"github.com/SuguruOoki/devpool/internal/ipc"
	"github.com/SuguruOoki/devpool/internal/leak"
	"github.com/SuguruOoki/devpool/internal/store"
)

const browserUsage = `使い方: devpool browser <サブコマンド>

  status              管理ブラウザの状態と MCP セッション
  ps                  管理ブラウザのプロセス（種別ごと）と、管理対象外のブラウザ
  memory              管理ブラウザのメモリ（種別ごと）・時系列・リーク判定
  monitor             status を一定間隔で表示し続ける（--interval 秒、Ctrl+C で終了）
  history             起動・停止の履歴と最近のイベント
  doctor              ブラウザの実行ファイル・設定・MCP の経路を点検する
  recycle             再生成する（貸し出し中なら返却後に再生成）
  stop [--force]      停止する（--force は貸し出し中でも管理対象のブラウザだけを停止）
  cleanup [--dry-run] 古い成果物と使われていない一時プロファイルを消す
  diagnose            状態・時系列・イベントを 1 ファイルに保存する
  benchmark           ローカルのテストページで検証を繰り返し、メモリを測る（--runs N）
  check [URL]         管理ブラウザの新しいコンテキストでページを検証するジョブを投入する
        --wait-text T --eval JS --expect JS --screenshot --metrics
        --fail-on-console-error --engine E --headed --timeout 秒 --async --json`

func cmdBrowser(args []string) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Println(browserUsage)
		if len(args) == 0 {
			return exitUsage
		}
		return exitOK
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "status":
		return browserStatus(rest)
	case "ps":
		return browserPS(rest)
	case "memory":
		return browserMemory(rest)
	case "monitor":
		return browserMonitor(rest)
	case "history":
		return browserHistory(rest)
	case "doctor":
		return browserDoctor(rest)
	case "recycle":
		return browserSimple(rest, "browser.recycle", nil)
	case "stop":
		f := parseFlags(rest, nil, nil)
		if f.err != nil {
			errorf("%v", f.err)
			return exitUsage
		}
		return browserSimple(rest, "browser.stop", map[string]any{"force": f.b("force")})
	case "cleanup":
		return browserCleanup(rest)
	case "diagnose":
		return browserDiagnose(rest)
	case "benchmark":
		return browserBenchmark(rest)
	case "check":
		return browserCheck(rest)
	default:
		errorf("不明なサブコマンドです: browser %s", sub)
		fmt.Fprintln(os.Stderr, browserUsage)
		return exitUsage
	}
}

type browserStatusReply struct {
	Browser daemon.BrowserView `json:"browser"`
	MCP     []daemon.MCPView   `json:"mcp"`
	Raw     browser.Status     `json:"raw"`
}

func fetchBrowserStatus() (browserStatusReply, error) {
	var r browserStatusReply
	err := call("browser.status", nil, &r)
	return r, err
}

func browserStatus(args []string) int {
	f := parseFlags(args, nil, nil)
	if f.err != nil {
		errorf("%v", f.err)
		return exitUsage
	}
	r, err := fetchBrowserStatus()
	if err != nil {
		errorf("%v", err)
		return remoteCode(err, exitUnavailable)
	}
	if f.b("json") {
		printJSON(r)
		return exitOK
	}
	renderBrowserView(os.Stdout, r.Browser, r.MCP)
	return exitOK
}

// renderBrowserView は Browser 節を表示する（status と browser status で共用）。
func renderBrowserView(w io.Writer, v daemon.BrowserView, mcps []daemon.MCPView) {
	if !v.Enabled {
		fmt.Fprintln(w, "  無効（設定 browser.enabled=false）")
		return
	}
	trend := "不明"
	if v.TrendMBPerMin != nil {
		trend = fmt.Sprintf("%+.1fMB/分", *v.TrendMBPerMin)
	}
	fmt.Fprintf(w, "  Engine %s  Mode %s  State %s\n", v.Engine, v.Mode, v.State)
	mcpPart := ""
	if v.MCPContexts > 0 || v.MCPPages > 0 {
		mcpPart = fmt.Sprintf("（うち MCP contexts %d / pages %d）", v.MCPContexts, v.MCPPages)
	}
	fmt.Fprintf(w, "  Instances %d/%d  Contexts %d/%d  Pages %d%s\n", v.Instances, v.MaxInstances, v.Contexts, v.MaxContexts, v.Pages, mcpPart)
	fmt.Fprintf(w, "  Memory %s  Peak %s  Trend %s（%s）\n", mbf(v.MemoryMB), mbf(v.PeakMB), trend, v.TrendBasis)
	fmt.Fprintf(w, "  閾値 target %s / warning %s / recycle %s / emergency %s\n",
		mb(v.Thresholds["target"]), mb(v.Thresholds["warning"]), mb(v.Thresholds["recycle"]), mb(v.Thresholds["emergency"]))
	uptime := "-"
	if v.Instances > 0 {
		uptime = dur(v.UptimeSec)
	}
	leakS := "no"
	if v.LeakSuspected {
		leakS = "YES（" + strings.Join(v.LeakReasons, "; ") + "）"
	}
	fmt.Fprintf(w, "  Reuse Count %d/%d  Uptime %s  Leak Suspected %s\n", v.ReuseCount, v.MaxReuse, uptime, leakS)
	fmt.Fprintf(w, "  Current Worktree %s  Current Job %s\n", orDash(v.CurrentWorktree), jobOrDash(v.CurrentJob))
	if len(v.RecycleReasons) > 0 {
		fmt.Fprintf(w, "  再生成の予定: %s\n", strings.Join(v.RecycleReasons, "; "))
	}
	if v.CooldownUntil != nil {
		fmt.Fprintf(w, "  クールダウン中（%s まで。新しい起動を止めています）\n", v.CooldownUntil.Format("15:04:05"))
	}
	if len(v.ByType) > 0 {
		var parts []string
		for _, t := range sortedTypes(v.ByType) {
			u := v.ByType[t]
			parts = append(parts, fmt.Sprintf("%s %d（%s）", t, u.Count, mbf(u.MB)))
		}
		fmt.Fprintf(w, "  Browser Processes: %s\n", strings.Join(parts, "  "))
	} else {
		fmt.Fprintln(w, "  Browser Processes: なし")
	}
	for _, l := range v.Leases {
		fmt.Fprintf(w, "  Lease %d  %s  job %s  %s  pages %d  %s  期限 %s\n", l.ID, l.Purpose, jobOrDash(l.JobID), firstNonEmpty(l.Agent, "-"), l.Pages, truncate(l.Worktree, 40), l.ExpiresAt.Format("15:04:05"))
	}
	for _, wi := range v.Waiting {
		fmt.Fprintf(w, "  待機 job %s（%s）: %s\n", jobOrDash(wi.JobID), wi.Purpose, wi.Reason)
	}
	if len(mcps) > 0 {
		fmt.Fprintf(w, "  MCP セッション %d\n", len(mcps))
		for _, m := range mcps {
			errS := ""
			if m.LastError != "" {
				errS = "  エラー: " + truncate(m.LastError, 60)
			}
			fmt.Fprintf(w, "    %s  %s %s  clients %d  contexts %d  pages %d  lease %s  idle %s  %s%s\n", m.ID, firstNonEmpty(m.Agent, "-"), shortSession(m.Session),
				m.Clients, m.Contexts, m.Pages, m.Lease, dur(m.IdleSec), truncate(m.Worktree, 36), errS)
		}
	}
	if v.UnmanagedAt == nil {
		fmt.Fprintln(w, "  Unmanaged Browsers: 未取得")
	} else {
		fmt.Fprintf(w, "  Unmanaged Browsers: %d 個 %s（%s 時点。devpool は停止しません）\n", len(v.Unmanaged), mbf(v.UnmanagedMB), v.UnmanagedAt.Format("15:04:05"))
		for _, u := range v.Unmanaged {
			mode := "headed"
			if u.Headless {
				mode = "headless"
			}
			fmt.Fprintf(w, "    %-18s pid %-6d %-8s %2d procs %9s  %s  %s\n", u.Product, u.RootPID, mode, u.Processes, mbf(u.MB), firstNonEmpty(u.Debugging, "-"), truncate(firstNonEmpty(u.Agent, u.Launcher, "-"), 40))
		}
	}
}

func sortedTypes(m map[string]daemon.TypeUsage) []string {
	order := map[string]int{"browser": 0, "renderer": 1, "gpu-process": 2, "gpu": 2, "utility": 3}
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Slice(ks, func(i, j int) bool {
		oi, ok1 := order[ks[i]]
		oj, ok2 := order[ks[j]]
		if !ok1 {
			oi = 9
		}
		if !ok2 {
			oj = 9
		}
		if oi != oj {
			return oi < oj
		}
		return ks[i] < ks[j]
	})
	return ks
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func jobOrDash(id int64) string {
	if id == 0 {
		return "-"
	}
	return fmt.Sprint(id)
}

func browserPS(args []string) int {
	f := parseFlags(args, nil, nil)
	if f.err != nil {
		errorf("%v", f.err)
		return exitUsage
	}
	r, err := fetchBrowserStatus()
	if err != nil {
		errorf("%v", err)
		return remoteCode(err, exitUnavailable)
	}
	if f.b("json") {
		printJSON(map[string]any{"managed": r.Raw.Processes, "unmanaged": r.Browser.Unmanaged})
		return exitOK
	}
	fmt.Println("■ 管理ブラウザ（devpool が起動・停止する）")
	if len(r.Raw.Processes) == 0 {
		fmt.Println("  なし")
	} else {
		t := tw(os.Stdout)
		fmt.Fprintln(t, "  PID\tPPID\tTYPE\tSUBTYPE\tFOOTPRINT\tRSS\tCPU%")
		for _, p := range r.Raw.Processes {
			fmt.Fprintf(t, "  %d\t%d\t%s\t%s\t%s\t%s\t%s\n", p.PID, p.PPID, orDash(p.Type), orDash(p.SubType), mbf(p.FootprintMB), mbf(p.RSSMB), cpu(p.CPUPercent))
		}
		t.Flush()
	}
	fmt.Println()
	fmt.Println("■ 管理対象外のブラウザ（監視とレポートのみ。停止しません）")
	if len(r.Browser.Unmanaged) == 0 {
		fmt.Println("  なし")
	} else {
		t := tw(os.Stdout)
		fmt.Fprintln(t, "  PRODUCT\tROOT PID\tMODE\tPROCS\tMEM\tDEBUG\t経過\t起動元")
		for _, u := range r.Browser.Unmanaged {
			mode := "headed"
			if u.Headless {
				mode = "headless"
			}
			fmt.Fprintf(t, "  %s\t%d\t%s\t%d\t%s\t%s\t%s\t%s\n", u.Product, u.RootPID, mode, u.Processes, mbf(u.MB), orDash(u.Debugging), dur(u.Elapsed), truncate(firstNonEmpty(u.Agent, u.Launcher, "-"), 50))
		}
		t.Flush()
	}
	fmt.Println("\nメモリは phys_footprint。RSS の単純合計は共有ページを重複して数えるため、実際の物理メモリ量より大きくなることがあります。")
	return exitOK
}

type samplesReply struct {
	Samples []browser.TimeSample `json:"samples"`
	Leak    leak.Assessment      `json:"leak"`
}

func browserMemory(args []string) int {
	f := parseFlags(args, nil, []string{"limit"})
	if f.err != nil {
		errorf("%v", f.err)
		return exitUsage
	}
	limit, _ := f.i("limit", 20)
	r, err := fetchBrowserStatus()
	if err != nil {
		errorf("%v", err)
		return remoteCode(err, exitUnavailable)
	}
	var s samplesReply
	if err := call("browser.samples", map[string]any{"limit": limit}, &s); err != nil {
		errorf("%v", err)
		return remoteCode(err, exitUnavailable)
	}
	if f.b("json") {
		printJSON(map[string]any{"browser": r.Browser, "samples": s.Samples, "leak": s.Leak})
		return exitOK
	}
	v := r.Browser
	fmt.Printf("管理ブラウザ合計 %s（ピーク %s）  閾値 warning %s / recycle %s / emergency %s\n", mbf(v.MemoryMB), mbf(v.PeakMB), mb(v.Thresholds["warning"]), mb(v.Thresholds["recycle"]), mb(v.Thresholds["emergency"]))
	for _, t := range sortedTypes(v.ByType) {
		u := v.ByType[t]
		fmt.Printf("  %-12s %2d 個  %s\n", t, u.Count, mbf(u.MB))
	}
	fmt.Printf("管理対象外のブラウザ合計 %s（%d 個）\n", mbf(v.UnmanagedMB), len(v.Unmanaged))
	fmt.Println()
	fmt.Println("リーク判定:")
	a := s.Leak
	fmt.Printf("  suspected=%v  recycle_recommended=%v  settled %d 件  サンプル %d 件\n", a.Suspected, a.RecycleRecommended, a.SettledCount, a.SampleCount)
	if a.SettledCount >= 2 {
		fmt.Printf("  ジョブごとの傾き %+.1fMB/job  基準からの増加 %+.1fMB  EWMA %.1fMB\n", a.SlopeMBPerJob, a.BaselineDeltaMB, a.EWMA)
	} else {
		fmt.Println("  ジョブごとの傾き: 不明（settled の記録が 2 件未満）")
	}
	if a.SampleCount >= 5 {
		fmt.Printf("  分ごとの傾き %+.1fMB/分\n", a.SlopeMBPerMin)
	} else {
		fmt.Println("  分ごとの傾き: 不明（サンプル不足）")
	}
	for _, sg := range a.Signals {
		fmt.Printf("  - %s: %s\n", sg.Name, sg.Detail)
	}
	for _, n := range a.Notes {
		fmt.Printf("  - %s\n", n)
	}
	if len(s.Samples) > 0 {
		fmt.Println()
		t := tw(os.Stdout)
		fmt.Fprintln(t, "時刻\tPHASE\tINST\tJOB\tTOTAL\tJS HEAP\tDOM\tLISTENERS\tPAGES\tCTX")
		for _, x := range s.Samples {
			fmt.Fprintf(t, "%s\t%s\t%d\t%s\t%s\t%s\t%s\t%s\t%d\t%d\n", x.At.Format("15:04:05"), x.Phase, x.InstanceID, jobOrDash(x.JobID), mbf(x.TotalMB),
				unknownF(x.JSHeapUsedMB), unknownI(x.DOMNodes), unknownI(x.Listeners), x.Pages, x.Contexts)
		}
		t.Flush()
	}
	return exitOK
}

func unknownF(v float64) string {
	if v < 0 {
		return "unknown"
	}
	return mbf(v)
}

func unknownI(v int64) string {
	if v < 0 {
		return "unknown"
	}
	return fmt.Sprint(v)
}

func browserMonitor(args []string) int {
	f := parseFlags(args, nil, []string{"interval"})
	if f.err != nil {
		errorf("%v", f.err)
		return exitUsage
	}
	iv, err := f.i("interval", 2)
	if err != nil || iv < 1 {
		errorf("--interval は 1 以上の秒数です")
		return exitUsage
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sig)
	for {
		r, err := fetchBrowserStatus()
		fmt.Print("\033[H\033[2J")
		fmt.Printf("devpool browser monitor  %s  （%d 秒ごと。Ctrl+C で終了）\n\n", time.Now().Format("15:04:05"), iv)
		if err != nil {
			fmt.Printf("  取得できません: %v\n", err)
		} else {
			renderBrowserView(os.Stdout, r.Browser, r.MCP)
		}
		select {
		case <-sig:
			fmt.Println()
			return exitOK
		case <-time.After(time.Duration(iv) * time.Second):
		}
	}
}

type historyReply struct {
	Instances []browser.InstanceRecord `json:"instances"`
	Events    []browser.Event          `json:"events"`
	Stored    []store.Event            `json:"stored"`
}

func browserHistory(args []string) int {
	f := parseFlags(args, nil, []string{"limit"})
	if f.err != nil {
		errorf("%v", f.err)
		return exitUsage
	}
	limit, _ := f.i("limit", 30)
	var h historyReply
	if err := call("browser.history", map[string]any{"limit": limit}, &h); err != nil {
		errorf("%v", err)
		return remoteCode(err, exitUnavailable)
	}
	if f.b("json") {
		printJSON(h)
		return exitOK
	}
	if len(h.Instances) == 0 {
		fmt.Println("この daemon の起動後に管理ブラウザは起動していません")
	} else {
		t := tw(os.Stdout)
		fmt.Fprintln(t, "ID\tENGINE\tMODE\tPID\t起動\t停止\t再利用\tPEAK\t停止理由\t残留")
		for _, in := range h.Instances {
			mode := "headed"
			if in.Headless {
				mode = "headless"
			}
			stopped := "（稼働中）"
			if !in.StoppedAt.IsZero() {
				stopped = in.StoppedAt.Format("15:04:05")
			}
			left := "なし"
			if !in.Released && !in.Running {
				left = fmt.Sprintf("未確認 %v", in.RemainingPIDs)
			}
			fmt.Fprintf(t, "%d\t%s\t%s\t%d\t%s\t%s\t%d\t%s\t%s\t%s\n", in.ID, in.Engine, mode, in.PID, in.LaunchedAt.Format("15:04:05"), stopped, in.ReuseCount, mbf(in.PeakMB), truncate(firstNonEmpty(in.StopReason, in.LaunchReason), 50), left)
		}
		t.Flush()
	}
	if len(h.Events) > 0 {
		fmt.Println("\n最近のイベント（今回の daemon）:")
		for _, e := range h.Events {
			fmt.Printf("  %s %-5s %-18s %s\n", e.At.Format("15:04:05"), e.Level, e.Kind, truncate(e.Message, 110))
		}
	}
	if len(h.Stored) > 0 {
		fmt.Println("\n記録されたイベント（daemon の再起動をまたぐ。起動・停止・クラッシュ・警告）:")
		for _, e := range h.Stored {
			fmt.Printf("  %s %-5s %-22s %s\n", e.At.Local().Format("01-02 15:04:05"), e.Level, e.Kind, truncate(e.Message, 100))
		}
	}
	return exitOK
}

func browserSimple(args []string, op string, params map[string]any) int {
	f := parseFlags(args, nil, nil)
	if f.err != nil {
		errorf("%v", f.err)
		return exitUsage
	}
	var res map[string]any
	if err := call(op, params, &res); err != nil {
		errorf("%v", err)
		return remoteCode(err, exitUnavailable)
	}
	if f.b("json") {
		printJSON(res)
		return exitOK
	}
	if s, ok := res["scheduled"].(bool); ok && s {
		fmt.Printf("貸し出し中のため、返却後に再生成します（%v）\n", res["reason"])
		return exitOK
	}
	if r, ok := res["result"].(map[string]any); ok {
		if st, _ := r["stopped"].(bool); st {
			fmt.Printf("管理ブラウザを停止しました（解放見込み %s、プロセス残留なし=%v）\n", mbf(toF(r["freed_mb"])), r["released"])
			if rem, ok := r["remaining_pids"].([]any); ok && len(rem) > 0 {
				fmt.Printf("  残っている PID: %v\n", rem)
			}
		} else {
			fmt.Printf("停止するものはありません（%v）\n", r["reason"])
		}
	}
	return exitOK
}

func toF(v any) float64 {
	f, _ := v.(float64)
	return f
}

func browserCleanup(args []string) int {
	f := parseFlags(args, nil, nil)
	if f.err != nil {
		errorf("%v", f.err)
		return exitUsage
	}
	var res struct {
		Items  []string `json:"items"`
		Total  string   `json:"total"`
		DryRun bool     `json:"dry_run"`
		Notes  []string `json:"notes"`
	}
	if err := call("browser.cleanup", map[string]any{"dry_run": f.b("dry-run")}, &res); err != nil {
		errorf("%v", err)
		return remoteCode(err, exitUnavailable)
	}
	if f.b("json") {
		printJSON(res)
		return exitOK
	}
	verb := "削除しました"
	if res.DryRun {
		verb = "削除対象（--dry-run のため何も消していません）"
	}
	fmt.Printf("%s: %d 件 %s\n", verb, len(res.Items), res.Total)
	for _, it := range res.Items {
		fmt.Printf("  %s\n", it)
	}
	for _, n := range res.Notes {
		fmt.Printf("注: %s\n", n)
	}
	return exitOK
}

func browserDiagnose(args []string) int {
	f := parseFlags(args, nil, nil)
	if f.err != nil {
		errorf("%v", f.err)
		return exitUsage
	}
	var res struct {
		Path    string             `json:"path"`
		Browser daemon.BrowserView `json:"browser"`
		Leak    leak.Assessment    `json:"leak"`
	}
	if err := call("browser.diagnose", nil, &res); err != nil {
		errorf("%v", err)
		return remoteCode(err, exitUnavailable)
	}
	if f.b("json") {
		printJSON(res)
		return exitOK
	}
	renderBrowserView(os.Stdout, res.Browser, nil)
	fmt.Printf("\nリーク判定: suspected=%v recycle_recommended=%v signals=%v\n", res.Leak.Suspected, res.Leak.RecycleRecommended, res.Leak.Signals)
	fmt.Printf("診断を保存しました: %s（ヒープスナップショットは取っていません）\n", res.Path)
	return exitOK
}

// browserDoctor はブラウザまわりを点検する（daemon が無くても実行ファイルと設定は確かめる）。
func browserDoctor(args []string) int {
	f := parseFlags(args, nil, nil)
	if f.err != nil {
		errorf("%v", f.err)
		return exitUsage
	}
	cfg, err := config.Load(pathsOrDie())
	if err != nil {
		errorf("設定: %v", err)
		return exitUsage
	}
	checks := browserDoctorChecks(cfg)
	if f.b("json") {
		var js []map[string]string
		for _, c := range checks {
			js = append(js, map[string]string{"status": c.status, "title": c.title, "detail": c.detail})
		}
		printJSON(js)
		return exitOK
	}
	worst := exitOK
	for _, c := range checks {
		fmt.Printf("[%s] %s: %s\n", c.status, c.title, c.detail)
		if c.status == "fail" {
			worst = exitUnavailable
		}
	}
	return worst
}

// browserDoctorChecks はブラウザの点検項目（devpool doctor からも使う）。
func browserDoctorChecks(cfg config.Config) []check {
	var out []check
	add := func(st, name, detail string) { out = append(out, check{status: st, title: name, detail: detail}) }
	b := cfg.Browser
	if !b.Enabled {
		add("warn", "ブラウザ管理", "無効（browser.enabled=false）")
		return out
	}
	mode := "headless"
	if !b.Headless {
		mode = "headed"
	}
	if exe, err := browser.ResolveExecutableWith(b.Engine, b.Headless, browser.ResolveOptions{Overrides: b.Executables}); err != nil {
		add("fail", "既定のブラウザ "+b.Engine+"（"+mode+"）", err.Error())
	} else {
		add("ok", "既定のブラウザ "+b.Engine+"（"+mode+"）", exe)
	}
	for _, e := range []string{"chromium", "headless-shell", "chrome-beta"} {
		if e == b.Engine {
			continue
		}
		if exe, err := browser.ResolveExecutableWith(e, e == "headless-shell", browser.ResolveOptions{Overrides: b.Executables}); err == nil {
			add("ok", "ブラウザ "+e, exe)
		} else {
			add("info", "ブラウザ "+e, "見つかりません（指定された場合は別のブラウザに切り替えずに失敗します）")
		}
	}
	m := b.Memory
	if !(m.TargetMB < m.WarningMB && m.WarningMB < m.RecycleMB && m.RecycleMB < m.EmergencyMB) {
		add("warn", "メモリ閾値", fmt.Sprintf("target %d < warning %d < recycle %d < emergency %d になっていません", m.TargetMB, m.WarningMB, m.RecycleMB, m.EmergencyMB))
	} else {
		add("ok", "メモリ閾値", fmt.Sprintf("target %dMB / warning %dMB / recycle %dMB / emergency %dMB（監視 %d 秒ごと。ハードリミットではありません）", m.TargetMB, m.WarningMB, m.RecycleMB, m.EmergencyMB, m.MonitorIntervalSeconds))
	}
	add("ok", "同時実行", fmt.Sprintf("instances %d / jobs %d / contexts %d / pages %d", b.MaxInstances, b.MaxConcurrentJobs, b.MaxContexts, b.MaxPagesPerContext))
	add("ok", "リモートデバッグ", "管理ブラウザは --remote-debugging-pipe で起動し、TCP のデバッグポートは開きません。MCP には 127.0.0.1 のトークン付き WebSocket だけを渡します")
	// daemon の情報（動いていれば）
	if r, err := fetchBrowserStatus(); err == nil {
		v := r.Browser
		add("ok", "管理ブラウザ", fmt.Sprintf("状態 %s、インスタンス %d、%s、MCP セッション %d", v.State, v.Instances, mbf(v.MemoryMB), len(r.MCP)))
		ports := 0
		for _, u := range v.Unmanaged {
			if strings.HasPrefix(u.Debugging, "port:") {
				ports++
			}
		}
		st := "ok"
		if len(v.Unmanaged) > 0 {
			st = "info"
		}
		add(st, "管理対象外のブラウザ", fmt.Sprintf("%d 個 %s（うち TCP デバッグポート付き %d 個）。devpool は停止しません", len(v.Unmanaged), mbf(v.UnmanagedMB), ports))
	} else {
		add("info", "管理ブラウザ", "daemon に接続できないため状態は未確認です")
	}
	return out
}

// ---- browser check ----

func browserCheck(args []string) int {
	f := parseFlags(args, []string{"screenshot", "metrics", "fail-on-console-error", "headed"}, []string{"wait-text", "eval", "expect", "engine"})
	if f.err != nil {
		errorf("%v", f.err)
		return exitUsage
	}
	if len(f.pos) > 1 {
		errorf("URL は 1 つだけ指定してください")
		return exitUsage
	}
	p := daemon.BrowserCheckParams{
		WaitText: f.s("wait-text"), Eval: f.s("eval"), Expect: f.s("expect"), Engine: f.s("engine"), Headed: f.b("headed"),
		Screenshot: f.b("screenshot"), Metrics: f.b("metrics"), FailOnConsoleError: f.b("fail-on-console-error"),
	}
	if len(f.pos) == 1 {
		p.URL = f.pos[0]
	}
	req, err := baseSubmit(f)
	if err != nil {
		errorf("%v", err)
		return exitUsage
	}
	p.TimeoutSec = req.TimeoutSec
	raw, _ := json.Marshal(p)
	req.Kind = string(core.KindBrowser)
	req.Mode = string(core.ModeInPlace)
	req.Argv = []string{"devpool-builtin:browser-check", string(raw)}
	req.Headed = p.Headed
	req.Browser = p.Engine
	return submitAndStream(req, f)
}

// ---- benchmark ----

const benchPage = `<!doctype html><html><head><meta charset="utf-8"><title>devpool benchmark</title></head>
<body><h1>devpool benchmark</h1><div id="list"></div>
<script>
const list = document.getElementById('list');
for (let i = 0; i < 2000; i++) { const d = document.createElement('div'); d.textContent = 'row ' + i; list.appendChild(d); }
localStorage.setItem('k', 'v'); document.cookie = 'bench=1';
document.body.dataset.ready = '1';
</script></body></html>`

func browserBenchmark(args []string) int {
	f := parseFlags(args, nil, []string{"runs"})
	if f.err != nil {
		errorf("%v", f.err)
		return exitUsage
	}
	runs, err := f.i("runs", 5)
	if err != nil || runs < 1 || runs > 50 {
		errorf("--runs は 1〜50 です")
		return exitUsage
	}
	var st daemon.StatusReport
	if err := call("status", nil, &st); err != nil {
		errorf("%v", err)
		return remoteCode(err, exitUnavailable)
	}
	if st.Machine.Memory.Pressure >= core.PressureCritical && !f.b("force") {
		errorf("メモリプレッシャーが CRITICAL のためベンチマークを実行しません")
		return core.ExitTempFail
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		errorf("テスト用のローカルサーバーを起動できません: %v", err)
		return exitUnavailable
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, benchPage)
	}), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	url := "http://" + ln.Addr().String() + "/"
	fmt.Printf("ローカルのテストページ %s を %d 回検証します（ジョブごとに新しいコンテキスト。外部には接続しません）\n\n", url, runs)
	type row struct {
		n    int
		code int
		took time.Duration
	}
	var rows []row
	for i := 1; i <= runs; i++ {
		raw, _ := json.Marshal(daemon.BrowserCheckParams{URL: url, Expect: "document.body.dataset.ready === '1' && localStorage.getItem('k') === 'v'", Metrics: true})
		req, err := baseSubmit(f)
		if err != nil {
			errorf("%v", err)
			return exitUsage
		}
		req.Kind = string(core.KindBrowser)
		req.Mode = string(core.ModeInPlace)
		req.Argv = []string{"devpool-builtin:browser-check", string(raw)}
		t0 := time.Now()
		code := streamJob(ipc.Request{Op: "submit", Submit: &req}, streamOpts{quiet: true})
		rows = append(rows, row{i, code, time.Since(t0)})
		if code != 0 {
			errorf("%d 回目が終了コード %d で失敗しました", i, code)
			break
		}
	}
	var s samplesReply
	_ = call("browser.samples", map[string]any{"limit": 500}, &s)
	r, _ := fetchBrowserStatus()
	fmt.Println()
	t := tw(os.Stdout)
	fmt.Fprintln(t, "回\t終了コード\t所要時間")
	for _, x := range rows {
		fmt.Fprintf(t, "%d\t%d\t%s\n", x.n, x.code, x.took.Round(time.Millisecond))
	}
	t.Flush()
	phases := map[string][]float64{}
	for _, x := range s.Samples {
		if x.TotalMB > 0 {
			phases[x.Phase] = append(phases[x.Phase], x.TotalMB)
		}
	}
	fmt.Println("\nフェーズごとの管理ブラウザ合計（phys_footprint、実測）:")
	for _, ph := range []string{browser.PhaseLaunch, browser.PhaseBeforeJob, browser.PhaseAfterLoad, browser.PhaseAfterPageClose, browser.PhaseAfterContextClose, browser.PhaseSettled} {
		xs := phases[ph]
		if len(xs) == 0 {
			continue
		}
		lo, hi, sum := xs[0], xs[0], 0.0
		for _, x := range xs {
			if x < lo {
				lo = x
			}
			if x > hi {
				hi = x
			}
			sum += x
		}
		fmt.Printf("  %-20s n=%-3d 平均 %-9s 最小 %-9s 最大 %s\n", ph, len(xs), mbf(sum/float64(len(xs))), mbf(lo), mbf(hi))
	}
	fmt.Printf("\nピーク %s  再利用回数 %d/%d  リーク疑い %v\n", mbf(r.Browser.PeakMB), r.Browser.ReuseCount, r.Browser.MaxReuse, r.Browser.LeakSuspected)
	for _, x := range rows {
		if x.code != 0 {
			return x.code
		}
	}
	return exitOK
}
