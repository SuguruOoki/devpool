package main

const runUsage = `devpool run [options] -- <command> [args...]

作業ディレクトリでコマンドを実行し、同じ終了コードを返します。
  --kind K           種別を指定（既定 custom）
                     build, unit-test, typecheck-full, typecheck-src, lint,
                     sql-test, e2e, browser, preview, lightweight, custom
  --async            標準出力にジョブ ID を返し、バックグラウンドで実行
  --no-queue         開始できない場合は待たずに拒否
  --timeout SEC      順番待ちを含む制限時間
  --priority N       優先度を指定（大きいほど先）
  --exclusive        他のジョブと同時に実行しない
  --mode sandbox     登録した Git リポジトリのスナップショットで実行
  --dry-run          実行するコマンドと場所を確認
  --json             結果を JSON で表示
  --quiet            進行状況の表示を抑制

例
  devpool run --kind unit-test -- go test ./...
  id=$(devpool run --async --kind build -- make)
  devpool queue
  devpool result "$id" --wait --follow
`

// Options after -- belong to the invoked program, including --help.
func jobHelp(cmd string, args []string) string {
	help := false
	for _, arg := range args {
		if arg == "--" {
			break
		}
		if arg == "-h" || arg == "--help" {
			help = true
			break
		}
	}
	if !help {
		return ""
	}
	switch cmd {
	case "init":
		return "devpool init [--dry-run]\n設定と保存先を初期化し、既存の設定は維持します。"
	case "up":
		return "devpool up\nデーモンを起動します。"
	case "cleanup":
		return "devpool cleanup [--older-than-days N] [--dry-run] [--json]\n古いログや作業コピーを整理します。"
	case "test", "typecheck", "lint", "build", "e2e":
		return "devpool " + cmd + " [--async] [--dry-run] [--timeout 秒] [-- args...]\n登録済みのプロジェクト設定にあるコマンドを実行します。"
	case "preview":
		return "devpool preview [--pin]\nプロジェクトの開発サーバーを起動します。"
	case "release":
		return "devpool release [--all]\n開発サーバーの利用を終えます。"
	case "queue":
		return "devpool queue [--watch [--interval 秒] [--count 回数]] [--json]\n実行中と待機中の ID、資源の予約、待機理由を表示します。"
	case "result":
		return "devpool result <id> [--wait] [--follow] [--json]\n--wait で完了を待ち、--follow で出力も追跡して終了を待ちます。未完了なら終了コードは 75 です。"
	case "cancel":
		return "devpool cancel <id> [--dry-run] [--json]\nジョブ全体の取り消しを要求します。完了は devpool result <id> --wait で確認できます。"
	case "skip":
		return "devpool skip <id> --reason TEXT [--approved] [--json]\n待機中の lint・typecheck を省略し、未実行として記録します。AI エージェントは、ユーザーの承認を得てから --approved を付けます。"
	case "memory":
		return "devpool memory [--json]\ndevpool memory report [--since 7d] [--until 0h] [--json]\ndevpool memory samples [--since 24h] [--until 0h]\nメモリの内訳、記録の集計と調整候補、1 分ごとの記録を表示します。設定は変更しません。"
	case "tune":
		return tuneUsage
	case "explain":
		return "devpool explain <id> [--json]\nジョブの待機理由を表示します。"
	case "logs":
		return "devpool logs <id> [-f | --follow]\n保持している出力を表示します。-f で実行中の出力を追跡します。"
	case "history":
		return "devpool history [--kind K] [--project NAME] [--worktree PATH] [--limit N] [--json]"
	case "project":
		return "devpool project templates | list\ndevpool project add <name> [--template NAME | --template-file FILE] [--root PATH] [--dry-run]\n省略時は現在の Git リポジトリを generic で登録します。"
	case "down":
		return "devpool down [--dry-run]\n管理中のジョブ、ブラウザ、サーバーを含めて停止します。"
	}
	return ""
}
