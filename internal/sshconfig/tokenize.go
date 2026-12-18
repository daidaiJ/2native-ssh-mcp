package sshconfig

import (
	"errors"
	"strings"
)

// tokenizeLine splits one config line into unquoted/unescaped tokens. '#' at
// the start of a token begins a comment; inside quotes or mid-token it is
// literal data.
func tokenizeLine(line string) ([]string, error) {
	var tokens []string
	var cur strings.Builder
	inToken := false
	var quote byte
	flush := func() {
		if inToken {
			tokens = append(tokens, cur.String())
			cur.Reset()
			inToken = false
		}
	}
	for i := 0; i < len(line); i++ {
		c := line[i]
		if quote != 0 {
			i, quote = consumeQuotedByte(line, i, c, quote, &cur)
			continue
		}
		switch c {
		case ' ', '\t', '\r':
			flush()
		case '#':
			if !inToken {
				i = len(line)
				continue
			}
			cur.WriteByte(c)
		case '\\':
			next, ok, err := consumeEscapedByte(line, i)
			if err != nil {
				return nil, err
			}
			if ok {
				i++
				cur.WriteString(next)
				inToken = true
				continue
			}
			cur.WriteByte(c)
			inToken = true
		case '\'', '"':
			quote = c
			inToken = true
		default:
			cur.WriteByte(c)
			inToken = true
		}
	}
	if quote != 0 {
		return nil, errors.New("unterminated quote")
	}
	flush()
	return tokens, nil
}

func consumeQuotedByte(line string, i int, c, quote byte, cur *strings.Builder) (int, byte) {
	if c == '\\' && quote == '"' && i+1 < len(line) {
		next := line[i+1]
		if next == '"' || next == '\\' {
			cur.WriteByte(next)
			return i + 1, quote
		}
		cur.WriteByte('\\')
		return i, quote
	}
	if c == quote {
		return i, 0
	}
	cur.WriteByte(c)
	return i, quote
}

func consumeEscapedByte(line string, i int) (string, bool, error) {
	if i+1 >= len(line) {
		return "", false, errors.New("trailing backslash")
	}
	next := line[i+1]
	if next == ' ' || next == '\t' || next == '#' || next == '"' || next == '\'' || next == '\\' {
		return string(next), true, nil
	}
	return "", false, nil
}
