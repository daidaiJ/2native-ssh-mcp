package tools

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"2native-ssh-mcp/internal/config"
	"2native-ssh-mcp/internal/manager"
)

// mockApprovalSession implements server.SessionWithElicitation with a canned
// response, mirroring mcp-go's own elicitation test mocks.
type mockApprovalSession struct {
	sessionID string
	result    *mcp.ElicitationResult
	err       error
	requested *mcp.ElicitationRequest
}

func (s *mockApprovalSession) Initialize()       {}
func (s *mockApprovalSession) Initialized() bool { return true }
func (s *mockApprovalSession) NotificationChannel() chan<- mcp.JSONRPCNotification {
	return make(chan mcp.JSONRPCNotification, 1)
}
func (s *mockApprovalSession) SessionID() string { return s.sessionID }
func (s *mockApprovalSession) RequestElicitation(_ context.Context, request mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
	s.requested = &request
	return s.result, s.err
}

func ctxWithSession(session server.ClientSession) context.Context {
	srv := server.NewMCPServer("test", "1.0.0", server.WithElicitation())
	return srv.WithContext(context.Background(), session)
}

func askConfig() *config.SSHConfig {
	return &config.SSHConfig{
		Name:         "prod",
		Host:         "h",
		Username:     "u",
		Port:         22,
		ApprovalMode: config.ApprovalModeAskDestructive,
	}
}

func TestGateAutoModeNeverAsks(t *testing.T) {
	// No session in the context: if the gate tried to elicit, it would
	// produce a fail-open note. auto mode must stay completely silent.
	proceed, note, outcome, decline := approvalGate(context.Background(), nil, &config.SSHConfig{Name: "dev", ApprovalMode: config.ApprovalModeAuto}, "rm -rf /")
	if !proceed || note != "" || decline != nil {
		t.Fatalf("auto mode must pass through untouched, got proceed=%v note=%q decline=%v", proceed, note, decline)
	}
	if outcome != manager.ApprovalAuto {
		t.Fatalf("auto mode must audit as %q, got %q", manager.ApprovalAuto, outcome)
	}
}

func TestGateSafeCommandNeverAsks(t *testing.T) {
	proceed, note, outcome, decline := approvalGate(context.Background(), nil, askConfig(), "ls -la /var/log")
	if !proceed || note != "" || decline != nil {
		t.Fatalf("safe command must pass through, got proceed=%v note=%q decline=%v", proceed, note, decline)
	}
	if outcome != manager.ApprovalNone {
		t.Fatalf("safe command must audit as %q, got %q", manager.ApprovalNone, outcome)
	}
}

func TestGateFailOpenWithoutSession(t *testing.T) {
	// No elicitation-capable session: command still runs, note appended.
	proceed, note, outcome, decline := approvalGate(context.Background(), server.NewMCPServer("test", "1.0.0", server.WithElicitation()), askConfig(), "rm -rf /tmp/build")
	if !proceed || decline != nil {
		t.Fatalf("fail-open must proceed without a decline result, got proceed=%v decline=%v", proceed, decline)
	}
	if note == "" || !contains(note, "does not support MCP elicitation") || !contains(note, `"prod"`) {
		t.Fatalf("note must name the connection and the reason, got %q", note)
	}
	if outcome != manager.ApprovalFailOpen {
		t.Fatalf("fail-open must audit as %q, got %q", manager.ApprovalFailOpen, outcome)
	}
}

// A session that has not been opened yet must still gate through the target
// connection's approval mode. ConfigFor("new-session", ...) intentionally
// returns nil for an unknown session, so wrapWithGate has to resolve the
// connection directly instead of treating the call as auto.
func TestWrapWithGateResolvesNewSessionConnection(t *testing.T) {
	m, err := manager.New(map[string]*config.SSHConfig{
		"prod":    {Name: "prod", Host: "h", Username: "u", Port: 22, ApprovalMode: config.ApprovalModeAskDestructive},
		"default": {Name: "default", Host: "h2", Username: "u", Port: 22, ApprovalMode: config.ApprovalModeAskDestructive},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name           string
		connectionName string
		wantConnection string
	}{
		{name: "explicit connection", connectionName: "prod", wantConnection: `"prod"`},
		{name: "default connection", connectionName: "", wantConnection: `"default"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := server.NewMCPServer("test", "1.0.0", server.WithElicitation())
			proceed, note, outcome, decline := wrapWithGate(
				context.Background(), srv, m, "new-session", tt.connectionName, "rm -rf /tmp/build")
			if !proceed || decline != nil {
				t.Fatalf("fail-open must proceed without a decline result, got proceed=%v decline=%v", proceed, decline)
			}
			if outcome != manager.ApprovalFailOpen {
				t.Fatalf("new session must be gated by the target connection, got outcome %q", outcome)
			}
			if !contains(note, "does not support MCP elicitation") || !contains(note, tt.wantConnection) {
				t.Fatalf("note must name the resolved connection and the reason, got %q", note)
			}
		})
	}
}

func TestGateFailOpenOnTransportError(t *testing.T) {
	s := &mockApprovalSession{sessionID: "s1", err: context.DeadlineExceeded}
	proceed, note, outcome, decline := approvalGate(ctxWithSession(s), server.NewMCPServer("test", "1.0.0", server.WithElicitation()), askConfig(), "rm -rf /tmp/build")
	if !proceed || decline != nil {
		t.Fatalf("transport error must fail open, got proceed=%v decline=%v", proceed, decline)
	}
	if !contains(note, "elicitation failed") {
		t.Fatalf("note must mention the elicitation failure, got %q", note)
	}
	if outcome != manager.ApprovalFailOpen {
		t.Fatalf("transport error must audit as %q, got %q", manager.ApprovalFailOpen, outcome)
	}
	if s.requested == nil {
		t.Fatal("expected an elicitation request to be sent")
	}
}

func TestGateDeclineBlocks(t *testing.T) {
	s := &mockApprovalSession{sessionID: "s1", result: &mcp.ElicitationResult{
		ElicitationResponse: mcp.ElicitationResponse{Action: mcp.ElicitationResponseActionDecline},
	}}
	proceed, note, outcome, decline := approvalGate(ctxWithSession(s), server.NewMCPServer("test", "1.0.0", server.WithElicitation()), askConfig(), "rm -rf /tmp/build")
	if proceed || note != "" || decline == nil {
		t.Fatalf("decline must block with a decline result, got proceed=%v note=%q decline=%v", proceed, note, decline)
	}
	if outcome != manager.ApprovalDeclined {
		t.Fatalf("decline must audit as %q, got %q", manager.ApprovalDeclined, outcome)
	}
	text := resultText(t, decline)
	if !contains(text, `"executed": false`) {
		t.Fatalf("decline result must report executed=false, got %s", text)
	}
}

func TestGateCancelBlocks(t *testing.T) {
	s := &mockApprovalSession{sessionID: "s1", result: &mcp.ElicitationResult{
		ElicitationResponse: mcp.ElicitationResponse{Action: mcp.ElicitationResponseActionCancel},
	}}
	proceed, _, outcome, decline := approvalGate(ctxWithSession(s), server.NewMCPServer("test", "1.0.0", server.WithElicitation()), askConfig(), "rm -rf /tmp/build")
	if proceed || decline == nil {
		t.Fatalf("cancel must block, got proceed=%v decline=%v", proceed, decline)
	}
	if outcome != manager.ApprovalDeclined {
		t.Fatalf("cancel must audit as %q, got %q", manager.ApprovalDeclined, outcome)
	}
}

func TestGateAcceptProceeds(t *testing.T) {
	s := &mockApprovalSession{sessionID: "s1", result: &mcp.ElicitationResult{
		ElicitationResponse: mcp.ElicitationResponse{Action: mcp.ElicitationResponseActionAccept},
	}}
	proceed, note, outcome, decline := approvalGate(ctxWithSession(s), server.NewMCPServer("test", "1.0.0", server.WithElicitation()), askConfig(), "rm -rf /tmp/build")
	if !proceed || note != "" || decline != nil {
		t.Fatalf("accept must proceed cleanly, got proceed=%v note=%q decline=%v", proceed, note, decline)
	}
	if outcome != manager.ApprovalAccepted {
		t.Fatalf("accept must audit as %q, got %q", manager.ApprovalAccepted, outcome)
	}
}

func TestGateAcceptWithConfirmFalseBlocks(t *testing.T) {
	s := &mockApprovalSession{sessionID: "s1", result: &mcp.ElicitationResult{
		ElicitationResponse: mcp.ElicitationResponse{
			Action:  mcp.ElicitationResponseActionAccept,
			Content: map[string]any{"confirm": false},
		},
	}}
	proceed, _, outcome, decline := approvalGate(ctxWithSession(s), server.NewMCPServer("test", "1.0.0", server.WithElicitation()), askConfig(), "rm -rf /tmp/build")
	if proceed || decline == nil {
		t.Fatalf("accept with confirm=false must block, got proceed=%v decline=%v", proceed, decline)
	}
	if outcome != manager.ApprovalDeclined {
		t.Fatalf("confirm=false must audit as %q, got %q", manager.ApprovalDeclined, outcome)
	}
}

func TestGateElicitationMessageCarriesCommandAndReason(t *testing.T) {
	s := &mockApprovalSession{sessionID: "s1", result: &mcp.ElicitationResult{
		ElicitationResponse: mcp.ElicitationResponse{Action: mcp.ElicitationResponseActionAccept},
	}}
	_, _, _, _ = approvalGate(ctxWithSession(s), server.NewMCPServer("test", "1.0.0", server.WithElicitation()), askConfig(), "rm -rf /tmp/build")
	msg := s.requested.Params.Message
	if !contains(msg, "prod") || !contains(msg, "rm -rf /tmp/build") || !contains(msg, "deletes files") {
		t.Fatalf("elicitation message must carry connection, command and reason, got %q", msg)
	}
}

func TestAppendNote(t *testing.T) {
	res := mcp.NewToolResultText("output")
	got := appendNote(res, "note body")
	if text := resultText(t, got); !contains(text, "output") || !contains(text, "note body") {
		t.Fatalf("note must be appended to the result text, got %q", text)
	}
	if same := appendNote(mcp.NewToolResultText("x"), ""); same == nil {
		t.Fatal("empty note must return the original result")
	}
}

// blockingApprovalSession waits for its context to finish, simulating a
// client that advertised elicitation but never answers.
type blockingApprovalSession struct {
	mockApprovalSession
}

func (s *blockingApprovalSession) RequestElicitation(ctx context.Context, _ mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestGateTimeoutFailsClosed(t *testing.T) {
	old := elicitationTimeout
	elicitationTimeout = 50 * time.Millisecond
	defer func() { elicitationTimeout = old }()

	s := &blockingApprovalSession{mockApprovalSession{sessionID: "s1"}}
	proceed, note, outcome, decline := approvalGate(ctxWithSession(s), server.NewMCPServer("test", "1.0.0", server.WithElicitation()), askConfig(), "rm -rf /tmp/build")
	if proceed || note != "" || decline == nil {
		t.Fatalf("timeout must fail closed, got proceed=%v note=%q decline=%v", proceed, note, decline)
	}
	if outcome != manager.ApprovalTimeout {
		t.Fatalf("timeout must audit as %q, got %q", manager.ApprovalTimeout, outcome)
	}
	if text := resultText(t, decline); !contains(text, "did not respond within") {
		t.Fatalf("decline reason must mention the timeout, got %s", text)
	}
}

func contains(s, sub string) bool {
	return strings.Contains(s, sub)
}

// The approval prompt is the human's last checkpoint: it must show which
// machine the destructive command will hit, not just the connection name.
func TestConfirmationRequestShowsHost(t *testing.T) {
	req := confirmationRequest(&config.SSHConfig{Name: "default", Host: "203.0.113.5", Port: 22}, "rm -rf /tmp/x", "matches rm -rf")
	if !strings.Contains(req.Params.Message, `connection "default" (host 203.0.113.5:22)`) {
		t.Fatalf("approval prompt must carry the host, got:\n%s", req.Params.Message)
	}
	// No host configured (shell transport edge): name only, no empty host.
	req = confirmationRequest(&config.SSHConfig{Name: "bare"}, "x", "y")
	if strings.Contains(req.Params.Message, "(host") {
		t.Fatalf("prompt without a host must not render an empty host part:\n%s", req.Params.Message)
	}
}
