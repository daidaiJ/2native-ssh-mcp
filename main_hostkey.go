package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"2native-ssh-mcp/internal/config"
	"2native-ssh-mcp/internal/hostkey"
)

func runHostkey(args []string) {
	if len(args) == 0 || args[0] != "forget" {
		fmt.Fprintln(os.Stderr, "usage: 2native-ssh-mcp hostkey forget <host[:port]> [--known-hosts-file <path>] [--config-file <path>]")
		os.Exit(1)
	}
	knownHostsFile, configFile, positional, err := parseHostkeyForgetArgs(args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if len(positional) != 1 {
		fmt.Fprintln(os.Stderr, "usage: 2native-ssh-mcp hostkey forget <host[:port]> [--known-hosts-file <path>] [--config-file <path>]")
		os.Exit(1)
	}
	if err := hostkeyForget(positional[0], knownHostsFile, configFile); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func parseHostkeyForgetArgs(args []string) (knownHostsFile, configFile string, positional []string, err error) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--known-hosts-file" || arg == "-known-hosts-file":
			if i+1 >= len(args) {
				return "", "", nil, errors.New("--known-hosts-file requires a path")
			}
			i++
			knownHostsFile = args[i]
		case strings.HasPrefix(arg, "--known-hosts-file="):
			knownHostsFile = strings.TrimPrefix(arg, "--known-hosts-file=")
		case arg == "--config-file" || arg == "-config-file":
			if i+1 >= len(args) {
				return "", "", nil, errors.New("--config-file requires a path")
			}
			i++
			configFile = args[i]
		case strings.HasPrefix(arg, "--config-file="):
			configFile = strings.TrimPrefix(arg, "--config-file=")
		case strings.HasPrefix(arg, "-"):
			return "", "", nil, fmt.Errorf("unknown flag %q for hostkey forget", arg)
		default:
			positional = append(positional, arg)
		}
	}
	return knownHostsFile, configFile, positional, nil
}

func hostkeyForget(arg, knownHostsFile, configFile string) error {
	target, err := hostkey.ParseTarget(arg)
	if err != nil {
		return err
	}
	if configFile != "" {
		target, knownHostsFile, err = resolveForgetTarget(arg, target, knownHostsFile, configFile)
		if err != nil {
			return err
		}
	}
	if knownHostsFile == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		knownHostsFile = filepath.Join(home, ".ssh", "known_hosts")
	}
	removed, err := hostkey.Forget(knownHostsFile, target.Host, target.Port)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("known_hosts file not found: %s", knownHostsFile)
		}
		return fmt.Errorf("forget host key: %w", err)
	}
	printForgetResult(removed, target, knownHostsFile)
	return nil
}

func resolveForgetTarget(arg string, target hostkey.Target, knownHostsFile, configFile string) (hostkey.Target, string, error) {
	opts, err := config.ParseArgs([]string{"--config-file", configFile})
	if err != nil {
		return target, knownHostsFile, err
	}
	for _, cfg := range opts.Configs {
		if matchesConnectionReference(cfg, arg) {
			target = hostkey.Target{Host: cfg.Host, Port: cfg.Port}
			if knownHostsFile == "" && cfg.KnownHostsFile != "" {
				knownHostsFile = cfg.KnownHostsFile
			}
			break
		}
		if cfg.Host == target.Host && cfg.Port == target.Port && knownHostsFile == "" && cfg.KnownHostsFile != "" {
			knownHostsFile = cfg.KnownHostsFile
		}
	}
	return target, knownHostsFile, nil
}

func printForgetResult(removed []int, target hostkey.Target, knownHostsFile string) {
	if len(removed) == 0 {
		fmt.Printf("No matching known_hosts entries for %s in %s\n", target.Display(), knownHostsFile)
		return
	}
	lineStrs := make([]string, len(removed))
	for i, n := range removed {
		lineStrs[i] = strconv.Itoa(n)
	}
	fmt.Printf("Removed %d known_hosts entr%s for %s from %s (lines: %s)\n",
		len(removed), pluralY(len(removed)), target.Display(), knownHostsFile, strings.Join(lineStrs, ", "))
}

func pluralY(n int) string {
	if n == 1 {
		return "y"
	}
	return "ies"
}

func matchesConnectionReference(cfg *config.SSHConfig, arg string) bool {
	if cfg == nil {
		return false
	}
	if cfg.Name == arg {
		return true
	}
	for _, alias := range cfg.Aliases {
		if alias == arg {
			return true
		}
	}
	return false
}
