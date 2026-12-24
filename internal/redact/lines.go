package redact

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Session returns a non-secret correlation label, not a reusable credential.
func Session(raw string) string {
	if raw == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(raw))
	return "sid-" + hex.EncodeToString(sum[:8])
}

// Replace the complete line on a hit. In particular, do not continue
// printing JSON values or cookie fragments following a sensitive field.
var sensitiveLine = regexp.MustCompile(`(?i)(authorization|(?:set-)?cookie|bearer|password|passwd|(?:^|\W)pwd\b|credential|secret|token|api[-_]?key|private[-_ ]?key|session[-_]?id|client[-_]?key|database_url|access[-_]?key|(?:^|\W)dsn\b|-----BEGIN|-----END|[a-z0-9+/=_-]{64,})`)

const Omitted = "[devpool: redacted]"

// Line is a best-effort filter, not a guarantee for arbitrary program output.
// It expects a whole record (no embedded newline or terminal control bytes).
func Line(s string) string {
	if !utf8.ValidString(s) || sensitiveLine.MatchString(s) || strings.IndexFunc(s, func(r rune) bool { return unicode.IsControl(r) && r != '\t' }) >= 0 || String(s) != s {
		return Omitted
	}
	return s
}

// Executable deliberately omits arguments from persistent job records.
func Executable(args []string) string {
	if len(args) == 0 {
		return ""
	}
	name := filepath.Base(args[0])
	if len(name) > 128 {
		return Omitted
	}
	return Line(name)
}
