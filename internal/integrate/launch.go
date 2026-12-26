package integrate

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// LaunchOptions はセッション単位の連携（セッション単位の起動）の設定。
type LaunchOptions struct {
	// DataDir は生成ファイルの置き場所。空なら Home/.devpool/share。
	DataDir string
	// SessionID は生成ファイル名に使う（空なら時刻）。
	SessionID string
	// Cwd はエージェントの作業ディレクトリ。~/.claude.json の projects[Cwd].mcpServers（local スコープ）を取り込むのに使う。
	Cwd string
	// IncludeProjectMCPJSON は <Cwd>/.mcp.json（project スコープ）のうち承認済みのサーバーも取り込む。
	IncludeProjectMCPJSON bool
	// ClaudeBin / CodexBin は起動する実行ファイル（既定 "claude" / "codex"）。
	ClaudeBin string
	CodexBin  string
	// CodexHome は Codex の設定ディレクトリ（既定 Home/.codex）。
	CodexHome string
	// ExtraArgs はエージェントにそのまま渡す追加の引数。
	ExtraArgs []string
	// Guide は追加するシステムプロンプト（空なら AgentGuide(GuideOptions{})）。
	Guide string
	// NoGuide はシステムプロンプト（Codex は developer_instructions）を追加しない。
	NoGuide bool
	// Now は時刻（テスト用）。
	Now func() time.Time
}

func (o LaunchOptions) dataDir(home string) string {
	if o.DataDir != "" {
		return o.DataDir
	}
	return filepath.Join(home, ".devpool", "share")
}

func (o LaunchOptions) session() string {
	if o.SessionID != "" {
		return sanitizeName(o.SessionID)
	}
	now := time.Now
	if o.Now != nil {
		now = o.Now
	}
	return now().UTC().Format("20060102T150405.000000000Z")
}

func (o LaunchOptions) guide() string {
	if o.Guide != "" {
		return o.Guide
	}
	return AgentGuide(GuideOptions{})
}

func sanitizeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// GuideOptions は AgentGuide の差し込み値。
type GuideOptions struct {
	// DevpoolCommand は案内に書く devpool のコマンド名（既定 "devpool"）。
	DevpoolCommand string
	// LevelCommand は検証レベルを確認するコマンド（既定 "<DevpoolCommand> recommend"。cmd/devpool のサブコマンド名に合わせる）。
	LevelCommand string
}

// AgentGuide はエージェントに渡す devpool の使い方（日本語、短く）。
func AgentGuide(o GuideOptions) string {
	dp := o.DevpoolCommand
	if dp == "" {
		dp = "devpool"
	}
	lv := o.LevelCommand
	if lv == "" {
		lv = dp + " recommend"
	}
	browser := "- ブラウザ確認は chrome-devtools MCP を使う（devpool 経由で 1 つのブラウザを共有する）。終わったらページを閉じる。"
	return strings.Join([]string{
		"# devpool（このマシンの資源管理）",
		"このマシンでは複数の AI エージェントが並行して動いています。重い処理は devpool を通して実行してください。",
		"- 型検査・テスト・lint・build・SQL テストなどの重いコマンドは `" + dp + " run -- pnpm <script>` で実行する。このセッションの pnpm は devpool のシムが自動的に devpool に回すことがある。",
		"- 受け付けたジョブには ID が付く。結果は `" + dp + " result <id> --wait` で待つ。同じコマンドを重ねて起動しない（新しい要求が古い要求を置き換える）。",
		"- 終了コード 75 は資源不足で実行できなかった（時間をおいて再実行する）、76 は新しい要求に置き換えられた、77 はブラウザなどの緊急停止。",
		"- lint・typecheck がメモリ不足で待機したら、待つ・省略・中止をユーザーに選んでもらう（`" + dp + " explain <id>`）。省略は承認を得てから `" + dp + " skip <id> --reason 理由 --approved` で行い、未実行の検査として報告する。",
		"- devpool の設定をこの環境に合わせるよう頼まれたら `" + dp + " tune --json` を読み、rules に従う。設定の変更は、実測の結果を示して承認を得てから行う。",
		"- 検証レベル（0: 静的確認 / 1: 単体テスト+型検査 / 2: API・DB 結合 / 3: 関連画面のヘッドレス確認 / 4: 複数画面の E2E と認証 / 5: 人間の目視）は `" + lv + "` で確認し、そのレベルまで検証する。自動で保証できない点は報告に明記する。",
		browser,
		"- 開発サーバーは PATH 上の `pnpm` または `node` から起動し、`" + dp + " servers` で管理状況を確認する。ポートの競合時は既存プロセスを止めず、別の Worktree に接続しない。利用後は元のコマンドを終了するか同じセッションで `" + dp + " release` を実行する。",
	}, "\n")
}

// ClaudeLaunch は `devpool agent claude` が起動する claude の引数と、生成すべきファイルを返す（ファイルは書かない）。
//
// 生成する MCP 設定は ~/.claude.json のトップレベルの mcpServers（user スコープ）と、Cwd に対応する
// projects[Cwd].mcpServers（local スコープ）を合わせたもの。chrome-devtools だけを
// {command: devpoolBin, args: ["mcp", "chrome-devtools", "--", <元の command>, <元の args...>]} に包み、他は変えない。
//
// --strict-mcp-config を付ける理由: 付けないと Claude Code は --mcp-config のサーバーと user / local / project の
// サーバーを合わせて起動するため、同じ名前の包まれていない chrome-devtools（user スコープ）も起動し得る
// （同名の場合にどちらが優先されるかは未検証）。strict にすると生成した設定だけを使う。
// その代わり、生成した設定に含めなかったサーバー（.mcp.json の未承認のもの、プラグインや claude.ai のコネクタ由来のもの）は
// このセッションでは使えない可能性がある（未検証）。
//
// 返す files は「パス → 内容」。呼び出し側がディレクトリ 0700・ファイル 0600 で書き、セッション終了後に消すこと
// （他のサーバーの env に認証情報が含まれ得るため）。
func ClaudeLaunch(home string, devpoolBin string, opts LaunchOptions) (argv []string, files map[string][]byte, err error) {
	if home == "" || !filepath.IsAbs(home) {
		return nil, nil, errors.New("integrate: home は絶対パスで指定する")
	}
	if devpoolBin == "" || !filepath.IsAbs(devpoolBin) {
		return nil, nil, errors.New("integrate: devpoolBin は絶対パスで指定する")
	}
	servers, err := claudeServers(home, opts)
	if err != nil {
		return nil, nil, err
	}
	if raw, ok := servers[MCPServerName]; ok {
		wrapped, err := wrapServerJSON(raw, devpoolBin)
		if err != nil {
			return nil, nil, err
		}
		servers[MCPServerName] = wrapped
	}
	content, err := encodeJSON(map[string]any{"mcpServers": servers}, "", "  ")
	if err != nil {
		return nil, nil, err
	}
	path := filepath.Join(opts.dataDir(home), "agents", "claude-mcp-"+opts.session()+".json")
	bin := opts.ClaudeBin
	if bin == "" {
		bin = "claude"
	}
	argv = []string{bin, "--mcp-config", path, "--strict-mcp-config"}
	if !opts.NoGuide {
		argv = append(argv, "--append-system-prompt", opts.guide())
	}
	argv = append(argv, opts.ExtraArgs...)
	return argv, map[string][]byte{path: append(content, '\n')}, nil
}

// claudeServers は user スコープと local スコープ（と、指定があれば project スコープ）の MCP サーバーを集める。
// 同名は local > project > user の順で優先する。
func claudeServers(home string, opts LaunchOptions) (map[string]json.RawMessage, error) {
	b, err := os.ReadFile(filepath.Join(home, ".claude.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]json.RawMessage{}, nil
	}
	if err != nil {
		return nil, err
	}
	var doc struct {
		MCPServers map[string]json.RawMessage `json:"mcpServers"`
		Projects   map[string]struct {
			MCPServers             map[string]json.RawMessage `json:"mcpServers"`
			EnabledMcpjsonServers  []string                   `json:"enabledMcpjsonServers"`
			DisabledMcpjsonServers []string                   `json:"disabledMcpjsonServers"`
			EnableAllProjectMcp    bool                       `json:"enableAllProjectMcpServers"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("~/.claude.json: %w", err)
	}
	out := map[string]json.RawMessage{}
	for k, v := range doc.MCPServers {
		out[k] = v
	}
	if opts.Cwd == "" {
		return out, nil
	}
	proj, ok := doc.Projects[opts.Cwd]
	if opts.IncludeProjectMCPJSON {
		if pb, err := os.ReadFile(filepath.Join(opts.Cwd, ".mcp.json")); err == nil {
			var pj struct {
				MCPServers map[string]json.RawMessage `json:"mcpServers"`
			}
			if json.Unmarshal(pb, &pj) == nil {
				for k, v := range pj.MCPServers {
					approved := ok && (proj.EnableAllProjectMcp || contains(proj.EnabledMcpjsonServers, k)) && !contains(proj.DisabledMcpjsonServers, k)
					if approved {
						out[k] = v
					}
				}
			}
		}
	}
	if ok {
		for k, v := range proj.MCPServers {
			out[k] = v
		}
	}
	return out, nil
}

// wrapServerJSON は 1 つのサーバー設定の command / args を包む（他のキーは残す）。既に包まれていればそのまま。
func wrapServerJSON(raw json.RawMessage, devpoolBin string) (json.RawMessage, error) {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("%s の設定が不正: %w", MCPServerName, err)
	}
	cmd, _ := m["command"].(string)
	if cmd == "" {
		return nil, fmt.Errorf("%s に command が無い（stdio 以外は包めない）", MCPServerName)
	}
	var args []string
	if a, ok := m["args"].([]any); ok {
		for _, x := range a {
			s, ok := x.(string)
			if !ok {
				return nil, fmt.Errorf("%s の args に文字列以外がある", MCPServerName)
			}
			args = append(args, s)
		}
	}
	if isWrapped(cmd, args) {
		return raw, nil
	}
	m["command"] = devpoolBin
	m["args"] = wrapArgs(cmd, args)
	b, err := encodeJSON(m, "", "")
	return json.RawMessage(b), err
}

// CodexLaunch は `devpool agent codex` が起動する codex の引数を返す（設定ファイルは変えない）。
//
// ~/.codex/config.toml の [mcp_servers.chrome-devtools] の command / args を読み、
// -c mcp_servers.chrome-devtools.command="<devpool>" と -c mcp_servers.chrome-devtools.args=[...] で上書きする。
// 値は TOML として正しく引用・エスケープする（argv で直接渡すのでシェルの引用は不要）。
// -c は該当キーだけを上書きし、同じテーブルの他のキー（enabled、ツールごとの承認設定）はそのまま残る（Codex の挙動。実行しての確認はしていない）。
//
// 指示の追加: Codex 0.178.0 の --help に指示用のフラグは無いが、設定キー developer_instructions がある
// （実行ファイル内の文字列で確認。実際の効果は未検証）。-c developer_instructions="..." で渡す。
// config.toml に既に developer_instructions があれば、その後ろに案内を足した値で上書きする。読めない形式なら指示は追加しない。
// なお Codex 0.178.0 の --help では -c は「Deprecated」と表示されるが、引き続き使える。
func CodexLaunch(home string, devpoolBin string, opts LaunchOptions) (argv []string, err error) {
	if home == "" || !filepath.IsAbs(home) {
		return nil, errors.New("integrate: home は絶対パスで指定する")
	}
	if devpoolBin == "" || !filepath.IsAbs(devpoolBin) {
		return nil, errors.New("integrate: devpoolBin は絶対パスで指定する")
	}
	codexHome := opts.CodexHome
	if codexHome == "" {
		codexHome = filepath.Join(home, ".codex")
	}
	bin := opts.CodexBin
	if bin == "" {
		bin = "codex"
	}
	argv = []string{bin}
	data, err := os.ReadFile(filepath.Join(codexHome, "config.toml"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	src := string(data)
	if err == nil {
		s, lerr := locateCodexServer(src)
		switch {
		case lerr == nil && !isWrapped(s.command, s.args):
			argv = append(argv,
				"-c", codexSection+".command="+tomlQuote(devpoolBin),
				"-c", codexSection+".args="+tomlStringArray(wrapArgs(s.command, s.args)))
		case lerr != nil && !errors.Is(lerr, errNotFound):
			return nil, fmt.Errorf("~/.codex/config.toml: %w", lerr)
		}
	}
	if !opts.NoGuide {
		guide := opts.guide()
		ok := true
		if kv, found, kerr := topLevelKV(src, "developer_instructions"); kerr != nil {
			ok = false
		} else if found {
			existing, derr := decodeTOMLString(src[kv.valStart:kv.valEnd])
			if derr != nil {
				ok = false // 複数行文字列などは読めないので上書きしない
			} else {
				guide = existing + "\n\n" + guide
			}
		}
		if ok {
			argv = append(argv, "-c", "developer_instructions="+tomlQuote(guide))
		}
	}
	argv = append(argv, opts.ExtraArgs...)
	return argv, nil
}
