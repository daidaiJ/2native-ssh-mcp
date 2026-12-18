package main

import (
	"flag"
	"fmt"
	"os"

	"2native-ssh-mcp/skills"
)

func runInstallSkill(args []string) {
	fs := flag.NewFlagSet("install-skill", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	target := fs.String("target", "all", "Client skill directory to use: claude, codex, agents, or all")
	status := fs.Bool("status", false, "Report each skill's status without changing files")
	remove := fs.Bool("remove", false, "Remove installed skill files owned by 2native-ssh-mcp")
	if err := fs.Parse(args); err != nil {
		os.Exit(1)
	}
	err := skills.Run(skills.InstallOptions{
		Target: *target,
		Status: *status,
		Remove: *remove,
		Out:    os.Stdout,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
