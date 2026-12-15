package manager

import (
	"bytes"
	"regexp"
	"strings"
	"unicode/utf8"
)

// maxStatefulLineBytes bounds the buffered fragment the stream processor
// holds while waiting for a line or PEM terminator. A longer unbroken line
// is replaced wholesale by a redaction placeholder rather than buffered.
const maxStatefulLineBytes = 64 * 1024

var (
	pemBeginPattern = regexp.MustCompile(`-----BEGIN [A-Z ]+-----`)
	pemEndPattern   = regexp.MustCompile(`-----END [A-Z ]+-----`)
)

// redactStream applies secret redaction across chunk boundaries. It holds
// the trailing incomplete line and any open PEM block until the classifying
// unit is complete, so a keyword/value pair or PEM block split across reads
// cannot leak its second half. A line longer than maxStatefulLineBytes is
// masked as a whole. final flushes whatever is left (an unterminated PEM
// block is masked instead of released).
type redactStream struct {
	line         []byte
	lineOverflow bool
	lineTail     []byte
	inPEM        bool
	pemBuf       []byte
	pemOverflow  bool
}

func (rs *redactStream) appendLinePart(b []byte) {
	if rs.lineOverflow {
		rs.lineTail = appendTail(rs.lineTail, b, 256)
		return
	}
	if len(rs.line)+len(b) > maxStatefulLineBytes {
		rs.lineOverflow = true
		rs.lineTail = appendTail(tailBytes(rs.line, 256), b, 256)
		rs.line = nil
		return
	}
	rs.line = append(rs.line, b...)
}

func appendTail(tail, b []byte, n int) []byte {
	tail = append(tail, b...)
	if len(tail) > n {
		tail = append([]byte(nil), tail[len(tail)-n:]...)
	}
	return tail
}

func (rs *redactStream) appendPEMPart(b []byte) {
	if rs.pemOverflow {
		return
	}
	if len(rs.pemBuf)+len(b) > maxStatefulLineBytes {
		rs.pemOverflow = true
		rs.pemBuf = nil
		return
	}
	rs.pemBuf = append(rs.pemBuf, b...)
}

func (rs *redactStream) finishLine(arrivedWithNewline bool, out *strings.Builder) {
	line := rs.line
	overflow := rs.lineOverflow
	tail := rs.lineTail
	rs.line = nil
	rs.lineOverflow = false
	rs.lineTail = nil

	if rs.inPEM {
		if overflow {
			rs.pemOverflow = true
		}
		chunk := make([]byte, 0, len(line)+1)
		chunk = append(chunk, line...)
		if arrivedWithNewline {
			chunk = append(chunk, '\n')
		}
		rs.appendPEMPart(chunk)
		// An overflowing line is masked as part of the block; it is
		// released only on an END marker, found in the captured tail
		// when the raw line was too long to keep.
		probe := line
		if overflow {
			probe = tail
		}
		if pemEndPattern.Match(probe) {
			if rs.pemOverflow {
				out.WriteString("[REDACTED PEM BLOCK]")
				if arrivedWithNewline {
					out.WriteByte('\n')
				}
			} else {
				out.WriteString(RedactSensitiveOutput(string(rs.pemBuf)))
			}
			rs.inPEM = false
			rs.pemBuf = nil
			rs.pemOverflow = false
		}
		return
	}

	joined := make([]byte, 0, len(line)+1)
	joined = append(joined, line...)
	if arrivedWithNewline {
		joined = append(joined, '\n')
	}
	if overflow {
		out.WriteString("[REDACTED: line too long]")
		if arrivedWithNewline {
			out.WriteByte('\n')
		}
		return
	}
	if pemBeginPattern.Match(line) && !pemEndPattern.Match(line) {
		rs.inPEM = true
		rs.pemBuf = nil
		rs.pemOverflow = false
		rs.appendPEMPart(joined)
		return
	}
	out.WriteString(RedactSensitiveOutput(string(joined)))
}

// Feed processes one raw chunk and returns the redacted output that is now
// safe to release (complete lines/blocks only until final).
func (rs *redactStream) Feed(raw string, final bool) string {
	var out strings.Builder
	data := []byte(raw)
	for len(data) > 0 {
		idx := bytes.IndexByte(data, '\n')
		if idx < 0 {
			rs.appendLinePart(data)
			break
		}
		line := data[:idx]
		data = data[idx+1:]
		rs.appendLinePart(line)
		rs.finishLine(true, &out)
	}
	if final {
		rs.finishLine(false, &out)
		if rs.inPEM {
			out.WriteString("[REDACTED PEM BLOCK]")
			if len(rs.pemBuf) > 0 && rs.pemBuf[len(rs.pemBuf)-1] == '\n' {
				out.WriteByte('\n')
			}
			rs.inPEM = false
			rs.pemBuf = nil
			rs.pemOverflow = false
		}
	}
	return out.String()
}

func tailBytes(b []byte, n int) []byte {
	if len(b) <= n {
		return b
	}
	return b[len(b)-n:]
}

// utf8Stream holds an incomplete trailing UTF-8 rune between chunks so a
// split character is delivered whole on the next read instead of becoming
// U+FFFD in JSON.
type utf8Stream struct {
	pending []byte
}

func (us *utf8Stream) Feed(raw string, final bool) string {
	data := append(us.pending, raw...)
	us.pending = nil
	if final {
		return string(data)
	}
	emit, hold := splitIncompleteUTF8(data)
	if len(hold) > 0 {
		us.pending = append(us.pending, hold...)
	}
	return string(emit)
}

// splitIncompleteUTF8 splits b into the safely-decodable prefix and a
// trailing incomplete rune (at most 3 bytes). Invalid bytes that cannot
// become valid by adding more bytes stay in the prefix and are handled by
// sanitizeInvalidUTF8 downstream.
func splitIncompleteUTF8(b []byte) ([]byte, []byte) {
	for i := len(b) - 1; i >= 0 && i >= len(b)-utf8.UTFMax; i-- {
		c := b[i]
		if c < 0x80 {
			return b, nil
		}
		if c&0xC0 == 0x80 {
			continue
		}
		var need int
		switch {
		case c&0xE0 == 0xC0:
			need = 2
		case c&0xF0 == 0xE0:
			need = 3
		case c&0xF8 == 0xF0:
			need = 4
		default:
			return b, nil
		}
		for j := i + 1; j < len(b); j++ {
			if b[j]&0xC0 != 0x80 {
				return b, nil
			}
		}
		if len(b)-i < need {
			return b[:i], b[i:]
		}
		return b, nil
	}
	return b, nil
}

// bgReadState is the per-session streaming state carried between sequential
// background reads. nextOffset is the absolute raw-log offset of the next
// byte the remote side should send; active is false after a final flush or
// after a seek.
type bgReadState struct {
	active     bool
	nextOffset int64
	redact     bool
	redactor   redactStream
	utf8       utf8Stream
}
