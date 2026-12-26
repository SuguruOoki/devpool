# devpool

複数のターミナルや Git worktree から実行するビルドやテストを、1 台の Mac で同じキューに入れる CLI です。ローカルのデーモンがメモリの余裕、CPU の空き、同時実行数を確認し、開始できるジョブから実行します。

- `devpool run -- <command>` で任意のコマンドを実行できます。プロジェクト登録は不要です。
- `--async` でジョブ ID を受け取り、別のターミナルからも進行状況の確認、ログの追跡、取り消しができます。
- リポジトリを登録すると、`devpool test` などの短いコマンドや、作業コピーを使った検証も利用できます。

## インストール

CLI とデーモンには macOS、Git、Go 1.27.5 以降、Xcode Command Line Tools が必要です。cgo と macOS の SQLite を使います。基本のキュー操作に Node.js やブラウザは不要です。

GitHub へのログインは不要です。ターミナルで次のコマンドを順に実行してください。

```sh
git clone https://github.com/SuguruOoki/devpool.git
cd devpool
./scripts/install.sh
export PATH="${DEVPOOL_HOME:-$HOME/.devpool}/bin:$PATH"
devpool version
devpool doctor --read-only
```

既定のインストール先は `~/.devpool/bin/devpool` です。インストーラーは既存の設定を維持します。シェルの起動ファイルやエージェントの設定は変更しません。次回以降も使う場合は、上の `export PATH=...` をシェルの起動ファイルに追加してください。

## キューを試す

```sh
devpool run --kind lightweight -- /bin/echo hello
first=$(devpool run --kind build --async --quiet -- /bin/sleep 10)
second=$(devpool run --kind unit-test --async --quiet -- /bin/echo tested)
devpool queue
devpool explain "$second"
devpool result "$first" --wait
devpool result "$second" --wait --follow
devpool history --limit 2
```

最初のジョブ投入時にデーモンが起動します。起動直後やメモリ負荷の回復時には、既定で 30 秒ほど安定を確認します。`build` と `unit-test` は既定で 1 枠を共有します。先に開始したジョブの実行中は、もう一方が待機します。優先度や空き容量によって順番は変わります。

取り消しや失敗時の終了コードも試すには、リポジトリ直下で `./examples/queue.sh` を実行します。専用の一時ディレクトリで 3 件を投入し、成功 `0`、失敗 `7`、取り消し `130` を確認して片付けます。通常のキューには触れません。

## よく使う操作

| やりたいこと | コマンド |
| --- | --- |
| テストをその場で実行する | `devpool run --kind unit-test -- go test ./...` |
| ビルドをキューに入れる | `id=$(devpool run --kind build --async -- make)` |
| 実行中と待機中のジョブを見る | `devpool queue --watch` |
| 待機理由を確認する | `devpool explain "$id"` |
| 出力だけ追跡する | `devpool logs "$id" -f` |
| 終了コードを受け取る | `devpool result "$id" --wait` |
| 待機中の lint・型検査を省略する | `devpool skip "$id" --reason "理由"` |
| メモリの記録と調整候補を見る | `devpool memory report --since 7d` |
| この環境に合わせて設定を選ぶ | `devpool tune`、`devpool tune --help` |
| ジョブを取り消す | `devpool cancel "$id"` |
| 資源の割り当てを見る | `devpool config capacity` |
| 使い方を調べる | `devpool help`、`devpool run --help`、`devpool queue --help` |

`devpool down` は、その保存先のデーモンと管理中のジョブ、サーバー、ブラウザをまとめて停止します。特定のジョブだけを止めるときは `cancel` を使います。

## プロジェクトごとの設定

対象の Git リポジトリに移動して実行します。次の例では、ルートに `go.mod` があるプロジェクトを登録します。

```sh
devpool project templates
devpool project add sample --template go --dry-run
devpool project add sample --template go
devpool project list
devpool test
```

| テンプレート | 用途 | 既定の実行場所 |
| --- | --- | --- |
| [generic](internal/templates/projects/generic.yaml) | 任意のコマンドを使う。テンプレート省略時の設定 | 現在の作業場所 |
| [go](internal/templates/projects/go.yaml) | `go test`、`go build`、`go vet`。依存関係は事前に取得 | スナップショットから作る作業コピー |
| [pnpm](internal/templates/projects/pnpm.yaml) | `package.json` の `typecheck`、`test`、`lint`、`build` | 元の worktree |
| [vite](internal/templates/projects/vite.yaml) | Vite ビルド、Vitest、ローカル開発サーバー | 元の worktree |

設定は自分の Mac に保存します。同じ Git 共通ディレクトリを使う worktree には自動で適用されます。`devpool run` はテンプレートにかかわらず現在のディレクトリで実行するのが既定です。

## AI に、この環境に合わせてもらう

適したテストの並列数やメモリの初期予測は、Mac の構成とプロジェクトによって変わります。AI エージェントには、次のように頼みます。

> `devpool tune --json` を読み、`rules` に従ってこの環境に合わせて。設定を変える前に、実測の結果と戻し方を見せて。

`devpool tune bench` は設定を変えずにワーカー数ごとの時間とメモリを比べ、`devpool tune set` は承認した設定を 1 つだけ反映します。変更前の設定は保存し、戻すコマンドも表示します。

## 詳細

- [実行とキュー管理](docs/queue.md) で優先度、タイムアウト、JSON 出力、待機理由と終了コードを説明しています。
- [メモリ配分の見直し](docs/memory-tuning.md) に、記録する内容、AI に分析させる方法、`devpool tune` で環境に合わせて設定を選ぶ方法があります。
- [設定と運用](docs/setup.md) に独自コマンドの登録、ログやスナップショットの扱い、更新と削除の手順があります。
- [開発とテスト](docs/development.md) にテスト方法、Go ライブラリ、実行を伴わない `devpool-plan` の例があります。
