// Package sshconfig parses OpenSSH client config files: quoted and escaped
// values, Key=Value forms, Host pattern blocks, Match blocks skipped, Include
// expansion with a depth limit, multiple IdentityFile directives, token
// expansion and multi-hop ProxyJump chains.
package sshconfig

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const maxIncludeDepth = 16

// Hop is one entry of a ProxyJump chain. Alias is the host part as written
// (which may be an SSH config alias); User and Port are set only when the hop
// spelled them explicitly (user@host:port).
type Hop struct {
	Raw   string
	Alias string
	User  string
	Port  int
}

// UnsupportedDirective records a directive the importer does not map to a
// connection field, keeping its source location so previews can explain it.
type UnsupportedDirective struct {
	Key    string
	Value  string
	File   string
	Line   int
	Reason string
}

// Entry is the resolved configuration for a host alias.
type Entry struct {
	HostName       string
	User           string
	Port           int
	IdentityFile   string   // first expanded IdentityFile (legacy primary field)
	IdentityFiles  []string // all expanded IdentityFile values in order
	IdentitiesOnly bool
	// ProxyJump is the raw value of the first ProxyJump directive. Lookup
	// keeps the historical single-alias validation; importers use Hops.
	ProxyJump string
	Hops      []Hop
	// Unsupported lists directives in the matching Host blocks that this
	// package does not interpret (ProxyCommand, HostKeyAlias, ...).
	Unsupported []UnsupportedDirective
	SourceFile  string
	SourceLine  int
}

// HostEntry is one concrete alias defined by a Host directive plus its
// resolved effective configuration.
type HostEntry struct {
	Alias string
	Entry Entry
}

type directiveValue struct {
	value string
	file  string
	line  int
}

type hostBlock struct {
	patterns []string
	file     string
	line     int

	hostname       string
	user           string
	port           int
	portSet        bool
	identitiesOnly bool
	identitiesSet  bool
	proxyJump      string
	identityFiles  []directiveValue
	unsupported    []UnsupportedDirective
}

// Directive accumulation state shared across Include expansion.
type parseState struct {
	blocks        []*hostBlock
	current       *hostBlock
	skippingMatch bool
	stack         map[string]int
}

// DefaultPath returns the default OpenSSH client config path (~/.ssh/config).
func DefaultPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".ssh", "config"), nil
}

// Lookup resolves a host alias from the SSH config file. When configFilePath
// is empty, the default ~/.ssh/config is used and a missing file returns nil.
// ProxyJump keeps the historical single-alias contract: multi-hop, user@host
// and host:port spellings are rejected with guidance to model them as
// connections; use ListHosts/ParseFile for the richer representation.
func Lookup(hostAlias, configFilePath string) (*Entry, error) {
	configPath := configFilePath
	if configPath == "" {
		p, err := DefaultPath()
		if err != nil {
			return nil, err
		}
		configPath = p
	}
	if _, err := os.Stat(configPath); err != nil {
		if configFilePath == "" {
			return nil, nil
		}
		return nil, err
	}
	blocks, err := parseConfigFile(configPath)
	if err != nil {
		return nil, err
	}
	entry := matchHost(hostAlias, blocks)
	if entry != nil && entry.ProxyJump != "" {
		if err := validateProxyJump(entry.ProxyJump); err != nil {
			return nil, err
		}
	}
	return entry, nil
}

// ListHosts parses path and returns every concrete alias defined by a Host
// directive (patterns containing wildcards or negation are skipped), with the
// effective configuration including global/earlier wildcard matches.
func ListHosts(path string) ([]HostEntry, error) {
	blocks, err := parseConfigFile(path)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []HostEntry
	for _, b := range blocks {
		for _, pattern := range b.patterns {
			if !isConcreteAlias(pattern) || seen[pattern] {
				continue
			}
			seen[pattern] = true
			entry := matchHost(pattern, blocks)
			if entry == nil {
				out = append(out, HostEntry{Alias: pattern, Entry: Entry{HostName: pattern, SourceFile: b.file, SourceLine: b.line}})
				continue
			}
			out = append(out, HostEntry{Alias: pattern, Entry: *entry})
		}
	}
	return out, nil
}

// MatchAlias reports whether alias matches a single Host pattern (supporting
// '*' and '?'); used by the importer's --host filter.
func MatchAlias(pattern, alias string) bool {
	return hostPatternMatches(alias, pattern)
}

func isConcreteAlias(pattern string) bool {
	if pattern == "" || strings.HasPrefix(pattern, "!") {
		return false
	}
	return !strings.ContainsAny(pattern, "*?")
}

// validateProxyJump enforces the single-alias form for Lookup. The richer
// parser (ListHosts) accepts multi-hop, user@host and host:port spellings.
func validateProxyJump(v string) error {
	if strings.EqualFold(strings.TrimSpace(v), "none") {
		return fmt.Errorf("ssh config: ProxyJump none is not supported; remove the directive instead")
	}
	if strings.ContainsAny(v, ", \t") {
		return fmt.Errorf("ssh config: multi-hop ProxyJump %q is not supported; only a single alias is accepted", v)
	}
	if strings.Contains(v, "@") {
		return fmt.Errorf("ssh config: ProxyJump %q with user@host is not supported; declare the jump host as a connection and reference it by name", v)
	}
	if strings.Contains(v, ":") {
		return fmt.Errorf("ssh config: ProxyJump %q with host:port is not supported; declare the jump host as a connection and reference it by name", v)
	}
	return nil
}

func parseConfigFile(filePath string) ([]*hostBlock, error) {
	s := &parseState{stack: map[string]int{}}
	if err := s.parseFile(filePath, 0); err != nil {
		return nil, err
	}
	s.closeCurrent()
	return s.blocks, nil
}

func (s *parseState) closeCurrent() {
	if s.current != nil {
		s.blocks = append(s.blocks, s.current)
		s.current = nil
	}
}

func (s *parseState) parseFile(filePath string, depth int) error {
	if depth > maxIncludeDepth {
		return fmt.Errorf("ssh config: Include depth exceeds %d at %s", maxIncludeDepth, filePath)
	}
	realPath, err := filepath.EvalSymlinks(filePath)
	if err != nil {
		realPath = filePath
	}
	if s.stack[realPath] > 0 {
		return fmt.Errorf("%s:1: Include cycle detected for %s", filePath, filePath)
	}
	s.stack[realPath]++
	defer func() { s.stack[realPath]-- }()

	f, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := scanner.Text()
		tokens, err := tokenizeLine(line)
		if err != nil {
			return fmt.Errorf("%s:%d: %w", filePath, lineNo, err)
		}
		if len(tokens) == 0 {
			continue
		}
		key, value, err := splitDirective(tokens)
		if err != nil {
			return fmt.Errorf("%s:%d: %w", filePath, lineNo, err)
		}
		if key == "" {
			continue
		}
		if err := s.applyDirective(key, value, filePath, lineNo, depth); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("%s:%d: %w", filePath, lineNo, err)
	}
	return nil
}

func (s *parseState) applyDirective(key, value, file string, line, depth int) error {
	switch key {
	case "host":
		s.closeCurrent()
		s.skippingMatch = false
		patterns := strings.Fields(value)
		if len(patterns) == 0 {
			return fmt.Errorf("%s:%d: Host directive has no patterns", file, line)
		}
		s.current = &hostBlock{patterns: patterns, file: file, line: line}
		return nil
	case "match":
		s.closeCurrent()
		s.skippingMatch = true
		return nil
	case "include":
		if s.skippingMatch {
			return nil
		}
		return s.expandInclude(value, file, line, depth)
	}
	if s.skippingMatch {
		return nil
	}
	if s.current == nil {
		// Global directives before any Host block apply to every host.
		s.current = &hostBlock{patterns: []string{"*"}, file: file, line: line}
	}
	return s.applyHostDirective(key, value, file, line)
}

func (s *parseState) applyHostDirective(key, value, file string, line int) error {
	b := s.current
	switch key {
	case "hostname":
		if b.hostname == "" {
			b.hostname = value
		}
	case "user":
		if b.user == "" {
			b.user = value
		}
	case "port":
		if !b.portSet {
			n, err := strconv.Atoi(strings.TrimSpace(value))
			if err != nil || n < 0 || n > 65535 {
				return fmt.Errorf("%s:%d: invalid Port value %q", file, line, value)
			}
			b.port, b.portSet = n, true
		}
	case "identityfile":
		b.identityFiles = append(b.identityFiles, directiveValue{value: value, file: file, line: line})
	case "identitiesonly":
		if !b.identitiesSet {
			switch strings.ToLower(strings.TrimSpace(value)) {
			case "yes", "true", "on", "1":
				b.identitiesOnly, b.identitiesSet = true, true
			case "no", "false", "off", "0":
				b.identitiesOnly, b.identitiesSet = false, true
			default:
				b.unsupported = append(b.unsupported, UnsupportedDirective{
					Key: key, Value: value, File: file, Line: line,
					Reason: fmt.Sprintf("invalid IdentitiesOnly value %q", value),
				})
				b.identitiesSet = true
			}
		}
	case "proxyjump":
		if b.proxyJump == "" {
			b.proxyJump = value
		}
	default:
		b.unsupported = append(b.unsupported, UnsupportedDirective{
			Key: key, Value: value, File: file, Line: line,
			Reason: "not mapped to a connection field by import-ssh-config",
		})
	}
	return nil
}

func (s *parseState) expandInclude(value, file string, line, depth int) error {
	if depth+1 > maxIncludeDepth {
		return fmt.Errorf("%s:%d: Include depth exceeds %d", file, line, maxIncludeDepth)
	}
	for _, pattern := range strings.Fields(value) {
		for _, includePath := range expandIncludePath(pattern, filepath.Dir(file)) {
			if _, err := os.Stat(includePath); err != nil {
				continue
			}
			if err := s.parseFile(includePath, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

// splitDirective returns the lowercase key and value. It accepts both
// "Key value" and "Key=Value" (including quoted values with spaces).
func splitDirective(tokens []string) (key, value string, err error) {
	first := tokens[0]
	rest := tokens[1:]
	if k, v, ok := strings.Cut(first, "="); ok {
		key = strings.ToLower(strings.TrimSpace(k))
		if key == "" {
			return "", "", fmt.Errorf("directive %q has an empty key", first)
		}
		if v != "" {
			rest = append([]string{v}, rest...)
		}
		return key, strings.Join(rest, " "), nil
	}
	if len(rest) > 0 && rest[0] == "=" {
		rest = rest[1:]
	}
	key = strings.ToLower(strings.TrimSpace(first))
	if key == "" {
		return "", "", errors.New("empty directive key")
	}
	return key, strings.Join(rest, " "), nil
}

// expandIncludePath expands ~ and glob patterns in an Include directive.
func expandIncludePath(pattern, baseDir string) []string {
	switch {
	case strings.HasPrefix(pattern, "~/"):
		home, _ := os.UserHomeDir()
		pattern = filepath.Join(home, pattern[2:])
	case strings.HasPrefix(pattern, "~"):
		return nil
	case !filepath.IsAbs(pattern):
		pattern = filepath.Join(baseDir, pattern)
	}
	if !strings.ContainsAny(pattern, "*?") {
		return []string{pattern}
	}
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return nil
	}
	sort.Strings(matches)
	return matches
}

// matchHost resolves an alias across blocks using OpenSSH first-value-wins
// semantics for scalar directives and ordered accumulation for IdentityFile.
func matchHost(hostAlias string, blocks []*hostBlock) *Entry {
	result := &Entry{}
	matched := false
	var identityRaw []directiveValue
	seenUnsupported := map[string]bool{}
	for _, block := range blocks {
		if !hostBlockMatches(hostAlias, block.patterns) {
			continue
		}
		matched = true
		identityRaw = applyHostBlock(result, block, seenUnsupported, identityRaw)
	}
	if !matched {
		return nil
	}
	for _, raw := range identityRaw {
		expanded := expandIdentityFile(raw.value, hostAlias, result)
		result.IdentityFiles = append(result.IdentityFiles, expanded)
	}
	if len(result.IdentityFiles) > 0 {
		result.IdentityFile = result.IdentityFiles[0]
	}
	result.Hops = parseProxyJump(result.ProxyJump)
	if !hasEffectiveConfig(result) {
		// A block matching only ignored/empty directives has no effective
		// configuration (same as the historical nil behavior).
		return nil
	}
	return result
}

func applyHostBlock(result *Entry, block *hostBlock, seenUnsupported map[string]bool, identityRaw []directiveValue) []directiveValue {
	if result.SourceFile == "" {
		result.SourceFile, result.SourceLine = block.file, block.line
	}
	if result.HostName == "" && block.hostname != "" {
		result.HostName = block.hostname
	}
	if result.User == "" && block.user != "" {
		result.User = block.user
	}
	if result.Port == 0 && block.portSet {
		result.Port = block.port
	}
	if result.ProxyJump == "" && block.proxyJump != "" {
		result.ProxyJump = block.proxyJump
	}
	if !result.IdentitiesOnly && block.identitiesOnly {
		result.IdentitiesOnly = true
	}
	identityRaw = append(identityRaw, block.identityFiles...)
	for _, u := range block.unsupported {
		key := fmt.Sprintf("%s|%s|%s:%d", u.Key, u.Value, u.File, u.Line)
		if !seenUnsupported[key] {
			seenUnsupported[key] = true
			result.Unsupported = append(result.Unsupported, u)
		}
	}
	return identityRaw
}

func hasEffectiveConfig(result *Entry) bool {
	return result.HostName != "" || result.User != "" || result.Port != 0 ||
		result.IdentityFile != "" || result.ProxyJump != "" || len(result.Unsupported) > 0
}

func hostBlockMatches(hostAlias string, patterns []string) bool {
	positiveMatch := false
	for _, pattern := range patterns {
		isNegated := strings.HasPrefix(pattern, "!")
		body := pattern
		if isNegated {
			body = pattern[1:]
		}
		if body == "" {
			continue
		}
		if hostPatternMatches(hostAlias, body) {
			if isNegated {
				return false
			}
			positiveMatch = true
		}
	}
	return positiveMatch
}

// hostPatternMatches implements OpenSSH's '*' and '?' glob matching.
func hostPatternMatches(hostAlias, pattern string) bool {
	p := []rune(pattern)
	s := []rune(hostAlias)
	si, pi := 0, 0
	star := -1
	match := 0
	for si < len(s) {
		if pi < len(p) && (p[pi] == '?' || p[pi] == s[si]) {
			si++
			pi++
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

// expandIdentityFile expands OpenSSH tokens and leading ~ in an IdentityFile
// value: %d local home, %u local user, %h remote hostname, %r remote user,
// %n original alias, %% literal percent.
func expandIdentityFile(raw, alias string, e *Entry) string {
	home, _ := os.UserHomeDir()
	localUser := ""
	if u, err := user.Current(); err == nil {
		localUser = u.Username
	}
	remoteHost := e.HostName
	if remoteHost == "" {
		remoteHost = alias
	}
	replacements := map[byte]string{
		'd': home,
		'u': localUser,
		'h': remoteHost,
		'r': e.User,
		'n': alias,
		'%': "%",
	}
	var b strings.Builder
	for i := 0; i < len(raw); i++ {
		if raw[i] == '%' && i+1 < len(raw) {
			if repl, ok := replacements[raw[i+1]]; ok {
				b.WriteString(repl)
				i++
				continue
			}
		}
		b.WriteByte(raw[i])
	}
	return expandTilde(b.String())
}

// parseProxyJump turns a ProxyJump directive into ordered hops. "none" (or
// empty) yields no hops; commas and whitespace separate chain entries; each
// entry may be user@host or host:port (bracketed IPv6 [::1]:port accepted).
func parseProxyJump(raw string) []Hop {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.EqualFold(trimmed, "none") {
		return nil
	}
	parts := strings.FieldsFunc(trimmed, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t'
	})
	hops := make([]Hop, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" || strings.EqualFold(part, "none") {
			continue
		}
		hop := Hop{Raw: part}
		hostPart := part
		if at := strings.LastIndex(hostPart, "@"); at >= 0 {
			hop.User = hostPart[:at]
			hostPart = hostPart[at+1:]
		}
		hop.Alias, hop.Port = splitHopHostPort(hostPart)
		hops = append(hops, hop)
	}
	return hops
}

func splitHopHostPort(hostPart string) (string, int) {
	if strings.HasPrefix(hostPart, "[") {
		if end := strings.Index(hostPart, "]"); end >= 0 {
			host := hostPart[1:end]
			if strings.HasPrefix(hostPart[end+1:], ":") {
				if n, err := strconv.Atoi(hostPart[end+2:]); err == nil {
					return host, n
				}
			}
			return host, 0
		}
	}
	if idx := strings.LastIndex(hostPart, ":"); idx >= 0 && !strings.Contains(hostPart[idx+1:], ":") {
		if n, err := strconv.Atoi(hostPart[idx+1:]); err == nil {
			return hostPart[:idx], n
		}
	}
	return hostPart, 0
}

func expandTilde(p string) string {
	if p == "~" {
		home, _ := os.UserHomeDir()
		return home
	}
	if strings.HasPrefix(p, "~/") {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, p[2:])
	}
	return p
}
