package manager

import (
	"strings"
	"testing"
)

func TestBuildKillScriptPGID(t *testing.T) {
	script := buildKillScript(startMarker{Kind: markerKindPGID, PID: 4321})
	for _, want := range []string{
		"kill -TERM -4321",
		"kill -TERM 4321",
		"while kill -0 -4321",
		"kill -KILL -4321",
		"kill -KILL 4321",
		"exit 0",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("PGID kill script missing %q:\n%s", want, script)
		}
	}
}

func TestBuildKillScriptPIDTree(t *testing.T) {
	script := buildKillScript(startMarker{Kind: markerKindPID, PID: 99})
	for _, want := range []string{
		"ids=99",
		"ps -A -o pid=,ppid=",
		"awk -v r=99",
		`kill -TERM "$p"`,
		`kill -KILL "$p"`,
		"exit 0",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("PID kill script missing %q:\n%s", want, script)
		}
	}
}
