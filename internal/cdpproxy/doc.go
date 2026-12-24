// Package cdpproxy は、daemon が 1 つだけ起動する管理ブラウザ（--remote-debugging-pipe 接続）を、
// 複数の MCP セッション（Claude Code / Codex の chrome-devtools-mcp など）で安全に共有するための
// セッション単位の CDP プロキシ。
//
// 構成:
//   - Hub: 上流ブラウザ 1 つにつき 1 つ。上流の Target discovery / flatten 自動アタッチを一度だけ有効にし、
//     届いたメッセージを Session ごとに振り分ける。ブラウザがクラッシュ・リサイクルされたら Rebind で
//     新しいブラウザにつなぎ直す（クライアントの WebSocket 接続は維持される）。
//   - Session: MCP セッション 1 つにつき 1 つ。127.0.0.1 のランダムなポートで待ち受け、
//     そのセッションのブラウザコンテキストとターゲットだけを見せる。
//
// 接続方法の決定（/json/version について）:
//
// Puppeteer は --browserUrl を受け取ると、その URL のパスの末尾に /json/version を付けて GET し、
// 応答の webSocketDebuggerUrl に接続する（chrome-devtools-mcp v1.16.0 同梱の Puppeteer で確認）。
// そこで発見用エンドポイントもトークンを必須にし、/<token>/json/version だけを返す
// （Endpoint.HTTPURL = http://127.0.0.1:PORT/<token> を --browserUrl に渡せば動く）。トークンなしの
// /json/version、/json/list などはすべて 404 にする。トークンを知っている者は WebSocket URL も
// 組み立てられるので、この発見用エンドポイントは新たな情報を漏らさない。
// 推奨は chrome-devtools-mcp に --wsEndpoint で Endpoint.WSURL を渡す方法で、その場合は
// SessionOptions.DisableHTTPDiscovery で発見用エンドポイントを完全に無効にできる。
// どちらの経路でも Host は 127.0.0.1 / localhost と自ポートのみ（DNS リバインディング対策、違反は 403）、
// Origin は無いかループバックのみ（違反は 403）、パスとトークンが一致しなければ 404。
//
// 上流 id の範囲:
//
// 同じパイプを daemon 自身も使うため、Hub は IDAllocator（既定は 1<<30 から始まる RangeAllocator）で
// 上流 id を払い出し、クライアントの id は応答時に元へ戻す。daemon 自身のコマンドは 1<<30 未満の id を
// 使うこと。Hub は自分が払い出していない id の応答を無視する。
//
// 隔離の範囲と制限:
//   - ブラウザレベル（sessionId なし）のメソッドは許可リスト方式。Target.* の主要メソッドは書き換え・
//     所有確認を行い、Browser.close はこの Session のコンテキスト破棄に置き換える。Tracing / SystemInfo /
//     Target.exposeDevToolsProtocol / Security.setIgnoreCertificateErrors など他の Session に影響しうるものは
//     "not permitted through devpool proxy" で拒否する。
//   - sessionId 付きのメソッドは、その CDP セッションが自分の Session のものなら原則そのまま通す。
//     ただしページセッション上の Storage.getCookies / setCookies / clearCookies は、Chrome が
//     browserContextId を受け付けず省略時は Chrome 本来の既定コンテキストを対象にするため、ブラウザレベルの
//     呼び出しに置き換えて Session の既定コンテキストを指定する（応答は元の sessionId で返す）。
//     ページセッション上の Tracing（パフォーマンス計測）は通すため、トレースには他の Session の
//     プロセス情報が含まれうる（同一ユーザーのエージェント間の誤操作防止が目的で、悪意ある相手からの
//     完全な隔離は目指さない）。
//   - ブラウザレベルの自動アタッチは flatten モードのみ対応する。上流は tab 経由でページをつなぐ
//     （Puppeteer と同じ）。tab を除外して page を直接求めるクライアントには、page の作成時に明示的に
//     アタッチして届ける（この場合 waitForDebuggerOnStart による停止開始は効かない）。
//   - params は cookie やトークンを含みうるため、ログにはメソッド名だけを出す。
package cdpproxy
