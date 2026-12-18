package manager

import (
	"strconv"
	"unicode/utf8"
)

const hexDigits = "0123456789abcdef"

// auditJSONBuilder appends canonical audit JSON fields in sorted key order,
// matching the map+encoding/json encoding (SetEscapeHTML(false)) byte for
// byte without the per-record maps and reflection overhead.
type auditJSONBuilder struct {
	b     []byte
	first bool
}

func (w *auditJSONBuilder) key(key string) {
	if !w.first {
		w.b = append(w.b, ',')
	}
	w.first = false
	w.b = append(w.b, '"')
	w.b = append(w.b, key...)
	w.b = append(w.b, '"', ':')
}

func (w *auditJSONBuilder) str(key, value string, omitEmpty bool) {
	if omitEmpty && value == "" {
		return
	}
	w.key(key)
	w.b = appendJSONString(w.b, value)
}

func (w *auditJSONBuilder) num(key string, value int64, omitZero bool) {
	if omitZero && value == 0 {
		return
	}
	w.key(key)
	w.b = strconv.AppendInt(w.b, value, 10)
}

func (w *auditJSONBuilder) boolean(key string, value bool) {
	w.key(key)
	w.b = strconv.AppendBool(w.b, value)
}

// canonicalJSON renders the record with a fixed field set in sorted key order
// and no HTML escaping, excluding the hash field. Field order matches the
// previous map-based encoder (encoding/json sorts map keys), keeping old hash
// chains verifiable byte for byte.
func (r AuditRecord) canonicalJSON() ([]byte, error) {
	capacity := 256 + len(r.Command) + len(r.TS) + len(r.Connection) + len(r.Tool) + len(r.Session)
	w := auditJSONBuilder{b: make([]byte, 0, capacity), first: true}
	w.b = append(w.b, '{')
	w.str("afterSha256", r.AfterSha256, true)
	w.str("approval", r.Approval, false)
	w.str("beforeSha256", r.BeforeSha256, true)
	w.str("category", r.Category, true)
	w.str("changeId", r.ChangeID, true)
	w.str("command", r.Command, false)
	w.str("connection", r.Connection, false)
	w.str("decider", r.Decider, true)
	w.num("diffAdded", int64(r.DiffAdded), true)
	w.num("diffRemoved", int64(r.DiffRemoved), true)
	w.str("diffSha256", r.DiffSha256, true)
	w.num("durationMs", r.DurationMs, true)
	w.str("errorCode", r.ErrorCode, false)
	w.num("exitCode", int64(r.ExitCode), false)
	w.str("mode", r.Mode, true)
	w.num("outputBytes", r.OutputBytes, true)
	w.str("prevHash", r.PrevHash, false)
	w.str("remotePath", r.RemotePath, true)
	w.str("risk", r.Risk, true)
	w.str("session", r.Session, false)
	w.boolean("success", r.Success)
	w.str("tool", r.Tool, false)
	w.str("ts", r.TS, false)
	w.str("type", r.Type, false)
	w.num("v", int64(r.V), false)
	w.b = append(w.b, '}')
	return w.b, nil
}

// appendJSONString mirrors encoding/json's string encoder with
// escapeHTML=false: control characters, quote and backslash are escaped,
// U+2028/U+2029 are escaped, invalid UTF-8 bytes become \ufffd, and HTML
// characters (<, >, &) stay literal.
func appendJSONString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if b >= 0x20 && b != '"' && b != '\\' {
				i++
				continue
			}
			dst = append(dst, s[start:i]...)
			switch b {
			case '\\', '"':
				dst = append(dst, '\\', b)
			case '\b':
				dst = append(dst, '\\', 'b')
			case '\f':
				dst = append(dst, '\\', 'f')
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				dst = append(dst, '\\', 'u', '0', '0', hexDigits[b>>4], hexDigits[b&0x0F])
			}
			i++
			start = i
			continue
		}
		c, size := utf8.DecodeRuneInString(s[i:])
		if c == utf8.RuneError && size == 1 {
			dst = append(dst, s[start:i]...)
			dst = append(dst, `\ufffd`...)
			i += size
			start = i
			continue
		}
		if c == '\u2028' || c == '\u2029' {
			dst = append(dst, s[start:i]...)
			dst = append(dst, '\\', 'u', '2', '0', '2', hexDigits[c&0xF])
			i += size
			start = i
			continue
		}
		i += size
	}
	dst = append(dst, s[start:]...)
	dst = append(dst, '"')
	return dst
}
