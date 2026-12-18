package manager

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Start markers confirm that the POSIX sh wrapper actually ran before the
// user command. The wrapper prints "<random-prefix>MCP_PGID <pid>" or
// "<random-prefix>MCP_PID <pid>" on stderr; the marker is stripped from the
// visible output and supplies the process target used by timeout cleanup.
const (
	markerKindPGID = "PGID"
	markerKindPID  = "PID"

	markerPGIDToken = "MCP_PGID "
	markerPIDToken  = "MCP_PID "
)

type startMarker struct {
	Kind string // markerKindPGID or markerKindPID
	PID  int
}

type markerTracker struct {
	prefix []byte
	mu     sync.Mutex
	seen   bool
	marker startMarker
}

func newMarkerTracker() *markerTracker {
	// 16 random bytes make the prefix unpredictable to the remote command;
	// hex keeps the shell token free of quoting characters.
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand never fails on supported platforms; keep the fallback
		// deterministic enough to remain usable in tests.
		binary.LittleEndian.PutUint64(b[:8], uint64(time.Now().UnixNano()))
	}
	return &markerTracker{prefix: []byte("mcp_" + fmt.Sprintf("%x", b[:]) + "_")}
}

func (t *markerTracker) prefixString() string { return string(t.prefix) }

func (t *markerTracker) set(m startMarker) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.seen {
		t.seen = true
		t.marker = m
	}
}

func (t *markerTracker) snapshot() (startMarker, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.marker, t.seen
}

func (t *markerTracker) isSeen() bool {
	_, seen := t.snapshot()
	return seen
}

// markerWriter removes the first valid start marker from a byte stream.
// It tolerates a marker split across SSH packets, login banners before it
// (even without a trailing newline), and CRLF translation when a PTY is
// enabled. After the marker, all bytes pass through untouched.
//
// When the marker was already seen on a sibling stream (PTY sessions can
// merge or split streams), buffered bytes switch to passthrough on the next
// write instead of waiting for Finish.
type markerWriter struct {
	tracker *markerTracker
	rest    io.Writer
	mu      sync.Mutex
	buf     []byte
	done    bool
}

func newMarkerWriter(t *markerTracker, rest io.Writer) *markerWriter {
	return &markerWriter{tracker: t, rest: rest}
}

func (w *markerWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(p) == 0 {
		return 0, nil
	}
	if w.done {
		return w.pass(p)
	}
	if w.tracker.isSeen() {
		w.done = true
		if err := writeAll(w.rest, w.buf); err != nil {
			return 0, err
		}
		w.buf = nil
		return w.pass(p)
	}
	w.buf = append(w.buf, p...)
	if err := w.scanLocked(); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (w *markerWriter) pass(p []byte) (int, error) {
	if err := writeAll(w.rest, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Finish flushes any bytes held back while waiting for a marker. It returns
// true when a valid marker was seen (on either wrapped stream).
func (w *markerWriter) Finish() (bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.done {
		w.done = true
		err := writeAll(w.rest, w.buf)
		w.buf = nil
		if err != nil {
			return false, err
		}
	}
	_, seen := w.tracker.snapshot()
	return seen, nil
}

func (w *markerWriter) scanLocked() error {
	prefix := w.tracker.prefix
	for {
		idx := bytes.Index(w.buf, prefix)
		if idx < 0 {
			keep := len(prefix) - 1
			if len(w.buf) > keep {
				n := len(w.buf) - keep
				if err := writeAll(w.rest, w.buf[:n]); err != nil {
					return err
				}
				w.buf = append(w.buf[:0], w.buf[n:]...)
			}
			return nil
		}
		if idx > 0 {
			if err := writeAll(w.rest, w.buf[:idx]); err != nil {
				return err
			}
			w.buf = append(w.buf[:0], w.buf[idx:]...)
		}
		marker, consumed, needMore := parseStartMarker(w.buf, prefix)
		if needMore {
			return nil
		}
		if consumed > 0 {
			w.tracker.set(marker)
			w.done = true
			rest := append([]byte(nil), w.buf[consumed:]...)
			w.buf = nil
			if len(rest) > 0 {
				return writeAll(w.rest, rest)
			}
			return nil
		}
		// False alarm: emit the first byte and keep looking for the prefix.
		if err := writeAll(w.rest, w.buf[:1]); err != nil {
			return err
		}
		w.buf = w.buf[1:]
	}
}

func writeAll(w io.Writer, p []byte) error {
	for len(p) > 0 {
		n, err := w.Write(p)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		p = p[n:]
	}
	return nil
}

// parseStartMarker inspects buf, which must start with prefix. A valid
// marker consumes its whole line (including \n or \r\n). A false alarm
// returns consumed=0 so the caller can advance one byte; an incomplete
// candidate returns needMore=true so the writer waits for the next packet.
func parseStartMarker(buf, prefix []byte) (startMarker, int, bool) {
	if len(buf) < len(prefix) || !bytes.HasPrefix(buf, prefix) {
		return startMarker{}, 0, false
	}
	tail := buf[len(prefix):]
	kind, kindName, ok, incomplete := matchMarkerKind(tail)
	if incomplete {
		return startMarker{}, 0, true
	}
	if !ok {
		return startMarker{}, 0, false
	}
	after := tail[len(kind):]
	digits := 0
	for digits < len(after) && after[digits] >= '0' && after[digits] <= '9' {
		digits++
	}
	if digits == 0 {
		if len(after) <= 24 {
			return startMarker{}, 0, true
		}
		return startMarker{}, 0, false
	}
	if digits == len(after) {
		if len(after) <= 24 {
			return startMarker{}, 0, true
		}
		return startMarker{}, 0, false
	}
	if after[digits] == '\r' {
		if digits+1 == len(after) {
			return startMarker{}, 0, true
		}
		if after[digits+1] != '\n' {
			return startMarker{}, 0, false
		}
	} else if after[digits] != '\n' {
		return startMarker{}, 0, false
	}
	pid, err := strconv.Atoi(string(after[:digits]))
	if err != nil || pid <= 0 {
		return startMarker{}, 0, false
	}
	end := len(prefix) + len(kind) + digits + 1
	if after[digits] == '\r' {
		end++
	}
	return startMarker{Kind: kindName, PID: pid}, end, false
}

func matchMarkerKind(tail []byte) (string, string, bool, bool) {
	for _, candidate := range []struct{ token, name string }{
		{markerPGIDToken, markerKindPGID},
		{markerPIDToken, markerKindPID},
	} {
		if bytes.HasPrefix(tail, []byte(candidate.token)) {
			return candidate.token, candidate.name, true, false
		}
	}
	// A short tail can still be the beginning of one of the candidates.
	partial := false
	for _, token := range []string{markerPGIDToken, markerPIDToken} {
		if len(tail) < len(token) && bytes.HasPrefix([]byte(token), tail) {
			partial = true
			break
		}
	}
	return "", "", false, partial
}

// buildExecScript builds the POSIX sh script sent via "sh -s" for a
// foreground exec command. The script prints the process (group) id marker
// on stderr, then runs the user command under POSIX sh with stdin detached
// from the script stream. When pty is set, /dev/tty preserves the TTY on
// stdin instead of /dev/null.
func buildExecScript(command, prefix string, pty bool) string {
	stdinRedirect := "</dev/null"
	if pty {
		stdinRedirect = "</dev/tty"
	}
	run := `printf "%s %s\n" "$2" "$$" >&2; exec sh -c -- "$1" ` + stdinRedirect
	groupToken := shellQuote(prefix + "MCP_PGID")
	pidToken := shellQuote(prefix + "MCP_PID")
	if pty {
		// A new session (setsid) would lose the controlling terminal and make
		// /dev/tty unusable. perl setpgrp changes only the process group,
		// keeping the session and controlling tty; without perl fall back to
		// the pid marker (the kill path then walks the process tree).
		return fmt.Sprintf(
			"MCP_RUN=%s\nMCP_CMD=%s\n"+
				"if command -v perl >/dev/null 2>&1; then\n"+
				"  exec perl -e 'setpgrp(0,0); exec @ARGV or die' sh -c \"$MCP_RUN\" sh \"$MCP_CMD\" %s\n"+
				"else\n"+
				"  exec sh -c \"$MCP_RUN\" sh \"$MCP_CMD\" %s\n"+
				"fi\n",
			shellQuote(run), shellQuote(command), groupToken, pidToken,
		)
	}
	return fmt.Sprintf(
		"MCP_RUN=%s\nMCP_CMD=%s\n"+
			"if command -v setsid >/dev/null 2>&1 && setsid -w true >/dev/null 2>&1; then\n"+
			"  exec setsid -w sh -c \"$MCP_RUN\" sh \"$MCP_CMD\" %s\n"+
			"elif command -v perl >/dev/null 2>&1; then\n"+
			"  exec perl -e 'setpgrp(0,0); exec @ARGV or die' sh -c \"$MCP_RUN\" sh \"$MCP_CMD\" %s\n"+
			"else\n"+
			"  exec sh -c \"$MCP_RUN\" sh \"$MCP_CMD\" %s\n"+
			"fi\n",
		shellQuote(run), shellQuote(command), groupToken, groupToken, pidToken,
	)
}

// ptyExecCommand carries the script in the exec request itself. With a PTY
// the session stdin is a terminal, which would make `sh -s` interactive
// (prompts, echo, job control). Encoding the script as printf %b input keeps
// the login shell seeing only a portable pipeline; the inner sh reads the
// decoded script from a pipe and stays non-interactive.
func ptyExecCommand(script string) string {
	return "sh -c 'printf %b \"" + octalEncode(script) + "\" | sh -s'"
}

func octalEncode(s string) string {
	var b strings.Builder
	b.Grow(len(s) * 4)
	for i := 0; i < len(s); i++ {
		fmt.Fprintf(&b, "\\%03o", s[i])
	}
	return b.String()
}
