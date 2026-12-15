package manager

import (
	"strings"
	"testing"
)

func TestRedactStreamHoldsSplitSecret(t *testing.T) {
	var rs redactStream
	if got := rs.Feed("password=abc", false); got != "" {
		t.Fatalf("partial line must be withheld, got %q", got)
	}
	got := rs.Feed("def\nnext\n", false)
	if strings.Contains(got, "abcdef") || strings.Contains(got, "def") {
		t.Fatalf("split secret leaked: %q", got)
	}
	if !strings.Contains(got, "password=[REDACTED]\nnext\n") {
		t.Fatalf("unexpected redacted output: %q", got)
	}
}

func TestRedactStreamMasksSplitPEMBlock(t *testing.T) {
	var rs redactStream
	parts := []string{
		"before\n-----BEGIN RSA PRIVATE KEY-----\nAA",
		"BBCC\n-----END RSA PRIVATE KEY-----\nafter\n",
	}
	var out strings.Builder
	for i, p := range parts {
		out.WriteString(rs.Feed(p, i == len(parts)-1))
	}
	got := out.String()
	if strings.Contains(got, "AABBCC") || strings.Contains(got, "BEGIN RSA") {
		t.Fatalf("PEM body leaked: %q", got)
	}
	if !strings.Contains(got, "[REDACTED PEM BLOCK]") || !strings.Contains(got, "after") {
		t.Fatalf("expected placeholder and trailing text, got %q", got)
	}
}

func TestRedactStreamMasksUnterminatedPEMAtFinal(t *testing.T) {
	var rs redactStream
	out := rs.Feed("-----BEGIN OPENSSH PRIVATE KEY-----\nsecretbody", false)
	out += rs.Feed("", true)
	if strings.Contains(out, "secretbody") || strings.Contains(out, "BEGIN OPENSSH") {
		t.Fatalf("unterminated PEM leaked: %q", out)
	}
	if !strings.Contains(out, "[REDACTED PEM BLOCK]") {
		t.Fatalf("missing placeholder: %q", out)
	}
}

func TestRedactStreamMasksOversizedLine(t *testing.T) {
	var rs redactStream
	line := strings.Repeat("x", maxStatefulLineBytes+10)
	if got := rs.Feed(line, false); got != "" {
		t.Fatalf("oversized line must not emit early: %q", got[:min(len(got), 40)])
	}
	got := rs.Feed("\n", false)
	if !strings.Contains(got, "[REDACTED: line too long]\n") || strings.Contains(got, "xxxx") {
		t.Fatalf("oversized line not masked: %q", got)
	}
}

func TestUTF8StreamHoldsSplitRune(t *testing.T) {
	// "中" is 3 bytes 0xE4 0xB8 0xAD.
	src := "a中b"
	first := src[:2] // 'a' plus first byte of 中
	second := src[2:]
	var us utf8Stream
	got := us.Feed(first, false)
	if got != "a" {
		t.Fatalf("split rune bytes must be withheld, got %q", got)
	}
	got += us.Feed(second, false)
	if got != "a中b" {
		t.Fatalf("reassembled = %q, want %q", got, "a中b")
	}
}

func TestSplitIncompleteUTF8LeavesCompleteAndInvalid(t *testing.T) {
	complete := []byte("ok中")
	emit, hold := splitIncompleteUTF8(complete)
	if string(emit) != "ok中" || len(hold) != 0 {
		t.Fatalf("complete input: emit=%q hold=%q", emit, hold)
	}
	invalid := []byte{0xff, 'a'}
	emit, hold = splitIncompleteUTF8(invalid)
	if len(emit) != 2 || len(hold) != 0 {
		t.Fatalf("invalid input should pass through unchanged: emit=%v hold=%v", emit, hold)
	}
}
