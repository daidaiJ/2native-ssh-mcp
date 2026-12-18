package main

import (
	"flag"
	"fmt"
	"os"
	"strings"

	"2native-ssh-mcp/internal/importer"
)

// repeatableString collects a flag value passed one or more times; comma
// separated values are split as well for convenience.
type repeatableString []string

func (r *repeatableString) String() string { return strings.Join(*r, ",") }

func (r *repeatableString) Set(v string) error {
	for _, part := range strings.Split(v, ",") {
		if p := strings.TrimSpace(part); p != "" {
			*r = append(*r, p)
		}
	}
	return nil
}

func runImportSSHConfig(args []string) {
	fs := flag.NewFlagSet("import-ssh-config", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var hosts repeatableString
	fs.Var(&hosts, "host", "SSH config alias or glob pattern to import (repeatable; default: all concrete hosts)")
	sshConfigFile := fs.String("ssh-config-file", "", "OpenSSH client config path (default: ~/.ssh/config)")
	configFile := fs.String("config-file", "", "Target 2native-ssh-mcp JSON config file (required with --write)")
	write := fs.Bool("write", false, "Write the merged config (default prints a preview only)")
	conflict := fs.String("conflict", importer.ConflictSkip, "Conflict policy for existing names/aliases: skip, overwrite, or rename")
	if err := fs.Parse(args); err != nil {
		os.Exit(1)
	}
	err := importer.Run(importer.Options{
		SSHConfigFile: *sshConfigFile,
		ConfigFile:    *configFile,
		Hosts:         hosts,
		Write:         *write,
		Conflict:      *conflict,
		Out:           os.Stdout,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
