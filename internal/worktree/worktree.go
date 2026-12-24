// Package worktree は git の Worktree を読み取り専用で調べる。
//
// ここで起動する git は、継承した GIT_* 環境変数をすべて取り除き、
// GIT_OPTIONAL_LOCKS=0 を付けて実行する。index の更新や fsmonitor の起動など、
// 依頼元の Worktree や .git ディレクトリへの書き込みを起こさないためである。
package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/SuguruOoki/devpool/internal/config"
)

// Info は Worktree の情報。
type Info struct {
	Root             string `json:"root"`       // git rev-parse --show-toplevel（絶対パス）
	CommonDir        string `json:"common_dir"` // git rev-parse --git-common-dir（絶対パス）
	GitDir           string `json:"git_dir"`    // git rev-parse --git-dir（絶対パス）
	Head             string `json:"head"`       // HEAD のコミット。未作成のブランチ（unborn）なら空
	Branch           string `json:"branch"`     // 現在のブランチ名。detached HEAD なら空
	Remote           string `json:"remote"`     // remote.origin.url（userinfo は取り除く）
	Name             string `json:"name"`       // Root のベース名
	IsLinkedWorktree bool   `json:"is_linked_worktree"`
}

// gitTimeout は 1 回の git 呼び出しの上限。
const gitTimeout = 30 * time.Second

// readOnlyConfig は git に常に渡す設定。fsmonitor デーモンの起動（.git への書き込み）を防ぐ。
var readOnlyConfig = []string{"--no-optional-locks", "-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null", "-c", "protocol.allow=never", "-c", "maintenance.auto=false"}

// CleanEnv は env から GIT_ で始まる変数をすべて取り除き、GIT_OPTIONAL_LOCKS=0 を足す。
// 依頼元のエージェントが設定した GIT_DIR や GIT_INDEX_FILE などで別の場所を読まないようにする。
func CleanEnv(env []string) []string {
	out := make([]string, 0, len(env)+2)
	for _, kv := range env {
		if strings.HasPrefix(kv, "GIT_") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0")
}

// Command は dir で読み取り専用の git を実行する exec.Cmd を返す。
func Command(ctx context.Context, dir string, args ...string) *exec.Cmd {
	full := append([]string{"-C", dir}, readOnlyConfig...)
	full = append(full, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Env = CleanEnv(os.Environ())
	cmd.Env = append(cmd.Env, "GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=", "GIT_NO_REPLACE_OBJECTS=1")
	cmd.Stdin = nil
	return cmd
}

// GitError は git が失敗したときのエラー。
type GitError struct {
	Args     []string
	ExitCode int
	Stderr   string
}

func (e *GitError) Error() string {
	return fmt.Sprintf("git %s: exit %d: %s", strings.Join(e.Args, " "), e.ExitCode, strings.TrimSpace(e.Stderr))
}

// Output は git を実行して標準出力を返す。終了コードが 0 以外なら *GitError を返す。
func Output(ctx context.Context, dir string, args ...string) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	cmd := Command(ctx, dir, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return stdout.Bytes(), &GitError{Args: args, ExitCode: ee.ExitCode(), Stderr: stderr.String()}
		}
		return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return stdout.Bytes(), nil
}

// exitCode は *GitError の終了コードを返す（それ以外は -1）。
func exitCode(err error) int {
	var ge *GitError
	if errors.As(err, &ge) {
		return ge.ExitCode
	}
	return -1
}

// Detect は dir を含む Worktree を調べる。dir が git の管理下でなければエラー。
func Detect(dir string) (Info, error) {
	return DetectContext(context.Background(), dir)
}

// detectPaths は Git が返すパスだけを読み取る。HEAD や設定をキャッシュしない。
func detectPaths(ctx context.Context, dir string) (Info, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return Info{}, err
	}
	out, err := Output(ctx, abs, "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-common-dir", "--git-dir")
	if err != nil {
		return Info{}, fmt.Errorf("worktree: %s is not inside a git worktree: %w", abs, err)
	}
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if len(lines) != 3 || lines[0] == "" {
		return Info{}, fmt.Errorf("worktree: unexpected rev-parse output for %s (bare repository?)", abs)
	}
	info := Info{
		Root:      filepath.Clean(lines[0]),
		CommonDir: filepath.Clean(lines[1]),
		GitDir:    filepath.Clean(lines[2]),
	}
	info.Name = filepath.Base(info.Root)
	info.IsLinkedWorktree = !samePath(info.CommonDir, info.GitDir)
	return info, nil
}

// Route はシムの振り分けに必要なパスとプロジェクトだけを調べる。
// 作業場所が登録済みなら git 1 回で済む。Head・Branch は常に空で、
// Remote もパスで特定できない場合だけ読む。版の確認には Detect を使う。
func Route(dir string, projects []config.Project) (Info, *config.Project, error) {
	ctx := context.Background()
	info, err := detectPaths(ctx, dir)
	if err != nil {
		return Info{}, nil, err
	}
	if project, ok := MatchProject(info, projects); ok {
		return info, project, nil
	}
	info.Remote, err = origin(ctx, info.Root)
	if err != nil {
		return Info{}, nil, err
	}
	project, _ := MatchProject(info, projects)
	return info, project, nil
}

// DetectContext は Detect の context 付き版。
func DetectContext(ctx context.Context, dir string) (Info, error) {
	info, err := detectPaths(ctx, dir)
	if err != nil {
		return Info{}, err
	}

	// HEAD は未作成（unborn）でもよい。その場合 rev-parse --verify -q は終了コード 1 を返す。
	if out, err := Output(ctx, info.Root, "rev-parse", "--verify", "-q", "HEAD^{commit}"); err == nil {
		info.Head = strings.TrimSpace(string(out))
	} else if exitCode(err) != 1 {
		return Info{}, err
	}
	// detached HEAD では symbolic-ref -q が終了コード 1 を返す。
	if out, err := Output(ctx, info.Root, "symbolic-ref", "--short", "-q", "HEAD"); err == nil {
		info.Branch = strings.TrimSpace(string(out))
	} else if exitCode(err) != 1 {
		return Info{}, err
	}
	info.Remote, err = origin(ctx, info.Root)
	if err != nil {
		return Info{}, err
	}
	return info, nil
}

func origin(ctx context.Context, root string) (string, error) {
	out, err := Output(ctx, root, "config", "--get", "remote.origin.url")
	if exitCode(err) == 1 { // origin 未設定
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return StripCredentials(strings.TrimSpace(string(out))), nil
}

// StripCredentials は URL 形式のリモートから userinfo（ユーザー名・トークン）を取り除く。
// scp 形式（git@github.com:org/repo.git）はそのまま返す。
func StripCredentials(remote string) string {
	if !strings.Contains(remote, "://") {
		return remote
	}
	u, err := url.Parse(remote)
	if err != nil || u.User == nil {
		return remote
	}
	u.User = nil
	return u.String()
}

// samePath はシンボリックリンクを解決した上で同じパスか。
func samePath(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if a == b {
		return true
	}
	ra, err1 := filepath.EvalSymlinks(a)
	rb, err2 := filepath.EvalSymlinks(b)
	return err1 == nil && err2 == nil && ra == rb
}

// MatchProject は Worktree が属するプロジェクトを探す。
// まず Match.GitCommonDirs（シンボリックリンク解決後のパスの完全一致）で探し、
// 見つからなければ Match.RemotePatterns（remote URL の部分一致）で探す。
func MatchProject(info Info, projects []config.Project) (*config.Project, bool) {
	if info.CommonDir != "" {
		for i := range projects {
			for _, d := range projects[i].Match.GitCommonDirs {
				if d == "" {
					continue
				}
				if samePath(config.ExpandHome(d), info.CommonDir) {
					return &projects[i], true
				}
			}
		}
	}
	if info.Remote != "" {
		for i := range projects {
			for _, p := range projects[i].Match.RemotePatterns {
				if p != "" && strings.Contains(info.Remote, p) {
					return &projects[i], true
				}
			}
		}
	}
	return nil, false
}
