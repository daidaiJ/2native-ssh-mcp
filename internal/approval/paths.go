package approval

import (
	"path"
	"strings"
)

var systemPathPrefixes = []string{
	"/etc", "/boot", "/bin", "/sbin", "/lib", "/lib64",
	"/usr/bin", "/usr/sbin", "/usr/lib", "/var/lib", "/root",
}

var systemTopLevel = map[string]bool{
	"/": true, "/etc": true, "/usr": true, "/bin": true, "/sbin": true,
	"/lib": true, "/lib64": true, "/boot": true, "/dev": true, "/proc": true,
	"/sys": true, "/var": true, "/home": true, "/root": true, "/run": true,
}

// isRawDevice reports a block/character device target that overwriting would
// destroy (null/zero/tty/std* are intentionally excluded).
func isRawDevice(target string) bool {
	clean := path.Clean(target)
	for _, p := range []string{"/dev/sd", "/dev/hd", "/dev/nvme", "/dev/vd", "/dev/mmcblk", "/dev/disk", "/dev/md", "/dev/loop", "/dev/dm-"} {
		if strings.HasPrefix(clean, p) {
			return true
		}
	}
	return false
}

func isSafeDeviceSink(target string) bool {
	switch path.Clean(target) {
	case "/dev/null", "/dev/zero", "/dev/tty", "/dev/stdin", "/dev/stdout", "/dev/stderr":
		return true
	}
	return false
}

// isCriticalPath reports paths whose deletion or truncation would take out
// the host or its system configuration. Comparisons use the cleaned path.
func isCriticalPath(raw string) bool {
	if raw == "~" || raw == "~/" {
		return true
	}
	if strings.Contains(strings.ToLower(raw), "authorized_keys") {
		return true
	}
	clean := path.Clean(raw)
	if clean == "/*" || strings.HasPrefix(clean, "/*/") {
		return true
	}
	if systemTopLevel[clean] {
		return true
	}
	for _, p := range systemPathPrefixes {
		if clean == p || strings.HasPrefix(clean, p+"/") {
			return true
		}
	}
	return false
}

// isCriticalWriteTarget covers configured/system files a redirect or in-place
// write should never silently replace.
func isCriticalWriteTarget(raw string) bool {
	if strings.Contains(strings.ToLower(raw), "authorized_keys") {
		return true
	}
	clean := path.Clean(raw)
	if clean == "/" || clean == "/etc" || clean == "/boot" || clean == "/root" {
		return true
	}
	for _, p := range []string{"/etc", "/boot", "/bin", "/sbin", "/lib", "/lib64", "/usr/bin", "/usr/sbin", "/usr/lib", "/root"} {
		if strings.HasPrefix(clean, p+"/") {
			return true
		}
	}
	if strings.HasPrefix(clean, "/dev/") && !isSafeDeviceSink(clean) {
		return true
	}
	return false
}

func isTempPath(clean string) bool {
	if clean == "/tmp" || clean == "/var/tmp" {
		return false
	}
	return strings.HasPrefix(clean, "/tmp/") || strings.HasPrefix(clean, "/var/tmp/")
}

func hasDotDot(raw string) bool {
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func hasGlob(raw string) bool {
	return strings.ContainsAny(raw, "*?[")
}

// commonTempScope returns a shared directory-or-file prefix for targets that
// are all inside /tmp or /var/tmp. It returns "" when no safe prefix exists.
func commonTempScope(cleaned []string) string {
	if len(cleaned) == 0 {
		return ""
	}
	common := splitPathSegments(cleaned[0])
	for _, p := range cleaned[1:] {
		segs := splitPathSegments(p)
		n := 0
		for n < len(common) && n < len(segs) && common[n] == segs[n] {
			n++
		}
		common = common[:n]
	}
	if len(common) == 0 {
		return ""
	}
	scope := "/" + strings.Join(common, "/")
	if !isTempPath(scope) {
		return ""
	}
	return scope
}

func splitPathSegments(p string) []string {
	trimmed := strings.Trim(path.Clean(p), "/")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "/")
}

// classifyPathOperands grades commands that destroy or overwrite explicit
// path operands (rm, rmdir, truncate). Targets under /tmp or /var/tmp are
// repeatable medium-risk actions eligible for session-similar grants; system
// and root targets are critical; anything else is high.
func classifyPathOperands(reason, category string, operands []word, allowTempSimilar bool) Assessment {
	if len(operands) == 0 {
		return Assessment{Risk: RiskHigh, Category: category, Reason: reason}
	}
	var cleaned []string
	anyTemp := 0
	similarEligible := true
	anyCritical := false
	for _, op := range operands {
		if !op.lit {
			similarEligible = false
			continue
		}
		raw := strings.TrimSpace(op.text)
		if raw == "" {
			continue
		}
		if isCriticalPath(raw) || isRawDevice(raw) {
			anyCritical = true
			continue
		}
		clean := path.Clean(raw)
		if !path.IsAbs(clean) {
			similarEligible = false
			continue
		}
		cleaned = append(cleaned, raw)
		if isTempPath(clean) {
			anyTemp++
		} else {
			similarEligible = false
		}
		if hasGlob(raw) || hasDotDot(raw) {
			similarEligible = false
		}
	}
	if anyCritical {
		return Assessment{Risk: RiskCritical, Category: category, Reason: reason}
	}
	if anyTemp == len(operands) && similarEligible && allowTempSimilar {
		scope := commonTempScope(cleaned)
		if scope != "" {
			return Assessment{Risk: RiskMedium, Category: category, Reason: reason, Scope: scope, Similar: true}
		}
	}
	if anyTemp == len(operands) && similarEligible {
		return Assessment{Risk: RiskHigh, Category: category, Reason: reason}
	}
	return Assessment{Risk: RiskHigh, Category: category, Reason: reason}
}

// hasCriticalOperand reports whether any literal operand is a system path.
func hasCriticalOperand(args []word) bool {
	for _, a := range args {
		if a.lit && isCriticalWriteTarget(a.text) {
			return true
		}
	}
	return false
}
