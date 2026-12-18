package approval

import (
	"fmt"
	"strings"
)

var (
	sudoValueOpts = map[string]bool{
		"-u": true, "-g": true, "-p": true, "-C": true, "-r": true, "-t": true,
		"-T": true, "-U": true, "-D": true, "-R": true,
		"--user": true, "--group": true, "--prompt": true, "--close-from": true,
		"--role": true, "--type": true, "--command-timeout": true,
		"--other-user": true, "--chdir": true, "--chroot": true,
	}
	doasValueOpts   = map[string]bool{"-C": true, "-u": true}
	envValueOpts    = map[string]bool{"-u": true, "--unset": true, "-C": true, "--chdir": true}
	niceValueOpts   = map[string]bool{"-n": true, "--adjustment": true}
	stdbufValueOpts = map[string]bool{
		"-i": true, "-o": true, "-e": true, "--input": true, "--output": true, "--error": true,
	}
	timeValueOpts    = map[string]bool{"-o": true, "--output": true, "-f": true, "--format": true}
	execValueOpts    = map[string]bool{"-a": true}
	timeoutValueOpts = map[string]bool{"-s": true, "--signal": true, "-k": true, "--kill-after": true}
	xargsValueOpts   = map[string]bool{
		"-a": true, "--arg-file": true, "-d": true, "--delimiter": true,
		"-E": true, "--eof": true, "-I": true, "--replace": true,
		"-L": true, "--max-lines": true, "-n": true, "--max-args": true,
		"-P": true, "--max-procs": true, "-s": true, "--max-chars": true,
		"--process-slot-var": true,
	}
)

func readonlyAssessment() Assessment {
	return Assessment{Risk: RiskReadonly}
}

func unknownCode(format string, args ...any) Assessment {
	return Assessment{
		Risk:     RiskUnknown,
		Category: "dynamic-code",
		Reason:   fmt.Sprintf(format, args...),
	}
}

// classifyWords grades one command invocation. Wrappers that run another
// command (sudo, env, timeout, xargs, shells with -c, eval) are unwrapped
// structurally instead of being pattern-matched.
func classifyWords(args []word, depth int) Assessment {
	if len(args) == 0 {
		return readonlyAssessment()
	}
	if depth > maxNesting {
		return Assessment{
			Risk:     RiskUnknown,
			Category: "dynamic-code",
			Reason:   "command nesting is too deep to classify statically",
		}
	}
	if !args[0].lit {
		return Assessment{
			Risk:     RiskUnknown,
			Category: "dynamic-command",
			Reason:   "the command name is computed at run time",
		}
	}
	name := strings.ToLower(args[0].text)
	rest := args[1:]
	if inner, direct, handled := unwrapCommand(name, rest, depth); handled {
		if direct != nil {
			return *direct
		}
		return classifyWords(inner, depth+1)
	}
	return classifyInvocation(name, rest, depth)
}

func unwrapCommand(name string, rest []word, depth int) ([]word, *Assessment, bool) {
	switch name {
	case "sudo":
		return dropOptsAndAssignments(rest, sudoValueOpts), nil, true
	case "doas":
		return dropOptsAndAssignments(rest, doasValueOpts), nil, true
	case "env":
		if envHasSplitString(rest) {
			a := unknownCode("env -S runs a command string that is not classified")
			return nil, &a, true
		}
		return dropOptsAndAssignments(rest, envValueOpts), nil, true
	case "nohup", "setsid", "builtin":
		return dropOptsAndAssignments(rest, nil), nil, true
	case "nice":
		return dropOptsAndAssignments(rest, niceValueOpts), nil, true
	case "stdbuf":
		return dropOptsAndAssignments(rest, stdbufValueOpts), nil, true
	case "time":
		return dropOptsAndAssignments(rest, timeValueOpts), nil, true
	case "exec":
		return dropOptsAndAssignments(rest, execValueOpts), nil, true
	case "timeout":
		inner := dropOptsAndAssignments(rest, timeoutValueOpts)
		if len(inner) == 0 {
			a := readonlyAssessment()
			return nil, &a, true
		}
		if !inner[0].lit {
			a := unknownCode("timeout duration is computed at run time")
			return nil, &a, true
		}
		return inner[1:], nil, true
	case "command":
		if hasFlag(rest, "-v", "-V") {
			a := readonlyAssessment()
			return nil, &a, true
		}
		return dropOptsAndAssignments(rest, nil), nil, true
	case "xargs":
		a := classifyWords(parseXargs(rest), depth+1)
		return nil, &a, true
	case "eval":
		a := classifyEval(rest, depth)
		return nil, &a, true
	case "source", ".":
		a := unknownCode("%s executes a script file that is not classified", name)
		return nil, &a, true
	case "sh", "bash", "dash", "zsh", "ash", "ksh", "mksh", "fish", "csh", "tcsh":
		a := classifyShell(rest, depth)
		return nil, &a, true
	case "su":
		a := classifySu(rest, depth)
		return nil, &a, true
	}
	return nil, nil, false
}

func envHasSplitString(args []word) bool {
	for _, w := range args {
		if w.lit && (w.text == "-S" || w.text == "--split-string" || strings.HasPrefix(w.text, "--split-string=")) {
			return true
		}
	}
	return false
}

func hasFlag(args []word, flags ...string) bool {
	for _, w := range args {
		if !w.lit {
			continue
		}
		for _, f := range flags {
			if w.text == f {
				return true
			}
		}
	}
	return false
}

func classifyEval(rest []word, depth int) Assessment {
	if len(rest) == 0 {
		return readonlyAssessment()
	}
	parts := make([]string, 0, len(rest))
	for _, w := range rest {
		if !w.lit {
			return unknownCode("eval executes dynamically built shell code")
		}
		parts = append(parts, w.text)
	}
	return assessShellString(strings.Join(parts, " "), depth)
}

// classifyShell handles sh/bash/zsh/...: a literal -c string is classified
// recursively, while a script file or stdin-fed shell cannot be inspected and
// becomes unknown.
func classifyShell(rest []word, depth int) Assessment {
	for i := 0; i < len(rest); i++ {
		w := rest[i]
		if !w.lit {
			return unknownCode("shell arguments are computed at run time")
		}
		t := w.text
		switch {
		case t == "--":
			if i+1 >= len(rest) {
				return unknownCode("shell reads commands from a script or stdin that are not classified")
			}
			return unknownCode("shell executes a script file or stdin that is not classified")
		case strings.HasPrefix(t, "--"):
			continue
		case isShellShortOption(t):
			a, consume := classifyShellShortOption(rest, i, t, depth)
			if a != nil {
				return *a
			}
			if consume {
				i++
			}
			continue
		case isShellPlusOption(t):
			if t == "+o" || t == "+O" {
				i++
			}
			continue
		default:
			return unknownCode("shell executes a script file that is not classified")
		}
	}
	return unknownCode("shell reads commands from a script or stdin that are not classified")
}

func isShellShortOption(t string) bool {
	return len(t) > 1 && t[0] == '-'
}

func isShellPlusOption(t string) bool {
	return len(t) > 1 && t[0] == '+'
}

// classifyShellShortOption handles short flags: -c runs the next literal
// string, -o/-O consume a following option name.
func classifyShellShortOption(rest []word, i int, t string, depth int) (*Assessment, bool) {
	if strings.ContainsRune(t[1:], 'c') {
		if i+1 >= len(rest) {
			a := unknownCode("shell -c has no command string")
			return &a, false
		}
		script := rest[i+1]
		if !script.lit {
			a := unknownCode("shell -c command string is computed at run time")
			return &a, false
		}
		a := assessShellString(script.text, depth)
		return &a, false
	}
	return nil, t == "-o" || t == "-O"
}

// classifySu unwraps `su [-c script] [user]`: a literal command string is
// classified like sh -c; an interactive/login shell is unknown.
func classifySu(rest []word, depth int) Assessment {
	var command *word
	suValueOpts := map[string]bool{"-s": true, "--shell": true, "-g": true, "--group": true, "-G": true, "--supp-group": true, "-w": true}
	for i := 0; i < len(rest); i++ {
		w := rest[i]
		if !w.lit {
			return unknownCode("su arguments are computed at run time")
		}
		t := w.text
		switch {
		case t == "-c" || t == "--command":
			if i+1 >= len(rest) {
				return unknownCode("su -c has no command string")
			}
			cmd := rest[i+1]
			command = &cmd
			i++
		case strings.HasPrefix(t, "--command="):
			command = &word{text: strings.TrimPrefix(t, "--command="), lit: true}
		case t == "-" || t == "-l" || t == "--login" || t == "-m" || t == "-p" || t == "--preserve-environment":
		case strings.HasPrefix(t, "-"):
			if optionTakesValue(t, suValueOpts) && i+1 < len(rest) {
				i++
			}
		}
	}
	if command == nil {
		return unknownCode("su starts an interactive shell or login profile that is not classified")
	}
	if !command.lit {
		return unknownCode("su -c command string is computed at run time")
	}
	return assessShellString(command.text, depth)
}

// parseXargs skips xargs options and returns the command xargs will run.
func parseXargs(args []word) []word {
	for i := 0; i < len(args); i++ {
		w := args[i]
		if !w.lit {
			return args[i:]
		}
		if w.text == "--" {
			return args[i+1:]
		}
		if strings.HasPrefix(w.text, "-") && w.text != "-" {
			if optionTakesValue(w.text, xargsValueOpts) && i+1 < len(args) {
				i++
			}
			continue
		}
		return args[i:]
	}
	return nil
}

// dropOptsAndAssignments skips option flags (consuming values for valueOpts),
// VAR=value prefixes and a leading --, returning the remaining command.
func dropOptsAndAssignments(args []word, valueOpts map[string]bool) []word {
	for i := 0; i < len(args); i++ {
		w := args[i]
		if !w.lit {
			return args[i:]
		}
		if w.text == "--" {
			return args[i+1:]
		}
		if isAssignmentWord(w) {
			continue
		}
		if strings.HasPrefix(w.text, "-") && w.text != "-" {
			if optionTakesValue(w.text, valueOpts) && i+1 < len(args) {
				i++
			}
			continue
		}
		return args[i:]
	}
	return nil
}

func isAssignmentWord(w word) bool {
	if !w.lit {
		return false
	}
	name, _, ok := strings.Cut(w.text, "=")
	if !ok || name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if i == 0 {
			if !isIdentStart(c) {
				return false
			}
			continue
		}
		if !isIdentPart(c) {
			return false
		}
	}
	return true
}

func isIdentStart(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func isIdentPart(c byte) bool {
	return isIdentStart(c) || c >= '0' && c <= '9'
}

func optionTakesValue(opt string, withValue map[string]bool) bool {
	if len(withValue) == 0 {
		return false
	}
	if withValue[opt] {
		return true
	}
	if strings.Contains(opt, "=") {
		return false
	}
	if strings.HasPrefix(opt, "--") {
		return withValue[opt]
	}
	if len(opt) > 2 && withValue[opt[:2]] {
		return false // attached value, e.g. -uroot or -n5
	}
	return false
}

// parseFlagsAndOperands splits simple options from operands, respecting a
// literal -- terminator. Non-literal words stay operands so callers can mark
// their targets dynamic.
func parseFlagsAndOperands(args []word, valueOpts map[string]bool) (flags []string, operands []word) {
	for i := 0; i < len(args); i++ {
		w := args[i]
		if !w.lit {
			operands = append(operands, w)
			continue
		}
		if w.text == "--" {
			operands = append(operands, args[i+1:]...)
			break
		}
		if strings.HasPrefix(w.text, "-") && w.text != "-" {
			flags = append(flags, w.text)
			if optionTakesValue(w.text, valueOpts) && i+1 < len(args) {
				i++
			}
			continue
		}
		operands = append(operands, w)
	}
	return flags, operands
}

func flagPresent(flags []string, names ...string) bool {
	for _, f := range flags {
		for _, n := range names {
			if f == n || strings.HasPrefix(f, n+"=") {
				return true
			}
		}
	}
	return false
}

func shortFlagCluster(flags []string, chars string) bool {
	for _, f := range flags {
		if len(f) < 2 || f[0] != '-' || f[1] == '-' {
			continue
		}
		if strings.ContainsAny(f[1:], chars) {
			return true
		}
	}
	return false
}

func classifyRedirect(r redirectInfo, depth int) Assessment {
	if !r.write {
		return readonlyAssessment()
	}
	_ = depth
	if !r.target.lit {
		return unknownCode("redirect target is computed at run time")
	}
	target := r.target.text
	if target == "" {
		return readonlyAssessment()
	}
	if isSafeDeviceSink(target) {
		return readonlyAssessment()
	}
	if isRawDevice(target) {
		return Assessment{Risk: RiskCritical, Category: "disk", Reason: "redirect overwrites a raw disk device"}
	}
	if isCriticalWriteTarget(target) {
		return Assessment{Risk: RiskHigh, Category: "redirect", Reason: "redirect overwrites a critical system file"}
	}
	return Assessment{Risk: RiskLow, Category: "write"}
}
