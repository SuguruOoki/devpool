# 設定と運用

## 保存先

既定のルートは `~/.devpool` です。変更する場合はインストール前に `export DEVPOOL_HOME="$HOME/.devpool-local"` のように指定し、以降のターミナルでも同じ値を使います。専用の絶対パスを選び、共有ディレクトリやリポジトリの中は避けてください。保存先ごとにデーモンが起動し、別の保存先のキューとは実行枠を共有しません。

| ルートからの相対パス | 内容 |
| --- | --- |
| `bin/devpool` | CLI とデーモンを兼ねる実行ファイル |
| `config/config.yaml` | マシンごとの設定 |
| `config/projects/*.yaml` | 登録したプロジェクトの設定 |
| `share/run` | ロック、PID、通信ソケット。パスが長い場合はソケットを一時領域に作成 |
| `share/state.db` | SQLite 形式のジョブ履歴と実行状態 |
| `share/logs` | デーモンのログと、明示的に有効にした保存ログ |
| `share/snapshots`、`share/sandboxes` | 検証するファイルとその作業コピー |
| `share/browser`、`share/artifacts` | 管理ブラウザのプロファイルと成果物 |

`./scripts/install.sh --binary-only` は実行ファイルだけを配置します。`devpool init` で設定を作成できます。更新時に設定を維持するには `--force` を付けずに実行します。

## 実行枠とメモリ

```sh
devpool config show
devpool config capacity
devpool config reserve 15% --dry-run
```

`config capacity` で自動計算値と現在の設定を比較できます。設定を変更する場合は [設定例](../configs/portable.example.yaml) から必要な項目だけを選んでください。予備メモリは `devpool config reserve 15%` などで変更でき、`devpool config reserve --reset` で自動計算に戻せます。

```yaml
resources:
  heavy_job_concurrency: 1
  build_concurrency: 1
  unit_test_workers: 1
scheduler:
  max_queue: 64
  default_timeout_seconds: 3600
estimates_mb:
  build: 4096
  unit-test: 3000
```

上の例は全体設定の一部です。同じキーがあれば既存の値を編集します。メモリ予測の単位は MiB です。最初は既定値を使い、必要に応じて `devpool history` の実測ピークと比較してください。設定ファイルを手で変更した場合は、作業の完了を確認してから `devpool down` と `devpool up` で読み直せます。

## 独自のコマンドを登録する

たとえば `make test` を実行するプロジェクト用に、自分の設定ファイル `$HOME/make-project.yaml` を用意します。

```yaml
name: sample
default_mode: inplace
package_roots: ["."]
kinds:
  unit-test:
    command: [make, test]
    dir: .
    estimate_mb: 1024
```

未登録の対象リポジトリに移動して内容を確認します。

```sh
devpool project add sample --template-file "$HOME/make-project.yaml" --dry-run
devpool project add sample --template-file "$HOME/make-project.yaml"
devpool test --dry-run
devpool test
```

- 別の場所から指定する場合は `--root /path/to/repo` を使います。プロジェクト名と Git 共通ディレクトリは登録時に決まります。リモート URL による照合は登録時に取り除きます。
- 登録済みのプロジェクトを変更するときは、`config/projects/sample.yaml` を編集します。同じリポジトリで `project add` を繰り返しても既存の設定は変更されません。
- `command` は実行ファイルと引数の配列です。`dir` はリポジトリルートからの相対パスです。外部のテンプレートは中身を確認し、信頼できるものだけを使ってください。
- `default_mode: inplace` は元の作業場所に出力を書き込みます。`sandbox` は投入時の Git 作業ツリーから検証用のコピーを作ります。ステージ前の変更や除外されていない未追跡ファイルも対象です。コピー内の生成物は元の作業場所に書き戻しません。
- Go テンプレートはルートの 1 モジュール向けで、`GOPROXY=off`、`GOWORK=off`、`GOTOOLCHAIN=local` を使用します。必要なモジュールと Go は先に用意します。pnpm と Vite のテンプレートは導入済みの依存関係を利用します。テストコマンドは監視を続けず、実行後に終了する設定にします。

## 任意の連携

- Vite テンプレートでは `devpool preview` で開発サーバーを起動し、`devpool release` で利用を終えます。`devpool servers` で管理状況を確認できます。単一アプリのルートで実行する構成を想定しています。
- エージェント連携を試す場合は `devpool agent codex --dry-run` や `devpool agent claude --dry-run` で起動内容を確認します。`devpool agent codex` などで起動すると、そのプロセスの PATH に専用のラッパーを加えます。
- 永続的な設定変更は任意です。`devpool integrate status` と `devpool integrate plan` で対象と差分を確認してください。`apply` と `revert` は `--yes` を付けると変更を実施します。通常の `run` とキュー管理には不要です。
- 管理ブラウザを使うには対応ブラウザを別途用意し、`devpool browser doctor` で確認します。`devpool browser status` で利用状況を確認できます。

## ログとデータの扱い

`run` は現在のユーザー権限で実行します。`inplace` では呼び出し側の環境を子プロセスに引き継ぎます。`sandbox` もファイルの作業コピーを分ける機能です。ネットワーク、ホームディレクトリ、外部サービスへのアクセスは子プロセスの権限や設定に依存します。信頼できるコマンドだけを実行してください。

既定の `logs.mode: memory` では、マスク処理をした出力をジョブあたり最大 64 KiB、直近 32 件までメモリに保持します。デーモン終了後はこの出力を読めません。終了状態と終了コードは履歴から取得できます。出力の保持を止めるには `logs.mode: "off"`、マスク処理後の出力をディスクにも残すには `logs.mode: redacted` を指定します。

ライブ出力、履歴、診断、スナップショット、画面の成果物にはパスやコード、機密情報が含まれる場合があります。自動マスクには限界があります。引数に秘密の値を直接書かず、保存先を Git に追加せず、出力を共有する前には内容を確認してください。

## 更新と削除

更新前に `devpool queue` で実行中と待機中のジョブがなくなったことを確認し、管理中のサーバーやブラウザを止めてよいタイミングで実行します。

```sh
devpool down
git pull --ff-only
./scripts/install.sh
devpool version
```

`git pull` とインストールは devpool の clone 先で実行します。古い作業コピーやログは `devpool cleanup --dry-run` で対象を確認してから `devpool cleanup` で整理できます。

削除前には `devpool uninstall --dry-run` で対象を確認します。`devpool uninstall` は管理対象を停止し、適用済みの連携を復元して実行ファイルを取り除きます。設定と履歴は残ります。専用ディレクトリ内の設定、状態、キャッシュも削除するときは、先に `devpool uninstall --purge --dry-run` を確認してから `devpool uninstall --purge` を実行します。シェル設定に手動で追加した PATH は自分で取り除いてください。
