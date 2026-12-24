// Package integrate は AI エージェント（Claude Code / Codex）と devpool の統合を生成・適用・解除する。
//
// セッション単位の連携（グローバルな変更なし）:
//   - ClaudeLaunch / CodexLaunch: `devpool agent claude|codex` が起動するときの引数と生成ファイルを作る。
//
// グローバル連携（明示的に適用し、元に戻せる）:
//   - pnpm-shim:   ~/.local/bin/pnpm のシンボリックリンクを devpool のシムに向ける（元のリンク先を記録し、シムはそこに連結する）
//   - mcp-claude:  ~/.claude.json の mcpServers.chrome-devtools を devpool 経由で起動するように包む
//   - mcp-codex:   ~/.codex/config.toml の [mcp_servers.chrome-devtools] の command / args を包む
//   - claude-hook: ~/.claude/settings.json の hooks.PreToolUse に devpool のフックを追加する
//
// 書き込む関数はすべて Env.Home（ホームディレクトリの代わり）を受け取るため、テストは一時ディレクトリで行える。
// Plan は差分を示すだけで何も書かない。Apply は計画時のハッシュと照合し、変わっていれば適用しない（楽観的検査）。
// Apply は元のファイルを <file>.devpool-backup-<timestamp> に保存し、何を変えたかを <データディレクトリ>/integrations.json に記録する。
// Revert は、適用後にファイルが変わっていなければバックアップのバイト列をそのまま戻し、変わっていれば対象部分だけを逆に編集する。
package integrate

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ItemName はグローバル連携 の項目名。
type ItemName string

const (
	ItemPnpmShim   ItemName = "pnpm-shim"
	ItemNodeShim   ItemName = "node-shim"
	ItemMCPClaude  ItemName = "mcp-claude"
	ItemMCPCodex   ItemName = "mcp-codex"
	ItemClaudeHook ItemName = "claude-hook"
)

// Items はグローバル連携 の項目の一覧。
func Items() []ItemName {
	return []ItemName{ItemPnpmShim, ItemNodeShim, ItemMCPClaude, ItemMCPCodex, ItemClaudeHook}
}

// Env は統合の対象環境。
type Env struct {
	// Home はホームディレクトリ（~ の代わり）。テストでは一時ディレクトリを渡す。
	Home string
	// DataDir は integrations.json の置き場所。空なら Home/.devpool/share。
	DataDir string
	// DevpoolBin は devpool 実行ファイルの絶対パス。
	DevpoolBin string
	// ShimPath は pnpm-shim のリンク先（devpool の pnpm シム）。空なら DataDir/shims/pnpm。
	ShimPath string
	// Now は時刻（テスト用）。nil なら time.Now。
	Now func() time.Time
}

func (e Env) dataDir() string {
	if e.DataDir != "" {
		return e.DataDir
	}
	return filepath.Join(e.Home, ".devpool", "share")
}

func (e Env) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

func (e Env) shimPath() string {
	if e.ShimPath != "" {
		return e.ShimPath
	}
	return filepath.Join(e.dataDir(), "shims", "pnpm")
}

func (e Env) validate() error {
	if e.Home == "" || !filepath.IsAbs(e.Home) {
		return errors.New("integrate: Home は絶対パスで指定する")
	}
	if e.DevpoolBin == "" || !filepath.IsAbs(e.DevpoolBin) {
		return errors.New("integrate: DevpoolBin は絶対パスで指定する")
	}
	return nil
}

// display は Home を ~ に置き換えた表示用のパス。
func (e Env) display(p string) string {
	if e.Home == "" {
		return p
	}
	for _, h := range []string{e.Home, realTarget(e.Home)} {
		if rel, err := filepath.Rel(h, p); err == nil && !strings.HasPrefix(rel, "..") {
			return "~/" + filepath.ToSlash(rel)
		}
	}
	return p
}

// Plan は dry-run の結果。JSON にして保存し、別のプロセスで Apply に渡してよい。
type Plan struct {
	Item ItemName `json:"item"`
	File string   `json:"file"`
	// BeforeHash は計画時の対象のハッシュ。Apply はこれと現在の値を照合する。
	BeforeHash string `json:"before_hash"`
	// HashScope は BeforeHash の範囲: file（ファイル全体）/ fragment（~/.claude.json の chrome-devtools エントリだけ）/ link（シンボリックリンクの値）。
	HashScope string `json:"hash_scope"`
	// NoOp は既に適用済みで変更が無いこと。
	NoOp bool `json:"no_op"`
	// Diff は統一差分形式の変更内容（表示用。トークンらしき文字列はマスク済み）。
	Diff string `json:"diff"`
	// Commands は同じ変更を手作業で行う場合のコマンド（参考）。
	Commands []string `json:"commands,omitempty"`
	Notes    []string `json:"notes,omitempty"`
	// DevpoolBin / ShimPath は計画を作ったときの値。Apply は現在の Env と照合し、違えば適用しない
	// （計画を JSON で保存して別のプロセスで適用したとき、表示した差分と違う内容を書かないため）。
	DevpoolBin string `json:"devpool_bin,omitempty"`
	ShimPath   string `json:"shim_path,omitempty"`
}

// Text は人間向けの計画の表示。
func (p Plan) Text() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "[%s] %s\n", p.Item, p.File)
	if p.NoOp {
		sb.WriteString("既に適用済み（変更なし）\n")
	} else {
		sb.WriteString(p.Diff)
	}
	if len(p.Commands) > 0 {
		sb.WriteString("同等の手作業:\n")
		for _, c := range p.Commands {
			sb.WriteString("  " + c + "\n")
		}
	}
	for _, n := range p.Notes {
		sb.WriteString("注意: " + n + "\n")
	}
	return sb.String()
}

// Result は Apply / Revert の結果。
type Result struct {
	Item ItemName `json:"item"`
	File string   `json:"file"`
	// Action: applied / already-applied / restored-exact / inverse-edit / removed-created / nothing-to-revert / drift-not-reverted
	Action string   `json:"action"`
	Backup string   `json:"backup,omitempty"`
	Notes  []string `json:"notes,omitempty"`
}

// Status は項目の現在の状態。
type Status struct {
	Item     ItemName `json:"item"`
	File     string   `json:"file"`
	Exists   bool     `json:"exists"`
	Applied  bool     `json:"applied"`  // 現在の内容が devpool 適用後の状態か
	Recorded bool     `json:"recorded"` // integrations.json に適用の記録があるか
	Drift    string   `json:"drift,omitempty"`
	Detail   string   `json:"detail,omitempty"`
}

// PlanItem は項目の変更内容を計算する（何も書かない）。
func PlanItem(env Env, item ItemName) (Plan, error) {
	if err := env.validate(); err != nil {
		return Plan{}, err
	}
	if item == ItemPnpmShim {
		return planPnpmShim(env)
	}
	if item == ItemNodeShim {
		return planNodeShim(env)
	}
	ti, err := textItemFor(item)
	if err != nil {
		return Plan{}, err
	}
	path := realTarget(ti.path(env))
	data, _, exists, err := readFileState(path)
	if err != nil {
		return Plan{}, err
	}
	c, err := ti.compute(env, data, exists)
	if err != nil {
		return Plan{}, err
	}
	p := Plan{Item: item, File: path, BeforeHash: c.scopeHash, HashScope: c.scope, NoOp: c.already, Commands: c.commands, Notes: c.notes, DevpoolBin: env.DevpoolBin}
	if !c.already {
		p.Diff = unifiedDiff(env.display(path), data, c.newData, 3)
	}
	return p, nil
}

// ApplyItem は計画を適用する。計画の後に対象が変わっていれば ErrChangedSincePlan を返す。
func ApplyItem(env Env, plan Plan) (Result, error) {
	if err := env.validate(); err != nil {
		return Result{}, err
	}
	lock, err := lockIntegration(env.dataDir())
	if err != nil {
		return Result{}, err
	}
	defer lock.Close()
	if plan.Item == ItemPnpmShim {
		return applyPnpmShim(env, plan)
	}
	if plan.Item == ItemNodeShim {
		return applyNodeShim(env, plan)
	}
	ti, err := textItemFor(plan.Item)
	if err != nil {
		return Result{}, err
	}
	if plan.DevpoolBin != "" && plan.DevpoolBin != env.DevpoolBin {
		return Result{}, fmt.Errorf("%w: devpool の実行ファイルが計画と異なる（%s → %s）", ErrChangedSincePlan, plan.DevpoolBin, env.DevpoolBin)
	}
	path := realTarget(ti.path(env))
	if plan.File != "" && plan.File != path {
		return Result{}, fmt.Errorf("%w: 対象ファイルが計画と異なる（%s → %s）", ErrChangedSincePlan, plan.File, path)
	}
	res := Result{Item: plan.Item, File: path}
	for attempt := 0; attempt < 5; attempt++ {
		data, mode, exists, err := readFileState(path)
		if err != nil {
			return res, err
		}
		c, err := ti.compute(env, data, exists)
		if err != nil {
			return res, err
		}
		if c.already {
			res.Action = "already-applied"
			res.Notes = append(res.Notes, "既に適用済みのため何もしない")
			return res, nil
		}
		if c.scopeHash != plan.BeforeHash {
			return res, ErrChangedSincePlan
		}
		backup := ""
		if exists {
			if backup, err = writeBackup(path, data, env.now()); err != nil {
				return res, fmt.Errorf("バックアップに失敗: %w", err)
			}
		} else {
			mode = 0o600
		}
		var expect []byte
		if exists {
			expect = data
		} else if _, err := os.Lstat(path); err == nil {
			continue // 計画の後に作られた。読み直す。
		}
		if err := writeFileAtomic(path, c.newData, mode, expect); err != nil {
			if backup != "" {
				_ = os.Remove(backup)
			}
			if errors.Is(err, errConcurrent) {
				continue
			}
			return res, err
		}
		rec := &Record{
			Item: plan.Item, File: path, AppliedAt: env.now().UTC(), DevpoolBin: env.DevpoolBin, Backup: backup,
			Created: !exists, Mode: uint32(mode), AppliedSHA256: sha256Hex(c.newData), Fragments: c.fragments,
			CreatedKeys: c.createdKeys, HookCommand: c.hookCommand,
		}
		if exists {
			rec.OriginalSHA256 = sha256Hex(data)
		}
		if err := updateManifest(env.dataDir(), func(m *Manifest) { m.Items[plan.Item] = rec }); err != nil {
			return res, fmt.Errorf("適用したが記録に失敗（バックアップ: %s）: %w", backup, err)
		}
		res.Action, res.Backup = "applied", backup
		res.Notes = append(res.Notes, c.notes...)
		return res, nil
	}
	return res, fmt.Errorf("%s: %w（5 回再試行した）", path, errConcurrent)
}

// RevertItem は適用を元に戻す。
//
// 適用後にファイルが変わっていなければ（ハッシュが記録と一致）、バックアップのバイト列をそのまま戻す。
// 変わっていれば、devpool が変えた部分だけを逆に編集し、その旨を Result.Notes で報告する。
func RevertItem(env Env, item ItemName) (Result, error) {
	if err := env.validate(); err != nil {
		return Result{}, err
	}
	lock, err := lockIntegration(env.dataDir())
	if err != nil {
		return Result{}, err
	}
	defer lock.Close()
	m, err := LoadManifest(env.dataDir())
	if err != nil {
		return Result{}, err
	}
	rec := m.Items[item]
	if item == ItemPnpmShim {
		return revertPnpmShim(env, rec)
	}
	if item == ItemNodeShim {
		return revertNodeShim(env, rec)
	}
	ti, err := textItemFor(item)
	if err != nil {
		return Result{}, err
	}
	path := realTarget(ti.path(env))
	if rec != nil && rec.File != "" {
		path = rec.File
	}
	res := Result{Item: item, File: path}
	forget := func() error {
		if rec == nil {
			return nil
		}
		return updateManifest(env.dataDir(), func(m *Manifest) { delete(m.Items, item) })
	}
	for attempt := 0; attempt < 5; attempt++ {
		data, mode, exists, err := readFileState(path)
		if err != nil {
			return res, err
		}
		if !exists {
			if rec != nil && rec.Created {
				res.Action = "nothing-to-revert"
				res.Notes = append(res.Notes, "devpool が作成したファイルは既に無い")
				return res, forget()
			}
			return res, fmt.Errorf("%s が無い", path)
		}
		if rec != nil && rec.AppliedSHA256 == sha256Hex(data) {
			if rec.Created {
				cur, _ := os.ReadFile(path)
				if sha256Hex(cur) != rec.AppliedSHA256 {
					continue
				}
				if err := os.Remove(path); err != nil {
					return res, err
				}
				res.Action = "removed-created"
				res.Notes = append(res.Notes, "devpool が作成したファイルを削除した")
				return res, forget()
			}
			orig, err := os.ReadFile(rec.Backup)
			if err == nil && sha256Hex(orig) == rec.OriginalSHA256 {
				if err := writeFileAtomic(path, orig, mode, data); err != nil {
					if errors.Is(err, errConcurrent) {
						continue
					}
					return res, err
				}
				res.Action, res.Backup = "restored-exact", rec.Backup
				res.Notes = append(res.Notes, "適用前のバイト列をそのまま戻した（バックアップは残している）")
				return res, forget()
			}
			res.Notes = append(res.Notes, "バックアップが無いか内容が記録と一致しないため、対象部分だけを戻す")
		}
		newData, note, changed, err := ti.inverse(env, data, rec)
		if err != nil {
			return res, err
		}
		if !changed {
			res.Action = "nothing-to-revert"
			res.Notes = append(res.Notes, note)
			return res, forget()
		}
		if err := writeFileAtomic(path, newData, mode, data); err != nil {
			if errors.Is(err, errConcurrent) {
				continue
			}
			return res, err
		}
		res.Action = "inverse-edit"
		if rec == nil {
			res.Notes = append(res.Notes, "integrations.json に記録が無いため、現在の内容から devpool の変更を外した")
		} else {
			res.Notes = append(res.Notes, "適用後にファイルが変更されていたため、devpool が変えた部分だけを逆に編集した（他の変更は残る）")
			res.Backup = rec.Backup
		}
		res.Notes = append(res.Notes, note)
		return res, forget()
	}
	return res, fmt.Errorf("%s: %w（5 回再試行した）", path, errConcurrent)
}

// StatusOf は項目の現在の状態を返す。
func StatusOf(env Env, item ItemName) (Status, error) {
	if err := env.validate(); err != nil {
		return Status{}, err
	}
	m, err := LoadManifest(env.dataDir())
	if err != nil {
		return Status{}, err
	}
	rec := m.Items[item]
	if item == ItemPnpmShim {
		return statusPnpmShim(env, rec)
	}
	if item == ItemNodeShim {
		return statusNodeShim(env, rec)
	}
	ti, err := textItemFor(item)
	if err != nil {
		return Status{}, err
	}
	path := realTarget(ti.path(env))
	st := Status{Item: item, File: path, Recorded: rec != nil}
	data, _, exists, err := readFileState(path)
	if err != nil {
		return st, err
	}
	st.Exists = exists
	c, err := ti.compute(env, data, exists)
	if err != nil {
		st.Detail = err.Error()
		if rec != nil {
			st.Drift = "記録はあるが現在のファイルを解釈できない"
		}
		return st, nil
	}
	st.Applied = c.already
	switch {
	case rec != nil && !c.already:
		st.Drift = "記録では適用済みだが、現在のファイルには適用されていない（外部で戻された・上書きされた可能性）"
	case rec == nil && c.already:
		st.Drift = "適用されているが integrations.json に記録が無い"
	case rec != nil && sha256Hex(data) != rec.AppliedSHA256:
		st.Drift = "適用後にファイルの他の部分が変更されている（Revert は devpool が変えた部分だけを戻す）"
	}
	return st, nil
}

// computed は textItem.compute の結果。
type computed struct {
	newData     []byte
	scopeHash   string
	scope       string
	already     bool
	fragments   map[string]Fragment
	createdKeys []string
	hookCommand string
	notes       []string
	commands    []string
}

// textItem はテキストファイルを編集する統合。
type textItem interface {
	path(env Env) string
	// compute は現在の内容から適用後の内容を計算する。適用済みなら already=true。
	compute(env Env, data []byte, exists bool) (computed, error)
	// inverse は devpool の変更だけを外した内容を返す。外すものが無ければ changed=false。
	inverse(env Env, data []byte, rec *Record) (newData []byte, note string, changed bool, err error)
}

func textItemFor(item ItemName) (textItem, error) {
	switch item {
	case ItemMCPClaude:
		return claudeMCPItem{}, nil
	case ItemMCPCodex:
		return codexMCPItem{}, nil
	case ItemClaudeHook:
		return claudeHookItem{}, nil
	}
	return nil, fmt.Errorf("integrate: 未知の項目 %q", item)
}

// ---- pnpm-shim ----

func pnpmLinkPath(env Env) string { return filepath.Join(env.Home, ".local", "bin", "pnpm") }

// pnpmLinkState は ~/.local/bin/pnpm の状態。hash は "link:<target>" か "absent"。
func pnpmLinkState(env Env) (target string, exists bool, hash string, err error) {
	path := pnpmLinkPath(env)
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, "absent", nil
	}
	if err != nil {
		return "", false, "", err
	}
	if fi.Mode()&fs.ModeSymlink == 0 {
		return "", true, "", fmt.Errorf("%s はシンボリックリンクではない（通常ファイルの置き換えは未対応。手作業で移動してから実行する）", path)
	}
	target, err = os.Readlink(path)
	if err != nil {
		return "", true, "", err
	}
	return target, true, "link:" + target, nil
}

func absLinkTarget(link, target string) string {
	if filepath.IsAbs(target) {
		return target
	}
	return filepath.Clean(filepath.Join(filepath.Dir(link), target))
}

func pnpmApplied(env Env, target string) bool {
	if target == "" {
		return false
	}
	shim := env.shimPath()
	abs := absLinkTarget(pnpmLinkPath(env), target)
	if abs == shim {
		return true
	}
	a, err1 := os.Stat(abs)
	b, err2 := os.Stat(shim)
	return err1 == nil && err2 == nil && os.SameFile(a, b)
}

func planPnpmShim(env Env) (Plan, error) {
	path := pnpmLinkPath(env)
	target, exists, hash, err := pnpmLinkState(env)
	if err != nil {
		return Plan{}, err
	}
	p := Plan{Item: ItemPnpmShim, File: path, BeforeHash: hash, HashScope: "link", ShimPath: env.shimPath()}
	if pnpmApplied(env, target) {
		p.NoOp = true
		return p, nil
	}
	shim := env.shimPath()
	if fi, err := os.Stat(shim); err != nil || fi.IsDir() || fi.Mode()&0o111 == 0 {
		return p, fmt.Errorf("シム %s が無いか実行できない（先にシムを用意する。用意せずに置き換えると pnpm が使えなくなる）", shim)
	}
	name := env.display(path)
	var sb strings.Builder
	fmt.Fprintf(&sb, "--- %s (symlink)\n+++ %s (symlink, devpool)\n", name, name)
	if exists {
		fmt.Fprintf(&sb, "-%s -> %s\n", name, target)
	} else {
		fmt.Fprintf(&sb, "-（無し）\n")
	}
	fmt.Fprintf(&sb, "+%s -> %s\n", name, shim)
	p.Diff = sb.String()
	p.Commands = []string{fmt.Sprintf("ln -sfn %s %s", shellQuote(shim), shellQuote(path))}
	if exists {
		p.Notes = append(p.Notes, "元のリンク先 "+target+" を integrations.json に記録し、シムは本物の pnpm としてそこに連結する（依存同期ラッパーを飛ばさない）")
	} else {
		p.Notes = append(p.Notes, path+" は無いので新規に作る。シムは PATH から本物の pnpm を探す")
	}
	return p, nil
}

func applyPnpmShim(env Env, plan Plan) (Result, error) {
	path := pnpmLinkPath(env)
	res := Result{Item: ItemPnpmShim, File: path}
	target, exists, hash, err := pnpmLinkState(env)
	if err != nil {
		return res, err
	}
	if pnpmApplied(env, target) {
		res.Action = "already-applied"
		return res, nil
	}
	if hash != plan.BeforeHash {
		return res, ErrChangedSincePlan
	}
	shim := env.shimPath()
	if plan.ShimPath != "" && plan.ShimPath != shim {
		return res, fmt.Errorf("%w: シムの場所が計画と異なる（%s → %s）", ErrChangedSincePlan, plan.ShimPath, shim)
	}
	if fi, err := os.Stat(shim); err != nil || fi.IsDir() || fi.Mode()&0o111 == 0 {
		return res, fmt.Errorf("シム %s が無いか実行できない", shim)
	}
	backup := ""
	if exists {
		backup = backupPath(path, env.now())
		if err := os.Symlink(target, backup); err != nil {
			return res, fmt.Errorf("バックアップに失敗: %w", err)
		}
	}
	if err := replaceSymlink(path, shim); err != nil {
		if backup != "" {
			_ = os.Remove(backup)
		}
		return res, err
	}
	rec := &Record{Item: ItemPnpmShim, File: path, AppliedAt: env.now().UTC(), DevpoolBin: env.DevpoolBin, Backup: backup,
		Created: !exists, LinkOriginal: target, LinkApplied: shim}
	if exists {
		rec.RealPnpm = absLinkTarget(path, target)
	}
	if err := updateManifest(env.dataDir(), func(m *Manifest) { m.Items[ItemPnpmShim] = rec }); err != nil {
		return res, fmt.Errorf("適用したが記録に失敗（元のリンク先: %s）: %w", target, err)
	}
	res.Action, res.Backup = "applied", backup
	if rec.RealPnpm != "" {
		res.Notes = append(res.Notes, "シムが連結する本物の pnpm: "+rec.RealPnpm)
	}
	return res, nil
}

// replaceSymlink は一時的なリンクを作って rename で置き換える（途中で pnpm が無い瞬間を作らない）。
func replaceSymlink(path, target string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	for i := 0; i < 10; i++ {
		tmp := fmt.Sprintf("%s.devpool-tmp-%d-%d", path, os.Getpid(), i)
		if err := os.Symlink(target, tmp); err != nil {
			if errors.Is(err, fs.ErrExist) {
				continue
			}
			return err
		}
		if err := os.Rename(tmp, path); err != nil {
			_ = os.Remove(tmp)
			return err
		}
		return nil
	}
	return errors.New("一時リンクを作れない")
}

func revertPnpmShim(env Env, rec *Record) (Result, error) {
	path := pnpmLinkPath(env)
	res := Result{Item: ItemPnpmShim, File: path}
	target, exists, _, err := pnpmLinkState(env)
	if err != nil {
		return res, err
	}
	if rec == nil {
		if pnpmApplied(env, target) {
			return res, errors.New("シムに向いているが integrations.json に元のリンク先の記録が無いため戻せない（手作業で ln -sfn <元のリンク先> " + path + "）")
		}
		res.Action = "nothing-to-revert"
		return res, nil
	}
	forget := func() error {
		return updateManifest(env.dataDir(), func(m *Manifest) { delete(m.Items, ItemPnpmShim) })
	}
	if !exists {
		res.Action = "nothing-to-revert"
		res.Notes = append(res.Notes, path+" が無い（外部で削除された）。記録だけ消す")
		return res, forget()
	}
	if target != rec.LinkApplied && !pnpmApplied(env, target) {
		res.Action = "drift-not-reverted"
		res.Notes = append(res.Notes, fmt.Sprintf("%s は devpool の適用後に %s へ変更されているため触らない（元のリンク先: %s。記録は残す）", path, target, rec.LinkOriginal))
		return res, nil
	}
	if rec.Created {
		if err := os.Remove(path); err != nil {
			return res, err
		}
		res.Action = "removed-created"
		return res, forget()
	}
	if err := replaceSymlink(path, rec.LinkOriginal); err != nil {
		return res, err
	}
	res.Action, res.Backup = "restored-exact", rec.Backup
	res.Notes = append(res.Notes, "リンク先を元の値 "+rec.LinkOriginal+" に戻した")
	return res, forget()
}

func statusPnpmShim(env Env, rec *Record) (Status, error) {
	path := pnpmLinkPath(env)
	st := Status{Item: ItemPnpmShim, File: path, Recorded: rec != nil}
	target, exists, _, err := pnpmLinkState(env)
	st.Exists = exists
	if err != nil {
		st.Detail = err.Error()
		return st, nil
	}
	st.Applied = pnpmApplied(env, target)
	st.Detail = "-> " + target
	switch {
	case rec != nil && !st.Applied:
		st.Drift = "記録では適用済みだが、リンクはシムを指していない"
	case rec == nil && st.Applied:
		st.Drift = "シムを指しているが integrations.json に元のリンク先の記録が無い"
	}
	return st, nil
}

// shellQuote は表示用のシェル引用。
func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("@%+=:,./_-", r)) {
			return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
		}
	}
	return s
}
