// Package redact はコマンドラインや URL に含まれる秘密情報をマスクする。
// ログ・レポート・JSON 出力の前に必ず通す。
package redact

import (
	"net/url"
	"regexp"
	"strings"
)

const mask = "***"

var (
	// --token=xxx, --password xxx, --api-key=xxx など
	flagPattern = regexp.MustCompile(`(?i)^(--?[a-z0-9_.-]*(token|secret|password|passwd|pwd|apikey|api-key|api_key|auth|credential|private[-_]?key|session|cookie|bearer)[a-z0-9_.-]*)(=)(.+)$`)
	flagName    = regexp.MustCompile(`(?i)^--?[a-z0-9_.-]*(token|secret|password|passwd|pwd|apikey|api-key|api_key|auth|credential|private[-_]?key|session|cookie|bearer)[a-z0-9_.-]*$`)
	// FOO_TOKEN=xxx のような環境変数代入
	envPattern = regexp.MustCompile(`(?i)^([A-Z0-9_]*(TOKEN|SECRET|PASSWORD|PASSWD|PWD|APIKEY|API_KEY|AUTH|CREDENTIAL|PRIVATE_KEY|SESSION|COOKIE|DATABASE_URL|DSN|ACCESS_KEY)[A-Z0-9_]*)=(.+)$`)
	// よく知られたトークン形式
	tokenPatterns = []*regexp.Regexp{
		regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{20,}`),
		regexp.MustCompile(`github_pat_[A-Za-z0-9_]{20,}`),
		regexp.MustCompile(`sk-[A-Za-z0-9_-]{20,}`),
		regexp.MustCompile(`xox[abposr]-[A-Za-z0-9-]{10,}`),
		regexp.MustCompile(`AKIA[0-9A-Z]{16}`),
		regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._~+/=-]{8,}`),
		regexp.MustCompile(`eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{5,}`), // JWT
	}
	// scheme://user:pass@host
	userinfoPattern = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)([^/\s:@]+):([^/\s@]+)@`)
	// ?token=xxx&
	queryPattern = regexp.MustCompile(`(?i)([?&](?:token|access_token|key|api_key|apikey|secret|password|sig|signature|auth)=)[^&\s]+`)
)

// Arg は 1 つの引数をマスクする。
func Arg(a string) string {
	if m := flagPattern.FindStringSubmatch(a); m != nil {
		return m[1] + "=" + mask
	}
	if m := envPattern.FindStringSubmatch(a); m != nil {
		return m[1] + "=" + mask
	}
	return String(a)
}

// Args は引数列をマスクする。`--token xxx` のように値が次の引数にある場合も扱う。
func Args(args []string) []string {
	out := make([]string, len(args))
	maskNext := false
	for i, a := range args {
		if maskNext {
			out[i] = mask
			maskNext = false
			continue
		}
		if flagName.MatchString(a) && !strings.Contains(a, "=") {
			out[i] = a
			maskNext = true
			continue
		}
		out[i] = Arg(a)
	}
	return out
}

// String は自由形式の文字列からトークンらしき部分をマスクする。
func String(s string) string {
	s = userinfoPattern.ReplaceAllString(s, "${1}${2}:"+mask+"@")
	s = queryPattern.ReplaceAllString(s, "${1}"+mask)
	for _, p := range tokenPatterns {
		s = p.ReplaceAllString(s, mask)
	}
	return s
}

// CommandLine は引数列をマスクして 1 行に連結する。
func CommandLine(args []string, max int) string {
	s := strings.Join(Args(args), " ")
	if max > 0 && len(s) > max {
		s = s[:max] + "…"
	}
	return s
}

// URL は URL の userinfo とクエリの秘密をマスクする。
func URL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return String(raw)
	}
	if u.User != nil {
		if _, has := u.User.Password(); has {
			u.User = url.UserPassword(u.User.Username(), mask)
		}
	}
	return String(u.String())
}

// IsSecretEnvName は環境変数名が秘密情報らしいか。
func IsSecretEnvName(name string) bool {
	return envPattern.MatchString(name + "=x")
}
