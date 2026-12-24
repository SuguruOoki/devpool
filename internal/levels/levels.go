// Package levels は変更ファイルから検証レベル（0〜5）を推奨する。
//
// レベルの定義:
//
//	0: 静的確認・差分の確認のみ
//	1: 単体テスト + 型検査
//	2: API / DB の結合確認
//	3: 関連画面のヘッドレスブラウザ確認（ワーカー 1）
//	4: 複数画面にまたがる E2E と認証フロー
//	5: ヘッド付きブラウザ・人間の目視・視覚回帰
//
// 推奨は変更ファイルのパスに対する規則の一致だけで決める。変更の意味は解析しないため、
// 自動選択で保証できないことを Recommendation.Unverified に必ず明記する。
package levels

import (
	"fmt"
	"sort"
	"strings"

	"github.com/SuguruOoki/devpool/internal/config"
)

// MinLevel / MaxLevel はレベルの範囲。
const (
	MinLevel = 0
	MaxLevel = 5
)

// UnmatchedLevel は規則に一致しないファイルに与えるレベル（保守的に 1）。
const UnmatchedLevel = 1

// Source は判定に使った規則の出どころ。
type Source string

const (
	SourceProject Source = "project"
	SourceDefault Source = "default"
	SourceNone    Source = "none" // どの規則にも一致しない
)

// FileLevel は 1 ファイルの判定。
type FileLevel struct {
	File    string `json:"file"`
	Level   int    `json:"level"`
	Pattern string `json:"pattern,omitempty"`
	Reason  string `json:"reason"`
	Source  Source `json:"source"`
}

// Recommendation は検証レベルの推奨。
type Recommendation struct {
	Level int `json:"level"`
	// Reasons は「ファイル → 規則」の説明（レベルの高い順）。
	Reasons []string `json:"reasons"`
	// Required は推奨レベルに関わらず実行すべき検証（プロジェクトが定める PR 前の確認など。呼び出し側が渡す）。
	Required []string `json:"required"`
	// Unverified は自動選択では保証できないことの明示。
	Unverified []string `json:"unverified"`
	// Suggestions は実行すべき devpool のコマンド（低いレベルから累積）。
	Suggestions []string `json:"suggestions"`
	// Files はファイルごとの判定。
	Files []FileLevel `json:"files"`
	// UserLevel は Apply で指定されたレベル（未指定は -1）。
	UserLevel int `json:"user_level"`
}

// Options は RecommendWith の入力。
type Options struct {
	// Rules はプロジェクトの規則（config.Project.Levels）。
	Rules []config.LevelRule
	// Defaults は組み込みの既定規則を使うか。
	Defaults bool
	// Required は必ず実行すべき検証（そのまま Recommendation.Required に入る）。
	Required []string
}

// SuggestionsByLevel はレベルごとに追加される devpool コマンド。cmd 側の実際のコマンド体系に合わせて差し替えてよい。
var SuggestionsByLevel = map[int][]string{
	0: {"git diff で差分を確認する", "devpool run -- pnpm lint"},
	1: {"devpool run -- pnpm typecheck", "devpool run -- pnpm test"},
	2: {"devpool run -- pnpm sql-test"},
	3: {"devpool browser check <関連画面の URL>（ヘッドレス、ワーカー 1）"},
	4: {"devpool e2e（認証フローを含む複数画面）"},
	5: {"devpool preview を起動し、人間が画面を目視確認する（視覚回帰）"},
}

// rule は規則の内部表現。
type rule struct {
	config.LevelRule
	fold bool // 大文字小文字を区別しない（既定規則のみ）
}

func r(level int, reason string, patterns ...string) []rule {
	out := make([]rule, 0, len(patterns))
	for _, p := range patterns {
		out = append(out, rule{LevelRule: config.LevelRule{Pattern: p, Level: level, Reason: reason}, fold: true})
	}
	return out
}

// defaultRules は組み込みの既定規則。1 つのファイルに複数一致した場合は最も高いレベルを採る。
var defaultRules = concat(
	r(0, "文書のみ", "*.md", "*.mdx", "*.txt", "*.adoc", "*.rst", "docs/**", "**/docs/**", "LICENSE*", "CHANGELOG*"),
	r(1, "TypeScript / JavaScript の変更（単体テスト + 型検査）", "*.ts", "*.mts", "*.cts", "*.js", "*.mjs", "*.cjs"),
	r(1, "依存関係・ビルド設定の変更", "package.json", "pnpm-lock.yaml", "pnpm-workspace.yaml", "tsconfig*.json", "vitest*.config.*", "turbo.json", ".oxlintrc*", "eslint.config.*"),
	r(2, "DB スキーマ・マイグレーション・リポジトリ層・API 定義（API / DB 結合）",
		"**/prisma/**", "*.prisma", "**/migrations/**", "*.sql", "**/sql/**", "**/repository/**", "**/repositories/**",
		"*repository*", "**/openapi/**", "openapi*.{yaml,yml,json}", "*.openapi.{yaml,yml,json}"),
	r(3, "画面・コンポーネントの変更（関連画面のヘッドレス確認）",
		"*.tsx", "*.jsx", "*.vue", "*.svelte", "**/pages/**", "**/components/**", "**/views/**", "**/screens/**"),
	r(4, "ルーティング・認証・ログイン・セッション・共通レイアウト（複数画面の E2E と認証フロー）",
		"**/router/**", "**/routes/**", "**/routing/**", "*router*.{ts,tsx,js,jsx}", "*routes*.{ts,tsx,js,jsx}",
		"**/auth/**", "*auth*.{ts,tsx,js,jsx}", "**/login/**", "*login*.{ts,tsx,js,jsx}",
		"**/session/**", "*session*.{ts,tsx,js,jsx}", "middleware.{ts,js}", "**/middleware/**",
		"layout.{tsx,jsx}", "_app.{tsx,jsx}"),
	r(5, "スタイル・デザイントークン・画像・フォント（人間の目視確認が必要）",
		"*.css", "*.scss", "*.sass", "*.less", "*.styl", "*.css.ts", "**/design-tokens/**", "**/tokens/**", "**/theme/**",
		"*.theme.*", "tailwind.config.*",
		"*.{png,jpg,jpeg,gif,svg,webp,avif,ico,bmp}", "*.{woff,woff2,ttf,otf,eot}"),
)

func concat(xs ...[]rule) []rule {
	var out []rule
	for _, x := range xs {
		out = append(out, x...)
	}
	return out
}

// DefaultRules は組み込みの既定規則を返す（表示・設定の雛形用）。
func DefaultRules() []config.LevelRule {
	out := make([]config.LevelRule, len(defaultRules))
	for i, x := range defaultRules {
		out[i] = x.LevelRule
	}
	return out
}

// Recommend は変更ファイルから検証レベルを推奨する。
//
// 規則の適用:
//   - ファイルごとに、プロジェクトの規則（rules）に 1 つでも一致すればその中の最高レベルを採る（既定規則は見ない）。
//     これにより、プロジェクトの規則で既定規則より低いレベルを指定できる。
//   - プロジェクトの規則に一致せず defaults が true なら、既定規則の中の最高レベルを採る。
//   - どれにも一致しないファイルは保守的に Level 1 とし、Unverified に明記する。
//   - 全体のレベルはファイルごとのレベルの最大値。
func Recommend(files []string, rules []config.LevelRule, defaults bool) Recommendation {
	return RecommendWith(files, Options{Rules: rules, Defaults: defaults})
}

// RecommendWith は Options を受け取る Recommend。
func RecommendWith(files []string, opt Options) Recommendation {
	rec := Recommendation{UserLevel: -1, Required: append([]string(nil), opt.Required...)}
	proj := make([]rule, 0, len(opt.Rules))
	for _, x := range opt.Rules {
		proj = append(proj, rule{LevelRule: x})
	}
	seen := map[string]bool{}
	for _, f := range files {
		f = strings.TrimSpace(f)
		if f == "" || seen[f] {
			continue
		}
		seen[f] = true
		fl := classifyFile(f, proj, SourceProject)
		if fl.Source == SourceNone && opt.Defaults {
			fl = classifyFile(f, defaultRules, SourceDefault)
		}
		rec.Files = append(rec.Files, fl)
	}
	sort.SliceStable(rec.Files, func(i, j int) bool {
		if rec.Files[i].Level != rec.Files[j].Level {
			return rec.Files[i].Level > rec.Files[j].Level
		}
		return rec.Files[i].File < rec.Files[j].File
	})
	for _, fl := range rec.Files {
		if fl.Level > rec.Level {
			rec.Level = fl.Level
		}
		rec.Reasons = append(rec.Reasons, describe(fl))
	}
	if len(rec.Files) == 0 {
		rec.Reasons = append(rec.Reasons, "変更ファイルなし → Level 0")
	}
	finalize(&rec)
	return rec
}

func classifyFile(f string, rules []rule, src Source) FileLevel {
	fl := FileLevel{File: f, Level: UnmatchedLevel, Source: SourceNone, Reason: "どの規則にも一致しない（保守的に Level 1）"}
	matched := false
	lower := strings.ToLower(f)
	for _, x := range rules {
		pat, name := x.Pattern, f
		if x.fold {
			pat, name = strings.ToLower(pat), lower
		}
		if !Match(pat, name) {
			continue
		}
		lv := clamp(x.Level)
		if !matched || lv > fl.Level {
			fl = FileLevel{File: f, Level: lv, Pattern: x.Pattern, Reason: x.Reason, Source: src}
			matched = true
		}
	}
	return fl
}

func describe(fl FileLevel) string {
	switch fl.Source {
	case SourceNone:
		return fmt.Sprintf("%s → Level %d（%s）", fl.File, fl.Level, fl.Reason)
	case SourceProject:
		return fmt.Sprintf("%s → Level %d（プロジェクト規則 %s: %s）", fl.File, fl.Level, fl.Pattern, fl.Reason)
	}
	return fmt.Sprintf("%s → Level %d（既定規則 %s: %s）", fl.File, fl.Level, fl.Pattern, fl.Reason)
}

func clamp(l int) int {
	if l < MinLevel {
		return MinLevel
	}
	if l > MaxLevel {
		return MaxLevel
	}
	return l
}

// Apply はユーザー指定のレベルを反映する。最終レベルは max(推奨, ユーザー指定)。
// ユーザー指定より低くすることはない。userLevel < 0 は未指定。
func Apply(rec Recommendation, userLevel int) Recommendation {
	if userLevel < 0 {
		return rec
	}
	userLevel = clamp(userLevel)
	out := rec
	out.Reasons = append([]string(nil), rec.Reasons...)
	out.UserLevel = userLevel
	switch {
	case userLevel > rec.Level:
		out.Level = userLevel
		out.Reasons = append(out.Reasons, fmt.Sprintf("ユーザー指定により Level %d（推奨は Level %d）", userLevel, rec.Level))
	case userLevel < rec.Level:
		out.Reasons = append(out.Reasons, fmt.Sprintf("ユーザー指定は Level %d だが、変更内容から Level %d を推奨（高い方を採る）", userLevel, rec.Level))
	default:
		out.Reasons = append(out.Reasons, fmt.Sprintf("ユーザー指定 Level %d は推奨と同じ", userLevel))
	}
	finalize(&out)
	return out
}

// finalize はレベルから Suggestions と Unverified を作り直す。
func finalize(rec *Recommendation) {
	rec.Suggestions = nil
	for l := MinLevel; l <= rec.Level; l++ {
		rec.Suggestions = append(rec.Suggestions, SuggestionsByLevel[l]...)
	}
	rec.Unverified = unverified(rec)
}

func unverified(rec *Recommendation) []string {
	var out []string
	if len(rec.Files) == 0 {
		out = append(out, "変更ファイルが検出されなかった。base の指定や未追跡ファイルの除外（.gitignore）を確認すること")
	}
	out = append(out, "パスの規則による推定であり、変更の意味や間接的な影響（共有モジュール・設定・依存関係を通じて他の画面や API に及ぶ影響）は保証しない")
	var unmatched []string
	hasCode, hasUI := false, false
	for _, f := range rec.Files {
		if f.Source == SourceNone {
			unmatched = append(unmatched, f.File)
		}
		if f.Level >= 1 {
			hasCode = true
		}
		if f.Level >= 3 {
			hasUI = true
		}
	}
	switch {
	case rec.Level == 0:
		out = append(out, "Level 0 は静的確認と差分の確認のみで、実行時の挙動は確認しない")
	case rec.Level <= 1 && hasCode:
		out = append(out, "DB・API との結合（Level 2）は自動選択では実行しない")
	}
	if rec.Level >= 3 && rec.Level < 4 {
		out = append(out, "認証や複数画面にまたがる遷移（Level 4 の E2E）は確認しない")
	}
	if rec.Level >= 3 {
		out = append(out, "ヘッドレスブラウザの確認は関連画面に限られ、他の画面への波及は保証しない")
	}
	if hasUI && rec.Level < 5 {
		out = append(out, "画面の視覚的な差分は Level 5 の人間確認が必要")
	}
	if rec.Level == 5 {
		out = append(out, "Level 5 は人間の目視・視覚回帰の確認を含むため、自動では完了しない")
	}
	if len(unmatched) > 0 {
		out = append(out, "規則に一致しないファイル（保守的に Level 1 とした）: "+strings.Join(unmatched, ", "))
	}
	return out
}
