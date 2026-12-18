// Package approval classifies commands for the destructive-command approval
// gate and drives the MCP elicitation round-trip.
//
// Classification parses the command as a shell AST and grades every startable
// command it contains instead of splitting raw text with regexes: quoting,
// wrappers (sudo/env/xargs/sh -c), pipes, substitutions and redirects are
// understood, while syntax it cannot parse or dynamic code becomes "unknown"
// and asks. Users who know their box can extend or relax the classification
// via config.ApprovalPatterns / ApprovalExemptPatterns, which keep priority
// over the built-in rules.
package approval

import (
	"fmt"
	"regexp"
	"strings"
)

// Mode is the effective approval mode for a connection.
type Mode string

const (
	// ModeAuto never asks (default; the pre-approval-gate behavior).
	ModeAuto Mode = "auto"
	// ModeAskDestructive asks via elicitation before destructive commands.
	ModeAskDestructive Mode = "ask-destructive"
)

// Risk is the graded severity of a command.
type Risk string

const (
	RiskReadonly Risk = "readonly"
	RiskLow      Risk = "low"
	RiskMedium   Risk = "medium"
	RiskHigh     Risk = "high"
	RiskCritical Risk = "critical"
	RiskUnknown  Risk = "unknown"
)

// Assessment describes how dangerous a command is and why.
type Assessment struct {
	Risk     Risk   `json:"risk"`
	Category string `json:"category,omitempty"`
	Reason   string `json:"reason,omitempty"`
	// Scope is the path prefix or command/service prefix a session-similar
	// grant is bound to. Empty means similar grants are not applicable.
	Scope string `json:"scope,omitempty"`
	// Similar is true only for repeatable medium-risk actions whose target
	// stays within Scope; high, critical, unknown and non-recoverable
	// actions never allow a session-similar grant.
	Similar bool `json:"similar,omitempty"`
}

// Destructive reports whether ask-destructive mode should prompt the human.
// Read-only and low-risk commands pass; medium, unknown, high and critical
// commands ask.
func (a Assessment) Destructive() bool {
	switch a.Risk {
	case RiskMedium, RiskUnknown, RiskHigh, RiskCritical:
		return true
	}
	return false
}

// riskRank orders risks for merging multiple commands in one input. Unknown
// outranks medium so an unclassified part can never inherit a similar grant.
func riskRank(r Risk) int {
	switch r {
	case RiskReadonly:
		return 0
	case RiskLow:
		return 1
	case RiskMedium:
		return 20
	case RiskUnknown:
		return 30
	case RiskHigh:
		return 40
	case RiskCritical:
		return 50
	}
	return 1
}

// IsDestructive reports whether cmd should trigger the approval gate for a
// connection. extra are user regexes that widen the destructive set; exempt
// are user regexes that force a command through without asking (they win over
// everything, including the built-ins — the operator owns that trade). The
// second return value is a human-readable reason for the elicitation message.
func IsDestructive(cmd string, extra, exempt []string) (bool, string) {
	a := Assess(cmd, extra, exempt)
	return a.Destructive(), a.Reason
}

// Assess classifies cmd once and returns the full assessment. Exempt patterns
// win over everything; approvalPatterns raise a lower-risk command to medium
// but never lower an already higher built-in risk.
func Assess(cmd string, extra, exempt []string) Assessment {
	trimmed := strings.TrimSpace(cmd)
	if trimmed == "" {
		return Assessment{Risk: RiskReadonly}
	}
	for _, p := range exempt {
		if re, err := regexp.Compile(p); err == nil && re.MatchString(trimmed) {
			return Assessment{
				Risk:     RiskReadonly,
				Category: "exempt",
				Reason:   fmt.Sprintf("matches approvalExemptPatterns entry %q", p),
			}
		}
	}
	base := assessBuiltin(trimmed)
	base = applyExtraPatterns(base, trimmed, extra)
	return base
}

func applyExtraPatterns(base Assessment, cmd string, extra []string) Assessment {
	for _, p := range extra {
		re, err := regexp.Compile(p)
		if err != nil || !re.MatchString(cmd) {
			continue
		}
		if riskRank(base.Risk) < riskRank(RiskMedium) {
			return Assessment{
				Risk:     RiskMedium,
				Category: "user-pattern",
				Reason:   fmt.Sprintf("matches approvalPatterns entry %q", p),
				Scope:    firstCommandWord(cmd),
				Similar:  true,
			}
		}
		if !strings.Contains(base.Reason, p) {
			base.Reason = strings.TrimSpace(base.Reason + "; matches approvalPatterns entry " + fmt.Sprintf("%q", p))
		}
		base.Similar = false
		return base
	}
	return base
}

// firstCommandWord is the coarse prefix used for user-pattern similar grants.
func firstCommandWord(cmd string) string {
	fields := strings.Fields(cmd)
	if len(fields) == 0 {
		return ""
	}
	word := strings.Trim(fields[0], "'\"")
	if strings.ContainsAny(word, "=$`(){}") {
		return ""
	}
	return word
}

// assessBuiltin runs the AST classifier and falls back to the small set of
// raw patterns for shells syntax the parser rejects (for example cmd.exe and
// PowerShell command lines with unescaped Windows paths).
func assessBuiltin(cmd string) Assessment {
	if a, ok := assessWithAST(cmd, 0); ok {
		return a
	}
	if a, ok := matchLegacyPatterns(cmd); ok {
		return a
	}
	return Assessment{
		Risk:     RiskUnknown,
		Category: "parse-error",
		Reason:   "command could not be parsed as a shell command; inspect it before running",
	}
}

// legacyPatterns are the unambiguous raw-text fallbacks used only when shell
// parsing fails. Constructs whose dangerous part is an argument or redirect
// are handled structurally by the AST classifier instead.
var legacyPatterns = []struct {
	re     *regexp.Regexp
	risk   Risk
	reason string
}{
	{regexp.MustCompile(`:\s*\(\s*\)\s*\{\s*:\s*\|\s*:\s*&\s*\}\s*;\s*:`), RiskCritical, "fork bomb"},
	{regexp.MustCompile(`(?i)\bdel\s+/[sq]\b|\brd\s+/s\b`), RiskHigh, "Windows destructive command"},
	{regexp.MustCompile(`(?i)\bremove-item\b[^;|&]*-recurse\b[^;|&]*-force\b`), RiskHigh, "PowerShell Remove-Item -Recurse -Force deletes a tree"},
	{regexp.MustCompile(`(?i)\bformat\s+[a-zA-Z]:`), RiskCritical, "Windows destructive command"},
}

func matchLegacyPatterns(cmd string) (Assessment, bool) {
	for _, p := range legacyPatterns {
		if p.re.MatchString(cmd) {
			return Assessment{Risk: p.risk, Category: "windows", Reason: p.reason}, true
		}
	}
	return Assessment{}, false
}
