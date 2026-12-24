package shim

import (
	"strconv"
	"strings"

	"github.com/SuguruOoki/devpool/internal/core"
)

// EnvShimDepth はシムを通った回数。素通しで本物の pnpm を起動するときに 1 増やして渡す。
// PATH の設定ミスなどでシム → ラッパー → シムと循環したときに検知するために使う。
const EnvShimDepth = "DEVPOOL_SHIM_DEPTH"

// MaxShimDepth はシムの入れ子の上限。これを超えたらシムは実行せずにエラーにするべき。
//
// 深さは循環だけでなく、正当な入れ子でも増える。既存のラッパーは本物の pnpm を探すときだけ
// ~/.local/bin を PATH から外し、exec する本物の pnpm には元の PATH を渡す。そのため pnpm-shim の適用後は、
// スクリプトの中の pnpm（pnpm run a → pnpm run b → pnpm exec c のような連鎖や turbo 経由の pnpm run）も
// 毎回シムを通り、深さが 1 ずつ増える。上限を小さくすると正当な入れ子が拒否されるため、余裕を持たせる。
// 循環した場合も 1 回の往復はプロセスの exec だけなので、この上限まで回っても負荷は小さい。
const MaxShimDepth = 8

// DefaultAgentMarkers は AI エージェントのシェルを示す環境変数（ヒューリスティック）。
// 末尾が "*" のものは接頭辞一致。
//   - CLAUDECODE: Claude Code の Bash ツールが 1 を設定する
//   - ORCA_AGENT_SESSION_ID: Orca が起動したエージェントのセッション
//   - CODEX_THREAD_ID: Codex のシェル
//   - CODEX_SANDBOX*: Codex のサンドボックス内（CODEX_SANDBOX, CODEX_SANDBOX_NETWORK_DISABLED など）
var DefaultAgentMarkers = []string{"CLAUDECODE", "ORCA_AGENT_SESSION_ID", "CODEX_THREAD_ID", "CODEX_SANDBOX*"}

// InterceptConfig は横取りの条件。ゼロ値で既定の動作（有効・既定のマーカー）になる。
type InterceptConfig struct {
	// Disabled は設定（agents.intercept_pnpm=false など）で横取りを止める。
	Disabled bool
	// AgentMarkers はエージェントのシェルを示す環境変数名。nil なら DefaultAgentMarkers。
	AgentMarkers []string
}

// ShouldIntercept はシムが pnpm を横取りしてよいかを返す。
//
// 横取りするのは次をすべて満たすときだけ:
//   - DEVPOOL_DISABLE が 1 / true / yes でない
//   - devpool のジョブの内側ではない（DEVPOOL_ACTIVE / DEVPOOL_JOB_ID が無い。再入防止）
//   - シムの素通しの連鎖の内側ではない（DEVPOOL_SHIM_DEPTH が 0）
//   - DEVPOOL_AGENT が設定されている、またはエージェントのマーカー環境変数がある
//
// 人間の端末（マーカーが無い）では素通しする。
func ShouldIntercept(env map[string]string, cfg InterceptConfig) (bool, string) {
	if cfg.Disabled {
		return false, "設定で横取りが無効"
	}
	if DisabledByEnv(env) {
		return false, core.EnvDisable + " が設定されている"
	}
	if env[core.EnvActive] != "" {
		return false, "devpool のジョブの内側（" + core.EnvActive + "）"
	}
	if env[core.EnvJobID] != "" {
		return false, "devpool のジョブの内側（" + core.EnvJobID + "）"
	}
	if ShimDepth(env) > 0 {
		return false, "シムの素通しの連鎖の内側（" + EnvShimDepth + "）"
	}
	if v := env[core.EnvAgent]; v != "" {
		return true, core.EnvAgent + "=" + v
	}
	markers := cfg.AgentMarkers
	if markers == nil {
		markers = DefaultAgentMarkers
	}
	for _, m := range markers {
		if name, ok := matchMarker(env, m); ok {
			return true, "エージェントのマーカー " + name
		}
	}
	return false, "エージェントのマーカーが無い（人間の端末とみなす）"
}

func matchMarker(env map[string]string, marker string) (string, bool) {
	if prefix, ok := strings.CutSuffix(marker, "*"); ok {
		for k, v := range env {
			if strings.HasPrefix(k, prefix) && v != "" {
				return k, true
			}
		}
		return "", false
	}
	if env[marker] != "" {
		return marker, true
	}
	return "", false
}

func DisabledByEnv(env map[string]string) bool { return truthy(env[core.EnvDisable]) }

func truthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// ShimDepth は DEVPOOL_SHIM_DEPTH の値（不正・未設定なら 0）。
func ShimDepth(env map[string]string) int {
	n, err := strconv.Atoi(strings.TrimSpace(env[EnvShimDepth]))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// AgentFromEnv は環境変数からエージェント名とセッション ID を推定する。
//
// 優先順位:
//  1. DEVPOOL_AGENT / DEVPOOL_SESSION（devpool agent が設定する）
//  2. CODEX_THREAD_ID → ("codex", スレッド ID)
//  3. CLAUDECODE → ("claude", CLAUDE_CODE_SESSION_ID、無ければ ORCA_AGENT_SESSION_ID)
//  4. ORCA_AGENT_SESSION_ID のみ → ("orca", セッション ID)
//
// Codex と Claude Code が入れ子で起動された場合は環境変数が両方残るため、どちらが内側かは判別できない（Codex を優先する）。
func AgentFromEnv(env map[string]string) (agent, session string) {
	if a := env[core.EnvAgent]; a != "" {
		s := env[core.EnvSession]
		if s == "" {
			s = firstNonEmpty(env["CODEX_THREAD_ID"], env["CLAUDE_CODE_SESSION_ID"], env["ORCA_AGENT_SESSION_ID"])
		}
		return a, s
	}
	if t := env["CODEX_THREAD_ID"]; t != "" {
		return "codex", t
	}
	if env["CLAUDECODE"] != "" {
		return "claude", firstNonEmpty(env["CLAUDE_CODE_SESSION_ID"], env["ORCA_AGENT_SESSION_ID"])
	}
	if s := env["ORCA_AGENT_SESSION_ID"]; s != "" {
		return "orca", s
	}
	for k, v := range env {
		if strings.HasPrefix(k, "CODEX_SANDBOX") && v != "" {
			return "codex", ""
		}
	}
	return "", ""
}

func firstNonEmpty(xs ...string) string {
	for _, x := range xs {
		if x != "" {
			return x
		}
	}
	return ""
}

// EnvMap は os.Environ() 形式（KEY=VALUE）を map にする。同じキーは後勝ち。
func EnvMap(environ []string) map[string]string {
	m := make(map[string]string, len(environ))
	for _, kv := range environ {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		m[k] = v
	}
	return m
}
