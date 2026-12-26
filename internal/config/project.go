package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/paths"
	"github.com/SuguruOoki/devpool/internal/yamlite"
)

// Project はプロジェクト（リポジトリ）ごとの設定。~/.devpool/config/projects/<name>.yaml。
type Project struct {
	// Warnings は読み込み時の警告（未知のキーなど）。保存しない。
	Warnings []string `json:"-"`
	Name     string   `json:"name,omitzero"`
	// Match はこのプロジェクトに属する Worktree の判定条件。
	Match ProjectMatch `json:"match,omitzero"`
	// PackageRoots は pnpm-lock.yaml を持つディレクトリ（リポジトリルートからの相対）。
	PackageRoots []string `json:"package_roots,omitzero"`
	// DefaultMode は既定の実行場所（inplace / sandbox）。
	DefaultMode core.ExecMode `json:"default_mode,omitzero"`
	// Kinds はジョブ種別ごとの設定。
	Kinds map[string]KindConfig `json:"kinds,omitzero"`
	// Scripts は pnpm のスクリプト名からジョブ種別への対応（シムの分類に使う）。
	// キーは "<package root>:<script>" または "<script>"。値は種別名か "passthrough"。
	Scripts map[string]string `json:"scripts,omitzero"`
	// ServerProfile は AI が明示的に要求した常駐コマンドの管理。空なら無効。
	ServerProfile string `json:"server_profile,omitzero"`
	// Sandbox は検証専用環境の設定。
	Sandbox ProjectSandbox `json:"sandbox,omitzero"`
	// Preview は開発サーバーの起動方法。
	Preview ProjectPreview `json:"preview,omitzero"`
	// E2E は E2E テストの起動方法。
	E2E ProjectE2E `json:"e2e,omitzero"`
	// HeavyTaskLock は既存のロックとの協調。
	HeavyTaskLock ProjectLockBridge `json:"heavy_task_lock,omitzero"`
	// Levels は検証レベルの推奨規則。
	Levels []LevelRule `json:"levels,omitzero"`
	// Tuning は devpool tune が書く、環境に合わせた調整値。
	Tuning ProjectTuning `json:"tuning"`
	// Notes は人間向けの注意書き（doctor で表示）。
	Notes []string `json:"notes,omitzero"`
}

// ProjectTuning は環境に合わせた調整値。0 は全体の設定に従う。
type ProjectTuning struct {
	UnitTestWorkers int `json:"unit_test_workers"`
}

// ProjectMatch は Worktree の判定条件。どれか 1 つに一致すれば対象。
type ProjectMatch struct {
	GitCommonDirs  []string `json:"git_common_dirs,omitzero"` // git rev-parse --git-common-dir の絶対パス
	RemotePatterns []string `json:"remote_patterns,omitzero"` // origin の URL に含まれる文字列
}

// KindConfig はジョブ種別ごとの設定。
type KindConfig struct {
	Command     []string          `json:"command,omitzero"`      // devpool typecheck 等で使うコマンド
	Dir         string            `json:"dir,omitzero"`          // 実行ディレクトリ（リポジトリルートからの相対）
	Mode        core.ExecMode     `json:"mode,omitzero"`         // 空なら DefaultMode
	EstimateMB  int64             `json:"estimate_mb,omitzero"`  // 初期予測（実測前）
	Env         map[string]string `json:"env,omitzero"`          // 追加の環境変数（例: VITEST_MAX_WORKERS）
	Disabled    string            `json:"disabled,omitzero"`     // 空でなければ無効。値は理由
	AgentDenied string            `json:"agent_denied,omitzero"` // 空でなければ AI エージェントからの要求を拒否する（人間の --human は可）。値は理由
	ShimOnly    string            `json:"shim_only,omitzero"`    // 空でなければ devpool からの直接実行は拒否し、シムで横取りした既存の呼び出しの順番待ちだけ行う。値は理由
	ColdArgs    []string          `json:"cold_args,omitzero"`    // --cold のときに追加する引数（例: turbo の --force）
	TimeoutSec  int               `json:"timeout_seconds,omitzero"`
	ColdCleanup []string          `json:"cold_cleanup,omitzero"` // --cold のときに消すファイル（相対・glob）
	Tags        []string          `json:"tags,omitzero"`
	Priority    int               `json:"priority,omitzero"`
}

// ProjectSandbox は検証専用環境の設定。
type ProjectSandbox struct {
	Enabled bool `json:"enabled,omitzero"`
	// DepsFiles は依存関係の再評価に使うファイル（glob、リポジトリルートからの相対）。
	DepsFiles []string `json:"deps_files,omitzero"`
	// Prepare は依存関係が変わったときに順に実行するコマンド。
	Prepare []PrepareStep `json:"prepare,omitzero"`
	// Preserve は同期で消さない未追跡のパス（node_modules やキャッシュ）。
	Preserve []string `json:"preserve,omitzero"`
	// CleanOnSwitch は別の Worktree・スナップショットに切り替えたときに消す生成物（glob）。
	CleanOnSwitch []string `json:"clean_on_switch,omitzero"`
	// Exclude はスナップショットから除外する追加パターン。
	Exclude []string `json:"exclude,omitzero"`
	// Env は Sandbox 内で使う環境変数（明示的に管理する設定）。
	Env map[string]string `json:"env,omitzero"`
	// EnvPassthrough は依頼元から引き継ぐ環境変数名（認証トークンなど。値はログに出さない）。
	EnvPassthrough []string `json:"env_passthrough,omitzero"`
	// RewriteOutput は出力中の Sandbox のパスを Worktree のパスに置き換えるか。
	RewriteOutput bool `json:"rewrite_output,omitzero"`
}

// PrepareStep は依存関係の準備コマンド。
type PrepareStep struct {
	Name    string   `json:"name,omitzero"`
	Dir     string   `json:"dir,omitzero"`
	Command []string `json:"command,omitzero"`
	// When はこのステップを実行する条件（deps / always / schema）。
	When string `json:"when,omitzero"`
	// Inputs は When=schema のときに見るファイル（glob）。
	Inputs []string `json:"inputs,omitzero"`
}

// ProjectPreview は開発サーバー。
type ProjectPreview struct {
	Enabled    string            `json:"enabled_reason,omitzero"` // 空なら有効。値があれば無効の理由
	Build      []string          `json:"build,omitzero"`          // 起動前のビルド（コンパイラはビルド後に終了する）
	Command    []string          `json:"command,omitzero"`
	Dir        string            `json:"dir,omitzero"`
	Port       int               `json:"port,omitzero"`        // 0 なら空きポートを割り当てて PORT に渡す
	PortEnv    string            `json:"port_env,omitzero"`    // ポートを渡す環境変数名
	PortArgs   []string          `json:"port_args,omitzero"`   // ポートを渡す引数（{port} を置換）
	HealthPath string            `json:"health_path,omitzero"` // HTTP のヘルスチェック
	Env        map[string]string `json:"env,omitzero"`
	EstimateMB int64             `json:"estimate_mb,omitzero"`
	Watch      bool              `json:"watch,omitzero"` // watch プロセスを常駐させる構成か（排他の判定に使う）
}

// ProjectE2E は E2E テスト。
type ProjectE2E struct {
	Enabled    string            `json:"enabled_reason,omitzero"`
	Command    []string          `json:"command,omitzero"`
	Dir        string            `json:"dir,omitzero"`
	Env        map[string]string `json:"env,omitzero"`
	Browsers   map[string]string `json:"browsers,omitzero"`    // --browser の値 → 追加する環境変数（KEY=VALUE を空白区切り）。無い値は拒否する
	HeadedArgs []string          `json:"headed_args,omitzero"` // --headed のときに追加する引数（例: playwright の --headed）
	EstimateMB int64             `json:"estimate_mb,omitzero"`
}

// ProjectLockBridge は既存のロックファイルとの協調。
type ProjectLockBridge struct {
	Dir   string `json:"dir,omitzero"`   // 例: ~/.cache/example/locks
	Slots int    `json:"slots,omitzero"` // 0 なら無効
	// SelfLockingKinds は、コマンド自身がこのロックを取る種別（devpool は取らずに任せる）。
	SelfLockingKinds []string `json:"self_locking_kinds,omitzero"`
}

// LevelRule は変更ファイルから検証レベルを推奨する規則。
type LevelRule struct {
	Pattern string `json:"pattern,omitzero"` // glob（** 可）
	Level   int    `json:"level,omitzero"`
	Reason  string `json:"reason,omitzero"`
}

// KindFor は種別の設定を返す（未設定なら空の設定と false）。
func (p *Project) KindFor(k core.JobKind) (KindConfig, bool) {
	kc, ok := p.Kinds[string(k)]
	return kc, ok
}

// ModeFor は種別の実行場所。
func (p *Project) ModeFor(k core.JobKind) core.ExecMode {
	if kc, ok := p.Kinds[string(k)]; ok && kc.Mode != "" {
		return kc.Mode
	}
	if p.DefaultMode != "" {
		return p.DefaultMode
	}
	return core.ModeInPlace
}

// LoadProjects は ~/.devpool/config/projects/*.yaml を読む。
func LoadProjects(p paths.Paths) ([]Project, error) {
	entries, err := os.ReadDir(p.Projects)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Project
	for _, e := range entries {
		if e.IsDir() || !(strings.HasSuffix(e.Name(), ".yaml") || strings.HasSuffix(e.Name(), ".yml")) {
			continue
		}
		path := filepath.Join(p.Projects, e.Name())
		pr, err := LoadProjectFile(path)
		if err != nil {
			return nil, err
		}
		out = append(out, pr)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// LoadProjectFile は 1 つのプロジェクト設定を読む。
func LoadProjectFile(path string) (Project, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Project{}, err
	}
	pr, err := ParseProject(b)
	if err != nil {
		return Project{}, fmt.Errorf("%s: %w", path, err)
	}
	if pr.Name == "" {
		pr.Name = strings.TrimSuffix(strings.TrimSuffix(filepath.Base(path), ".yaml"), ".yml")
	}
	return pr, nil
}

// ParseProject はプロジェクト設定の YAML を読み、パスを展開して検証する。
func ParseProject(b []byte) (Project, error) {
	var pr Project
	if err := yamlite.Unmarshal(b, &pr); err != nil {
		return Project{}, err
	}
	if unknown, err := yamlite.UnknownKeys(b, &pr); err == nil && len(unknown) > 0 {
		pr.Warnings = append(pr.Warnings, "未知のキーを無視しました: "+strings.Join(unknown, ", "))
	}
	for i, d := range pr.Match.GitCommonDirs {
		pr.Match.GitCommonDirs[i] = filepath.Clean(ExpandHome(d))
	}
	pr.HeavyTaskLock.Dir = ExpandHome(pr.HeavyTaskLock.Dir)
	switch pr.ServerProfile {
	case "", "vite":
	default:
		return Project{}, errors.New("server_profile は vite / 空のいずれかです")
	}
	if n := pr.Tuning.UnitTestWorkers; n < 0 || n > 1<<20 {
		return Project{}, errors.New("tuning.unit_test_workers は 0 以上で指定してください")
	}
	for k := range pr.Kinds {
		if _, err := core.ParseKind(k); err != nil {
			return Project{}, fmt.Errorf("kinds: %w", err)
		}
	}
	return pr, nil
}

func ValidProjectName(name string) bool {
	return name != "" && name != "." && name != ".." && filepath.Base(name) == name && !strings.ContainsAny(name, "\x00\r\n")
}

// AddProject never overwrites an existing file, even on concurrent registration.
func AddProject(p paths.Paths, pr Project) error {
	if !ValidProjectName(pr.Name) {
		return fmt.Errorf("不正なプロジェクト名です")
	}
	if err := os.MkdirAll(p.Projects, 0o700); err != nil {
		return err
	}
	b, err := yamlite.Marshal(pr)
	if err != nil {
		return err
	}
	path := filepath.Join(p.Projects, pr.Name+".yaml")
	return writeConfig(path, append([]byte("# devpool のプロジェクト設定\n"), b...), false)
}
