package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/daemon"
	"github.com/SuguruOoki/devpool/internal/ipc"
	"github.com/SuguruOoki/devpool/internal/store"
)

func mb(v int64) string                { return core.FormatMB(float64(v)) }
func mbf(v float64) string             { return core.FormatMB(v) }
func tw(w io.Writer) *tabwriter.Writer { return tabwriter.NewWriter(w, 0, 0, 2, ' ', 0) }

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	if n <= 1 {
		return string(r[:n])
	}
	return string(r[:n-1]) + "…"
}

func shortSession(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

// 旧 daemon の応答に予備がないときは、適用中の設定で同じ予算を確認できた場合だけ補う。
func completeReserve(m *daemon.MachineView) {
	if m.EmergencyReserveMB != nil {
		return
	}
	b, err := activeBudget(pathsOrDie(), m.Memory.PhysicalMB, false)
	if err == nil && b != nil && b.PhysicalMB == m.PhysicalMB && b.BudgetMB == m.BudgetMB && b.ExclusiveBudgetMB == m.ExclusiveBudgetMB {
		m.EmergencyReserveMB = &b.ReserveMB
	}
}

func budgetLine(m daemon.MachineView) string {
	line := fmt.Sprintf("devpool 予算 %s（専有モード %s）", memorySize(m.BudgetMB), memorySize(m.ExclusiveBudgetMB))
	if m.EmergencyReserveMB != nil {
		line += "  予備 " + memorySize(*m.EmergencyReserveMB)
	}
	return line + fmt.Sprintf("  ジョブ予約 %s  実測 %s", mb(m.ReservedMB), mb(m.MeasuredMB))
}

func cmdStatus(args []string) int {
	f := parseFlags(args, []string{"watch", "fresh"}, []string{"interval"})
	if f.err != nil {
		errorf("%v", f.err)
		return exitUsage
	}
	interval, err := f.i("interval", 2)
	if err != nil || interval < 1 {
		interval = 2
	}
	var local localSwap
	render := func() (daemon.StatusReport, error) {
		var st daemon.StatusReport
		err := call("status", map[string]any{"fresh": f.b("fresh")}, &st)
		if err == nil {
			completeReserve(&st.Machine)
			if f.b("watch") && st.Machine.Memory.Swap == nil {
				st.Machine.Memory.Swap, err = local.read(time.Duration(interval) * time.Second)
			}
		}
		return st, err
	}
	if !f.b("watch") {
		st, err := render()
		if err != nil {
			errorf("%v", err)
			return remoteCode(err, exitUnavailable)
		}
		if f.b("json") {
			printJSON(st)
		} else {
			printStatus(os.Stdout, st)
		}
		return exitOK
	}
	for {
		st, err := render()
		if f.b("json") {
			if err != nil {
				errorf("%v", err)
			} else if err := json.NewEncoder(os.Stdout).Encode(st); err != nil {
				return exitInternal
			}
		} else {
			var b strings.Builder
			if err != nil {
				fmt.Fprintf(&b, "devpool: %v\n", err)
			} else {
				printStatus(&b, st)
			}
			fmt.Print("\x1b[H\x1b[2J" + b.String())
			fmt.Printf("\n（%d 秒ごとに更新。Ctrl-C で終了）\n", interval)
		}
		time.Sleep(time.Duration(interval) * time.Second)
	}
}

func pressureLabel(p core.Pressure) string {
	switch p {
	case core.PressureCritical:
		return "CRITICAL"
	case core.PressureWarning:
		return "WARNING"
	}
	return "NORMAL"
}

func printStatus(w io.Writer, st daemon.StatusReport) {
	m := st.Machine
	mem := m.Memory
	fmt.Fprintf(w, "devpool %s  daemon pid %d  起動から %s  %s\n\n", st.Version, st.PID, dur(time.Since(st.StartedAt).Seconds()), mem.At.Format("2006-01-02 15:04:05"))

	fmt.Fprintln(w, "■ Machine")
	fmt.Fprintf(w, "  物理 %s  使用 %s（アプリ %s / wired %s / 圧縮 %s）  空き %s  キャッシュ %s\n",
		mb(m.PhysicalMB), mb(mem.UsedMB), mb(mem.AppMB), mb(mem.WiredMB), mb(mem.CompressedMB), mb(mem.AvailableMB), mb(mem.CachedMB))
	fmt.Fprintf(w, "  プレッシャー %s（%s から、カーネル level %d）\n",
		pressureLabel(mem.Pressure), m.PressureSince.Format("15:04:05"), mem.KernelLevel)
	fmt.Fprintf(w, "  %s\n", memorySwapLine(mem))
	if m.Limits != nil {
		fmt.Fprintf(w, "  %s  予約 %d 枠\n", cpuLine(m.CPU, *m.Limits), m.ReservedCPUs)
		fmt.Fprintf(w, "  起動判定 %s  計算対象 %s  予備控除後の余裕 %s（予約控除前）\n", m.Admission, memorySize(m.Limits.CapacityMiB), memorySize(m.Limits.Available(mem.UsedMB)))
	}
	fmt.Fprintf(w, "  %s\n\n", budgetLine(m))

	fmt.Fprintln(w, "■ Agents")
	if len(st.Agents) == 0 {
		fmt.Fprintln(w, "  （検出なし）")
	} else {
		t := tw(w)
		fmt.Fprintln(t, "  AGENT\tSESSION\tPROCS\tMEM\tBROWSERS\tJOBS\tWORKTREES")
		for _, a := range st.Agents {
			jobs := make([]string, 0, len(a.Jobs))
			for _, j := range a.Jobs {
				jobs = append(jobs, fmt.Sprint(j))
			}
			fmt.Fprintf(t, "  %s\t%s\t%d\t%s\t%d\t%s\t%s\n", a.Agent, shortSession(a.Session), a.Processes, mbf(a.MemoryMB), a.Browsers,
				strings.Join(jobs, ","), truncate(strings.Join(a.Worktrees, ", "), 60))
		}
		t.Flush()
	}
	fmt.Fprintln(w)

	fmt.Fprintln(w, "■ Jobs")
	if len(st.Running)+len(st.Queued) == 0 {
		fmt.Fprintln(w, "  実行中・待機中のジョブはありません")
	} else {
		t := tw(w)
		fmt.Fprintln(t, "  ID\tSTATE\tKIND\tMODE\tWORKTREE\tAGENT\t予測\t実測\tピーク\t待機\t実行\t理由・コマンド")
		for _, j := range append(append([]daemon.JobView{}, st.Running...), st.Queued...) {
			why := j.Command
			if j.State == core.StateQueued && j.WaitReason != "" {
				why = j.WaitReason
				if j.NeedMB > 0 {
					why += "（あと " + mb(j.NeedMB) + "）"
				}
			}
			state := string(j.State)
			if j.Exclusive {
				state += "(専有)"
			}
			fmt.Fprintf(t, "  %d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", j.ID, state, j.Kind, j.Mode, truncate(j.WorktreeName, 24), j.Agent,
				mb(j.EstimateMB), mb(j.MeasuredMB), mb(j.PeakMB), dur(j.WaitSeconds), dur(j.RunSeconds), truncate(why, 70))
		}
		t.Flush()
	}
	if len(st.Recent) > 0 {
		fmt.Fprintln(w, "  最近の終了:")
		t := tw(w)
		for _, j := range st.Recent {
			fmt.Fprintf(t, "  %d\t%s\t%s\texit %d\t%s\t%s\t%s\n", j.ID, j.State, j.Kind, j.ExitCode, mb(j.PeakMB), dur(j.RunSeconds), truncate(j.Command, 60))
		}
		t.Flush()
	}
	fmt.Fprintln(w)

	fmt.Fprintln(w, "■ Environments")
	printEnvSection(w, "Sandbox", st.Env.Sandboxes)
	printEnvSection(w, "Preview", st.Env.Previews)
	for _, s := range st.Env.Servers {
		fmt.Fprintln(w, "  Server  "+s.Summary)
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "■ Browser（devpool 管理）")
	printBrowserSection(w, st.Env.Browser, st.Env.MCP)
	fmt.Fprintln(w)

	fmt.Fprintln(w, "■ Unmanaged Heavy Processes（監視のみ。devpool は停止しません）")
	procs := st.Unmanaged.Processes
	sort.Slice(procs, func(a, b int) bool { return procs[a].MemoryMB > procs[b].MemoryMB })
	if len(procs) == 0 {
		fmt.Fprintln(w, "  （閾値以上のプロセスはありません）")
	} else {
		t := tw(w)
		fmt.Fprintln(t, "  PID\tCATEGORY\tMEM\tCPU%\t経過\tWORKTREE\tAGENT\tORPHAN\tCOMMAND")
		for i, p := range procs {
			if i >= 20 {
				fmt.Fprintf(t, "  …ほか %d 件（devpool ps --all）\n", len(procs)-i)
				break
			}
			orphan := ""
			if p.Orphan {
				orphan = "yes"
			}
			fmt.Fprintf(t, "  %d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", p.PID, p.Category, mbf(p.MemoryMB), cpu(p.CPUPercent),
				dur(time.Since(p.StartTime).Seconds()), truncate(p.Worktree, 28), p.Agent, orphan, truncate(p.Command, 60))
		}
		t.Flush()
	}
	if len(st.Unmanaged.Browsers) > 0 {
		fmt.Fprintln(w, "  ブラウザ:")
		t := tw(w)
		for _, b := range st.Unmanaged.Browsers {
			who := "管理外"
			if b.Managed {
				who = "devpool"
			}
			mode := "headed"
			if b.Headless {
				mode = "headless"
			}
			fmt.Fprintf(t, "  %d\t%s\t%s\t%s\t%d procs\t%s\t%s\t%s\n", b.RootPID, b.Product, who, mbf(b.TotalMB), len(b.Processes), mode,
				firstNonEmpty(b.Launcher, "-"), firstNonEmpty(b.Agent, ""))
		}
		t.Flush()
	}
	fmt.Fprintf(w, "  観測した重いプロセスの合計: phys_footprint %s / RSS 単純合計 %s（物理使用量とは一致しません）\n",
		mbf(st.Unmanaged.FootSumMB), mbf(st.Unmanaged.RSSSumMB))
	if len(st.Notices) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "■ 注意")
		for _, n := range st.Notices {
			fmt.Fprintf(w, "  - %s\n", n)
		}
	}
}

func cpu(v float64) string {
	if v < 0 {
		return "-"
	}
	return fmt.Sprintf("%.0f", v)
}

func firstNonEmpty(xs ...string) string {
	for _, x := range xs {
		if x != "" {
			return x
		}
	}
	return ""
}

// printEnvSection は拡張機能が返した JSON を簡潔に表示する。
func printEnvSection(w io.Writer, title string, raw json.RawMessage) {
	if len(raw) == 0 || string(raw) == "null" {
		fmt.Fprintf(w, "  %s: なし\n", title)
		return
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) == nil {
		if why, ok := obj["disabled"].(string); ok {
			fmt.Fprintf(w, "  %s: 無効（%s）\n", title, why)
			return
		}
		if items, ok := obj["items"].([]any); ok {
			if len(items) == 0 {
				fmt.Fprintf(w, "  %s: なし\n", title)
				return
			}
			fmt.Fprintf(w, "  %s:\n", title)
			for _, it := range items {
				if m, ok := it.(map[string]any); ok {
					fmt.Fprintf(w, "    %s\n", summarizeMap(m))
				}
			}
			return
		}
		fmt.Fprintf(w, "  %s: %s\n", title, summarizeMap(obj))
		return
	}
	var arr []map[string]any
	if json.Unmarshal(raw, &arr) == nil {
		if len(arr) == 0 {
			fmt.Fprintf(w, "  %s: なし\n", title)
			return
		}
		fmt.Fprintf(w, "  %s:\n", title)
		for _, m := range arr {
			fmt.Fprintf(w, "    %s\n", summarizeMap(m))
		}
		return
	}
	fmt.Fprintf(w, "  %s: %s\n", title, string(raw))
}

// summarizeMap は "summary" があればそれを、なければ主要なキーを並べる。
func summarizeMap(m map[string]any) string {
	if s, ok := m["summary"].(string); ok {
		return s
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		switch v := m[k].(type) {
		case map[string]any, []any:
			continue
		case float64:
			parts = append(parts, fmt.Sprintf("%s=%g", k, v))
		default:
			s := fmt.Sprint(v)
			if s == "" {
				continue
			}
			parts = append(parts, fmt.Sprintf("%s=%s", k, truncate(s, 60)))
		}
	}
	return strings.Join(parts, " ")
}

func printBrowserSection(w io.Writer, raw, mcp json.RawMessage) {
	if len(raw) == 0 || string(raw) == "null" {
		fmt.Fprintln(w, "  なし")
		return
	}
	var dis map[string]any
	if json.Unmarshal(raw, &dis) == nil {
		if why, ok := dis["disabled"].(string); ok {
			fmt.Fprintf(w, "  無効（%s）\n", why)
			return
		}
	}
	var v daemon.BrowserView
	if err := json.Unmarshal(raw, &v); err != nil {
		fmt.Fprintf(w, "  表示できません: %v\n", err)
		return
	}
	var mcps []daemon.MCPView
	if len(mcp) > 0 && string(mcp) != "null" {
		_ = json.Unmarshal(mcp, &mcps)
	}
	renderBrowserView(w, v, mcps)
}

func cmdPS(args []string) int {
	f := parseFlags(args, []string{"all"}, nil)
	if f.err != nil {
		errorf("%v", f.err)
		return exitUsage
	}
	var ps []daemon.ProcView
	if err := call("ps", map[string]any{"all": f.b("all")}, &ps); err != nil {
		errorf("%v", err)
		return remoteCode(err, exitUnavailable)
	}
	if f.b("json") {
		printJSON(ps)
		return exitOK
	}
	if len(ps) == 0 {
		fmt.Println("devpool が所有するプロセスはありません（管理対象外も見るには --all）")
		return exitOK
	}
	t := tw(os.Stdout)
	fmt.Fprintln(t, "OWNER\tPID\tPPID\tPGID\tMEM\tCPU%\t経過\tKIND/CATEGORY\tWORKTREE\tCOMMAND")
	for _, p := range ps {
		k := p.JobKind
		if p.Unmanaged {
			k = p.Category
		}
		fmt.Fprintf(t, "%s\t%d\t%d\t%d\t%s\t%s\t%s\t%s\t%s\t%s\n", p.Owner, p.PID, p.PPID, p.PGID, mbf(p.MemoryMB), cpu(p.CPU), dur(p.ElapsedS), k,
			truncate(p.Worktree, 28), truncate(p.Command, 80))
	}
	t.Flush()
	return exitOK
}

func cmdMemory(args []string) int {
	if len(args) > 0 {
		switch args[0] {
		case "report":
			return cmdMemoryReport(args[1:])
		case "samples":
			return cmdMemorySamples(args[1:])
		}
	}
	f := parseFlags(args, nil, nil)
	if f.err != nil {
		errorf("%v", f.err)
		return exitUsage
	}
	var mr daemon.MemoryReport
	if err := call("memory", nil, &mr); err != nil {
		errorf("%v", err)
		return remoteCode(err, exitUnavailable)
	}
	completeReserve(&mr.Machine)
	if f.b("json") {
		printJSON(mr)
		return exitOK
	}
	m := mr.Machine.Memory
	fmt.Printf("物理 %s  使用 %s  空き %s  キャッシュ %s  圧縮 %s  プレッシャー %s\n",
		mb(mr.Machine.PhysicalMB), mb(m.UsedMB), mb(m.AvailableMB), mb(m.CachedMB), mb(m.CompressedMB), pressureLabel(m.Pressure))
	fmt.Println(memorySwapLine(m))
	fmt.Printf("%s\n\n", budgetLine(mr.Machine))
	fmt.Println("カテゴリ別（観測した重いプロセスの phys_footprint 合計）:")
	printSortedMap(mr.ByCategory)
	fmt.Println("\nWorktree 別:")
	printSortedMap(mr.ByWorktree)
	fmt.Printf("\ndevpool 管理 %s / 管理対象外 %s\n\n", mbf(mr.ManagedMB), mbf(mr.UnmanagedMB))
	fmt.Println("上位のプロセス:")
	t := tw(os.Stdout)
	for _, p := range mr.Top {
		managed := "管理外"
		if p.Managed {
			managed = p.ManagedBy
		}
		fmt.Fprintf(t, "  %d\t%s\t%s\t%s\t%s\t%s\n", p.PID, mbf(p.MemoryMB), p.Category, managed, truncate(p.Worktree, 28), truncate(p.Command, 70))
	}
	t.Flush()
	fmt.Println()
	for _, n := range mr.Notes {
		fmt.Printf("※ %s\n", n)
	}
	return exitOK
}

func printSortedMap(m map[string]float64) {
	type kv struct {
		k string
		v float64
	}
	var xs []kv
	for k, v := range m {
		xs = append(xs, kv{k, v})
	}
	sort.Slice(xs, func(a, b int) bool { return xs[a].v > xs[b].v })
	t := tw(os.Stdout)
	for i, x := range xs {
		if i >= 15 {
			break
		}
		fmt.Fprintf(t, "  %s\t%s\n", x.k, mbf(x.v))
	}
	t.Flush()
}

func cmdQueue(args []string) int {
	f := parseFlags(args, []string{"watch"}, []string{"interval", "count"})
	interval, err := f.i("interval", 2)
	count, countErr := f.i("count", 0)
	watch := f.b("watch")
	if f.err != nil || err != nil || countErr != nil || interval < 1 || interval > 86400 ||
		f.has("count") && count < 1 || !watch && (f.has("count") || f.has("interval")) || len(f.pos) != 0 || f.hadDD {
		errorf("使い方: devpool queue [--watch [--interval 秒] [--count 回数]] [--json]")
		return exitUsage
	}
	for i := 1; ; i++ {
		var q daemon.QueueReport
		if err := call("queue", nil, &q); err != nil {
			errorf("%v", err)
			return remoteCode(err, exitUnavailable)
		}
		completeReserve(&q.Machine)
		switch {
		case f.b("json") && watch:
			if err := json.NewEncoder(os.Stdout).Encode(q); err != nil {
				return exitInternal
			}
		case f.b("json"):
			printJSON(q)
		default:
			if watch {
				if info, err := os.Stdout.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
					fmt.Print("\x1b[H\x1b[2J")
				}
			}
			printQueue(q)
		}
		if !watch || i == count {
			return exitOK
		}
		time.Sleep(time.Duration(interval) * time.Second)
	}
}

func printQueue(q daemon.QueueReport) {
	fmt.Printf("%s  プレッシャー %s\n\n", budgetLine(q.Machine), pressureLabel(q.Machine.Memory.Pressure))
	t := tw(os.Stdout)
	fmt.Fprintln(t, "ID\tSTATE\tKIND\tPRIO\tEFF\t予測\t実測\t待機\tWORKTREE\tCOMMAND")
	for _, j := range append(append([]daemon.JobView{}, q.Running...), q.Queued...) {
		fmt.Fprintf(t, "%d\t%s\t%s\t%d\t%.0f\t%s\t%s\t%s\t%s\t%s\n", j.ID, j.State, j.Kind, j.Priority, j.EffPriority, mb(j.EstimateMB),
			mb(j.MeasuredMB), dur(j.WaitSeconds), truncate(j.WorktreeName, 24), truncate(j.Command, 60))
	}
	t.Flush()
	if len(q.Explain) > 0 {
		fmt.Println("\n待機理由:")
		for _, e := range q.Explain {
			fmt.Printf("  %s\n", e)
		}
	}
}

func cmdHistory(args []string) int {
	f := parseFlags(args, nil, []string{"kind", "project", "worktree", "limit"})
	if f.err != nil {
		errorf("%v", f.err)
		return exitUsage
	}
	limit, err := f.i("limit", 30)
	if err != nil {
		errorf("%v", err)
		return exitUsage
	}
	var views []daemon.JobView
	err = callReq(ipc.Request{Op: "history", Limit: limit, Params: mustJSON(store.HistoryFilter{Kind: f.s("kind"), Project: f.s("project"), Worktree: f.s("worktree"), Limit: limit})}, &views)
	if err != nil {
		errorf("%v", err)
		return remoteCode(err, exitUnavailable)
	}
	if f.b("json") {
		printJSON(views)
		return exitOK
	}
	t := tw(os.Stdout)
	fmt.Fprintln(t, "ID\t開始\tSTATE\tEXIT\tKIND\tMODE\t予測\tピーク\t待機\t実行\tWORKTREE\tAGENT\tCOMMAND")
	for _, v := range views {
		fmt.Fprintf(t, "%d\t%s\t%s\t%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", v.ID, v.EnqueuedAt.Format("01-02 15:04"), v.State, v.ExitCode, v.Kind, v.Mode,
			mb(v.EstimateMB), mb(v.PeakMB), dur(v.WaitSeconds), dur(v.RunSeconds), truncate(v.WorktreeName, 22), v.Agent, truncate(v.Command, 50))
	}
	t.Flush()
	return exitOK
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

func cmdEvents(args []string) int {
	f := parseFlags(args, nil, []string{"limit", "kind"})
	if f.err != nil {
		errorf("%v", f.err)
		return exitUsage
	}
	limit, _ := f.i("limit", 50)
	var evs []store.Event
	if err := callReq(ipc.Request{Op: "events", Limit: limit, Params: mustJSON(map[string]string{"kind": f.s("kind")})}, &evs); err != nil {
		errorf("%v", err)
		return remoteCode(err, exitUnavailable)
	}
	if f.b("json") {
		printJSON(evs)
		return exitOK
	}
	for _, e := range evs {
		fmt.Printf("%s  %-5s  %-20s  %s\n", e.At.Format("01-02 15:04:05"), e.Level, e.Kind, e.Message)
	}
	return exitOK
}
