package manager

import (
	"bytes"
	"strings"
	"testing"

	"2native-ssh-mcp/internal/config"
)

func TestBuildExecScriptWrapsCommand(t *testing.T) {
	script := buildExecScript("echo 'a b'", "PFX_", false)
	for _, want := range []string{
		"setsid -w",
		"perl -e 'setpgrp(0,0); exec @ARGV or die'",
		"'PFX_MCP_PGID'",
		"'PFX_MCP_PID'",
		`exec sh -c -- "$1" </dev/null`,
		"'echo '\\''a b'\\'''",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("script missing %q:\n%s", want, script)
		}
	}
}

func TestBuildExecScriptPTYUsesDevTTY(t *testing.T) {
	script := buildExecScript("echo hi", "PFX_", true)
	if !strings.Contains(script, `exec sh -c -- "$1" </dev/tty`) {
		t.Fatalf("pty script must preserve the TTY on stdin:\n%s", script)
	}
	if strings.Contains(script, "</dev/null") {
		t.Fatalf("pty script must not detach stdin to /dev/null:\n%s", script)
	}
}

func TestPTYExecCommandEncodesScript(t *testing.T) {
	script := "echo hi\n"
	cmd := ptyExecCommand(script)
	if !strings.HasPrefix(cmd, "sh -c 'printf %b \"") || !strings.HasSuffix(cmd, "\" | sh -s'") {
		t.Fatalf("unexpected pty exec command: %s", cmd)
	}
	if strings.ContainsAny(cmd, "\n'") && strings.Count(cmd, "'") != 2 {
		t.Fatalf("pty exec command must contain only the two outer quotes: %s", cmd)
	}
	// Every script byte must be octal-escaped so no single quote or newline
	// from the script can reach the login shell's parser.
	body := strings.TrimSuffix(strings.TrimPrefix(cmd, `sh -c 'printf %b "`), `" | sh -s'`)
	for i := 0; i < len(body); i++ {
		c := body[i]
		if c != '\\' && (c < '0' || c > '7') {
			t.Fatalf("unexpected byte %q in encoded body: %s", c, body)
		}
	}
}

func TestMarkerWriterStripsSplitMarker(t *testing.T) {
	tracker := newMarkerTracker()
	var out bytes.Buffer
	w := newMarkerWriter(tracker, &out)
	marker := tracker.prefixString() + "MCP_PGID 12345\n"
	packets := []string{"login banner", marker[:len(tracker.prefix)/2], marker[len(tracker.prefix)/2:], "hello\n"}
	for _, p := range packets {
		if _, err := w.Write([]byte(p)); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	seen, err := w.Finish()
	if err != nil || !seen {
		t.Fatalf("Finish = %v, %v; want seen", seen, err)
	}
	if got := out.String(); got != "login bannerhello\n" {
		t.Fatalf("output = %q, want banner + user output only", got)
	}
	m, ok := tracker.snapshot()
	if !ok || m.Kind != markerKindPGID || m.PID != 12345 {
		t.Fatalf("marker = %+v, %v", m, ok)
	}
}

func TestMarkerWriterCRLFAndBannerWithoutNewline(t *testing.T) {
	tracker := newMarkerTracker()
	var out bytes.Buffer
	w := newMarkerWriter(tracker, &out)
	in := "banner" + tracker.prefixString() + "MCP_PID 77\r\nbody"
	if _, err := w.Write([]byte(in)); err != nil {
		t.Fatal(err)
	}
	seen, _ := w.Finish()
	if !seen {
		t.Fatal("CRLF marker not recognized")
	}
	if got := out.String(); got != "bannerbody" {
		t.Fatalf("output = %q", got)
	}
	m, _ := tracker.snapshot()
	if m.Kind != markerKindPID || m.PID != 77 {
		t.Fatalf("marker = %+v", m)
	}
}

func TestMarkerWriterIgnoresForgedAndMalformedMarkers(t *testing.T) {
	tracker := newMarkerTracker()
	var out bytes.Buffer
	w := newMarkerWriter(tracker, &out)
	prefix := tracker.prefixString()
	// Malformed line first, then the real marker, then a forged one.
	in := prefix + "MCP_PGID abc\n" +
		prefix + "MCP_PGID 10\n" +
		"user output\n" +
		prefix + "MCP_PGID 999\n"
	if _, err := w.Write([]byte(in)); err != nil {
		t.Fatal(err)
	}
	if seen, _ := w.Finish(); !seen {
		t.Fatal("marker not seen")
	}
	m, _ := tracker.snapshot()
	if m.PID != 10 {
		t.Fatalf("first valid marker must win, got %+v", m)
	}
	if !strings.Contains(out.String(), "user output") || !strings.Contains(out.String(), prefix+"MCP_PGID 999") {
		t.Fatalf("forged marker in output must pass through untouched: %q", out.String())
	}
	if !strings.Contains(out.String(), prefix+"MCP_PGID abc") {
		t.Fatalf("malformed marker should stay in output: %q", out.String())
	}
}

func TestMarkerWriterNoMarkerFlushesOnFinish(t *testing.T) {
	tracker := newMarkerTracker()
	var out bytes.Buffer
	w := newMarkerWriter(tracker, &out)
	if _, err := w.Write([]byte("partial")); err != nil {
		t.Fatal(err)
	}
	seen, err := w.Finish()
	if err != nil || seen {
		t.Fatalf("Finish = %v, %v; want unseen", seen, err)
	}
	if out.String() != "partial" {
		t.Fatalf("held bytes not flushed: %q", out.String())
	}
}

func TestMarkerWriterSiblingStreamSeesMarker(t *testing.T) {
	tracker := newMarkerTracker()
	var out, errOut bytes.Buffer
	ow := newMarkerWriter(tracker, &out)
	ew := newMarkerWriter(tracker, &errOut)
	if _, err := ow.Write([]byte("abcdef")); err != nil {
		t.Fatal(err)
	}
	if _, err := ew.Write([]byte(tracker.prefixString() + "MCP_PGID 5\n")); err != nil {
		t.Fatal(err)
	}
	// The stdout writer notices the marker seen on stderr and releases held bytes.
	if _, err := ow.Write([]byte("ghi")); err != nil {
		t.Fatal(err)
	}
	if out.String() != "abcdefghi" {
		t.Fatalf("stdout = %q", out.String())
	}
	if strings.Contains(errOut.String(), "MCP_PGID") {
		t.Fatalf("stderr marker not stripped: %q", errOut.String())
	}
}

func TestUnconfirmedExecResultWhenNoMarker(t *testing.T) {
	tracker := newMarkerTracker()
	stdout := &limitedBuffer{max: 1024}
	stderr := &limitedBuffer{max: 1024}
	outMarker := newMarkerWriter(tracker, stdout)
	errMarker := newMarkerWriter(tracker, stderr)
	_, _ = outMarker.Write([]byte("hi"))
	_, _ = errMarker.Write([]byte(""))
	res, err := finishExecResult(stdout, stderr, outMarker, errMarker, tracker, nil, &config.SSHConfig{})
	if err == nil {
		t.Fatal("expected unconfirmed error")
	}
	if code := AsToolError(err).Code; code != CodeCommandStartUnconfirmed {
		t.Fatalf("code = %s, want %s", code, CodeCommandStartUnconfirmed)
	}
	if res.Status != StatusStartUnconfirmed || res.ExecutionState != ExecutionUnknown || res.Guidance == "" {
		t.Fatalf("unexpected result: %+v", res)
	}
	if res.ReplaySafe {
		t.Fatal("unconfirmed result must not be replay-safe")
	}
	if res.Stdout != "hi" {
		t.Fatalf("stdout = %q", res.Stdout)
	}
}

func TestFinishExecResultSeenMarkerOK(t *testing.T) {
	tracker := newMarkerTracker()
	stdout := &limitedBuffer{max: 1024}
	stderr := &limitedBuffer{max: 1024}
	outMarker := newMarkerWriter(tracker, stdout)
	errMarker := newMarkerWriter(tracker, stderr)
	_, _ = outMarker.Write([]byte("hello"))
	_, _ = errMarker.Write([]byte(tracker.prefixString() + "MCP_PGID 42\n"))
	res, err := finishExecResult(stdout, stderr, outMarker, errMarker, tracker, nil, &config.SSHConfig{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Status != StatusOK || res.Stdout != "hello" || res.ExitCode != 0 {
		t.Fatalf("unexpected result: %+v", res)
	}
}
