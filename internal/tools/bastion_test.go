package tools

import (
	"strings"
	"testing"

	"2native-ssh-mcp/internal/manager"
)

func TestErrorResultAddsBastionGuidance(t *testing.T) {
	res := errorResult(manager.NewToolError(manager.CodeSFTPError, "SFTP failed: No PTY requested.", false))
	text := resultText(t, res)
	if !strings.Contains(text, `"bastionGuidance"`) || !strings.Contains(text, "transportMode") || !strings.Contains(text, "commandTemplate") {
		t.Fatalf("bastion marker in tool error must add guidance:\n%s", text)
	}
}

func TestErrorResultForAddsBastionGuidanceFromOutput(t *testing.T) {
	cmdRes := manager.CommandResult{
		Status:     manager.StatusExited,
		Stdout:     "Please select one of the assets:",
		ReplaySafe: true,
	}
	res := errorResultFor(manager.NewToolError(manager.CodeCommandExecutionError, "failed", false), cmdRes)
	text := resultText(t, res)
	if !strings.Contains(text, `"bastionGuidance"`) || !strings.Contains(text, "interactive terminal") {
		t.Fatalf("bastion marker in partial output must add guidance:\n%s", text)
	}
}

func TestCommandResultJSONCarriesBastionGuidance(t *testing.T) {
	res := manager.CommandResult{
		Stdout:          "No PTY requested.",
		Status:          manager.StatusOK,
		ReplaySafe:      true,
		BastionGuidance: "use shell transport",
	}
	cfg := configJSONFormat()
	text := resultText(t, commandResult(res, &cfg))
	if !strings.Contains(text, `"bastionGuidance": "use shell transport"`) {
		t.Fatalf("json result must carry bastionGuidance:\n%s", text)
	}
	if rendered := res.Text(); !strings.Contains(rendered, "[bastion] use shell transport") {
		t.Fatalf("text result must carry bastion section:\n%s", rendered)
	}
}
