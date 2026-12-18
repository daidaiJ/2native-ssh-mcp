// Package hostkey handles host key fingerprint formatting and explicit
// known_hosts cleanup for the hostkey forget CLI.
package hostkey

import (
	"crypto/hmac"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// Target is a hostname and port parsed from a hostkey CLI argument.
type Target struct {
	Host string
	Port int
}

// Display renders the target for messages (bracketed IPv6 and non-22 ports).
func (t Target) Display() string {
	port := t.Port
	if port == 0 {
		port = 22
	}
	if port == 22 {
		return t.Host
	}
	if strings.Contains(t.Host, ":") {
		return "[" + t.Host + "]:" + strconv.Itoa(port)
	}
	return t.Host + ":" + strconv.Itoa(port)
}

// ParseTarget parses host, host:port, [ipv6]:port, or a bare IPv6 literal
// (port 22).
func ParseTarget(arg string) (Target, error) {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return Target{}, errors.New("host argument is required")
	}
	if strings.HasPrefix(arg, "[") {
		end := strings.Index(arg, "]")
		if end < 0 {
			return Target{}, fmt.Errorf("invalid host %q: missing closing bracket", arg)
		}
		host := arg[1:end]
		rest := arg[end+1:]
		port := 22
		if rest != "" {
			if !strings.HasPrefix(rest, ":") {
				return Target{}, fmt.Errorf("invalid host %q: unexpected suffix %q", arg, rest)
			}
			n, err := parsePort(rest[1:])
			if err != nil {
				return Target{}, err
			}
			port = n
		}
		if host == "" {
			return Target{}, fmt.Errorf("invalid host %q: empty host", arg)
		}
		return Target{Host: host, Port: port}, nil
	}
	if strings.Count(arg, ":") == 1 {
		idx := strings.LastIndex(arg, ":")
		host := arg[:idx]
		if host == "" {
			return Target{}, fmt.Errorf("invalid host %q: empty host", arg)
		}
		port, err := parsePort(arg[idx+1:])
		if err != nil {
			return Target{}, err
		}
		return Target{Host: host, Port: port}, nil
	}
	// Bare hostname or bare IPv6 literal.
	return Target{Host: arg, Port: 22}, nil
}

func parsePort(raw string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 1 || n > 65535 {
		return 0, fmt.Errorf("invalid port %q: must be 1-65535", raw)
	}
	return n, nil
}

func hostCandidates(host string, port int) []string {
	if port == 0 {
		port = 22
	}
	var out []string
	add := func(s string) {
		for _, existing := range out {
			if existing == s {
				return
			}
		}
		out = append(out, s)
	}
	if port == 22 {
		add(host)
		add("[" + host + "]:22")
	} else {
		add("[" + host + "]:" + strconv.Itoa(port))
	}
	if lower := strings.ToLower(host); lower != host {
		if port == 22 {
			add(lower)
			add("[" + lower + "]:22")
		} else {
			add("[" + lower + "]:" + strconv.Itoa(port))
		}
	}
	return out
}

// Forget removes known_hosts lines whose host field matches target from path.
// It returns the 1-based line numbers removed. Other lines and comments are
// preserved verbatim; the file is rewritten atomically with mode 0600.
func Forget(path, host string, port int) ([]int, error) {
	if strings.TrimSpace(host) == "" {
		return nil, errors.New("host is required")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	candidates := hostCandidates(host, port)
	text := string(data)
	lines := strings.Split(text, "\n")
	trailingNewline := strings.HasSuffix(text, "\n")
	if trailingNewline {
		lines = lines[:len(lines)-1]
	}
	kept := make([]string, 0, len(lines))
	var removed []int
	for i, raw := range lines {
		trimmed := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			kept = append(kept, raw)
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) < 2 {
			kept = append(kept, raw)
			continue
		}
		if matchHostField(fields[0], candidates) {
			removed = append(removed, i+1)
			continue
		}
		kept = append(kept, raw)
	}
	if len(removed) == 0 {
		return nil, nil
	}
	newText := strings.Join(kept, "\n")
	if trailingNewline && len(kept) > 0 {
		newText += "\n"
	}
	if err := writeAtomic(path, []byte(newText)); err != nil {
		return nil, err
	}
	return removed, nil
}

func matchHostField(field string, candidates []string) bool {
	for _, pat := range strings.Split(field, ",") {
		pat = strings.TrimSpace(pat)
		if pat == "" {
			continue
		}
		if strings.HasPrefix(pat, "|") {
			if hashedHostMatches(pat, candidates) {
				return true
			}
			continue
		}
		for _, candidate := range candidates {
			if globMatchFold(pat, candidate) {
				return true
			}
		}
	}
	return false
}

func hashedHostMatches(token string, candidates []string) bool {
	parts := strings.Split(token, "|")
	if len(parts) != 4 || parts[1] != "1" {
		return false
	}
	salt, err1 := base64.StdEncoding.DecodeString(parts[2])
	want, err2 := base64.StdEncoding.DecodeString(parts[3])
	if err1 != nil || err2 != nil {
		return false
	}
	for _, candidate := range candidates {
		mac := hmac.New(sha1.New, salt)
		_, _ = mac.Write([]byte(candidate))
		if subtle.ConstantTimeCompare(mac.Sum(nil), want) == 1 {
			return true
		}
	}
	return false
}

func globMatchFold(pattern, s string) bool {
	p := []rune(strings.ToLower(pattern))
	q := []rune(strings.ToLower(s))
	pi, si, star, match := 0, 0, -1, 0
	for si < len(q) {
		if pi < len(p) && (p[pi] == '?' || p[pi] == q[si]) {
			pi++
			si++
			continue
		}
		if pi < len(p) && p[pi] == '*' {
			star = pi
			match = si
			pi++
			continue
		}
		if star >= 0 {
			pi = star + 1
			match++
			si = match
			continue
		}
		return false
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}

func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".known_hosts.*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	_ = tmp.Sync()
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		if runtime.GOOS == "windows" {
			if rmErr := os.Remove(path); rmErr == nil || errors.Is(rmErr, os.ErrNotExist) {
				if retryErr := os.Rename(tmpName, path); retryErr == nil {
					cleanup = false
					return nil
				}
			}
		}
		return err
	}
	cleanup = false
	return nil
}
