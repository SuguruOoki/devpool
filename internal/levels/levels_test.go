package levels

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/SuguruOoki/devpool/internal/config"
)

func TestMatch(t *testing.T) {
	cases := []struct {
		pat, name string
		want      bool
	}{
		{"*.md", "README.md", true},
		{"*.md", "docs/a/b.md", true},
		{"*.md", "a.mdx", false},
		{"docs/**", "docs/a/b.png", true},
		{"docs/**", "lib/docs/a.md", false},
		{"**/docs/**", "lib/docs/a.md", true},
		{"**/prisma/**", "lib/prisma/schema/user.prisma", true},
		{"lib/src/**/*.ts", "lib/src/a/b/c.ts", true},
		{"lib/src/**/*.ts", "lib/src/c.ts", true},
		{"lib/src/**/*.ts", "lib/test/c.ts", false},
		{"*.{png,svg}", "a/b/logo.svg", true},
		{"*.{png,svg}", "a/b/logo.jpg", false},
		{"/README.md", "README.md", true},
		{"src/?.ts", "src/a.ts", true},
		{"src/[ab].ts", "src/c.ts", false},
		{"**", "anything/at/all", true},
		{"a/**/b", "a/b", true},
		{"a/**/b", "a/x/y/b", true},
	}
	for _, tc := range cases {
		if got := Match(tc.pat, tc.name); got != tc.want {
			t.Errorf("Match(%q, %q) = %v, want %v", tc.pat, tc.name, got, tc.want)
		}
	}
}

func TestRecommendDefaults(t *testing.T) {
	cases := []struct {
		name  string
		files []string
		level int
	}{
		{"文書のみ", []string{"README.md", "docs/design/a.md", "lib/docs/notes.txt"}, 0},
		{"BE src の ts", []string{"lib/src/usecase/catalog.ts"}, 1},
		{"BE のテスト", []string{"lib/src/usecase/catalog.test.ts", "README.md"}, 1},
		{"package.json", []string{"lib/package.json"}, 1},
		{"prisma schema", []string{"lib/prisma/schema/product.prisma"}, 2},
		{"migration sql", []string{"lib/prisma/migrations/20240101_x/migration.sql"}, 2},
		{"repository", []string{"lib/src/infra/EmployeeRepository.ts"}, 2},
		{"sql ファイル", []string{"lib/sql/report.sql"}, 2},
		{"FE component", []string{"apps/app/src/components/Button.tsx"}, 3},
		{"FE page", []string{"apps/app/src/pages/products/index.tsx"}, 3},
		{"FE routing", []string{"apps/app/src/router/routes.ts"}, 4},
		{"FE auth hook", []string{"apps/app/src/features/account/useAuth.ts"}, 4},
		{"session", []string{"lib/src/presentation/SessionMiddleware.ts"}, 4},
		{"login page", []string{"apps/app/src/pages/login/index.tsx"}, 4},
		{"css", []string{"apps/app/src/styles/global.css"}, 5},
		{"scss module", []string{"apps/app/src/components/Button.module.scss"}, 5},
		{"design token", []string{"packages/ui/design-tokens/color.json"}, 5},
		{"画像", []string{"apps/app/public/logo.png"}, 5},
		{"docs 内の画像は最高レベル", []string{"docs/screen.png"}, 5},
		{"混在は最大", []string{"README.md", "lib/src/a.ts", "lib/prisma/schema/a.prisma", "apps/app/src/components/A.tsx"}, 3},
		{"未分類", []string{"Makefile"}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := Recommend(tc.files, nil, true)
			if rec.Level != tc.level {
				t.Fatalf("Level = %d, want %d; reasons=%v", rec.Level, tc.level, rec.Reasons)
			}
			if len(rec.Reasons) != len(tc.files) {
				t.Errorf("Reasons はファイルごと: %v", rec.Reasons)
			}
			if len(rec.Unverified) == 0 {
				t.Errorf("Unverified は空にしない")
			}
			if len(rec.Suggestions) == 0 {
				t.Errorf("Suggestions が空")
			}
		})
	}
}

func contains(xs []string, sub string) bool {
	for _, x := range xs {
		if strings.Contains(x, sub) {
			return true
		}
	}
	return false
}

func TestRecommendUnverifiedStatements(t *testing.T) {
	rec := Recommend([]string{"apps/app/src/components/A.tsx"}, nil, true)
	if !contains(rec.Unverified, "画面の視覚的な差分は Level 5 の人間確認が必要") {
		t.Errorf("Level 3 で視覚差分の注意が無い: %v", rec.Unverified)
	}
	if !contains(rec.Unverified, "Level 4") {
		t.Errorf("Level 3 で E2E 未実施の注意が無い: %v", rec.Unverified)
	}
	if !contains(rec.Suggestions, "devpool browser check") || !contains(rec.Suggestions, "pnpm typecheck") {
		t.Errorf("Suggestions は累積: %v", rec.Suggestions)
	}
	rec = Recommend([]string{"Makefile"}, nil, true)
	if !contains(rec.Unverified, "規則に一致しないファイル") || !contains(rec.Unverified, "Makefile") {
		t.Errorf("未分類の明示が無い: %v", rec.Unverified)
	}
	rec = Recommend(nil, nil, true)
	if rec.Level != 0 || !contains(rec.Unverified, "変更ファイルが検出されなかった") {
		t.Errorf("空の変更: %+v", rec)
	}
	rec = Recommend([]string{"a.css"}, nil, true)
	if !contains(rec.Unverified, "自動では完了しない") {
		t.Errorf("Level 5 の注意が無い: %v", rec.Unverified)
	}
	rec = Recommend([]string{"lib/src/a.ts"}, nil, true)
	if !contains(rec.Unverified, "Level 2") {
		t.Errorf("Level 1 で結合未確認の注意が無い: %v", rec.Unverified)
	}
}

func TestRecommendProjectRules(t *testing.T) {
	rules := []config.LevelRule{
		{Pattern: "apps/app/src/components/**", Level: 2, Reason: "Storybook の視覚回帰が CI にある"},
		{Pattern: "lib/src/catalog/**", Level: 4, Reason: "商品一覧は E2E 必須"},
	}
	rec := Recommend([]string{"apps/app/src/components/A.tsx", "lib/src/other/x.ts"}, rules, true)
	if rec.Level != 2 {
		t.Fatalf("プロジェクト規則がファイル単位で既定規則より優先されるべき: %d %v", rec.Level, rec.Reasons)
	}
	if rec.Files[0].Source != SourceProject || rec.Files[1].Source != SourceDefault {
		t.Fatalf("Source: %+v", rec.Files)
	}
	rec = Recommend([]string{"lib/src/catalog/calc.ts"}, rules, true)
	if rec.Level != 4 || !contains(rec.Reasons, "プロジェクト規則 lib/src/catalog/**") {
		t.Fatalf("got %d %v", rec.Level, rec.Reasons)
	}
	// 既定規則を使わない: 一致しないファイルは Level 1。
	rec = Recommend([]string{"README.md"}, nil, false)
	if rec.Level != UnmatchedLevel || rec.Files[0].Source != SourceNone {
		t.Fatalf("got %+v", rec)
	}
	// 範囲外のレベルは丸める。
	rec = Recommend([]string{"x.md"}, []config.LevelRule{{Pattern: "*.md", Level: 9}}, false)
	if rec.Level != MaxLevel {
		t.Fatalf("clamp: %d", rec.Level)
	}
	rec = RecommendWith([]string{"x.md"}, Options{Defaults: true, Required: []string{"pnpm lint:check（PR 前の必須確認）"}})
	if !reflect.DeepEqual(rec.Required, []string{"pnpm lint:check（PR 前の必須確認）"}) {
		t.Fatalf("Required: %v", rec.Required)
	}
}

func TestApplyNeverLowersUserLevel(t *testing.T) {
	low := Recommend([]string{"lib/src/a.ts"}, nil, true)
	got := Apply(low, 3)
	if got.Level != 3 || got.UserLevel != 3 || !contains(got.Suggestions, "devpool browser check") {
		t.Fatalf("ユーザー指定で上げる: %+v", got)
	}
	if low.Level != 1 {
		t.Fatalf("元の推奨を書き換えた: %d", low.Level)
	}
	high := Recommend([]string{"apps/app/src/router/a.ts"}, nil, true)
	got = Apply(high, 2)
	if got.Level != 4 || !contains(got.Reasons, "高い方を採る") {
		t.Fatalf("推奨の方が高い場合は推奨: %+v", got)
	}
	if got = Apply(high, -1); got.Level != 4 || got.UserLevel != -1 {
		t.Fatalf("未指定: %+v", got)
	}
	if got = Apply(low, 42); got.Level != MaxLevel {
		t.Fatalf("clamp: %d", got.Level)
	}
	if got = Apply(low, 1); got.Level != 1 || !contains(got.Reasons, "推奨と同じ") {
		t.Fatalf("同じ: %+v", got)
	}
}

// ---- ChangedFiles（一時リポジトリ） ----

type repo struct {
	t   *testing.T
	dir string
	env []string
}

// newRepo は利用者の git 設定を読まない一時リポジトリを作る。
func newRepo(t *testing.T) *repo {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git が無い")
	}
	home := t.TempDir()
	// ChangedFiles が利用者の ~/.gitconfig を読まないよう HOME を差し替える。
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	dir := t.TempDir()
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			env = append(env, kv)
		}
	}
	env = append(env, "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
	r := &repo{t: t, dir: dir, env: env}
	r.git("init", "-q", "-b", "main")
	r.git("config", "commit.gpgsign", "false")
	return r
}

func (r *repo) git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", append([]string{"-C", r.dir}, args...)...)
	cmd.Env = r.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func (r *repo) write(rel, content string) {
	r.t.Helper()
	p := filepath.Join(r.dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func TestChangedFiles(t *testing.T) {
	r := newRepo(t)
	r.write("README.md", "a\n")
	r.write("src/a.ts", "export const a = 1\n")
	r.write("src/old.ts", "export const o = 1\n")
	r.write(".gitignore", "*.log\n")
	r.git("add", "-A")
	r.git("commit", "-q", "-m", "A")
	r.git("update-ref", "refs/remotes/origin/main", "HEAD")
	r.git("checkout", "-q", "-b", "feature")
	r.write("src/a.ts", "export const a = 2\n")
	r.write("src/b.tsx", "export const B = () => null\n")
	r.git("mv", "src/old.ts", "src/new.ts")
	r.git("add", "-A")
	r.git("commit", "-q", "-m", "B")
	// 未コミットの変更・ステージ済み・未追跡・無視されるファイル。
	r.write("README.md", "changed\n")
	r.write("db/c.sql", "select 1;\n")
	r.git("add", "db/c.sql")
	r.write("styles/d.css", "a{}\n")
	r.write("debug.log", "ignored\n")
	r.write("dir with space/e f.md", "x\n")

	indexBefore, err := os.ReadFile(filepath.Join(r.dir, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	stBefore, _ := os.Stat(filepath.Join(r.dir, ".git", "index"))

	c, err := ChangedFilesDetail(r.dir, "")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"README.md", "db/c.sql", "dir with space/e f.md", "src/a.ts", "src/b.tsx", "src/new.ts", "src/old.ts", "styles/d.css"}
	if !reflect.DeepEqual(c.Files, want) {
		t.Fatalf("Files = %q\nwant  %q", c.Files, want)
	}
	if c.Base != "origin/main" || c.MergeBase == "" {
		t.Fatalf("base: %+v", c)
	}

	// サブディレクトリから呼んでもリポジトリルートからの相対パス。
	sub, err := ChangedFiles(filepath.Join(r.dir, "src"), "")
	if err != nil || !reflect.DeepEqual(sub, want) {
		t.Fatalf("subdir: %q %v", sub, err)
	}
	// 明示した base。
	c2, err := ChangedFilesDetail(r.dir, "HEAD~1")
	if err != nil || c2.Base != "HEAD~1" || !reflect.DeepEqual(c2.Files, want) {
		t.Fatalf("explicit base: %+v %v", c2, err)
	}
	if _, err := ChangedFiles(r.dir, "no-such-ref"); err == nil {
		t.Fatal("存在しない base はエラー")
	}
	// 読み取り専用: index を書き換えていない。
	indexAfter, _ := os.ReadFile(filepath.Join(r.dir, ".git", "index"))
	stAfter, _ := os.Stat(filepath.Join(r.dir, ".git", "index"))
	if !bytes.Equal(indexBefore, indexAfter) || !stBefore.ModTime().Equal(stAfter.ModTime()) {
		t.Fatal("ChangedFiles が .git/index を書き換えた")
	}

	// 推奨まで通す。
	rec := Recommend(c.Files, nil, true)
	if rec.Level != 5 {
		t.Fatalf("css を含むので Level 5: %d %v", rec.Level, rec.Reasons)
	}
}

func TestChangedFilesFallbacks(t *testing.T) {
	// origin が無く 2 コミット: HEAD~1 を使う。
	r := newRepo(t)
	r.write("a.ts", "1\n")
	r.git("add", "-A")
	r.git("commit", "-q", "-m", "1")
	r.write("b.ts", "2\n")
	r.git("add", "-A")
	r.git("commit", "-q", "-m", "2")
	c, err := ChangedFilesDetail(r.dir, "")
	if err != nil || c.Base != "HEAD~1" || !reflect.DeepEqual(c.Files, []string{"b.ts"}) {
		t.Fatalf("HEAD~1: %+v %v", c, err)
	}

	// 1 コミットのみ: base 無し。未コミット + 未追跡だけ。
	r2 := newRepo(t)
	r2.write("a.ts", "1\n")
	r2.git("add", "-A")
	r2.git("commit", "-q", "-m", "1")
	r2.write("a.ts", "2\n")
	r2.write("new.md", "x\n")
	c, err = ChangedFilesDetail(r2.dir, "")
	if err != nil || c.Base != "" || !reflect.DeepEqual(c.Files, []string{"a.ts", "new.md"}) {
		t.Fatalf("single commit: %+v %v", c, err)
	}

	// コミットが無い: ステージ済み + 未追跡。
	r3 := newRepo(t)
	r3.write("staged.ts", "1\n")
	r3.git("add", "staged.ts")
	r3.write("untracked.ts", "1\n")
	files, err := ChangedFiles(r3.dir, "")
	if err != nil || !reflect.DeepEqual(files, []string{"staged.ts", "untracked.ts"}) {
		t.Fatalf("no commits: %q %v", files, err)
	}

	// git リポジトリではない。
	if _, err := ChangedFiles(t.TempDir(), ""); err == nil {
		t.Fatal("リポジトリ外はエラー")
	}
}

// 既定の候補に共通の祖先が無い（shallow clone や無関係な履歴の origin/develop）場合は、エラーにせず次の候補を使う。
func TestChangedFilesSkipsUnrelatedDefaultBase(t *testing.T) {
	r := newRepo(t)
	r.write("a.ts", "1\n")
	r.git("add", "-A")
	r.git("commit", "-q", "-m", "1")
	r.write("b.ts", "2\n")
	r.git("add", "-A")
	r.git("commit", "-q", "-m", "2")
	// 無関係な履歴を origin/develop にする。
	r.git("checkout", "-q", "--orphan", "unrelated")
	r.git("rm", "-q", "-rf", "--cached", ".")
	r.write("other.txt", "x\n")
	r.git("add", "other.txt")
	r.git("commit", "-q", "-m", "orphan")
	r.git("update-ref", "refs/remotes/origin/develop", "HEAD")
	r.git("checkout", "-q", "-f", "main")
	if err := os.Remove(filepath.Join(r.dir, "other.txt")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}

	c, err := ChangedFilesDetail(r.dir, "")
	if err != nil {
		t.Fatalf("既定の候補の merge-base 失敗でエラーにした: %v", err)
	}
	if c.Base != "HEAD~1" || !reflect.DeepEqual(c.Files, []string{"b.ts"}) {
		t.Fatalf("HEAD~1 に落ちるべき: %+v", c)
	}
	// 明示した base で merge-base が求まらなければエラー。
	if _, err := ChangedFiles(r.dir, "origin/develop"); err == nil {
		t.Fatal("明示した base の merge-base 失敗はエラーにするべき")
	}
	// オプションのような base は git に渡さない。
	if _, err := ChangedFiles(r.dir, "--output=/tmp/x"); err == nil {
		t.Fatal("\"-\" で始まる base はエラーにするべき")
	}
}
