// Package scan は管理対象外を含むプロセスを観測し、Worktree・起動元エージェント・
// ブラウザのインスタンス単位に分類する。観測とレポートのみで、停止は行わない。
package scan

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/redact"
	"github.com/SuguruOoki/devpool/internal/sysinfo"
)

// Proc は観測したプロセス（表示用に整えたもの）。
type Proc struct {
	core.ProcInfo
	Category  string  `json:"category"` // node / typescript / esbuild / vite / vitest / browser / agent / docker / other
	Command   string  `json:"command"`  // マスク済み・短縮済み
	Worktree  string  `json:"worktree,omitempty"`
	Agent     string  `json:"agent,omitempty"`   // claude / codex / orca / human / unknown
	Session   string  `json:"session,omitempty"` // エージェントのセッション ID（短縮）
	Orphan    bool    `json:"orphan"`            // 開発ツール（node 系など）なのに PPID が 1（親が終了して launchd に付け替わった）
	Managed   bool    `json:"managed"`
	ManagedBy string  `json:"managed_by,omitempty"`
	Ports     []int   `json:"ports,omitempty"`
	MemoryMB  float64 `json:"memory_mb"` // footprint（取れなければ RSS）
}

// Browser はブラウザのインスタンス（本体と子プロセスの集合）。
type Browser struct {
	Product     string             `json:"product"` // Chrome Stable / Chrome Beta / Chrome for Testing / Chromium / Headless Shell
	RootPID     int                `json:"root_pid"`
	Path        string             `json:"path"`
	Headless    bool               `json:"headless"`
	UserDataDir string             `json:"user_data_dir,omitempty"`
	Debugging   string             `json:"debugging,omitempty"` // pipe / port:<n> / none
	Launcher    string             `json:"launcher,omitempty"`  // 起動元の要約
	Agent       string             `json:"agent,omitempty"`
	Session     string             `json:"session,omitempty"`
	Elapsed     time.Duration      `json:"elapsed"`
	TotalMB     float64            `json:"total_mb"`
	ByType      map[string]int     `json:"by_type"`
	TypeMB      map[string]float64 `json:"type_mb"`
	Processes   []Proc             `json:"processes"`
	Managed     bool               `json:"managed"`
}

// Report は 1 回の観測結果。
type Report struct {
	At        time.Time `json:"at"`
	Processes []Proc    `json:"processes"`
	Browsers  []Browser `json:"browsers"`
	RSSSumMB  float64   `json:"rss_sum_mb"`
	FootSumMB float64   `json:"footprint_sum_mb"`
}

// Options は観測の範囲。
type Options struct {
	Watch         []string       // 対象のプロセス名（部分一致）
	ThresholdMB   float64        // これ未満は Processes に含めない（ブラウザは常に集計）
	ManagedPIDs   map[int]string // devpool 管理下の PID → 管理者（job:12 など）
	WorktreeRoots []string       // Worktree の親ディレクトリ候補（表示の短縮に使う）
	WithPorts     bool           // lsof で LISTEN ポートを調べる（遅い）
}

// agentEnvKeys は起動元の特定に使う環境変数（これ以外の値は読まない・出さない）。
var agentEnvKeys = []string{"DEVPOOL_AGENT", "DEVPOOL_SESSION", "ORCA_AGENT_SESSION_ID", "CODEX_THREAD_ID", "CLAUDECODE", "CLAUDE_CODE_SESSION_ID"}

// Scan はプロセスを観測する。
func Scan(smp *sysinfo.Sampler, opt Options) (Report, error) {
	table, err := smp.ProcessTable(sysinfo.Options{OnlyUID: os.Getuid(), WithArgs: true, WithCwd: true})
	if err != nil {
		return Report{}, err
	}
	rep := Report{At: time.Now()}
	byPID := map[int]core.ProcInfo{}
	for _, p := range table {
		byPID[p.PID] = p
		if p.RSSMB > 0 {
			rep.RSSSumMB += p.RSSMB
		}
		if p.FootprintMB > 0 {
			rep.FootSumMB += p.FootprintMB
		}
	}
	var ports map[int][]int
	if opt.WithPorts {
		ports = ListeningPorts()
	}
	// ブラウザのインスタンスを組み立てる
	inBrowser := map[int]bool{}
	for _, p := range table {
		product := browserProduct(p.Path)
		if product == "" || argValue(p.Args, "--type") != "" || !isBrowserMain(p.Path) {
			continue
		}
		b := Browser{Product: product, RootPID: p.PID, Path: p.Path, ByType: map[string]int{}, TypeMB: map[string]float64{}}
		b.Headless = product == "Headless Shell" || hasArgPrefix(p.Args, "--headless")
		b.UserDataDir = argValue(p.Args, "--user-data-dir")
		switch {
		case hasArgPrefix(p.Args, "--remote-debugging-pipe"):
			b.Debugging = "pipe"
		case argValue(p.Args, "--remote-debugging-port") != "":
			b.Debugging = "port:" + argValue(p.Args, "--remote-debugging-port")
		default:
			b.Debugging = "none"
		}
		b.Elapsed = time.Since(p.StartTime)
		for _, m := range sysinfo.Descendants(table, p.PID) {
			typ := argValue(m.Args, "--type")
			if m.PID == p.PID {
				typ = "browser"
			}
			if typ == "utility" {
				if st := argValue(m.Args, "--utility-sub-type"); st != "" {
					typ = "utility:" + shortUtility(st)
				}
			}
			if typ == "" {
				typ = "other"
			}
			mem := memOf(m)
			b.ByType[typ]++
			b.TypeMB[typ] += mem
			b.TotalMB += mem
			inBrowser[m.PID] = true
			pr := makeProc(m, byPID, opt)
			pr.Category = "browser:" + typ
			b.Processes = append(b.Processes, pr)
			if pr.Managed {
				b.Managed = true
			}
		}
		b.Launcher, b.Agent, b.Session = launcherOf(table, byPID, p)
		rep.Browsers = append(rep.Browsers, b)
	}
	sort.Slice(rep.Browsers, func(i, j int) bool { return rep.Browsers[i].TotalMB > rep.Browsers[j].TotalMB })
	for _, p := range table {
		if inBrowser[p.PID] {
			continue
		}
		cat := category(p)
		if cat == "" || !watched(p, opt.Watch) {
			continue
		}
		if memOf(p) < opt.ThresholdMB {
			continue
		}
		pr := makeProc(p, byPID, opt)
		pr.Category = cat
		if ports != nil {
			pr.Ports = ports[p.PID]
		}
		rep.Processes = append(rep.Processes, pr)
	}
	sort.Slice(rep.Processes, func(i, j int) bool { return rep.Processes[i].MemoryMB > rep.Processes[j].MemoryMB })
	return rep, nil
}

func memOf(p core.ProcInfo) float64 {
	if p.FootprintMB > 0 {
		return p.FootprintMB
	}
	if p.RSSMB > 0 {
		return p.RSSMB
	}
	return 0
}

func makeProc(p core.ProcInfo, byPID map[int]core.ProcInfo, opt Options) Proc {
	pr := Proc{ProcInfo: p, MemoryMB: memOf(p), Orphan: p.PPID == 1 && orphanable(category(p))}
	pr.Command = redact.CommandLine(shortArgs(p), 160)
	pr.Args = nil // 生の引数は外に出さない
	pr.Worktree = worktreeOf(p.Cwd)
	if who, ok := opt.ManagedPIDs[p.PID]; ok {
		pr.Managed, pr.ManagedBy = true, who
	}
	pr.Agent, pr.Session = agentOf(p.PID, byPID)
	return pr
}

func shortArgs(p core.ProcInfo) []string {
	if len(p.Args) == 0 {
		return []string{p.Name}
	}
	args := append([]string{}, p.Args...)
	args[0] = filepath.Base(args[0])
	for i := 1; i < len(args); i++ {
		if strings.HasPrefix(args[i], "/") && len(args[i]) > 60 {
			args[i] = "…/" + filepath.Base(args[i])
		}
	}
	return args
}

// agentOf は環境変数（読める場合）と親の連鎖から起動元を推定する。
func agentOf(pid int, byPID map[int]core.ProcInfo) (agent, session string) {
	if env := selectedEnv(pid); env != nil {
		switch {
		case env["DEVPOOL_AGENT"] != "":
			return env["DEVPOOL_AGENT"], short(env["DEVPOOL_SESSION"])
		case env["CODEX_THREAD_ID"] != "":
			return "codex", short(env["ORCA_AGENT_SESSION_ID"] + env["CODEX_THREAD_ID"])
		case env["CLAUDECODE"] != "" || env["CLAUDE_CODE_SESSION_ID"] != "":
			return "claude", short(firstNonEmpty(env["ORCA_AGENT_SESSION_ID"], env["CLAUDE_CODE_SESSION_ID"]))
		case env["ORCA_AGENT_SESSION_ID"] != "":
			return "orca", short(env["ORCA_AGENT_SESSION_ID"])
		}
	}
	seen := map[int]bool{}
	for cur := byPID[pid].PPID; cur > 1 && !seen[cur]; cur = byPID[cur].PPID {
		seen[cur] = true
		n := strings.ToLower(filepath.Base(byPID[cur].Path))
		switch {
		case n == "claude":
			return "claude", strconv.Itoa(cur)
		case n == "codex":
			return "codex", strconv.Itoa(cur)
		}
	}
	return "unknown", ""
}

// selectedEnv は起動元の特定に使うキーだけを返す（他の値は捨てる）。
func selectedEnv(pid int) map[string]string {
	_, env, err := sysinfo.GetArgsEnv(pid)
	if err != nil || len(env) == 0 {
		return nil
	}
	out := map[string]string{}
	for _, e := range env {
		for _, k := range agentEnvKeys {
			if strings.HasPrefix(e, k+"=") {
				out[k] = e[len(k)+1:]
			}
		}
	}
	return out
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}

func short(s string) string {
	return redact.Session(s)
}

func launcherOf(table []core.ProcInfo, byPID map[int]core.ProcInfo, root core.ProcInfo) (string, string, string) {
	var chain []string
	seen := map[int]bool{}
	for cur := root.PPID; cur > 0 && !seen[cur] && len(chain) < 6; cur = byPID[cur].PPID {
		seen[cur] = true
		p, ok := byPID[cur]
		if !ok {
			break
		}
		name := filepath.Base(p.Path)
		if name == "node" && len(p.Args) > 1 {
			name = "node " + filepath.Base(p.Args[1])
		}
		chain = append(chain, name)
		if cur == 1 {
			break
		}
	}
	agent, session := agentOf(root.PID, byPID)
	if root.PPID == 1 {
		chain = append(chain, "launchd")
	}
	return strings.Join(chain, " ← "), agent, session
}

// isBrowserMain はブラウザ本体の実行ファイルか（crashpad や Helper を除く）。
func isBrowserMain(path string) bool {
	if strings.Contains(path, "crashpad") || strings.Contains(path, "Helper") {
		return false
	}
	return strings.Contains(path, ".app/Contents/MacOS/") || strings.HasSuffix(path, "/chrome-headless-shell")
}

func browserProduct(path string) string {
	switch {
	case strings.Contains(path, "Google Chrome Beta.app") || strings.Contains(path, "Google Chrome Beta Helper"):
		return "Chrome Beta"
	case strings.Contains(path, "Google Chrome for Testing"):
		return "Chrome for Testing"
	case strings.Contains(path, "Google Chrome Canary"):
		return "Chrome Canary"
	case strings.Contains(path, "Google Chrome.app") || strings.Contains(path, "Google Chrome Helper"):
		return "Chrome Stable"
	case strings.Contains(path, "chrome-headless-shell"):
		return "Headless Shell"
	case strings.Contains(path, "Chromium.app"):
		return "Chromium"
	}
	return ""
}

// orphanable は「親が終了して残った」と判断してよいカテゴリか（launchd が直接起動するアプリや Docker は除く）。
func orphanable(cat string) bool {
	switch cat {
	case "docker", "browser", "chrome", "app", "other", "":
		return false
	}
	return true
}

func category(p core.ProcInfo) string {
	name := strings.ToLower(filepath.Base(p.Path))
	if name == "" {
		name = strings.ToLower(p.Name)
	}
	joined := strings.ToLower(strings.Join(p.Args, " "))
	switch {
	case name == "tsc" || strings.Contains(joined, "/typescript/bin/tsc") || name == "tsgo":
		return "typescript"
	case strings.HasPrefix(name, "esbuild"):
		return "esbuild"
	case name == "node":
		switch {
		case strings.Contains(joined, "vitest"):
			return "vitest"
		case strings.Contains(joined, "/vite") || strings.Contains(joined, " vite"):
			return "vite"
		case strings.Contains(joined, "nest"):
			return "nest"
		case strings.Contains(joined, "turbo"):
			return "turbo"
		case strings.Contains(joined, "pnpm"):
			return "pnpm"
		case strings.Contains(joined, "chrome-devtools-mcp"):
			return "mcp"
		case strings.Contains(joined, "playwright"):
			return "playwright"
		}
		return "node"
	case name == "pnpm" || name == "turbo":
		return name
	case name == "claude" || name == "codex":
		return "agent"
	case strings.Contains(strings.ToLower(p.Path), "orbstack") || strings.HasPrefix(name, "com.docker"):
		return "docker"
	}
	return ""
}

func watched(p core.ProcInfo, watch []string) bool {
	if len(watch) == 0 {
		return true
	}
	base := filepath.Base(p.Path)
	for _, w := range watch {
		if strings.EqualFold(base, w) || strings.Contains(strings.ToLower(p.Path), strings.ToLower(w)) || strings.EqualFold(p.Name, w) {
			return true
		}
	}
	return false
}

func argValue(args []string, key string) string {
	for i, a := range args {
		if strings.HasPrefix(a, key+"=") {
			return a[len(key)+1:]
		}
		if a == key && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

func hasArgPrefix(args []string, prefix string) bool {
	for _, a := range args {
		if strings.HasPrefix(a, prefix) {
			return true
		}
	}
	return false
}

func shortUtility(st string) string {
	st = strings.TrimSuffix(st, ".mojom.NetworkService")
	if i := strings.LastIndex(st, "."); i >= 0 {
		return st[i+1:]
	}
	return st
}

// worktreeOf は cwd から Worktree の表示名を作る（git は呼ばない）。
func worktreeOf(cwd string) string {
	if cwd == "" || cwd == "/" {
		return ""
	}
	home, _ := os.UserHomeDir()
	c := cwd
	orca := filepath.Join(home, "orca", "workspaces") + "/"
	ghq := filepath.Join(home, "ghq") + "/"
	switch {
	case strings.HasPrefix(c, orca):
		parts := strings.Split(strings.TrimPrefix(c, orca), "/")
		if len(parts) >= 2 {
			return parts[0] + "/" + parts[1]
		}
		return parts[0]
	case strings.HasPrefix(c, ghq):
		parts := strings.Split(strings.TrimPrefix(c, ghq), "/")
		if len(parts) >= 3 && parts[0] == "github.com" {
			return "ghq:" + parts[2]
		}
		return "ghq:" + parts[0]
	case strings.HasPrefix(c, "/private/tmp/") || strings.HasPrefix(c, "/tmp/"):
		rest := strings.TrimPrefix(strings.TrimPrefix(c, "/private"), "/tmp/")
		return "tmp:" + strings.Split(rest, "/")[0]
	case strings.HasPrefix(c, "/private/var/folders/"):
		parts := strings.Split(c, "/")
		if len(parts) > 7 {
			return "T:" + parts[7]
		}
	}
	if strings.HasPrefix(c, home) {
		return "~" + strings.TrimPrefix(c, home)
	}
	return c
}

// ListeningPorts は lsof で LISTEN 中の TCP ポートを PID ごとに返す（読み取りのみ）。
func ListeningPorts() map[int][]int {
	out := map[int][]int{}
	cmd := exec.Command("/usr/sbin/lsof", "-nP", "-iTCP", "-sTCP:LISTEN", "-F", "pn")
	b, err := cmd.Output()
	if err != nil {
		return out
	}
	pid := 0
	sc := bufio.NewScanner(strings.NewReader(string(b)))
	for sc.Scan() {
		l := sc.Text()
		if l == "" {
			continue
		}
		switch l[0] {
		case 'p':
			pid, _ = strconv.Atoi(l[1:])
		case 'n':
			if i := strings.LastIndex(l, ":"); i >= 0 {
				if port, err := strconv.Atoi(l[i+1:]); err == nil {
					dup := false
					for _, x := range out[pid] {
						if x == port {
							dup = true
						}
					}
					if !dup {
						out[pid] = append(out[pid], port)
					}
				}
			}
		}
	}
	return out
}
