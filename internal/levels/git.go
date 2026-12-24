package levels

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"
)

// DefaultBases は base を省略したときに順に試す比較対象。
var DefaultBases = []string{"origin/develop", "origin/main", "HEAD~1"}

// gitTimeout は 1 回の git コマンドの上限。
const gitTimeout = 30 * time.Second

// Changes は ChangedFiles の詳細。
type Changes struct {
	Files     []string `json:"files"`
	Base      string   `json:"base"`       // 実際に使った比較対象（見つからなければ空）
	MergeBase string   `json:"merge_base"` // HEAD と Base の merge-base（無ければ空）
	TopLevel  string   `json:"top_level"`  // リポジトリのルート
}

// ChangedFiles は root の Worktree で変更されたファイル（リポジトリルートからの相対パス）を返す。
//
// 次の和集合（重複なし・辞書順）:
//   - git diff --name-only <merge-base(HEAD, base)>（コミット済み + 作業ツリーの変更）
//   - git diff --name-only HEAD（未コミットの変更。ステージ済みを含む）
//   - git ls-files --others --exclude-standard（未追跡ファイル。.gitignore で除外されるものは含まない）
//
// base が空なら origin/develop → origin/main → HEAD~1 の順に、存在して HEAD との merge-base が求まるものを使う
// （shallow clone などで共通の祖先が無い候補は飛ばす）。どれも使えなければ未コミットの変更と未追跡ファイルだけを返す。
// base を明示した場合は、見つからない・merge-base が求まらないときにエラーを返す。"-" で始まる base はエラー。
// git は読み取り専用で使う: GIT_OPTIONAL_LOCKS=0 を設定し、呼び出し元の GIT_* 環境変数は引き継がない。
func ChangedFiles(root string, base string) ([]string, error) {
	c, err := ChangedFilesDetail(root, base)
	return c.Files, err
}

// ChangedFilesDetail は ChangedFiles に使った base などの情報も返す。
func ChangedFilesDetail(root string, base string) (Changes, error) {
	var c Changes
	if strings.HasPrefix(base, "-") {
		// git のオプションとして解釈されないようにする（base は利用者の入力）。
		return c, fmt.Errorf("base %q は ref ではない", base)
	}
	top, err := git(root, "rev-parse", "--show-toplevel")
	if err != nil {
		return c, fmt.Errorf("git rev-parse --show-toplevel: %w", err)
	}
	c.TopLevel = strings.TrimSpace(string(top))
	files := map[string]bool{}
	add := func(out []byte) {
		for _, f := range bytes.Split(out, []byte{0}) {
			if s := string(f); s != "" {
				files[s] = true
			}
		}
	}

	hasHead := refExists(c.TopLevel, "HEAD")
	if hasHead {
		explicit := base != ""
		candidates := DefaultBases
		if explicit {
			candidates = []string{base}
		}
		for _, b := range candidates {
			if !refExists(c.TopLevel, b) {
				continue
			}
			mb, err := git(c.TopLevel, "merge-base", "HEAD", b)
			if err != nil {
				if explicit {
					return c, fmt.Errorf("git merge-base HEAD %s: %w", b, err)
				}
				// 既定の候補で共通の祖先が無い（shallow clone や無関係な履歴）: 次の候補を試す。
				continue
			}
			c.Base, c.MergeBase = b, strings.TrimSpace(string(mb))
			break
		}
		if explicit && c.Base == "" {
			return c, fmt.Errorf("base %q が見つからない", base)
		}
		if c.Base != "" {
			out, err := git(c.TopLevel, "diff", "--name-only", "--no-renames", "-z", c.MergeBase, "--")
			if err != nil {
				return c, fmt.Errorf("git diff %s: %w", c.MergeBase, err)
			}
			add(out)
		}
		out, err := git(c.TopLevel, "diff", "--name-only", "--no-renames", "-z", "HEAD", "--")
		if err != nil {
			return c, fmt.Errorf("git diff HEAD: %w", err)
		}
		add(out)
	} else {
		// コミットが 1 つも無いリポジトリ: ステージ済みのファイルを変更とみなす。
		out, err := git(c.TopLevel, "ls-files", "-z", "--cached")
		if err != nil {
			return c, fmt.Errorf("git ls-files --cached: %w", err)
		}
		add(out)
	}
	out, err := git(c.TopLevel, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return c, fmt.Errorf("git ls-files --others: %w", err)
	}
	add(out)

	for f := range files {
		c.Files = append(c.Files, f)
	}
	sort.Strings(c.Files)
	return c, nil
}

func refExists(dir, ref string) bool {
	_, err := git(dir, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	return err == nil
}

// git は読み取り専用の git コマンドを実行する。
func git(dir string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gitTimeout)
	defer cancel()
	full := append([]string{"-C", dir, "-c", "core.quotepath=off"}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Env = gitEnv()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			msg = "timeout"
		}
		if msg != "" {
			return out, fmt.Errorf("%w: %s", err, msg)
		}
		return out, err
	}
	return out, nil
}

// gitEnv は GIT_* を除いた環境に GIT_OPTIONAL_LOCKS=0 を加える。
func gitEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GIT_") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
}
