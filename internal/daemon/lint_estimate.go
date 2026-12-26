package daemon

import (
	"context"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/store"
	"github.com/SuguruOoki/devpool/internal/worktree"
)

const (
	// maxLintFiles 以下のファイルを指定した lint だけを、小さい lint として予測する。
	// 全体の lint や大きなマージのコミットは、数倍のメモリを使うため含めない。
	// 上限は、小さいまま収まることを実測で確かめた範囲（1〜19 ファイル）に合わせている。
	maxLintFiles    = 19
	lintFilesPrefix = "lint-files-v1:"
	lintCommit      = "lint-commit-v1:"
)

var lintFile = regexp.MustCompile(`^(?:\./)?[a-zA-Z0-9_@$(\[][a-zA-Z0-9_@$()\[\]./+-]*\.[cm]?[jt]sx?$`)

// lintFileGroup は、少数のファイルだけを指定した oxlint を見分ける。
// 知らないオプション、ディレクトリ、glob が 1 つでもあれば空を返し、従来の予測を使う。
func lintFileGroup(args []string) string {
	if len(args) > 0 && args[0] == "exec" {
		args = args[1:]
	}
	if len(args) == 0 || args[0] != "oxlint" {
		return ""
	}
	mode, files := "plain", 0
	for i := 1; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--type-check":
			mode = "type-check"
		case a == "--fix" || a == "--fix-suggestions" || a == "--deny-warnings" || a == "--quiet":
		case a == "--tsconfig" && i+1 < len(args) && strings.TrimPrefix(args[i+1], "./") == "tsconfig.json":
			i++
		case lintFile.MatchString(a) && !strings.Contains(a, ".."):
			files++
		default:
			return ""
		}
	}
	if files < 1 || files > maxLintFiles {
		return ""
	}
	return lintFilesPrefix + mode + ":"
}

// recordedLintGroup は履歴の scope から種類を戻す。古い履歴は正規化した引数をそのまま持つ。
func recordedLintGroup(scope string) string {
	for _, g := range []string{lintFilesPrefix + "plain:", lintFilesPrefix + "type-check:", lintCommit} {
		if strings.HasPrefix(scope, g) {
			return g
		}
	}
	parts := strings.Fields(scope)
	for i, p := range parts {
		if len(p) > 1 && p[0] == '\'' && p[len(p)-1] == '\'' {
			parts[i] = p[1 : len(p)-1]
		}
	}
	return lintFileGroup(parts)
}

// plainCommit は、ステージ済みの変更だけをコミットする git commit か。
// -a やパスの指定は、コミット対象がステージの内容と変わるため含めない。
func plainCommit(argv []string) bool {
	if len(argv) < 2 || filepath.Base(argv[0]) != "git" || argv[1] != "commit" {
		return false
	}
	for i := 2; i < len(argv); i++ {
		switch a := argv[i]; {
		case a == "-m" || a == "-qm" || a == "-F" || a == "-qF" || a == "--message" || a == "--file":
			i++
		case a == "-q" || a == "--quiet" || a == "-s" || a == "--signoff" || a == "--no-edit" ||
			strings.HasPrefix(a, "--message=") || strings.HasPrefix(a, "--file="):
		default:
			return false
		}
	}
	return true
}

func lintGroup(rec store.JobRecord, argv []string) string {
	if rec.Kind != core.KindLint || rec.Mode != core.ModeInPlace || rec.Cold || rec.Project == "" || len(argv) < 2 ||
		!filepath.IsAbs(rec.Worktree) || filepath.IsAbs(relOrAbs(rec.Worktree, rec.Cwd)) {
		return ""
	}
	if plainCommit(argv) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		out, err := worktree.Output(ctx, rec.Worktree, "diff", "--cached", "--name-only", "-z")
		if err != nil || strings.Count(string(out), "\x00") > maxLintFiles {
			return ""
		}
		return lintCommit
	}
	if rec.Source != "shim" || rec.Command != "pnpm" {
		return ""
	}
	return lintFileGroup(argv[1:])
}

// lintEstimate は同じ種類の lint の実測から予測する。コミットは、フックが呼ぶファイル指定の lint も根拠にする。
func (d *Daemon) lintEstimate(rec store.JobRecord, group string) ([]store.UnitPeak, func(string) bool) {
	dir := strings.TrimPrefix(rec.Cwd, rec.Worktree)
	rows, err := d.store.RecentLintPeaks(rec.Project, dir, group == lintCommit)
	if err != nil {
		return nil, nil
	}
	return rows, func(scope string) bool {
		g := recordedLintGroup(scope)
		return g == group || group == lintCommit && g != ""
	}
}
