package manager

import (
	"regexp"
	"strings"
)

var (
	bearerTokenPattern = regexp.MustCompile(`(?i)(Bearer\s+)[A-Za-z0-9\-._~+/]+=*`)
	pemBlockPattern    = regexp.MustCompile(`-----BEGIN [A-Z ]+-----[\s\S]*?-----END [A-Z ]+-----`)
	// passwordKVPattern is kept only as the semantic reference for the
	// hand-rolled redactKV scanner and its differential test.
	passwordKVPattern = regexp.MustCompile(`(?i)(password|passwd|pwd|secret|token|api[_-]?key)\s*[:=]\s*\S+`)
)

const redactedPlaceholder = "[REDACTED]"

// Redaction is opt-in (config redactSecrets) because scanning secret-bearing
// output is inherently expensive. When it is enabled, a cheap single-pass
// anchor pre-scan gates each regex so a pattern only runs when its own anchor
// occurred, and the hottest pattern (keyword=value) uses a byte scanner that
// is byte-for-byte equivalent to the regex but ~30x faster.

// Anchor classes. Any match of a redaction pattern must contain the class
// anchor (compared ASCII-case-insensitively — a superset of the case-sensitive
// PEM pattern), so output that trips no anchor cannot hold a secret.
const (
	anchorBearer = 1 << iota
	anchorPEM
	anchorKV
	anchorAny = anchorBearer | anchorPEM | anchorKV
)

var (
	bearerAnchors = []string{"bearer"}
	pemAnchors    = []string{"begin "}
	kvAnchors     = []string{"password", "passwd", "pwd", "secret", "token", "apikey", "api_key", "api-key"}
	// kvKeywords mirrors the passwordKVPattern alternation order; at any
	// position the keywords are mutually prefix-exclusive, so first match
	// wins exactly like the regex alternation.
	kvKeywords = []string{"password", "passwd", "pwd", "secret", "token", "apikey", "api_key", "api-key"}
)

var asciiFoldTable = func() [256]byte {
	var t [256]byte
	for b := 0; b < 256; b++ {
		if b >= 'A' && b <= 'Z' {
			t[b] = byte(b | 0x20)
		} else {
			t[b] = byte(b)
		}
	}
	return t
}()

// anchorFirstMask is indexed by the raw byte (both ASCII cases are marked),
// so hot scans avoid a fold conversion per input byte.
var anchorFirstMask = func() [256]byte {
	var t [256]byte
	for b := 0; b < 256; b++ {
		folded := asciiFoldTable[b]
		for _, a := range bearerAnchors {
			if a[0] == folded {
				t[b] |= anchorBearer
			}
		}
		for _, a := range pemAnchors {
			if a[0] == folded {
				t[b] |= anchorPEM
			}
		}
		for _, a := range kvAnchors {
			if a[0] == folded {
				t[b] |= anchorKV
			}
		}
	}
	return t
}()

// kvByFirst groups the kv keywords by every raw first byte that folds to
// their first letter, so a candidate position only compares against the 1-3
// keywords it could actually start.
var kvByFirst = func() [256][]string {
	var t [256][]string
	for b := 0; b < 256; b++ {
		folded := asciiFoldTable[b]
		for _, kw := range kvKeywords {
			if kw[0] == folded {
				t[b] = append(t[b], kw)
			}
		}
	}
	return t
}()

// kvSecondAllowed marks folded second bytes that can follow a kv keyword's
// first byte; most candidate positions in ordinary output are rejected before
// touching kvByFirst's keyword list.
var kvSecondAllowed = func() [256]bool {
	var t [256]bool
	for _, kw := range kvKeywords {
		t[asciiFoldTable[kw[1]]] = true
	}
	return t
}()

func hasASCIIPrefixFold(s string, at int, want string) bool {
	if at < 0 || len(s)-at < len(want) {
		return false
	}
	for j := 0; j < len(want); j++ {
		if asciiFoldTable[s[at+j]] != want[j] {
			return false
		}
	}
	return true
}

// kvKeywordLenAt returns the length of the kv keyword starting at s[at],
// matching ASCII-case-insensitively in kvKeywords alternation order; 0 when
// none matches.
func kvKeywordLenAt(s string, at int) int {
	if at >= len(s) {
		return 0
	}
	kws := kvByFirst[s[at]]
	if len(kws) == 0 || at+1 >= len(s) || !kvSecondAllowed[asciiFoldTable[s[at+1]]] {
		return 0
	}
	second := asciiFoldTable[s[at+1]]
	for _, kw := range kws {
		if len(s)-at < len(kw) || second != kw[1] {
			continue
		}
		if hasASCIIPrefixFold(s, at+2, kw[2:]) {
			return len(kw)
		}
	}
	return 0
}

// scanSecretAnchors reports which redaction anchor classes occur in s with a
// single linear pass. It is a superset check: a clear class guarantees its
// regex cannot match, so the expensive scan is skipped for that pattern.
// Classes already found are not re-checked, so anchor-dense output does not
// pay repeated keyword comparisons.
func scanSecretAnchors(s string) int {
	mask := 0
	for i := 0; i < len(s); i++ {
		m := anchorFirstMask[s[i]] &^ byte(mask)
		if m == 0 {
			continue
		}
		if m&anchorBearer != 0 && hasASCIIPrefixFold(s, i+1, "earer") {
			mask |= anchorBearer
		}
		if m&anchorPEM != 0 && hasASCIIPrefixFold(s, i+1, "egin ") {
			mask |= anchorPEM
		}
		if m&anchorKV != 0 && kvKeywordLenAt(s, i) != 0 {
			mask |= anchorKV
		}
		if mask == anchorAny {
			return mask
		}
	}
	return mask
}

// outputMayContainSecrets is a superset check: false guarantees that no
// redaction regex could match.
func outputMayContainSecrets(s string) bool {
	return scanSecretAnchors(s) != 0
}

// RedactSensitiveOutput masks common secret patterns before returning command
// output to the MCP client.
func RedactSensitiveOutput(s string) string {
	if s == "" {
		return s
	}
	anchors := scanSecretAnchors(s)
	if anchors == 0 {
		return s
	}
	out := s
	if anchors&anchorBearer != 0 {
		out = bearerTokenPattern.ReplaceAllString(out, "${1}"+redactedPlaceholder)
	}
	if anchors&anchorPEM != 0 {
		out = pemBlockPattern.ReplaceAllString(out, "[REDACTED PEM BLOCK]")
	}
	if anchors&anchorKV != 0 {
		out = redactKV(out)
	}
	return out
}

// isRegexSpace matches the Go regexp \s class: [\t\n\f\r ] (ASCII only).
func isRegexSpace(c byte) bool {
	switch c {
	case '\t', '\n', '\f', '\r', ' ':
		return true
	}
	return false
}

// redactKV rewrites keyword<space>*[:=]<space>*value runs to
// "keyword=[REDACTED]", byte-for-byte equivalent to
// passwordKVPattern.ReplaceAllString(s, "${1}="+redactedPlaceholder) for
// ASCII input (guarded by a differential test). Accepted divergence: the
// regex's (?i) also folds a few non-ASCII letters (e.g. the Kelvin sign for
// 'k'), which the ASCII-only scanner does not match — irrelevant for real
// credentials.
func redactKV(s string) string {
	var b strings.Builder
	wrote := 0
	for i := 0; i < len(s); {
		if anchorFirstMask[s[i]]&anchorKV == 0 {
			i++
			continue
		}
		klen := kvKeywordLenAt(s, i)
		if klen == 0 {
			i++
			continue
		}
		j := i + klen
		for j < len(s) && isRegexSpace(s[j]) {
			j++
		}
		if j >= len(s) || (s[j] != ':' && s[j] != '=') {
			i++
			continue
		}
		j++ // the [:=]
		for j < len(s) && isRegexSpace(s[j]) {
			j++
		}
		valueStart := j
		for j < len(s) && !isRegexSpace(s[j]) {
			j++
		}
		if j == valueStart {
			i++ // \S+ needs at least one byte; no value here
			continue
		}
		if wrote == 0 {
			b.Grow(len(s))
		}
		b.WriteString(s[wrote:i])
		b.WriteString(s[i : i+klen])
		b.WriteByte('=')
		b.WriteString(redactedPlaceholder)
		wrote = j
		i = j
	}
	if wrote == 0 {
		return s
	}
	b.WriteString(s[wrote:])
	return b.String()
}

// redactCommandOutput applies redaction to stdout/stderr sections.
func redactCommandOutput(stdout, stderr string) (string, string) {
	return RedactSensitiveOutput(stdout), RedactSensitiveOutput(stderr)
}
