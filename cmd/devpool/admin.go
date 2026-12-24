package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/daemon"
	"github.com/SuguruOoki/devpool/internal/integrate"
	"github.com/SuguruOoki/devpool/internal/ipc"
	"github.com/SuguruOoki/devpool/internal/levels"
	"github.com/SuguruOoki/devpool/internal/paths"
	"github.com/SuguruOoki/devpool/internal/shim"
	"github.com/SuguruOoki/devpool/internal/snapshot"
	"github.com/SuguruOoki/devpool/internal/store"
	"github.com/SuguruOoki/devpool/internal/sysinfo"
	"github.com/SuguruOoki/devpool/internal/templates"
	"github.com/SuguruOoki/devpool/internal/worktree"
	"github.com/SuguruOoki/devpool/internal/yamlite"
)

func cmdVersion(args []string) int {
	f := parseFlags(args, nil, nil)
	out := map[string]any{"version": daemon.Version, "protocol": ipc.ProtocolVersion, "go": runtime.Version(), "config_version": config.FileVersion, "database_version": store.SchemaVersion}
	var d map[string]any
	if err := ipc.Call(pathsOrDie().Socket(), ipc.Request{Op: "ping", Version: ipc.ProtocolVersion}, &d); err == nil {
		out["daemon"] = d
	}
	if f.b("json") {
		printJSON(out)
		return exitOK
	}
	fmt.Printf("devpool %s（protocol %s, config %d, database %d, %s）\n", daemon.Version, ipc.ProtocolVersion, config.FileVersion, store.SchemaVersion, runtime.Version())
	if d != nil {
		fmt.Printf("daemon: version %v pid %v\n", d["version"], d["pid"])
	} else {
		fmt.Println("daemon: 停止中")
	}
	return exitOK
}

// cmdInit は設定ファイルとディレクトリを作る。既存の設定は上書きしない（--force で既定に戻す。バックアップあり）。
func cmdInit(args []string) int {
	f := parseFlags(args, nil, nil)
	if f.err != nil {
		errorf("%v", f.err)
		return exitUsage
	}
	p := pathsOrDie()
	if f.b("dry-run") {
		fmt.Printf("作成するディレクトリ: %s %s %s %s\n", p.Config, p.Data, p.Cache, p.Projects)
		fmt.Printf("設定ファイル: %s（既存なら変更しません）\n", p.ConfigFile())
		return exitOK
	}
	if err := p.EnsureAll(); err != nil {
		errorf("%v", err)
		return exitInternal
	}
	if _, err := os.Stat(p.ConfigFile()); err == nil && !f.b("force") {
		fmt.Printf("設定ファイルは既にあります: %s（変更しません）\n", p.ConfigFile())
	} else {
		backup, err := config.WriteDefault(p)
		if err != nil {
			errorf("%v", err)
			return exitInternal
		}
		fmt.Printf("設定ファイルを作成しました: %s\n", p.ConfigFile())
		if backup != "" {
			fmt.Printf("  既存の設定は %s にバックアップしました\n", backup)
		}
	}
	if err := ensureShims(p); err != nil {
		errorf("シムの作成に失敗しました: %v", err)
		return exitInternal
	}
	fmt.Println("次の手順:")
	fmt.Println("  devpool config capacity")
	fmt.Println("  devpool project templates")
	fmt.Println("  devpool project add <name> --template <名前> --root <Git リポジトリ> --dry-run")
	fmt.Println("  devpool doctor --read-only")
	return exitOK
}

// ensureShims はシムのディレクトリに pnpm → devpool のシンボリックリンクを作る（devpool 管理下のディレクトリのみ）。
func ensureShims(p paths.Paths) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	if resolved, err := filepath.EvalSymlinks(self); err == nil {
		self = resolved
	}
	if err := os.MkdirAll(p.Shims, 0o700); err != nil {
		return err
	}
	cfg, _ := config.Load(p)
	names := cfg.Agents.ShimCommands
	if len(names) == 0 {
		names = []string{"pnpm"}
	}
	for _, n := range names {
		if n == "" || n == "." || n == ".." || filepath.Base(n) != n {
			return fmt.Errorf("shim_commands はコマンド名だけを指定してください")
		}
		link := filepath.Join(p.Shims, n)
		if cur, err := os.Readlink(link); err == nil {
			if cur == self {
				continue
			}
			if !strings.HasPrefix(filepath.Base(cur), "devpool") {
				return fmt.Errorf("既存のリンクを保持します（%s）", link)
			}
			if err := os.Remove(link); err != nil {
				return err
			}
		}
		if err := os.Symlink(self, link); err != nil {
			return err
		}
	}
	return nil
}

func cmdUp(args []string) int {
	f := parseFlags(args, nil, nil)
	if f.err != nil {
		errorf("%v", f.err)
		return exitUsage
	}
	p := pathsOrDie()
	if err := ensureShims(p); err != nil {
		errorf("シムの作成に失敗しました: %v", err)
		return exitInternal
	}
	if err := ensureDaemon(p); err != nil {
		errorf("%v", err)
		return exitUnavailable
	}
	var d map[string]any
	_ = ipc.Call(p.Socket(), ipc.Request{Op: "ping", Version: ipc.ProtocolVersion}, &d)
	if f.b("json") {
		printJSON(d)
	} else {
		fmt.Printf("daemon は動いています（pid %v, version %v）\n", d["pid"], d["version"])
	}
	return exitOK
}

// Closing the listener starts shutdown. The daemon releases its exclusive
// lock only after the workers, extensions and state database have closed.
// Keep the handle open through any follow-up checks or removal. Never create
// the lock in an uninitialized home.
func lockStoppedDaemon(p paths.Paths, wait time.Duration) (*os.File, error) {
	f, err := os.OpenFile(p.DaemonLock(), os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("daemon のロックファイルを確認できません")
	}
	deadline := time.Now().Add(wait)
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if err != syscall.EWOULDBLOCK || !time.Now().Before(deadline) {
			f.Close()
			return nil, err
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func cmdDown(args []string) int {
	f := parseFlags(args, nil, nil)
	if f.err != nil {
		errorf("%v", f.err)
		return exitUsage
	}
	if f.b("dry-run") {
		fmt.Println("[dry-run] daemon と管理対象のプロセスを停止する")
		return exitOK
	}
	p := pathsOrDie()
	pingReq := ipc.Request{Op: "ping", Version: ipc.ProtocolVersion}
	running := ipc.CallTimeout(p.Socket(), pingReq, nil, 2*time.Second) == nil
	wait := time.Second
	if running {
		if err := ipc.CallTimeout(p.Socket(), ipc.Request{Op: "shutdown", Version: ipc.ProtocolVersion}, nil, 5*time.Second); err != nil {
			errorf("%v", err)
			return exitInternal
		}
		wait = 60 * time.Second
	}
	lock, err := lockStoppedDaemon(p, wait)
	if err != nil {
		errorf("daemon の停止を確認できませんでした（%s）: %v", p.DaemonLog(), err)
		return exitInternal
	}
	if lock != nil {
		defer lock.Close()
	}
	if running {
		fmt.Println("daemon を停止しました（管理対象のプロセスも停止しました）")
	} else {
		fmt.Println("daemon は停止しています")
	}
	return exitOK
}

func cmdConfig(args []string) int {
	f := parseFlags(args, []string{"reset"}, nil)
	if f.err != nil {
		errorf("%v", f.err)
		return exitUsage
	}
	if len(f.pos) > 0 && f.pos[0] == "reserve" {
		return cmdReserve(f)
	}
	if len(f.pos) > 0 && f.pos[0] == "capacity" {
		return cmdCapacity(f)
	}
	if f.b("help") {
		fmt.Println("devpool config show [--json]")
		fmt.Println("devpool config capacity [--json]")
		fmt.Print(reserveUsage)
		return exitOK
	}
	if len(f.pos) != 1 || f.pos[0] != "show" || f.b("reset") {
		errorf("使い方: devpool config show [--json] / devpool config reserve --help")
		return exitUsage
	}
	p := pathsOrDie()
	cfg, err := config.Load(p)
	if err != nil {
		errorf("%v", err)
		return exitUsage
	}
	projects, perr := config.LoadProjects(p)
	if f.b("json") {
		printJSON(map[string]any{"config": cfg, "projects": projects, "paths": p})
		return exitOK
	}
	b, err := yamlite.Marshal(cfg)
	if err != nil {
		errorf("%v", err)
		return exitInternal
	}
	fmt.Printf("# %s\n%s\n", p.ConfigFile(), b)
	if perr != nil {
		errorf("プロジェクト設定: %v", perr)
	}
	for _, pr := range projects {
		fmt.Printf("# プロジェクト %s（%s）\n", pr.Name, filepath.Join(p.Projects, pr.Name+".yaml"))
	}
	return exitOK
}

func cmdProject(args []string) int {
	f := parseFlags(args, nil, []string{"template", "template-file", "repo", "root"})
	if f.err != nil || len(f.pos) == 0 {
		errorf("使い方: devpool project add <name> [--template NAME | --template-file FILE] [--root PATH] / project list / project templates")
		return exitUsage
	}
	p := pathsOrDie()
	switch f.pos[0] {
	case "templates":
		names := templates.ProjectNames()
		if f.b("json") {
			printJSON(names)
		} else {
			fmt.Println(strings.Join(names, "\n"))
		}
		return exitOK
	case "list":
		projects, err := config.LoadProjects(p)
		if err != nil {
			errorf("%v", err)
			return exitUsage
		}
		if f.b("json") {
			printJSON(projects)
			return exitOK
		}
		if len(projects) == 0 {
			fmt.Println("登録済みのプロジェクトはありません（devpool project add）")
		}
		for _, pr := range projects {
			fmt.Printf("%s\n  git_common_dirs: %s\n  remote_patterns: %s\n  default_mode: %s\n", pr.Name,
				strings.Join(pr.Match.GitCommonDirs, ", "), strings.Join(pr.Match.RemotePatterns, ", "), pr.DefaultMode)
			kinds := make([]string, 0, len(pr.Kinds))
			for k := range pr.Kinds {
				kinds = append(kinds, k)
			}
			sort.Strings(kinds)
			for _, k := range kinds {
				kc := pr.Kinds[k]
				state := ""
				if kc.Disabled != "" {
					state = "（無効: " + kc.Disabled + "）"
				}
				fmt.Printf("  %s: %s [%s]%s\n", k, strings.Join(kc.Command, " "), firstNonEmpty(string(kc.Mode), string(pr.DefaultMode)), state)
			}
		}
		return exitOK
	case "add":
		if len(f.pos) < 2 {
			errorf("プロジェクト名を指定してください")
			return exitUsage
		}
		name := f.pos[1]
		if !config.ValidProjectName(name) || len(f.pos) != 2 || f.hadDD {
			errorf("有効なプロジェクト名を1つ指定してください")
			return exitUsage
		}
		for _, opt := range []string{"root", "repo", "template", "template-file"} {
			if f.has(opt) && (strings.TrimSpace(f.s(opt)) == "" || len(f.multi[opt]) > 1) {
				errorf("--%s には値を1つ指定してください", opt)
				return exitUsage
			}
		}
		if (f.has("root") && f.has("repo")) || (f.has("template") && f.has("template-file")) {
			errorf("リポジトリとテンプレートはそれぞれ1つだけ指定してください")
			return exitUsage
		}
		repo := firstNonEmpty(f.s("root"), f.s("repo"), ".")
		tmpl := firstNonEmpty(f.s("template"), "generic")
		var body []byte
		if f.has("template-file") {
			var readErr error
			body, readErr = templates.FromFile(config.ExpandHome(f.s("template-file")))
			if readErr != nil {
				errorf("%v", readErr)
				return exitUsage
			}
		} else if b, ok := templates.Project(tmpl); ok {
			body = b
		} else {
			errorf("テンプレートがありません: %s（利用可能: %s）", tmpl, strings.Join(templates.ProjectNames(), ", "))
			return exitUsage
		}
		pr, err := config.ParseProject(body)
		if err != nil {
			errorf("テンプレートの読み込みに失敗しました: %v", err)
			return exitInternal
		}
		pr.Name = name
		if f.has("template-file") && len(pr.Warnings) > 0 {
			errorf("外部設定に未対応の項目があります: %s", strings.Join(pr.Warnings, ", "))
			return exitUsage
		}
		info, err := worktree.Detect(config.ExpandHome(repo))
		if err != nil {
			errorf("%s は Git のリポジトリではありません: %v", repo, err)
			return exitUsage
		}
		common, err := filepath.EvalSymlinks(info.CommonDir)
		if err != nil {
			errorf("Git の共通ディレクトリを特定できません")
			return exitUsage
		}
		pr.Match.GitCommonDirs = []string{common}
		pr.Match.RemotePatterns = nil
		// Keep local registrations intact across repeated setup.
		existing, err := config.LoadProjects(p)
		if err != nil {
			errorf("既存のプロジェクト設定を確認できません")
			return exitUsage
		}
		for _, registered := range existing {
			for _, d := range registered.Match.GitCommonDirs {
				real, err := filepath.EvalSymlinks(config.ExpandHome(d))
				if err == nil && real == common {
					fmt.Printf("同じ Git 共通ディレクトリを %s で登録済みです。設定は変更していません\n", registered.Name)
					return exitOK
				}
			}
			if registered.Name == pr.Name {
				errorf("同名の登録があるため --root で上書きできません")
				return exitUsage
			}
		}
		if f.b("dry-run") {
			b, _ := yamlite.Marshal(pr)
			fmt.Printf("# %s に書き込む内容\n%s\n", filepath.Join(p.Projects, name+".yaml"), b)
			return exitOK
		}
		if err := p.EnsureAll(); err != nil {
			errorf("%v", err)
			return exitInternal
		}
		if err := config.AddProject(p, pr); err != nil {
			errorf("%v", err)
			return exitInternal
		}
		fmt.Printf("プロジェクト %s を登録しました: %s\n", name, filepath.Join(p.Projects, name+".yaml"))
		if ping(p) == nil {
			_ = ipc.Call(p.Socket(), ipc.Request{Op: "reload", Version: ipc.ProtocolVersion}, nil)
		}
		return exitOK
	}
	errorf("不明なサブコマンドです: %s", f.pos[0])
	return exitUsage
}

func cmdRecommend(args []string) int {
	f := parseFlags(args, nil, []string{"base", "level"})
	if f.err != nil {
		errorf("%v", f.err)
		return exitUsage
	}
	cwd, _ := os.Getwd()
	info, err := worktree.Detect(cwd)
	if err != nil {
		errorf("Git の Worktree ではありません")
		return exitUsage
	}
	files, err := levels.ChangedFiles(info.Root, f.s("base"))
	if err != nil {
		errorf("%v", err)
		return exitInternal
	}
	projects, _ := config.LoadProjects(pathsOrDie())
	var rules []config.LevelRule
	if proj, ok := worktree.MatchProject(info, projects); ok {
		rules = proj.Levels
	}
	levels.SuggestionsByLevel = map[int][]string{
		0: {"git diff で差分を確認する", "devpool lint"},
		1: {"devpool typecheck --src（sandbox）", "devpool test --changed"},
		2: {"devpool test --sql（inplace。DB を使うため sandbox では無効）"},
		3: {"devpool browser check <関連画面の URL>（ヘッドレス、1 ページずつ）"},
		4: {"devpool e2e --headless"},
		5: {"devpool preview を起動し、人間が画面を目視確認する"},
	}
	rec := levels.Recommend(files, rules, true)
	if lv, err := f.i("level", -1); err == nil && lv >= 0 {
		rec = levels.Apply(rec, lv)
	}
	if f.b("json") {
		printJSON(rec)
		return exitOK
	}
	fmt.Printf("推奨する検証レベル: %d（変更ファイル %d 件）\n", rec.Level, len(files))
	for _, r := range rec.Reasons {
		fmt.Printf("  - %s\n", r)
	}
	fmt.Println("実行するコマンド:")
	for _, s := range rec.Suggestions {
		fmt.Printf("  %s\n", s)
	}
	for _, u := range rec.Unverified {
		fmt.Printf("  ※ %s\n", u)
	}
	return exitOK
}

// --- doctor ---

type check struct {
	status string // ok / warn / fail / info
	title  string
	detail string
}

func cmdDoctor(args []string) int {
	f := parseFlags(args, []string{"read-only"}, []string{"cwd"})
	if f.err != nil {
		errorf("%v", f.err)
		return exitUsage
	}
	if f.b("read-only") {
		return readOnlyDoctor(f)
	}
	if f.has("cwd") {
		errorf("--cwd は --read-only と指定してください")
		return exitUsage
	}
	p := pathsOrDie()
	var cs []check
	add := func(status, title, detail string) { cs = append(cs, check{status, title, detail}) }

	add("info", "devpool", fmt.Sprintf("%s（%s/%s, %s）", daemon.Version, runtime.GOOS, runtime.GOARCH, runtime.Version()))
	for _, d := range []string{p.Config, p.Data, p.Cache, p.Logs, p.Sandboxes, p.Snapshots} {
		if st, err := os.Stat(d); err != nil {
			add("warn", "ディレクトリ "+d, "ありません（devpool init）")
		} else if st.Mode().Perm()&0o077 != 0 {
			add("warn", "ディレクトリ "+d, fmt.Sprintf("権限が %o です（0700 を推奨）", st.Mode().Perm()))
		}
	}
	cfg, err := config.Load(p)
	if err != nil {
		add("fail", "設定ファイル", err.Error())
	} else {
		add("ok", "設定ファイル", p.ConfigFile())
		for _, w := range cfg.Warnings {
			add("warn", "設定ファイル", w)
		}
	}
	projects, err := config.LoadProjects(p)
	if err != nil {
		add("fail", "プロジェクト設定", err.Error())
	}
	if len(projects) == 0 {
		add("warn", "プロジェクト", "登録がありません（devpool project add）")
	}
	for _, pr := range projects {
		for _, w := range pr.Warnings {
			add("warn", "プロジェクト "+pr.Name, w)
		}
		for _, d := range pr.Match.GitCommonDirs {
			if _, err := os.Stat(d); err != nil {
				add("warn", "プロジェクト "+pr.Name, d+" が見つかりません")
			} else {
				add("ok", "プロジェクト "+pr.Name, d)
			}
		}
		for _, n := range pr.Notes {
			add("info", "  "+pr.Name, n)
		}
		for k, kc := range pr.Kinds {
			if kc.Disabled != "" {
				add("info", "  "+pr.Name+" "+k, "無効: "+kc.Disabled)
			}
			if kc.AgentDenied != "" {
				add("info", "  "+pr.Name+" "+k, "エージェントからは実行しない: "+kc.AgentDenied)
			}
		}

		if pr.HeavyTaskLock.Slots > 0 {
			add("info", "  "+pr.Name+" heavy-task-lock", fmt.Sprintf("%s（%d 枠）と協調します", pr.HeavyTaskLock.Dir, pr.HeavyTaskLock.Slots))
		}
	}
	var d map[string]any
	if err := ipc.Call(p.Socket(), ipc.Request{Op: "ping", Version: ipc.ProtocolVersion}, &d); err != nil {
		add("warn", "daemon", "停止中（devpool up、またはジョブの投入時に自動起動します）")
	} else if fmt.Sprint(d["version"]) != daemon.Version {
		add("warn", "daemon", fmt.Sprintf("版が異なります（daemon %v / CLI %s）。devpool down && devpool up", d["version"], daemon.Version))
	} else {
		add("ok", "daemon", fmt.Sprintf("pid %v, socket %s", d["pid"], p.Socket()))
	}
	// APFS のクローン
	if err := os.MkdirAll(p.Sandboxes, 0o700); err == nil {
		src := filepath.Join(p.Sandboxes, ".doctor-src")
		dst := filepath.Join(p.Sandboxes, ".doctor-dst")
		_ = os.WriteFile(src, []byte("devpool"), 0o600)
		cloned, err := snapshot.CloneOrCopy(src, dst)
		switch {
		case err != nil:
			add("fail", "APFS clone", err.Error())
		case cloned:
			add("ok", "APFS clone", "copy-on-write で複製できます（"+p.Sandboxes+"）")
		default:
			add("warn", "APFS clone", "clonefile が使えないため通常のコピーになります")
		}
		os.Remove(src)
		os.Remove(dst)
	}
	// メモリ
	if mem, sw, err := sysinfo.MemorySnapshot(); err == nil {
		lvl := map[int]string{1: "NORMAL", 2: "WARNING", 4: "CRITICAL"}[mem.KernelLevel]
		st := "ok"
		if mem.KernelLevel >= 2 {
			st = "warn"
		}
		add(st, "メモリ", fmt.Sprintf("物理 %s / 使用 %s / 圧縮 %s / カーネルのプレッシャー %s",
			mb(mem.PhysicalMB), mb(mem.UsedMB), mb(mem.CompressedMB), lvl))
		if sw.Usage != nil {
			add("info", "スワップ", swapUsageText(sw.Usage)+"（速度と増減は devpool swap --watch）")
		} else {
			add("warn", "スワップ", "使用量を取得できません")
		}
		phys := cfg.PhysicalMB(mem.PhysicalMB)
		add("info", "devpool 予算", fmt.Sprintf("予備 %s / 通常 %s / 専有 %s", memorySize(cfg.ReserveMB()), mb(cfg.BudgetMB(phys)), mb(cfg.ExclusiveBudgetMB(phys))))
	}
	// pnpm の解決
	self, _ := os.Executable()
	if rp, ok, _ := integrate.RealPnpm(p.Data); ok {
		add("ok", "pnpm（シムの素通し先）", rp)
		if selected, err := exec.LookPath("pnpm"); err != nil || !samePath(selected, filepath.Join(p.Shims, "pnpm")) {
			add("warn", "pnpm 自動管理", "PATH で devpool のシムが優先されていません")
		} else {
			add("ok", "pnpm 自動管理", "登録プロジェクトのエージェントからの呼び出しを制御します")
		}
	} else if real, err := shim.ResolveReal("pnpm", os.Getenv("PATH"), []string{p.Shims}, self); err != nil {
		add("warn", "pnpm", "PATH 上に見つかりません: "+err.Error())
	} else {
		add("ok", "pnpm（シムの素通し先）", real)
	}
	if target, err := os.Readlink(filepath.Join(p.Shims, "pnpm")); err != nil {
		add("warn", "シム", filepath.Join(p.Shims, "pnpm")+" がありません（devpool up で作成）")
	} else {
		add("ok", "シム", filepath.Join(p.Shims, "pnpm")+" → "+target)
	}
	if strings.Contains(os.Getenv("PATH"), p.Shims) {
		add("info", "PATH", "この端末の PATH にシムが含まれています（devpool agent の内側）")
	} else {
		add("info", "PATH", "専用の shims ディレクトリは PATH にありません（グローバル統合は別途判定）")
	}
	for _, tool := range []string{"git", "lsof"} {
		if lp, err := exec.LookPath(tool); err != nil {
			add("fail", tool, "見つかりません")
		} else {
			add("ok", tool, lp)
		}
	}
	cs = append(cs, browserDoctorChecks(cfg)...)
	cs = append(cs, integrationDoctorChecks(p)...)

	if f.b("json") {
		var out []map[string]string
		for _, c := range cs {
			out = append(out, map[string]string{"status": c.status, "title": c.title, "detail": c.detail})
		}
		printJSON(out)
	} else {
		mark := map[string]string{"ok": "✓", "warn": "!", "fail": "✗", "info": "·"}
		for _, c := range cs {
			fmt.Printf("%s %s: %s\n", mark[c.status], c.title, c.detail)
		}
	}
	for _, c := range cs {
		if c.status == "fail" {
			return 1
		}
	}
	return exitOK
}

// --- cleanup / uninstall / daemon ---

func cmdCleanup(args []string) int {
	f := parseFlags(args, nil, []string{"older-than-days"})
	if f.err != nil {
		errorf("%v", f.err)
		return exitUsage
	}
	days, err := f.i("older-than-days", 7)
	if err != nil {
		errorf("%v", err)
		return exitUsage
	}
	var out map[string]any
	if err := call("cleanup", map[string]any{"dry_run": f.b("dry-run"), "older_than_days": days}, &out); err != nil {
		errorf("%v", err)
		return remoteCode(err, exitInternal)
	}
	if f.b("json") {
		printJSON(out)
		return exitOK
	}
	if items, ok := out["items"].([]any); ok {
		verb := "削除しました"
		if f.b("dry-run") {
			verb = "削除対象（--dry-run のため削除しません）"
		}
		fmt.Printf("%s: %d 件 / %v\n", verb, len(items), out["total"])
		for _, it := range items {
			fmt.Printf("  %v\n", it)
		}
	}
	if notes, ok := out["notes"].([]any); ok {
		for _, n := range notes {
			fmt.Printf("※ %v\n", n)
		}
	}
	return exitOK
}

// cmdUninstall は devpool を取り除く。--purge で状態・設定・キャッシュも消す。
func cmdUninstall(args []string) int {
	const usage = "使い方: devpool uninstall [--dry-run] [--purge]"
	dry, purge := false, false
	for _, arg := range args {
		switch arg {
		case "--dry-run":
			dry = true
		case "--purge":
			purge = true
		case "-h", "--help":
			fmt.Println(usage)
			return exitOK
		default:
			errorf("%s", usage)
			return exitUsage
		}
	}
	p := pathsOrDie()
	bin := filepath.Join(p.Bin, "devpool")
	env, err := integrateEnv(p, nil)
	if err != nil {
		errorf("%v", err)
		return exitInternal
	}
	if _, err := os.Lstat(bin); !os.IsNotExist(err) && (err != nil || env.DevpoolBin != bin) {
		errorf("実行中の devpool とインストール先の一致を確認できません: %s", bin)
		return exitInternal
	}
	manifest, err := integrate.LoadManifest(p.Data)
	if err != nil {
		errorf("統合の記録を読めません: %v", err)
		return exitInternal
	}
	items := manifestItems(manifest)
	if manifest.Version != 1 || len(items) != len(manifest.Items) {
		errorf("統合の記録を確認できないため削除を中止しました")
		return exitInternal
	}
	if dry {
		fmt.Println("[dry-run] daemon を停止する")
	} else {
		if code := cmdDown(nil); code != exitOK {
			return code
		}
		lock, err := lockStoppedDaemon(p, 10*time.Second)
		if err != nil {
			errorf("daemon の停止を確認できません: %v", err)
			return exitInternal
		}
		if lock != nil {
			defer lock.Close()
		}
	}
	if len(items) > 0 {
		if code := revertItems(env, items, dry); code != exitOK {
			errorf("統合の復元に失敗したため、実行ファイルと状態を残しました")
			return code
		}
	}
	if !dry {
		// 他のツールが設定を変更している場合、RevertItem は記録を残して正常に戻る。
		remaining, err := integrate.LoadManifest(p.Data)
		if err != nil || len(remaining.Items) != 0 {
			errorf("未復元の統合があるため削除を中止しました。devpool integrate status で確認してください")
			return exitInternal
		}
	}
	targets := []string{p.Shims}
	if purge {
		targets = append(targets, p.Cache, p.Config, p.Data)
	}
	// 途中で失敗しても再実行できるよう実行ファイルを最後に消す。
	for _, target := range append(targets, bin) {
		if dry {
			fmt.Printf("[dry-run] 削除する: %s\n", target)
			continue
		}
		if target == bin {
			err = os.Remove(bin)
		} else {
			err = os.RemoveAll(target)
		}
		if err != nil && !os.IsNotExist(err) {
			errorf("削除できません: %v", err)
			return exitInternal
		}
		fmt.Printf("✓ 削除: %s\n", target)
	}
	if !purge {
		fmt.Printf("状態・設定・キャッシュは残しています（%s, %s, %s）。消す場合は --purge\n", p.Data, p.Config, p.Cache)
	}
	return exitOK
}

func cmdDaemon(args []string) int {
	if len(args) == 0 || args[0] != "run" {
		errorf("使い方: devpool daemon run")
		return exitUsage
	}
	f := parseFlags(args[1:], []string{"stderr"}, nil)
	opt := daemon.Options{Foreground: true}
	if f.b("stderr") {
		opt.LogWriter = os.Stderr
	}
	if err := daemon.Run(opt); err != nil {
		if err == daemon.ErrAlreadyRunning {
			fmt.Fprintln(os.Stderr, "devpool: daemon は既に動いています")
			return exitOK
		}
		errorf("daemon: %v", err)
		return exitInternal
	}
	return exitOK
}

var _ = bytes.NewBuffer
var _ = core.ExitOK
