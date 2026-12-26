// Command devpool はローカル開発環境のリソース管理ツール。
//
// 起動名で動作が変わる:
//   - devpool: CLI
//   - pnpm（シムのシンボリックリンク）: AI エージェントの pnpm を横取りしてジョブとして実行する
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	base := filepath.Base(os.Args[0])
	if base != "devpool" && !strings.HasPrefix(base, "devpool") {
		os.Exit(shimMain(base, os.Args[1:]))
	}
	os.Exit(run(os.Args[1:]))
}

// usage は devpool help の本文。
const usage = `devpool — ローカル開発環境のリソース管理（Codex / Claude Code の並列実行向け）

使い方: devpool <command> [options] [-- args]

基本:
  init                     設定ファイルとディレクトリを作る（既存の設定は維持）
  doctor [--read-only] [--cwd PATH]  環境と設定を診断する
  up / down                daemon を起動・停止する（down は管理対象をすべて止める）
  status [--watch]         マシン・エージェント・ジョブ・環境・管理対象外の重いプロセス
  ps [--all]               devpool が所有するプロセス（--all で管理対象外も表示）
  memory                   メモリの内訳（RSS 合計と物理使用量を区別）
  memory report [--since 7d] [--until 0h] [--json]   記録を集計し、配分の調整候補を出す（設定は変えない）
  memory samples [--since 24h] [--until 0h]          1 分ごとの記録を JSON Lines で出す
  tune [--json]            この環境に合わせた設定の候補と、AI 向けの進め方（変更しない）
  tune bench|set           ワーカー数を実測で比べる・承認した設定を適用する（tune --help）
  swap [--watch] [--json]   スワップの使用量・増減・読み戻しと書き出しの速度
  queue [--watch]          実行中・待機中のジョブと待機理由
  history [--kind K] [--project P] [--limit N]
  events [--limit N]       daemon のイベント（プレッシャーの変化など）
  config show              設定を表示する
  config capacity          CPU・メモリ・ブラウザの設定と自動値を比較（変更なし）
  config reserve [容量|割合|--reset] [--dry-run]  予備メモリを確認・変更する
  project add <name> [--template NAME|--template-file FILE] [--root PATH]
  project templates        使用できる設定のひな形を表示する
  project list
  recommend [--base REF]   変更ファイルから検証レベルを推奨する

検証ジョブ（予算・優先度・排他を通して実行。終了コードは元のコマンドのもの）:
  typecheck [--src|--full] [--cold]
  test [--changed] [--sql] [-- files...]
  lint [-- args]
  build
  e2e [--headless|--headed] [--changed] [--browser chromium|chrome-beta] [-- args]
  run [--kind K] [--async] -- <cmd...>  任意のコマンドを実行する。--async は ID を返す
  preview [--pin]          開発サーバーをオンデマンドで起動する
  servers [--json]         自動管理中の開発サーバー、ポートと利用者数
  servers audit [--json]   稼働中の開発用 Node と管理外の理由を照会
  servers explain [--cwd PATH] [--as-agent] -- node|pnpm ...  起動せず判定
  release                  preview の利用を終える（idle 後に停止）

ジョブの操作:
  explain <id>             待機理由を表示する
  result <id> [--wait] [--follow]  結果と終了コードを取得する
  logs <id> [-f]           保存済みの出力を表示する。-f で追跡する
  skip <id> --reason TEXT [--approved]  待機中の lint・typecheck を省略する
  cancel <id>              待機中または実行中のジョブを取り消す

ブラウザ:
  browser status|ps|memory|monitor|history|doctor|recycle|stop|cleanup|diagnose|benchmark

エージェント統合:
  agent codex|claude [-- args]   PATH と環境変数をこの起動に限って設定して起動する
  integrate plan|status|apply|revert [--dry-run]
  hook claude-pretooluse|codex-pretooluse
  mcp chrome-devtools -- <cmd...>

保守:
  cleanup [--dry-run]      古いログ・成果物・sandbox を消す
  uninstall [--dry-run]    devpool を取り除く手順を実行する
  daemon run               daemon をフォアグラウンドで動かす（デバッグ用）
  version

共通オプション:
  --json  --async  --timeout <秒>  --priority <n>  --dry-run
  --mode inplace|sandbox  --exclusive  --force  --no-queue  --human  --quiet
`

func run(args []string) int {
	if len(args) == 0 {
		fmt.Print(usage)
		return 0
	}
	cmd, rest := args[0], args[1:]
	if text := jobHelp(cmd, rest); text != "" {
		fmt.Println(text)
		return 0
	}
	switch cmd {
	case "help", "-h", "--help":
		fmt.Print(usage)
		return 0
	case "version", "--version":
		return cmdVersion(rest)
	case "init":
		return cmdInit(rest)
	case "doctor":
		return cmdDoctor(rest)
	case "up":
		return cmdUp(rest)
	case "down":
		return cmdDown(rest)
	case "status":
		return cmdStatus(rest)
	case "ps":
		return cmdPS(rest)
	case "memory":
		return cmdMemory(rest)
	case "tune":
		return cmdTune(rest)
	case "swap":
		return cmdSwap(rest)
	case "queue":
		return cmdQueue(rest)
	case "history":
		return cmdHistory(rest)
	case "events":
		return cmdEvents(rest)
	case "config":
		return cmdConfig(rest)
	case "project":
		return cmdProject(rest)
	case "recommend":
		return cmdRecommend(rest)
	case "typecheck", "test", "lint", "build", "e2e":
		return cmdKind(cmd, rest)
	case "run":
		return cmdRun(rest)
	case "preview":
		return cmdPreview(rest)
	case "servers":
		return cmdServers(rest)
	case "release":
		return cmdRelease(rest)
	case "cancel":
		return cmdCancel(rest)
	case "skip":
		return cmdSkip(rest)
	case "logs":
		return cmdLogs(rest)
	case "result":
		return cmdResult(rest)
	case "explain":
		return cmdExplain(rest)
	case "browser":
		return cmdBrowser(rest)
	case "agent":
		return cmdAgent(rest)
	case "integrate":
		return cmdIntegrate(rest)
	case "hook":
		return cmdHook(rest)
	case "mcp":
		return cmdMCP(rest)
	case "cleanup":
		return cmdCleanup(rest)
	case "uninstall":
		return cmdUninstall(rest)
	case "daemon":
		return cmdDaemon(rest)
	}
	fmt.Fprintf(os.Stderr, "devpool: 不明なコマンドです: %s（devpool help）\n", cmd)
	return 64
}
