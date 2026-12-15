package tools

import (
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"2native-ssh-mcp/internal/manager"
)

func TestErrorResultMergesToolErrorDetails(t *testing.T) {
	te := manager.NewToolError(manager.CodeRemoteStateUnknown, "commit unknown", false)
	te.Details = map[string]any{"submissionState": "unknown", "nextAction": "check remote state"}
	res := errorResult(te)
	if len(res.Content) == 0 {
		t.Fatal("no content")
	}
	txt, ok := res.Content[0].(mcp.TextContent)
	if !ok {
		t.Fatal("unexpected content type")
	}
	for _, want := range []string{`"submissionState"`, `"unknown"`, `"nextAction"`} {
		if !strings.Contains(txt.Text, want) {
			t.Fatalf("missing %s in %s", want, txt.Text)
		}
	}
}
