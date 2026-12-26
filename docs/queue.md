# コマンドの実行とキュー管理

同じユーザー、同じ `DEVPOOL_HOME` を使うターミナルは Unix ドメインソケットを介して 1 つのデーモンに接続します。作業ディレクトリや worktree が異なる場合も同じマシンの資源を分け合います。

## 実行する

```sh
devpool run --kind unit-test -- go test -p 1 ./...
devpool run --kind build --timeout 600 -- make build
devpool run -- /bin/sh -c 'printf "%s\n" hello | wc -l'
```

`--` より前に devpool のオプションを置き、後ろに実行ファイルと引数を並べます。シェルの機能を使うときは明示的にシェルを起動します。実行中に入力を求めないコマンドを使ってください。`run` はジョブの終了まで待ち、元のコマンドの終了コードを返します。

| オプション | 挙動 |
| --- | --- |
| `--kind K` | 予測メモリ、優先度、同時実行の組み合わせを選択します。省略時は `custom` です |
| `--async` | 受け付けた時点で標準出力に ID を返します。ジョブの成否は `result` で確認します |
| `--quiet` | 進行状況の表示を抑制します |
| `--timeout 600` | 待機を含む制限時間を秒単位で指定します。既定は 3,600 秒です |
| `--no-queue` | すぐ開始できない場合には待機せず終了します |
| `--priority N` | 大きい数値を優先します。0 は種別ごとの既定値です |
| `--exclusive` | 他のジョブと同時に実行しない要求を出します。管理外プロセスには作用しません |
| `--mode sandbox` | 対応する登録済みプロジェクトで、投入時の作業コピーを使います |
| `--dry-run` | 子コマンドを実行せず、実行内容を表示します。デーモンが起動することはあります |

`build`、`unit-test`、`sql-test`、`typecheck-src`、`typecheck-full`、`e2e` は重い処理の枠を共有します。ほかに `lint`、`lightweight`、`preview`、`browser`、`custom` を指定できます。予測値が 2,048 MiB 以上の通常ジョブも重い処理に数えます。実際の負荷に合う種別を選んでください。

同じ検証を複数回依頼すると、実行内容やスナップショットなどの条件が一致した場合に同じ ID を共有します。`sandbox` では、同じ範囲への新しい依頼が古い待機ジョブを置き換えることもあります。ファイル書き込みのように毎回の実行が必要なコマンドには、共有・置き換えの対象外である `custom` を使います。

## 進捗と結果を確認する

```sh
id=$(devpool run --kind build --async --quiet -- make build)
devpool queue
devpool explain "$id"
devpool result "$id" --wait --follow
```

- `queue` は実行中と待機中のジョブを表示します。`queue --watch` は既定で 2 秒ごとに更新します。表示を止めるには Ctrl+C を押します。
- `result "$id"` は現在の状態を返します。`--wait` は終了まで待ち、`--follow` を加えると出力も表示します。`result --wait` で Ctrl+C を押すとジョブの取り消しを要求します。
- `logs "$id" -f` の Ctrl+C は表示だけを止めます。後から読めるのは保持されている範囲です。
- `history --kind build --limit 10` は完了したジョブを調べるのに使えます。`--project` や `--worktree` で絞り込めます。

### 取り消す

```sh
devpool cancel "$id" --dry-run
devpool cancel "$id"
devpool result "$id" --wait
```

`cancel` は指定した ID 全体に対する要求です。複数の利用者が同じ ID を共有している場合は全員に影響します。停止の完了は `result` で確認します。`down` は同じキューで動作するすべての管理対象に影響します。

### 待機中の検査を省略する

メモリ不足で待機すると、「待つ・省略・中止」の選択肢が 1 度表示される。後から確認するには `devpool explain <id>` を使う。

```sh
devpool skip <id> --reason "空きメモリ不足。関連テストは合格"
```

* 対象は、待機中の `lint`・`typecheck-src`・`typecheck-full` だけ。実行中のジョブ、テスト、build、シェル経由のコマンド、他の呼び出し元と結果を共有しているジョブは省略できない。
* `git commit` を含むジョブでは、コミットは行い、フック内の `pnpm` による対象の検査だけを省略する。残りのフックは実行する。
* 検査だけのジョブは実行せずに終了コード 0 を返し、状態を `skipped` にする。合格ではないので、メッセージに「未実行」と表示する。
* AI エージェントは、ユーザーの承認を得てから `--approved` を付ける。承認の有無は自己申告で、devpool が本人確認をするわけではない。
* 省略した検査は `devpool events --kind check.skipped` で確認し、PR をレビューに出す前に実行する。省略は指定した 1 件だけに効く。

### スクリプトから使う

```sh
id=$(devpool run --async --quiet -- /bin/sh -c 'echo example; exit 7') || exit $?
code=0
devpool result "$id" --wait --json || code=$?
printf 'job=%s exit=%s\n' "$id" "$code"
```

`run --async --json` の受け付け結果には `job_id` と `state` が含まれます。`result --wait --json` の終了結果には `job_id`、`state`、`exit_code` が含まれます。子プロセスの出力を追跡する場合、JSON モードでは子の出力を標準エラーに分けます。

```sh
devpool queue --json
devpool queue --watch --interval 1 --count 3 --json
```

単発の出力は 1 つの JSON オブジェクトです。監視時は 1 回の観測が 1 行に収まり、上の例では計 3 行を出力します。`machine` にマシンの状態、`running` と `queued` にジョブ、`explain` に待機理由の一覧が入ります。待機中のジョブごとに `wait_code` と `wait_reason` も確認できます。

### 終了コード

子コマンド自身も同じ終了コードを返すことがあります。区別するときは `result "$id" --json` の `state` も確認してください。

| コード | devpool が返す場合の意味 |
| --- | --- |
| 0 | 成功。`--async` の場合は受け付け成功。検査を省略した場合も 0 で、`state` は `skipped` |
| 64 | 引数や設定の誤り |
| 69 | 利用できない機能や実行環境 |
| 70 | 内部エラー、通信の失敗など |
| 75 | 開始できない、キューが満杯、または待たずに問い合わせたジョブが未完了 |
| 76 | 新しい依頼に置き換えられた |
| 77 | 資源不足による緊急停止 |
| 124 | 待機中または実行中のタイムアウト |
| 130 | 取り消し |

## なかなか始まらないとき

1. `devpool queue` と `devpool explain "$id"` で、実行枠、メモリ、CPU、排他条件のどれで待っているか確認します。空き条件を満たす別のジョブが先に進むことがあります。待ち時間が長いジョブは優先度が上がります。
2. `devpool config capacity` で割り当てを、`devpool memory` と `devpool swap` で使用状況を調べます。`WARNING` や `CRITICAL` の間は新規の開始を保留します。`recovery` は安定した観測を待っている状態です。メモリ不足なら、不要な処理を終えるか、テストの並列数を下げます。
3. `devpool status` と `devpool events --limit 10` で前後の変化を確認します。中断したくない処理がある場合は `down` を使わず、不要な ID だけを取り消してください。

予測値と CPU 枠は開始判断に使います。実行中のプロセスのメモリや CPU 使用量がその範囲に収まる保証はありません。
