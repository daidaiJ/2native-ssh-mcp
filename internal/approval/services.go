package approval

import (
	"fmt"
	"strings"
)

var (
	gitReadonly = map[string]bool{
		"status": true, "log": true, "diff": true, "show": true, "blame": true,
		"describe": true, "rev-parse": true, "ls-files": true, "ls-remote": true,
		"shortlog": true, "show-ref": true, "for-each-ref": true, "cat-file": true,
		"count-objects": true, "fsck": true, "grep": true, "reflog": true,
		"version": true, "help": true, "whatchanged": true, "range-diff": true,
	}
	gitLow = map[string]bool{
		"add": true, "am": true, "apply": true, "archive": true, "bisect": true,
		"bundle": true, "cherry-pick": true, "clone": true, "commit": true,
		"config": true, "fetch": true, "format-patch": true, "gc": true, "init": true,
		"lfs": true, "maintenance": true, "merge": true, "mergetool": true,
		"notes": true, "prune": true, "pull": true, "rebase": true, "remote": true,
		"repack": true, "replace": true, "revert": true, "rm": true,
		"show-branch": true, "sparse-checkout": true, "submodule": true, "switch": true,
		"worktree": true, "difftool": true, "gui": true, "bugreport": true,
		"diagnose": true, "var": true, "instaweb": true, "request-pull": true,
		"tag": true, "branch": true,
	}
)

func splitSubcommand(args []word, valueOpts map[string]bool) (string, []word, bool) {
	for i := 0; i < len(args); i++ {
		w := args[i]
		if !w.lit {
			return "", nil, false
		}
		t := w.text
		if t == "--" {
			if i+1 >= len(args) || !args[i+1].lit {
				return "", nil, false
			}
			return strings.ToLower(args[i+1].text), args[i+2:], true
		}
		if strings.HasPrefix(t, "-") && t != "-" {
			if optionTakesValue(t, valueOpts) && i+1 < len(args) {
				i++
			}
			continue
		}
		return strings.ToLower(t), args[i+1:], true
	}
	return "", nil, false
}

var gitGlobalValueOpts = map[string]bool{
	"-C": true, "-c": true, "--git-dir": true, "--work-tree": true,
	"--namespace": true, "--config-env": true, "--super-prefix": true,
}

func classifyGit(rest []word) Assessment {
	sub, args, ok := splitSubcommand(rest, gitGlobalValueOpts)
	if !ok {
		return readonlyAssessment()
	}
	switch sub {
	case "push":
		return classifyGitPush(args)
	case "reset":
		return classifyGitReset(args)
	case "clean":
		return classifyGitClean(args)
	case "checkout":
		return classifyGitCheckout(args)
	case "restore":
		return classifyGitRestore(args)
	case "branch":
		return classifyGitBranch(args)
	case "stash":
		return classifyGitStash(args)
	}
	if gitReadonly[sub] {
		return readonlyAssessment()
	}
	if gitLow[sub] {
		return Assessment{Risk: RiskLow, Category: "routine"}
	}
	return Assessment{Risk: RiskUnknown, Category: "unknown-command", Reason: fmt.Sprintf("git subcommand %q is not classified by the approval rules", sub)}
}

func classifyGitPush(args []word) Assessment {
	flags := collectFlags(args)
	if anyArgContains(args, "--force") || flagPresent(flags, "-f") || shortFlagCluster(flags, "f") {
		return Assessment{Risk: RiskHigh, Category: "discard", Reason: "git push --force overwrites remote history"}
	}
	return Assessment{Risk: RiskLow, Category: "routine"}
}

func classifyGitReset(args []word) Assessment {
	if hasLiteralArg(args, "--hard") {
		return Assessment{Risk: RiskHigh, Category: "discard", Reason: "git reset --hard discards changes"}
	}
	return Assessment{Risk: RiskLow, Category: "routine"}
}

func classifyGitClean(args []word) Assessment {
	flags := collectFlags(args)
	if flagPresent(flags, "-n", "--dry-run") {
		return readonlyAssessment()
	}
	if flagPresent(flags, "--force") || shortFlagCluster(flags, "f") {
		return Assessment{Risk: RiskHigh, Category: "discard", Reason: "git clean removes untracked files"}
	}
	return Assessment{Risk: RiskLow, Category: "routine"}
}

func classifyGitCheckout(args []word) Assessment {
	if hasLiteralArg(args, "--") {
		return Assessment{Risk: RiskHigh, Category: "discard", Reason: "git checkout -- discards working tree changes"}
	}
	return Assessment{Risk: RiskLow, Category: "routine"}
}

func classifyGitRestore(args []word) Assessment {
	flags := collectFlags(args)
	if flagPresent(flags, "--staged") && !flagPresent(flags, "--worktree") {
		return Assessment{Risk: RiskLow, Category: "routine"}
	}
	return Assessment{Risk: RiskHigh, Category: "discard", Reason: "git restore discards working tree changes"}
}

func classifyGitBranch(args []word) Assessment {
	flags := collectFlags(args)
	if flagPresent(flags, "-d", "-D", "--delete") {
		return Assessment{Risk: RiskHigh, Category: "delete", Reason: "git branch delete removes a branch"}
	}
	if len(operandsOf(args)) == 0 {
		return readonlyAssessment()
	}
	return Assessment{Risk: RiskLow, Category: "routine"}
}

func classifyGitStash(args []word) Assessment {
	action, _, has := splitSubcommand(args, nil)
	if !has {
		return Assessment{Risk: RiskLow, Category: "routine"}
	}
	switch action {
	case "list", "show":
		return readonlyAssessment()
	case "drop", "clear":
		return Assessment{Risk: RiskHigh, Category: "discard", Reason: "git stash " + action + " discards stashed changes"}
	}
	return Assessment{Risk: RiskLow, Category: "routine"}
}

var (
	systemctlReadonly = map[string]bool{
		"status": true, "is-active": true, "is-enabled": true, "is-failed": true,
		"is-system-running": true, "show": true, "cat": true, "list-units": true,
		"list-unit-files": true, "list-timers": true, "list-sockets": true,
		"list-jobs": true, "list-dependencies": true, "list-machines": true,
		"list-automounts": true, "list-paths": true, "help": true, "version": true,
		"get-default": true, "show-environment": true, "whoami": true,
	}
	systemctlService = map[string]bool{
		"start": true, "restart": true, "try-restart": true, "reload": true,
		"reload-or-restart": true, "try-reload-or-restart": true, "stop": true,
		"condrestart": true, "force-reload": true,
	}
	systemctlNonSimilar = map[string]bool{
		"enable": true, "disable": true, "mask": true, "unmask": true,
		"preset": true, "preset-all": true, "link": true, "revert": true,
		"set-default": true, "set-property": true, "edit": true, "clean": true,
		"freeze": true, "thaw": true, "bind": true,
	}
	systemctlCritical = map[string]bool{
		"reboot": true, "poweroff": true, "halt": true, "kexec": true,
		"soft-reboot": true, "isolate": true, "rescue": true, "emergency": true,
		"suspend": true, "hibernate": true, "hybrid-sleep": true,
		"suspend-then-hibernate": true,
	}
	systemctlLow = map[string]bool{
		"daemon-reload": true, "daemon-reexec": true, "reset-failed": true,
		"kill": true, "list-unit-files": true,
	}
	systemctlValueOpts = map[string]bool{
		"-H": true, "--host": true, "-M": true, "--machine": true, "-t": true,
		"--type": true, "-p": true, "--property": true, "--state": true,
		"--root": true, "--image": true, "--kill-whom": true, "--kill-value": true,
		"-s": true, "--signal": true, "--when": true, "--message": true,
		"--timestamp": true, "--job-mode": true, "--what": true, "-n": true,
		"--lines": true, "-o": true, "--output": true, "--preset-mode": true,
		"--boot-loader-entry": true, "--boot-loader-menu": true, "--reboot-argument": true,
	}
)

func classifySystemctl(rest []word) Assessment {
	flags, operands := parseFlagsAndOperands(rest, systemctlValueOpts)
	_ = flags
	if len(operands) == 0 {
		return readonlyAssessment()
	}
	if !operands[0].lit {
		return unknownCode("systemctl action is computed at run time")
	}
	action := strings.ToLower(operands[0].text)
	units := operands[1:]
	if systemctlReadonly[action] {
		return readonlyAssessment()
	}
	if systemctlService[action] {
		scope, similar := joinLiteralWords(units)
		return Assessment{
			Risk:     RiskMedium,
			Category: "service",
			Reason:   fmt.Sprintf("systemctl %s changes a service state", action),
			Scope:    scope,
			Similar:  similar,
		}
	}
	if systemctlNonSimilar[action] {
		reason := fmt.Sprintf("systemctl %s changes service enablement", action)
		if action == "kill" {
			reason = "systemctl kill terminates processes"
		}
		return Assessment{Risk: RiskMedium, Category: "service", Reason: reason}
	}
	if systemctlCritical[action] {
		return Assessment{Risk: RiskCritical, Category: "host", Reason: fmt.Sprintf("systemctl %s stops or restarts the host", action)}
	}
	if systemctlLow[action] {
		return Assessment{Risk: RiskLow, Category: "routine"}
	}
	return Assessment{Risk: RiskUnknown, Category: "service", Reason: fmt.Sprintf("systemctl action %q is not classified", action)}
}

func classifyService(rest []word) Assessment {
	_, operands := parseFlagsAndOperands(rest, nil)
	if len(operands) < 2 || !operands[0].lit || !operands[1].lit {
		return readonlyAssessment()
	}
	name := operands[0].text
	action := strings.ToLower(operands[1].text)
	if action == "status" {
		return readonlyAssessment()
	}
	switch action {
	case "start", "stop", "restart", "reload", "force-reload", "try-restart":
		return Assessment{
			Risk:     RiskMedium,
			Category: "service",
			Reason:   fmt.Sprintf("service %s %s changes a service state", name, action),
			Scope:    name,
			Similar:  true,
		}
	}
	return Assessment{Risk: RiskMedium, Category: "service", Reason: fmt.Sprintf("service action %q is not classified", action)}
}

func joinLiteralWords(words []word) (string, bool) {
	if len(words) == 0 {
		return "", false
	}
	parts := make([]string, 0, len(words))
	for _, w := range words {
		if !w.lit || w.text == "" {
			return "", false
		}
		parts = append(parts, w.text)
	}
	return strings.Join(parts, ","), true
}

var (
	dockerReadonly = map[string]bool{
		"ps": true, "images": true, "logs": true, "inspect": true, "version": true,
		"info": true, "stats": true, "top": true, "events": true, "history": true,
		"search": true, "diff": true, "port": true,
	}
	dockerDelete = map[string]bool{
		"rm": true, "rmi": true, "prune": true, "remove": true,
	}
	dockerLow = map[string]bool{
		"run": true, "exec": true, "build": true, "pull": true, "push": true,
		"create": true, "start": true, "cp": true, "save": true, "load": true,
		"commit": true, "import": true, "export": true, "login": true, "logout": true,
		"tag": true, "attach": true, "wait": true, "update": true, "rename": true,
		"network": true, "volume": true, "image": true, "container": true,
		"compose": true, "system": true, "buildx": true, "context": true,
		"secret": true, "config": true, "plugin": true, "builder": true,
	}
	dockerStop      = map[string]bool{"stop": true, "restart": true, "kill": true, "pause": true}
	dockerValueOpts = map[string]bool{
		"-H": true, "--host": true, "--context": true, "--config": true,
		"-l": true, "--log-level": true, "--tlscacert": true, "--tlscert": true,
		"--tlskey": true,
	}
)

func classifyDocker(rest []word) Assessment {
	_, operands := parseFlagsAndOperands(rest, dockerValueOpts)
	if len(operands) == 0 || !operands[0].lit {
		return readonlyAssessment()
	}
	sub := strings.ToLower(operands[0].text)
	args := operands[1:]
	if dockerReadonly[sub] {
		return readonlyAssessment()
	}
	if dockerDelete[sub] {
		return Assessment{Risk: RiskHigh, Category: "delete", Reason: "docker " + sub + " removes containers or images"}
	}
	if dockerStop[sub] {
		scope, similar := joinLiteralWords(args)
		return Assessment{Risk: RiskMedium, Category: "service", Reason: "docker " + sub + " changes container state", Scope: scope, Similar: similar}
	}
	if sub == "system" || sub == "volume" || sub == "network" || sub == "image" || sub == "container" {
		return classifyDockerObject(sub, args)
	}
	if dockerLow[sub] {
		return Assessment{Risk: RiskLow, Category: "routine"}
	}
	return Assessment{Risk: RiskUnknown, Category: "container", Reason: fmt.Sprintf("docker subcommand %q is not classified", sub)}
}

func classifyDockerObject(group string, args []word) Assessment {
	if len(args) == 0 || !args[0].lit {
		return readonlyAssessment()
	}
	action := strings.ToLower(args[0].text)
	switch action {
	case "ls", "list", "inspect", "df", "info", "events", "logs", "history":
		return readonlyAssessment()
	case "rm", "remove", "prune":
		return Assessment{Risk: RiskHigh, Category: "delete", Reason: "docker " + group + " " + action + " removes resources"}
	case "stop", "restart", "kill":
		scope, similar := joinLiteralWords(args[1:])
		return Assessment{Risk: RiskMedium, Category: "service", Reason: "docker " + group + " " + action + " changes container state", Scope: scope, Similar: similar}
	}
	if group == "system" && action == "prune" {
		return Assessment{Risk: RiskHigh, Category: "delete", Reason: "docker system prune removes resources"}
	}
	return Assessment{Risk: RiskLow, Category: "routine"}
}

var (
	kubectlReadonly = map[string]bool{
		"get": true, "describe": true, "logs": true, "top": true, "explain": true,
		"version": true, "api-resources": true, "api-versions": true,
		"cluster-info": true, "events": true, "diff": true, "wait": true,
	}
	kubectlLow = map[string]bool{
		"apply": true, "create": true, "replace": true, "patch": true, "edit": true,
		"scale": true, "rollout": true, "set": true, "run": true, "expose": true,
		"autoscale": true, "cp": true, "exec": true, "attach": true,
		"port-forward": true, "proxy": true, "debug": true, "label": true,
		"annotate": true, "auth": true, "config": true, "plugin": true, "completion": true,
	}
	kubectlValueOpts = map[string]bool{
		"--kubeconfig": true, "--context": true, "--namespace": true, "-n": true,
		"--server": true, "-s": true, "--token": true, "--user": true,
		"--cluster": true, "-o": true, "--output": true, "--as": true,
		"--as-group": true, "--certificate-authority": true, "--client-certificate": true,
		"--client-key": true, "--request-timeout": true, "-v": true, "--v": true,
		"--cache-dir": true, "--selector": true, "-l": true, "--field-selector": true,
		"--filename": true, "-f": true, "--chunk-size": true, "--sort-by": true,
	}
)

func classifyKubectl(rest []word) Assessment {
	sub, args, ok := splitSubcommand(rest, kubectlValueOpts)
	if !ok {
		return readonlyAssessment()
	}
	if kubectlReadonly[sub] {
		return readonlyAssessment()
	}
	switch sub {
	case "delete":
		return Assessment{Risk: RiskHigh, Category: "delete", Reason: "kubectl delete removes resources"}
	case "drain":
		return Assessment{Risk: RiskHigh, Category: "cluster", Reason: "kubectl drain evicts pods from a node"}
	case "cordon", "uncordon", "taint":
		return Assessment{Risk: RiskMedium, Category: "cluster", Reason: "kubectl " + sub + " changes node scheduling"}
	}
	_ = args
	if kubectlLow[sub] {
		return Assessment{Risk: RiskLow, Category: "routine"}
	}
	return Assessment{Risk: RiskUnknown, Category: "cluster", Reason: fmt.Sprintf("kubectl subcommand %q is not classified", sub)}
}

func classifyIptables(rest []word) Assessment {
	flags := collectFlags(rest)
	mutating := map[string]bool{
		"-F": true, "--flush": true, "-A": true, "--append": true,
		"-I": true, "--insert": true, "-D": true, "--delete": true,
		"-R": true, "--replace": true, "-N": true, "--new-chain": true,
		"-X": true, "--delete-chain": true, "-P": true, "--policy": true,
		"-Z": true, "--zero": true, "-E": true, "--rename-chain": true,
	}
	for _, f := range flags {
		if mutating[f] {
			if f == "-F" || f == "--flush" {
				return Assessment{Risk: RiskHigh, Category: "network", Reason: "iptables -F flushes the firewall"}
			}
			return Assessment{Risk: RiskHigh, Category: "network", Reason: "iptables modifies firewall rules"}
		}
	}
	return readonlyAssessment()
}

func classifyNft(rest []word) Assessment {
	for _, w := range rest {
		if !w.lit {
			continue
		}
		l := strings.ToLower(w.text)
		switch l {
		case "flush":
			return Assessment{Risk: RiskHigh, Category: "network", Reason: "nft flush clears the firewall"}
		case "delete", "destroy", "add", "insert", "replace", "rename", "reset":
			return Assessment{Risk: RiskHigh, Category: "network", Reason: "nft modifies firewall rules"}
		case "-f", "--file":
			return Assessment{Risk: RiskHigh, Category: "network", Reason: "nft loads firewall rules from a file"}
		}
	}
	return readonlyAssessment()
}

func classifyUfw(rest []word) Assessment {
	_, operands := parseFlagsAndOperands(rest, nil)
	if len(operands) == 0 || !operands[0].lit {
		return readonlyAssessment()
	}
	action := strings.ToLower(operands[0].text)
	switch action {
	case "status", "show":
		return readonlyAssessment()
	case "reset":
		return Assessment{Risk: RiskHigh, Category: "network", Reason: "ufw reset clears the firewall"}
	case "allow", "deny", "reject", "limit", "delete", "insert", "route", "enable", "disable", "default", "logging":
		return Assessment{Risk: RiskHigh, Category: "network", Reason: "ufw modifies firewall rules"}
	}
	return Assessment{Risk: RiskMedium, Category: "network", Reason: "ufw action is not classified"}
}

func collectFlags(args []word) []string {
	var flags []string
	for _, w := range args {
		if w.lit && strings.HasPrefix(w.text, "-") && w.text != "-" {
			flags = append(flags, w.text)
		}
	}
	return flags
}

func operandsOf(args []word) []word {
	_, operands := parseFlagsAndOperands(args, nil)
	return operands
}

func hasLiteralArg(args []word, want string) bool {
	for _, w := range args {
		if w.lit && w.text == want {
			return true
		}
	}
	return false
}

func anyArgContains(args []word, sub string) bool {
	for _, w := range args {
		if w.lit && strings.Contains(w.text, sub) {
			return true
		}
	}
	return false
}
