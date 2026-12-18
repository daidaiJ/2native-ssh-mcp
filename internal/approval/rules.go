package approval

import (
	"fmt"
	"strings"
)

// readonlyCommands are known to only inspect state or print output.
var readonlyCommands = map[string]bool{
	"[": true, "[[": true, ":": true, "alias": true, "basename": true, "cat": true,
	"cd": true, "cmp": true, "column": true, "comm": true, "cut": true, "date": true,
	"df": true, "diff": true, "dirname": true, "du": true, "echo": true, "egrep": true,
	"expr": true, "false": true, "fgrep": true, "file": true, "free": true, "getent": true,
	"grep": true, "head": true, "hostname": true, "id": true, "jobs": true, "join": true,
	"journalctl": true, "less": true, "locale": true, "locate": true, "ls": true,
	"md5sum": true, "more": true, "netstat": true, "nl": true, "nproc": true, "od": true,
	"paste": true, "pgrep": true, "printf": true, "pwd": true, "read": true, "readlink": true,
	"realpath": true, "rev": true, "seq": true, "sha1sum": true, "sha224sum": true,
	"sha256sum": true, "sha384sum": true, "sha512sum": true, "sleep": true, "sort": true,
	"ss": true, "stat": true, "strings": true, "tac": true, "tail": true, "test": true,
	"time": true, "top": true, "tr": true, "true": true, "tty": true, "type": true,
	"uname": true, "uniq": true, "uptime": true, "vmstat": true, "wc": true, "which": true,
	"who": true, "whoami": true, "yes": true,
	"export": true, "local": true, "declare": true, "typeset": true, "set": true,
	"unset": true, "shopt": true, "umask": true, "ulimit": true, "wait": true,
	"exit": true, "return": true, "shift": true, "times": true, "trap": true,
	"getopts": true, "hash": true, "dirs": true, "pushd": true, "popd": true, "let": true,
	"readonly": true,
}

// lowCommands are routine mutating or build/transfer tools that are not
// destructive by themselves. Any critical system path operand raises them.
var lowCommands = map[string]bool{
	"mkdir": true, "touch": true, "cp": true, "mv": true, "ln": true, "install": true,
	"tar": true, "zip": true, "unzip": true, "gzip": true, "gunzip": true, "bzip2": true,
	"xz": true, "curl": true, "wget": true, "rsync": true, "scp": true, "ssh": true,
	"sftp": true, "go": true, "cargo": true, "rustc": true, "gcc": true, "g++": true,
	"clang": true, "make": true, "cmake": true, "ninja": true, "gem": true,
	"composer": true, "mvn": true, "gradle": true, "dotnet": true, "java": true,
	"javac": true, "python": true, "python3": true, "pypy3": true, "node": true,
	"nodejs": true, "ruby": true, "php": true, "lua": true, "perl": true,
	"terraform": true, "tofu": true, "ansible": true, "ansible-playbook": true,
	"helm": true, "aws": true, "gcloud": true, "az": true, "gh": true, "jq": true,
	"yq": true, "base64": true, "openssl": true, "ssh-keygen": true, "nc": true,
	"ncat": true, "socat": true, "tmux": true, "screen": true, "sync": true,
	"watch": true, "ping": true, "dig": true, "nslookup": true, "host": true,
	"traceroute": true, "nmap": true, "git-lfs": true, "crontab": true,
}

func classifyInvocation(name string, rest []word, depth int) Assessment {
	if a, ok := classifyFilesystemInvocation(name, rest, depth); ok {
		return a
	}
	if a, ok := classifyHostInvocation(name, rest); ok {
		return a
	}
	if a, ok := classifyContainerNetInvocation(name, rest); ok {
		return a
	}
	if a, ok := classifyDataInvocation(name, rest); ok {
		return a
	}
	if readonlyCommands[name] {
		return readonlyAssessment()
	}
	if lowCommands[name] {
		if mutatingArgsMayHitSystem(name) && hasCriticalOperand(rest) {
			return Assessment{Risk: RiskHigh, Category: "system-write", Reason: name + " writes to a critical system path"}
		}
		return Assessment{Risk: RiskLow, Category: "routine"}
	}
	return Assessment{
		Risk:     RiskUnknown,
		Category: "unknown-command",
		Reason:   fmt.Sprintf("command %q is not classified by the approval rules", name),
	}
}

func classifyFilesystemInvocation(name string, rest []word, depth int) (Assessment, bool) {
	switch name {
	case "rm", "unlink", "rmdir":
		return classifyDelete(name, rest), true
	case "shred":
		return Assessment{Risk: RiskHigh, Category: "delete", Reason: "shred destroys file contents"}, true
	case "truncate":
		return classifyTruncate(rest), true
	case "dd":
		return classifyDD(rest), true
	case "find":
		return classifyFind(rest, depth), true
	case "chmod", "chown", "chgrp":
		return classifyChmod(name, rest), true
	case "fdisk", "sfdisk", "parted", "wipefs":
		return Assessment{Risk: RiskCritical, Category: "disk", Reason: name + " edits or erases partition data"}, true
	}
	if strings.HasPrefix(name, "mkfs") {
		return Assessment{Risk: RiskCritical, Category: "disk", Reason: "mkfs formats a filesystem"}, true
	}
	return Assessment{}, false
}

func classifyHostInvocation(name string, rest []word) (Assessment, bool) {
	switch name {
	case "systemctl":
		return classifySystemctl(rest), true
	case "service":
		return classifyService(rest), true
	case "kill", "pkill", "killall":
		return Assessment{Risk: RiskMedium, Category: "process", Reason: name + " terminates processes"}, true
	case "shutdown":
		return Assessment{Risk: RiskCritical, Category: "host", Reason: "shutdown takes the host down"}, true
	case "reboot":
		return Assessment{Risk: RiskCritical, Category: "host", Reason: "reboot restarts the host"}, true
	case "halt":
		return Assessment{Risk: RiskCritical, Category: "host", Reason: "halt stops the host"}, true
	case "poweroff":
		return Assessment{Risk: RiskCritical, Category: "host", Reason: "poweroff takes the host down"}, true
	case "init":
		return classifyInit(rest), true
	case "crontab":
		return classifyCrontab(rest), true
	case "userdel":
		return Assessment{Risk: RiskHigh, Category: "account", Reason: "userdel deletes an account"}, true
	case "groupdel":
		return Assessment{Risk: RiskHigh, Category: "account", Reason: "groupdel deletes a group"}, true
	case "useradd", "usermod", "groupadd", "groupmod", "passwd", "chpasswd", "visudo":
		return Assessment{Risk: RiskMedium, Category: "account", Reason: name + " changes accounts or authentication"}, true
	}
	return Assessment{}, false
}

func classifyContainerNetInvocation(name string, rest []word) (Assessment, bool) {
	switch name {
	case "docker", "podman":
		return classifyDocker(rest), true
	case "kubectl":
		return classifyKubectl(rest), true
	case "iptables", "ip6tables":
		return classifyIptables(rest), true
	case "nft":
		return classifyNft(rest), true
	case "ufw":
		return classifyUfw(rest), true
	}
	return Assessment{}, false
}

func classifyDataInvocation(name string, rest []word) (Assessment, bool) {
	switch name {
	case "git":
		return classifyGit(rest), true
	case "mysql", "mariadb", "psql", "sqlite3":
		return classifySQL(name, rest), true
	case "sed", "gsed":
		return classifySed(name, rest), true
	case "tee":
		return classifyTee(rest), true
	case "awk", "gawk", "mawk":
		return classifyAwk(rest), true
	case "python", "python3", "pypy3", "node", "nodejs", "ruby", "php", "lua", "perl":
		return classifyInterpreter(name, rest), true
	case "apt", "apt-get", "yum", "dnf", "apk", "pacman", "zypper":
		return classifyPackageManager(name, rest), true
	case "npm", "yarn", "pnpm", "pip", "pip3":
		return classifyPackageTool(name, rest), true
	case "remove-item":
		return classifyRemoveItem(rest), true
	case "del":
		return classifyWindowsDel(rest), true
	case "rd":
		return classifyWindowsRD(rest), true
	case "format":
		return classifyWindowsFormat(rest), true
	}
	return Assessment{}, false
}

func mutatingArgsMayHitSystem(name string) bool {
	switch name {
	case "cp", "mv", "ln", "install", "tee", "tar", "unzip", "curl", "wget", "rsync", "scp":
		return true
	}
	return false
}

// classifyDelete grades rm/unlink/rmdir by their operand paths.
func classifyDelete(name string, rest []word) Assessment {
	_, operands := parseFlagsAndOperands(rest, nil)
	reason := name + " deletes files"
	if name == "rmdir" {
		reason = "rmdir removes directories"
	}
	return classifyPathOperands(reason, "delete", operands, name != "unlink")
}

func classifyTruncate(rest []word) Assessment {
	_, operands := parseFlagsAndOperands(rest, map[string]bool{"-s": true, "--size": true, "-r": true, "--reference": true})
	if len(operands) == 0 {
		return Assessment{Risk: RiskHigh, Category: "delete", Reason: "truncate destroys file contents"}
	}
	return classifyPathOperands("truncate destroys file contents", "delete", operands, true)
}

func classifyDD(rest []word) Assessment {
	for _, w := range rest {
		if !w.lit {
			continue
		}
		if strings.HasPrefix(w.text, "of=") {
			target := strings.TrimPrefix(w.text, "of=")
			if isRawDevice(target) {
				return Assessment{Risk: RiskCritical, Category: "disk", Reason: "dd writes to a raw device"}
			}
			if isCriticalWriteTarget(target) {
				return Assessment{Risk: RiskHigh, Category: "disk", Reason: "dd writes to a critical system path"}
			}
		}
	}
	for _, w := range rest {
		if !w.lit && strings.Contains(w.text, "of=") {
			return unknownCode("dd output target is computed at run time")
		}
	}
	return Assessment{Risk: RiskLow, Category: "routine"}
}

// classifyFind looks for -delete and -exec/-execdir actions; plain find is
// read-only.
func classifyFind(rest []word, depth int) Assessment {
	best := readonlyAssessment()
	for i := 0; i < len(rest); i++ {
		w := rest[i]
		if !w.lit {
			continue
		}
		switch w.text {
		case "-delete":
			a := Assessment{Risk: RiskHigh, Category: "delete", Reason: "find -delete removes matching files"}
			if riskRank(a.Risk) > riskRank(best.Risk) {
				best = a
			}
		case "-exec", "-execdir", "-ok", "-okdir":
			inner, next := findExecCommand(rest, i+1)
			if a := classifyWords(inner, depth+1); riskRank(a.Risk) > riskRank(best.Risk) {
				best = a
			}
			i = next
		}
	}
	return best
}

// findExecCommand collects the command after -exec up to a ; or + terminator.
func findExecCommand(rest []word, start int) ([]word, int) {
	var inner []word
	for i := start; i < len(rest); i++ {
		if rest[i].lit && (rest[i].text == ";" || rest[i].text == "+") {
			return inner, i
		}
		inner = append(inner, rest[i])
	}
	return inner, len(rest) - 1
}

func classifyChmod(name string, rest []word) Assessment {
	flags, operands := parseFlagsAndOperands(rest, map[string]bool{"--reference": true})
	recursive := flagPresent(flags, "--recursive") || shortFlagCluster(flags, "R")
	if recursive {
		return Assessment{Risk: RiskHigh, Category: "permissions", Reason: name + " -R changes a whole tree"}
	}
	for _, op := range operands {
		if op.lit && isCriticalWriteTarget(op.text) {
			return Assessment{Risk: RiskHigh, Category: "permissions", Reason: name + " changes permissions on a system path"}
		}
	}
	return Assessment{Risk: RiskLow, Category: "routine"}
}

func classifySed(name string, rest []word) Assessment {
	inPlace := false
	for _, w := range rest {
		if w.lit && (w.text == "-i" || strings.HasPrefix(w.text, "-i") || strings.HasPrefix(w.text, "--in-place")) {
			inPlace = true
		}
	}
	if !inPlace {
		return readonlyAssessment()
	}
	_, operands := parseFlagsAndOperands(rest, map[string]bool{"-e": true, "--expression": true, "-f": true, "--file": true})
	for _, op := range operands {
		if op.lit && isCriticalWriteTarget(op.text) {
			return Assessment{Risk: RiskHigh, Category: "system-write", Reason: name + " edits a critical system file"}
		}
	}
	return Assessment{Risk: RiskLow, Category: "edit"}
}

func classifyTee(rest []word) Assessment {
	_, operands := parseFlagsAndOperands(rest, nil)
	for _, op := range operands {
		if op.lit && isCriticalWriteTarget(op.text) {
			return Assessment{Risk: RiskHigh, Category: "system-write", Reason: "tee writes to a critical system file"}
		}
	}
	return Assessment{Risk: RiskLow, Category: "write"}
}

func classifyAwk(rest []word) Assessment {
	for _, w := range rest {
		if !w.lit {
			continue
		}
		t := w.text
		if strings.Contains(t, "system(") || strings.Contains(t, "getline") || strings.Contains(t, `> "`) || strings.Contains(t, `>> "`) {
			return unknownCode("awk program can execute commands or write files")
		}
	}
	return readonlyAssessment()
}

func classifyInterpreter(name string, rest []word) Assessment {
	detect := interpreterInlineFlags[name]
	if detect == nil {
		return Assessment{Risk: RiskLow, Category: "routine"}
	}
	for _, w := range rest {
		if !w.lit {
			continue
		}
		t := w.text
		if !strings.HasPrefix(t, "-") || t == "--" {
			break
		}
		if detect(t) {
			return unknownCode("%s", interpreterInlineReason(name))
		}
	}
	return Assessment{Risk: RiskLow, Category: "routine"}
}

var interpreterInlineFlags = map[string]func(string) bool{
	"python":  pythonInlineFlag,
	"python3": pythonInlineFlag,
	"pypy3":   pythonInlineFlag,
	"perl":    perlInlineFlag,
	"node":    nodeInlineFlag,
	"nodejs":  nodeInlineFlag,
	"ruby":    rubyInlineFlag,
	"php":     func(t string) bool { return t == "-r" },
	"lua":     func(t string) bool { return t == "-e" },
}

func pythonInlineFlag(t string) bool {
	return t == "-c" || (len(t) > 2 && !strings.HasPrefix(t, "--") && strings.Contains(t[1:], "c"))
}

func perlInlineFlag(t string) bool {
	return t == "-e" || t == "-E" || (len(t) > 2 && !strings.HasPrefix(t, "--") && strings.ContainsAny(t[1:], "eE"))
}

func nodeInlineFlag(t string) bool {
	return t == "-e" || t == "--eval" || t == "-p" || t == "--print" || strings.HasPrefix(t, "--eval=")
}

func rubyInlineFlag(t string) bool {
	return t == "-e" || (len(t) > 2 && !strings.HasPrefix(t, "--") && strings.Contains(t[1:], "e"))
}

func interpreterInlineReason(name string) string {
	switch name {
	case "python", "python3", "pypy3":
		return name + " -c executes inline code that is not classified"
	case "node", "nodejs":
		return name + " -e executes inline code that is not classified"
	case "perl":
		return "perl -e executes inline code that is not classified"
	case "ruby":
		return "ruby -e executes inline code that is not classified"
	case "php":
		return "php -r executes inline code that is not classified"
	default:
		return "lua -e executes inline code that is not classified"
	}
}

func classifyInit(rest []word) Assessment {
	for _, w := range rest {
		if !w.lit || strings.HasPrefix(w.text, "-") {
			continue
		}
		if w.text == "0" || w.text == "6" {
			return Assessment{Risk: RiskCritical, Category: "host", Reason: "init 0/6 stops or reboots the host"}
		}
		break
	}
	return Assessment{Risk: RiskLow, Category: "routine"}
}

func classifyCrontab(rest []word) Assessment {
	flags, _ := parseFlagsAndOperands(rest, map[string]bool{"-u": true})
	if flagPresent(flags, "-r") {
		return Assessment{Risk: RiskHigh, Category: "delete", Reason: "crontab -r removes the crontab"}
	}
	if flagPresent(flags, "-l") {
		return readonlyAssessment()
	}
	return Assessment{Risk: RiskLow, Category: "routine"}
}

var sqlDestructive = []string{"drop table", "drop database", "drop schema", "truncate table"}

func classifySQL(name string, rest []word) Assessment {
	for _, w := range rest {
		if !w.lit {
			continue
		}
		lower := strings.ToLower(w.text)
		for _, needle := range sqlDestructive {
			if strings.Contains(lower, needle) {
				return Assessment{Risk: RiskHigh, Category: "database", Reason: "SQL drop/truncate destroys data"}
			}
		}
	}
	return Assessment{Risk: RiskLow, Category: "routine"}
}

func classifyPackageManager(name string, rest []word) Assessment {
	_, operands := parseFlagsAndOperands(rest, nil)
	for _, op := range operands {
		if !op.lit {
			continue
		}
		switch strings.ToLower(op.text) {
		case "remove", "purge", "autoremove", "erase", "rm", "del":
			return Assessment{Risk: RiskHigh, Category: "delete", Reason: name + " " + op.text + " removes packages"}
		}
	}
	return Assessment{Risk: RiskLow, Category: "routine"}
}

func classifyPackageTool(name string, rest []word) Assessment {
	_, operands := parseFlagsAndOperands(rest, nil)
	for _, op := range operands {
		if !op.lit {
			continue
		}
		switch strings.ToLower(op.text) {
		case "uninstall", "remove", "rm", "un":
			return Assessment{Risk: RiskHigh, Category: "delete", Reason: name + " uninstall removes packages"}
		}
	}
	return Assessment{Risk: RiskLow, Category: "routine"}
}

func classifyRemoveItem(rest []word) Assessment {
	recursive, force := false, false
	for _, w := range rest {
		if !w.lit {
			continue
		}
		l := strings.ToLower(w.text)
		if l == "-recurse" || strings.HasPrefix(l, "-recurse") {
			recursive = true
		}
		if l == "-force" || strings.HasPrefix(l, "-force") {
			force = true
		}
	}
	if recursive && force {
		return Assessment{Risk: RiskHigh, Category: "windows", Reason: "PowerShell Remove-Item -Recurse -Force deletes a tree"}
	}
	return Assessment{Risk: RiskLow, Category: "windows"}
}

func classifyWindowsDel(rest []word) Assessment {
	for _, w := range rest {
		if w.lit && strings.EqualFold(w.text, "/s") {
			return Assessment{Risk: RiskHigh, Category: "windows", Reason: "Windows destructive command"}
		}
	}
	return Assessment{Risk: RiskLow, Category: "windows"}
}

func classifyWindowsRD(rest []word) Assessment {
	for _, w := range rest {
		if w.lit && strings.EqualFold(w.text, "/s") {
			return Assessment{Risk: RiskHigh, Category: "windows", Reason: "Windows destructive command"}
		}
	}
	return Assessment{Risk: RiskLow, Category: "windows"}
}

func classifyWindowsFormat(rest []word) Assessment {
	for _, w := range rest {
		if !w.lit {
			continue
		}
		if len(w.text) >= 2 && w.text[1] == ':' {
			return Assessment{Risk: RiskCritical, Category: "disk", Reason: "Windows destructive command"}
		}
	}
	return Assessment{Risk: RiskLow, Category: "windows"}
}
