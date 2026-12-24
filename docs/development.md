# 開発とテスト

Go の依存関係は標準ライブラリだけです。macOS 用の CLI は cgo からシステムの SQLite とプロセス情報 API を利用します。ツールチェーンの最小バージョンは [go.mod](../go.mod) にあります。

## macOS での確認

Git、Go、C コンパイラ、Python 3 を PATH から使える状態にします。開発サーバーの結合テストでは、Python でローカルのループバック接続を受け付けます。

```sh
gofmt -l .
go vet ./...
DEVPOOL_TEST_FIXED_MAC=1 go test -count=1 -p 2 -short ./...
DEVPOOL_TEST_FIXED_MAC=1 GOFLAGS=-race go test -count=1 -p 1 -timeout 18m ./...
```

`DEVPOOL_TEST_FIXED_MAC=1` は結合テスト内でビルドする CLI に、[テスト用の計測値](../tests/integration/testdata/mac.go.txt) を適用します。開発中の Mac の負荷でキュー待ち時間が変動するのを防ぎます。インストールした CLI には影響しません。`GOFLAGS=-race` は結合テストがビルドする子プロセスにも適用されます。

ブラウザを使うテストは利用可能なローカルの Chromium などを検出します。Chrome DevTools MCP との接続も試す場合は、`DEVPOOL_TEST_CDT_MCP` にインストール済みの JavaScript エントリーポイントの絶対パスを設定します。Node.js は PATH から探すか、`DEVPOOL_TEST_NODE` に実行ファイルの絶対パスを指定します。利用できない機能のスキップは `go test -v` で確認できます。

### キューの動作だけを調べる

```sh
DEVPOOL_TEST_FIXED_MAC=1 go test -count=1 -v ./tests/integration \
  -run 'TestRunQueueLifecycle|TestRunCustomSideEffectsAreIndependent|TestLatestWinsSupersedes|TestNoQueueBackpressure'
```

実際の計測値で CLI を試すには、次のように実行します。インストール先は変更しません。スクリプトは一時的な保存先の中だけで、64 MiB と見積もった小さなシェルコマンドを実行します。負荷が高く、最初のジョブが 60 秒以内に始まらない場合は、キューと待機理由を表示して終了します。

```sh
mkdir -p bin
go build -trimpath -buildvcs=false -o bin/devpool ./cmd/devpool
DEVPOOL_BIN="$PWD/bin/devpool" ./examples/queue.sh
```

## スケジューラーを単体で利用する

Go パッケージと `devpool-plan` は cgo なしで使えます。マシンの情報は呼び出し側が用意します。次のコマンドはジョブを起動しません。

```sh
CGO_ENABLED=0 go test . ./cmd/devpool-plan ./internal/scheduler ./internal/capacity
CGO_ENABLED=0 go run ./cmd/devpool-plan < examples/snapshot.json
CGO_ENABLED=0 go run ./examples/consumer
```

[入力例](../examples/snapshot.json) はメモリ 8,192 MiB、使用中 2,048 MiB のホストに、各 3,072 MiB のジョブを 2 件投入します。通常予算は 5,120 MiB です。最初のジョブを開始すると、2 件目は 1,024 MiB 不足して待機します。`waiting` の `reason` は `memory_budget` になります。`devpool-plan` は待機や拒否があっても判定できれば終了コード 0 を返します。入力エラーは 2、入出力エラーは 1 です。

[Go の利用例](../examples/consumer/main.go) では 1 プロセス内で `Pool` を共有します。

1. `devpool.New` で予算と並列数を決め、`Submit` で要求のチケットを取得します。
2. `Schedule` に観測時刻、メモリ、CPU 情報、負荷状態を渡します。返された `Start` のジョブだけを呼び出し側で起動します。
3. プロセスの終了を確認してから `Finish` を呼び、次の観測値で再度 `Schedule` を実行します。
4. 待機中の依頼を取り下げる場合は `Cancel`、実行中の購読をやめる場合は `Detach` を使います。実際のプロセス管理は呼び出し側が担当します。

[公開型](../devpool.go)、[投入と終了処理](../pool.go)、[開始判断](../schedule.go) に入力の制約や状態の説明があります。複数プロセスで実行枠を共有する場合は [CLI](../README.md) を利用してください。

## 変更を共有する前に

テストには架空のプロジェクト名、合成データ、一時ディレクトリを使います。実際の設定、コマンド履歴、ブラウザプロファイル、端末の出力やビルドしたバイナリを追加しないでください。`git diff --cached --check` と `git diff --cached --stat` で対象を確認します。
