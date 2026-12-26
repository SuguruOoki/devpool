package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/daemon"
	"github.com/SuguruOoki/devpool/internal/ipc"
	"github.com/SuguruOoki/devpool/internal/memlog"
	"github.com/SuguruOoki/devpool/internal/paths"
	"github.com/SuguruOoki/devpool/internal/shim"
	"github.com/SuguruOoki/devpool/internal/sysinfo"
	"github.com/SuguruOoki/devpool/internal/tune"
	"github.com/SuguruOoki/devpool/internal/yamlite"
)

const tuneUsage = `devpool tune [--since 14d] [--json]
  この環境（CPU・メモリ・実行履歴）と、測る価値のある設定・調整候補・進め方を表示する。変更はしない。
  AI には「devpool tune --json を読み、rules に従ってこの環境に合わせて」と頼む。

devpool tune bench [--workers 1,2,4] [--rounds 2] [--timeout 秒] [--json] -- <vitest を実行するコマンド>
  ワーカー数だけを変えて同じテストを 1 件ずつ実行し、時間とメモリを比べる。設定は変えない。

devpool tune set unit-test-workers <数> --project NAME [--dry-run] [--approved] [--json]
devpool tune set estimate.<種別> <MiB> [--dry-run] [--approved] [--json]
  設定を 1 つ変更して反映する。元の設定ファイルを保存し、戻すコマンドを表示する。
  unit-test-workers の 0 は全体の設定に従う。AI エージェントは、ユーザーの承認を得てから --approved を付ける。
`

type tuneProject struct {
	Name          string `json:"name"`
	Workers       int    `json:"unit_test_workers"` // 実際に使う値
	Source        string `json:"source"`            // project / global / kinds.unit-test.env
	Runs          int    `json:"runs"`
	PeakP95MB     int64  `json:"peak_p95_mb"`
	WaitP95Second int64  `json:"wait_p95_seconds"`
}

type tuneAction struct {
	Action   string `json:"action"` // measure / set
	Target   string `json:"target"`
	Reason   string `json:"reason"`
	Command  string `json:"command"`
	Revert   string `json:"revert,omitempty"`
	Approval bool   `json:"needs_user_approval"`
	Tradeoff string `json:"tradeoff"`
}

type tunePlan struct {
	Schema  string `json:"schema"`
	Machine struct {
		Chip        string        `json:"chip"`
		Cores       []tune.Core   `json:"cores"`
		CPUBudget   int           `json:"cpu_budget"`
		PhysicalMB  int64         `json:"physical_mb"`
		AvailableMB int64         `json:"available_mb"`
		ReserveMB   int64         `json:"reserve_mb"`
		Pressure    core.Pressure `json:"pressure"`
	} `json:"machine"`
	Projects []tuneProject    `json:"projects"`
	Actions  []tuneAction     `json:"actions"`
	Observed []memlog.Finding `json:"observations"` // 設定の変更では直せないもの
	Rules    []string         `json:"rules"`
}

func cmdTune(args []string) int {
	if len(args) > 0 {
		switch args[0] {
		case "bench":
			return cmdTuneBench(args[1:])
		case "set":
			return cmdTuneSet(args[1:])
		}
	}
	f := parseFlags(args, nil, []string{"since"})
	if f.b("help") {
		fmt.Print(tuneUsage)
		return exitOK
	}
	if f.err != nil || len(f.pos) > 0 || f.hadDD {
		errorf("%s", tuneUsage)
		return exitUsage
	}
	period, err := memoryPeriod(f, "14d")
	if err != nil {
		errorf("%v", err)
		return exitUsage
	}
	p := pathsOrDie()
	cfg, err := config.Load(p)
	if err != nil {
		errorf("%v", err)
		return exitUsage
	}
	projects, err := config.LoadProjects(p)
	if err != nil {
		errorf("%v", err)
		return exitUsage
	}
	var mem daemon.MemoryReport
	var rep memlog.Report
	if err = call("memory", nil, &mem); err == nil {
		err = call("memory-report", period, &rep)
	}
	if err != nil {
		errorf("%v", err)
		return remoteCode(err, exitUnavailable)
	}
	completeReserve(&mem.Machine)
	plan := buildTunePlan(cfg, projects, mem.Machine, rep, sysinfo.Cores())
	plan.Machine.Chip = sysinfo.Chip()
	if f.b("json") {
		printJSON(plan)
		return exitOK
	}
	m := plan.Machine
	fmt.Printf("%s  ", m.Chip)
	for _, c := range m.Cores {
		fmt.Printf("%s %d コア  ", c.Name, c.Count)
	}
	fmt.Printf("CPU 予算 %d\n物理 %s  空き %s  プレッシャー %s\n\n単体テストのワーカー数:\n", m.CPUBudget, mb(m.PhysicalMB), mb(m.AvailableMB), pressureLabel(m.Pressure))
	for _, x := range plan.Projects {
		fmt.Printf("  %s  %d（%s）  実行 %d 件  ピーク P95 %s\n", x.Name, x.Workers, x.Source, x.Runs, mb(x.PeakP95MB))
	}
	fmt.Println("\n次にできること:")
	for _, a := range plan.Actions {
		fmt.Printf("  [%s] %s: %s\n    %s\n", a.Action, a.Target, a.Reason, a.Command)
	}
	if len(plan.Actions) == 0 {
		fmt.Println("  なし（履歴が足りない場合もある）")
	}
	fmt.Println("\nAI に任せるときは「devpool tune --json を読み、rules に従ってこの環境に合わせて」と頼む。")
	return exitOK
}

// projectWorkers は単体テストで実際に使うワーカー数と、その設定元。
func projectWorkers(cfg config.Config, pr config.Project) (int, string) {
	if v, ok := pr.Kinds[string(core.KindUnitTest)].Env["VITEST_MAX_WORKERS"]; ok {
		n, _ := strconv.Atoi(v)
		return n, "kinds.unit-test.env"
	}
	if n := pr.Tuning.UnitTestWorkers; n > 0 {
		return n, "project"
	}
	return cfg.Resources.UnitTestWorkers, "global"
}

func buildTunePlan(cfg config.Config, projects []config.Project, m daemon.MachineView, rep memlog.Report, cores []tune.Core) tunePlan {
	var p tunePlan
	p.Schema = "devpool.tune/v1"
	p.Projects, p.Actions, p.Observed = []tuneProject{}, []tuneAction{}, []memlog.Finding{}
	p.Machine.Cores, p.Machine.PhysicalMB, p.Machine.AvailableMB, p.Machine.Pressure = cores, m.PhysicalMB, m.Memory.AvailableMB, m.Memory.Pressure
	p.Machine.ReserveMB = cfg.ReserveMB()
	p.Machine.CPUBudget = cfg.Limits(m.PhysicalMB, m.CPU).CPUs
	p.Rules = []string{
		"設定を変える前に、必ず action が measure のコマンドで実測する。コア数だけからワーカー数を決めない。",
		"<...> は、そのプロジェクトで 10 秒以上かかる代表的な単体テストに置き換え、そのリポジトリの中で実行する。DB などを共有するテスト、外部サービスに接続するテスト、開発サーバーの起動には使わない。",
		"machine.pressure が 0（NORMAL）でないとき、またはユーザーが重い作業をしているときは測らない。--force やキューの迂回で開始しない。",
		"bench の recommended_workers が 0 なら判断しない。それ以外は、実測値と next.command をユーザーに示す。1 も、測定済みとして記録するために設定できる。",
		"needs_user_approval が true の変更は、内容・根拠・戻し方を示して承認を得てから --approved を付けて実行する。承認を得ずに付けない。",
		"一度に変える設定は 1 つ。変更後は devpool memory report --since で待機時間、pressure、resource_exhausted を前と比べ、悪化したら revert のコマンドで戻す。",
		"速くするために検査の対象や合否の基準を変えない。",
	}
	for _, pr := range projects {
		x := tuneProject{Name: pr.Name}
		x.Workers, x.Source = projectWorkers(cfg, pr)
		for _, k := range rep.JobKinds {
			if k.Project == pr.Name && k.Kind == string(core.KindUnitTest) {
				x.Runs += k.Runs
				x.PeakP95MB, x.WaitP95Second = max(x.PeakP95MB, k.PeakMB.P95), max(x.WaitP95Second, k.WaitSec.P95)
			}
		}
		p.Projects = append(p.Projects, x)
		if x.Runs >= 20 && x.Workers <= 1 && x.Source == "global" && p.Machine.CPUBudget > 1 {
			p.Actions = append(p.Actions, tuneAction{Action: "measure", Target: pr.Name + " unit-test",
				Reason:   fmt.Sprintf("単体テストが 1 ワーカーに制限されている（CPU 予算 %d、実行 %d 件）", p.Machine.CPUBudget, x.Runs),
				Command:  "devpool tune bench --workers " + joinInts(tune.Candidates(cores, p.Machine.CPUBudget)) + " --json -- <vitest を実行するコマンドと代表的なテスト>",
				Tradeoff: "計測中は、ほかの重いジョブが待機する。並列にするとメモリが増えるため、速さだけでは選ばない"})
		}
	}
	for _, x := range rep.Findings {
		kind, ok := strings.CutPrefix(x.Setting, "estimates_mb.")
		if !ok || x.Proposed == nil {
			p.Observed = append(p.Observed, x)
			continue
		}
		p.Actions = append(p.Actions, tuneAction{Action: "set", Target: x.Setting, Reason: x.Evidence, Approval: true,
			Command:  fmt.Sprintf("devpool tune set estimate.%s %v --approved", kind, x.Proposed),
			Revert:   fmt.Sprintf("devpool tune set estimate.%s %v --approved", kind, x.Current),
			Tradeoff: x.Tradeoff})
	}
	return p
}

func joinInts(xs []int) string {
	var s []string
	for _, x := range xs {
		s = append(s, strconv.Itoa(x))
	}
	return strings.Join(s, ",")
}

type benchReport struct {
	Schema      string        `json:"schema"`
	Project     string        `json:"project"`
	Trials      []tune.Trial  `json:"trials"`
	Results     []tune.Result `json:"results"`
	Recommended int           `json:"recommended_workers"` // 0 は判断できない
	Reason      string        `json:"reason"`
	Next        *tuneAction   `json:"next,omitempty"`
}

func cmdTuneBench(args []string) int {
	f := parseFlags(args, nil, []string{"workers", "rounds"})
	if f.b("help") {
		fmt.Print(tuneUsage)
		return exitOK
	}
	if f.err != nil || !f.hadDD || len(f.rest) == 0 || len(f.pos) > 0 {
		errorf("%s", tuneUsage)
		return exitUsage
	}
	p := pathsOrDie()
	cfg, err := config.Load(p)
	if err != nil {
		errorf("%v", err)
		return exitUsage
	}
	limit := cfg.Limits(int64(sysinfo.PhysicalMemory()>>20), sysinfo.CPUTopology()).CPUs
	workers := tune.Candidates(sysinfo.Cores(), limit)
	if f.has("workers") {
		workers = nil
		for _, s := range strings.Split(f.s("workers"), ",") {
			n, err := strconv.Atoi(strings.TrimSpace(s))
			if err != nil || n < 1 || n > limit {
				errorf("--workers は 1〜%d の整数をカンマで区切って指定してください", limit)
				return exitUsage
			}
			workers = append(workers, n)
		}
		sort.Ints(workers)
		workers = slices.Compact(workers)
	}
	rounds := 2
	if f.has("rounds") {
		if rounds, err = strconv.Atoi(f.s("rounds")); err != nil || rounds < 1 || rounds > 5 {
			errorf("--rounds は 1〜5 で指定してください")
			return exitUsage
		}
	}
	timeout := "900"
	if f.has("timeout") {
		timeout = f.s("timeout")
	}
	self, err := os.Executable()
	if err != nil {
		errorf("%v", err)
		return exitInternal
	}
	rep := benchReport{Schema: "devpool.tune-bench/v1"}
	order := tune.Order(workers, rounds)
	for i, n := range order {
		fmt.Fprintf(os.Stderr, "[%d/%d] %d ワーカー: ", i+1, len(order), n)
		// 環境変数はプロジェクトの設定や --maxWorkers より優先されるため、コマンドの直前で指定する。
		argv := append([]string{"run", "--async", "--json", "--exclusive", "--kind", "unit-test", "--timeout", timeout, "--",
			"/usr/bin/env", "VITEST_MAX_WORKERS=" + strconv.Itoa(n)}, f.rest...)
		cmd := exec.Command(self, argv...)
		var errOut bytes.Buffer
		cmd.Stderr = &errOut
		out, err := cmd.Output()
		var job struct {
			ID int64 `json:"job_id"`
		}
		if err != nil || json.Unmarshal(out, &job) != nil || job.ID == 0 {
			errorf("ジョブを投入できません: %s", strings.TrimSpace(errOut.String()))
			return exitUnavailable
		}
		wait := exec.Command(self, "result", strconv.FormatInt(job.ID, 10), "--wait", "--quiet", "--json")
		_ = wait.Run() // 終了コードはテストのもの。結果は下で読む
		var v daemon.JobView
		if err := callReq(ipc.Request{Op: "result", JobID: job.ID}, &v); err != nil {
			errorf("%v", err)
			return remoteCode(err, exitInternal)
		}
		rep.Project = v.Project
		t := tune.Trial{Workers: n, Seconds: v.RunSeconds, PeakMB: v.PeakMB, OK: v.State == core.StateSucceeded, JobID: v.ID, State: string(v.State)}
		rep.Trials = append(rep.Trials, t)
		fmt.Fprintf(os.Stderr, "%.1f 秒  ピーク %s  %s\n", t.Seconds, mb(t.PeakMB), t.State)
		if !t.OK {
			fmt.Fprintf(os.Stderr, "成功しなかったため中止します（devpool logs %d）\n", v.ID)
			break
		}
	}
	rep.Results, rep.Recommended, rep.Reason = tune.Choose(rep.Trials)
	complete := len(rep.Trials) == len(order) && rep.Trials[len(order)-1].OK
	if !complete {
		rep.Recommended, rep.Reason = 0, "成功しない実行があったため、判断できない"
	}
	if rep.Recommended > 0 && rep.Project != "" {
		name := shellWord(rep.Project)
		prev := 0
		if projects, err := config.LoadProjects(p); err == nil {
			for _, pr := range projects {
				if pr.Name == rep.Project {
					prev = pr.Tuning.UnitTestWorkers
				}
			}
		}
		rep.Next = &tuneAction{Action: "set", Target: rep.Project + " unit-test-workers", Reason: rep.Reason, Approval: true,
			Command:  fmt.Sprintf("devpool tune set unit-test-workers %d --project %s --approved", rep.Recommended, name),
			Revert:   fmt.Sprintf("devpool tune set unit-test-workers %d --project %s --approved", prev, name),
			Tradeoff: "このプロジェクトの単体テストすべてに適用される。測っていないテストでは、メモリの増え方が異なる場合がある"}
	}
	if f.b("json") {
		printJSON(rep)
	} else {
		fmt.Println("ワーカー  時間     ピーク    時間×メモリ")
		for _, r := range rep.Results {
			mark := ""
			if r.Workers == rep.Recommended {
				mark = "  ← 推奨"
			}
			fmt.Printf("%-8d  %5.1fs  %8s  %6.1f GB·秒%s\n", r.Workers, r.Seconds, mb(r.PeakMB), r.Cost, mark)
		}
		fmt.Println(rep.Reason)
		if rep.Next != nil {
			fmt.Println("適用:", strings.TrimSuffix(rep.Next.Command, " --approved"))
		} else if rep.Recommended > 0 {
			fmt.Println("登録済みのプロジェクトではないため、適用するには devpool project add で登録してください")
		}
	}
	if !complete {
		return exitUnavailable
	}
	return exitOK
}

func shellWord(s string) string {
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
			return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
		}
	}
	return s
}

type tuneChange struct {
	Setting  string `json:"setting"`
	Previous int64  `json:"previous"`
	Value    int64  `json:"value"`
	File     string `json:"file"`
	DryRun   bool   `json:"dry_run"`
	Changed  bool   `json:"changed"`
	Reloaded bool   `json:"reloaded"`
	Backup   string `json:"backup,omitempty"`
	Revert   string `json:"revert"`
}

func cmdTuneSet(args []string) int {
	f := parseFlags(args, []string{"approved"}, []string{"project"})
	if f.b("help") {
		fmt.Print(tuneUsage)
		return exitOK
	}
	if f.err != nil || len(f.pos) != 2 || f.hadDD {
		errorf("%s", tuneUsage)
		return exitUsage
	}
	n, err := strconv.ParseInt(f.pos[1], 10, 64)
	if err != nil {
		errorf("値は整数で指定してください")
		return exitUsage
	}
	if agent, _ := shim.AgentFromEnv(shim.EnvMap(os.Environ())); agent != "" && !f.b("dry-run") && !f.b("approved") {
		errorf("AI エージェントからの設定変更には、ユーザーの承認が必要です。--dry-run の内容と根拠を示し、承認を得てから --approved を付けてください")
		return exitUsage
	}
	p := pathsOrDie()
	if !f.b("dry-run") {
		dir, err := os.Open(p.Config)
		if err != nil {
			errorf("%v", err)
			return exitUsage
		}
		defer dir.Close()
		if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX); err != nil {
			errorf("設定のロックを取得できません: %v", err)
			return exitInternal
		}
	}
	ch, raw, edited, err := planTuneSet(p, f.pos[0], n, f.s("project"))
	if err != nil {
		errorf("%v", err)
		return exitUsage
	}
	ch.DryRun = f.b("dry-run")
	if !ch.DryRun {
		running, err := activeBudget(p, int64(sysinfo.PhysicalMemory()>>20), true)
		if err != nil {
			errorf("daemon の設定を確認できません: %v", err)
			return exitUnavailable
		}
		if ch.Backup, err = saveReserve(ch.File, raw, edited); err != nil {
			errorf("保存できません: %v", err)
			return exitInternal
		}
		ch.Changed = edited != nil
		if running != nil {
			if err := ipc.CallTimeout(p.Socket(), ipc.Request{Op: "reload", Version: ipc.ProtocolVersion}, nil, 5*time.Second); err != nil {
				errorf("ファイルには保存しましたが、daemon に反映できません。同じコマンドで再試行できます: %v", err)
				return exitUnavailable
			}
			ch.Reloaded = true
		}
	}
	if f.b("json") {
		printJSON(ch)
		return exitOK
	}
	fmt.Printf("%s: %d → %d\n", ch.Setting, ch.Previous, ch.Value)
	switch {
	case ch.DryRun:
		fmt.Println("dry-run のため保存・反映はしていません。")
	case ch.Reloaded:
		fmt.Println("daemon に反映しました。新しく始まるジョブに適用します。")
	default:
		fmt.Println("daemon は停止中です。次回起動時に設定を読み込みます。")
	}
	if ch.Backup != "" {
		fmt.Println("変更前の設定:", ch.Backup)
	}
	fmt.Println("戻す:", ch.Revert)
	return exitOK
}

// planTuneSet は変更後のファイルを作り、設定として読み直せることまで確かめる。書き込まない。
func planTuneSet(p paths.Paths, key string, n int64, project string) (ch tuneChange, raw, edited []byte, err error) {
	cfg, src, err := config.LoadSource(p)
	if err != nil {
		return ch, nil, nil, err
	}
	detected := int64(sysinfo.PhysicalMemory() >> 20)
	ch.Value = n
	if key == "unit-test-workers" {
		limit := int64(cfg.Limits(detected, sysinfo.CPUTopology()).CPUs)
		if n < 0 || n > limit {
			return ch, nil, nil, fmt.Errorf("unit-test-workers は 0〜%d で指定してください", limit)
		}
		if !config.ValidProjectName(project) {
			return ch, nil, nil, fmt.Errorf("--project に登録済みのプロジェクト名を指定してください（devpool project list）")
		}
		entries, err := os.ReadDir(p.Projects)
		if err != nil {
			return ch, nil, nil, err
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") && !strings.HasSuffix(e.Name(), ".yml") {
				continue
			}
			path := filepath.Join(p.Projects, e.Name())
			pr, err := config.LoadProjectFile(path)
			if err != nil {
				return ch, nil, nil, err
			}
			if pr.Name != project {
				continue
			}
			if _, src := projectWorkers(cfg, pr); src == "kinds.unit-test.env" {
				return ch, nil, nil, fmt.Errorf("%s の kinds.unit-test.env にある VITEST_MAX_WORKERS が優先されます。先にその設定を見直してください", path)
			}
			ch.File, ch.Setting, ch.Previous = path, project+" tuning.unit_test_workers", int64(pr.Tuning.UnitTestWorkers)
			ch.Revert = fmt.Sprintf("devpool tune set unit-test-workers %d --project %s", ch.Previous, shellWord(project))
			if raw, err = os.ReadFile(path); err != nil || ch.Previous == n {
				return ch, raw, nil, err
			}
			if edited, err = yamlite.SetNumber(raw, "tuning", "unit_test_workers", float64(n)); err != nil {
				return ch, nil, nil, err
			}
			if got, err := config.ParseProject(edited); err != nil || got.Tuning.UnitTestWorkers != int(n) {
				return ch, nil, nil, fmt.Errorf("書き換えた設定を確認できません: %v", err)
			}
			return ch, raw, edited, nil
		}
		return ch, nil, nil, fmt.Errorf("プロジェクト %s は登録されていません（devpool project list）", project)
	}
	name, ok := strings.CutPrefix(key, "estimate.")
	kind, kerr := core.ParseKind(name)
	if !ok || kerr != nil || project != "" {
		return ch, nil, nil, fmt.Errorf("変更できるのは unit-test-workers（--project が必要）と estimate.<種別> です")
	}
	if maxMB := cfg.ExclusiveBudgetMB(detected); n < 64 || n > maxMB {
		return ch, nil, nil, fmt.Errorf("予測は 64〜%d MiB で指定してください（専有予算を超えると開始できません）", maxMB)
	}
	if src == nil {
		return ch, nil, nil, fmt.Errorf("設定ファイルがありません。先に devpool init を実行してください")
	}
	ch.File, ch.Setting, ch.Previous = p.ConfigFile(), "estimates_mb."+string(kind), cfg.EstimateMB(kind)
	ch.Revert = fmt.Sprintf("devpool tune set estimate.%s %d", kind, ch.Previous)
	if ch.Previous == n {
		return ch, src, nil, nil
	}
	edited, err = config.EditEstimate(src, kind, n)
	return ch, src, edited, err
}
