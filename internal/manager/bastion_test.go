package manager

import (
	"strings"
	"testing"

	"2native-ssh-mcp/internal/config"
)

func TestBastionGuidanceMarkers(t *testing.T) {
	for _, text := range []string{
		"No PTY requested.\r\n",
		"Please select one of the assets:",
		"ERROR: please select an asset to continue",
	} {
		g := BastionGuidance(text)
		if g == "" {
			t.Fatalf("marker %q must produce guidance", text)
		}
		for _, want := range []string{"transportMode", "commandTemplate", "interactive terminal", "Matched marker"} {
			if !strings.Contains(g, want) {
				t.Fatalf("guidance missing %q: %s", want, g)
			}
		}
	}
	if got := BastionGuidance("normal command output"); got != "" {
		t.Fatalf("unrelated output must not get bastion guidance: %s", got)
	}
}

func TestFinalizeCommandSetsBastionGuidance(t *testing.T) {
	m, err := New(map[string]*config.SSHConfig{
		"c": {Name: "c", Host: "h", Username: "u", Port: 22},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	res, err := m.finalizeCommand("c", nil, "ls", CommandResult{
		Stdout:   "No PTY requested.\n",
		Status:   StatusOK,
		ExitCode: 0,
	}, nil, commandAudit{})
	if err != nil {
		t.Fatal(err)
	}
	if res.BastionGuidance == "" {
		t.Fatal("bastion marker in output must set BastionGuidance")
	}
	if !strings.Contains(res.Text(), "[bastion]") || !strings.Contains(res.Text(), "transportMode") {
		t.Fatalf("text rendering must include the bastion section:\n%s", res.Text())
	}
}
