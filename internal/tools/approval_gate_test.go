package tools

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"2native-ssh-mcp/internal/approval"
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
	requests  int
}

func (s *mockApprovalSession) Initialize()       {}
func (s *mockApprovalSession) Initialized() bool { return true }
func (s *mockApprovalSession) NotificationChannel() chan<- mcp.JSONRPCNotification {
	return make(chan mcp.JSONRPCNotification, 1)
}
func (s *mockApprovalSession) SessionID() string { return s.sessionID }
func (s *mockApprovalSession) RequestElicitation(_ context.Context, request mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
	s.requested = &request
	s.requests++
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

func acceptDecision(decision string) *mcp.ElicitationResult {
	return &mcp.ElicitationResult{
		ElicitationResponse: mcp.ElicitationResponse{
			Action:  mcp.ElicitationResponseActionAccept,
			Content: map[string]any{"decision": decision},
		},
	}
}

func TestGateAutoModeNeverAsks(t *testing.T) {
	// No session in the context: if the gate tried to elicit, it would
	// produce a fail-open note. auto mode must stay completely silent.
	g := approvalGate(context.Background(), nil, &config.SSHConfig{Name: "dev", ApprovalMode: config.ApprovalModeAuto}, "rm -rf /")
	if !g.Proceed || g.Note != "" || g.Decline != nil {
		t.Fatalf("auto mode must pass through untouched, got proceed=%v note=%q decline=%v", g.Proceed, g.Note, g.Decline)
	}
	if g.Outcome != manager.ApprovalAuto {
		t.Fatalf("auto mode must audit as %q, got %q", manager.ApprovalAuto, g.Outcome)
	}
	if g.Assessment.Risk != approval.RiskCritical || g.Assessment.Category != "delete" {
		t.Fatalf("auto mode must still classify for audit, got %+v", g.Assessment)
	}
}

func TestGateSafeCommandNeverAsks(t *testing.T) {
	g := approvalGate(context.Background(), nil, askConfig(), "ls -la /var/log")
	if !g.Proceed || g.Note != "" || g.Decline != nil {
		t.Fatalf("safe command must pass through, got proceed=%v note=%q decline=%v", g.Proceed, g.Note, g.Decline)
	}
	if g.Outcome != manager.ApprovalNone {
		t.Fatalf("safe command must audit as %q, got %q", manager.ApprovalNone, g.Outcome)
	}
	if g.Assessment.Risk != approval.RiskReadonly {
		t.Fatalf("safe command must classify readonly, got %+v", g.Assessment)
	}
}

func TestGateQuotedLookalikeNotGated(t *testing.T) {
	g := approvalGate(context.Background(), nil, askConfig(), `echo "a && rm -rf /"`)
	if !g.Proceed || g.Outcome != manager.ApprovalNone || g.Assessment.Destructive() {
		t.Fatalf("quoted text must not trigger the gate, got %+v", g)
	}
}

func TestGateFailOpenWithoutSession(t *testing.T) {
	// No elicitation-capable session: command still runs, note appended.
	g := approvalGate(context.Background(), server.NewMCPServer("test", "1.0.0", server.WithElicitation()), askConfig(), "rm -rf /tmp/build")
	if !g.Proceed || g.Decline != nil {
		t.Fatalf("fail-open must proceed without a decline result, got proceed=%v decline=%v", g.Proceed, g.Decline)
	}
	if g.Note == "" || !contains(g.Note, "does not support MCP elicitation") || !contains(g.Note, `"prod"`) {
		t.Fatalf("note must name the connection and the reason, got %q", g.Note)
	}
	if g.Outcome != manager.ApprovalFailOpen {
		t.Fatalf("fail-open must audit as %q, got %q", manager.ApprovalFailOpen, g.Outcome)
	}
	if g.Assessment.Risk != approval.RiskMedium || !g.Assessment.Similar {
		t.Fatalf("temp delete should be medium/similar, got %+v", g.Assessment)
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
			g := wrapWithGate(context.Background(), srv, m, "new-session", tt.connectionName, "rm -rf /tmp/build")
			if !g.Proceed || g.Decline != nil {
				t.Fatalf("fail-open must proceed without a decline result, got proceed=%v decline=%v", g.Proceed, g.Decline)
			}
			if g.Outcome != manager.ApprovalFailOpen {
				t.Fatalf("new session must be gated by the target connection, got outcome %q", g.Outcome)
			}
			if !contains(g.Note, "does not support MCP elicitation") || !contains(g.Note, tt.wantConnection) {
				t.Fatalf("note must name the resolved connection and the reason, got %q", g.Note)
			}
		})
	}
}

func TestGateFailOpenOnTransportError(t *testing.T) {
	s := &mockApprovalSession{sessionID: "s1", err: context.DeadlineExceeded}
	g := approvalGate(ctxWithSession(s), server.NewMCPServer("test", "1.0.0", server.WithElicitation()), askConfig(), "rm -rf /tmp/build")
	if !g.Proceed || g.Decline != nil {
		t.Fatalf("transport error must fail open, got proceed=%v decline=%v", g.Proceed, g.Decline)
	}
	if !contains(g.Note, "elicitation failed") {
		t.Fatalf("note must mention the elicitation failure, got %q", g.Note)
	}
	if g.Outcome != manager.ApprovalFailOpen || g.Decider != manager.DeciderPolicy {
		t.Fatalf("transport error must audit fail-open/policy, got %q/%q", g.Outcome, g.Decider)
	}
	if s.requested == nil {
		t.Fatal("expected an elicitation request to be sent")
	}
}

func TestGateDeclineBlocks(t *testing.T) {
	s := &mockApprovalSession{sessionID: "s1", result: &mcp.ElicitationResult{
		ElicitationResponse: mcp.ElicitationResponse{Action: mcp.ElicitationResponseActionDecline},
	}}
	g := approvalGate(ctxWithSession(s), server.NewMCPServer("test", "1.0.0", server.WithElicitation()), askConfig(), "rm -rf /tmp/build")
	if g.Proceed || g.Note != "" || g.Decline == nil {
		t.Fatalf("decline must block with a decline result, got proceed=%v note=%q decline=%v", g.Proceed, g.Note, g.Decline)
	}
	if g.Outcome != manager.ApprovalDeclined || g.Decider != manager.DeciderUser {
		t.Fatalf("decline must audit as %q by user, got %q/%q", manager.ApprovalDeclined, g.Outcome, g.Decider)
	}
	text := resultText(t, g.Decline)
	if !contains(text, `"executed": false`) {
		t.Fatalf("decline result must report executed=false, got %s", text)
	}
}

func TestGateCancelBlocks(t *testing.T) {
	s := &mockApprovalSession{sessionID: "s1", result: &mcp.ElicitationResult{
		ElicitationResponse: mcp.ElicitationResponse{Action: mcp.ElicitationResponseActionCancel},
	}}
	g := approvalGate(ctxWithSession(s), server.NewMCPServer("test", "1.0.0", server.WithElicitation()), askConfig(), "rm -rf /tmp/build")
	if g.Proceed || g.Decline == nil {
		t.Fatalf("cancel must block, got proceed=%v decline=%v", g.Proceed, g.Decline)
	}
	if g.Outcome != manager.ApprovalDeclined {
		t.Fatalf("cancel must audit as %q, got %q", manager.ApprovalDeclined, g.Outcome)
	}
}

func TestGateAcceptOnceProceeds(t *testing.T) {
	s := &mockApprovalSession{sessionID: "s1", result: acceptDecision("once")}
	g := approvalGate(ctxWithSession(s), server.NewMCPServer("test", "1.0.0", server.WithElicitation()), askConfig(), "rm -rf /tmp/build")
	if !g.Proceed || g.Note != "" || g.Decline != nil {
		t.Fatalf("once must proceed cleanly, got proceed=%v note=%q decline=%v", g.Proceed, g.Note, g.Decline)
	}
	if g.Outcome != manager.ApprovalAccepted || g.Decider != manager.DeciderUser {
		t.Fatalf("once must audit accepted/user, got %q/%q", g.Outcome, g.Decider)
	}
}

func TestGateLegacyConfirmStillWorks(t *testing.T) {
	s := &mockApprovalSession{sessionID: "s1", result: &mcp.ElicitationResult{
		ElicitationResponse: mcp.ElicitationResponse{
			Action:  mcp.ElicitationResponseActionAccept,
			Content: map[string]any{"confirm": false},
		},
	}}
	g := approvalGate(ctxWithSession(s), server.NewMCPServer("test", "1.0.0", server.WithElicitation()), askConfig(), "rm -rf /tmp/build")
	if g.Proceed || g.Decline == nil || g.Outcome != manager.ApprovalDeclined {
		t.Fatalf("legacy confirm=false must block, got %+v", g)
	}
	s.result.Content = map[string]any{"confirm": true}
	g = approvalGate(ctxWithSession(s), server.NewMCPServer("test", "1.0.0", server.WithElicitation()), askConfig(), "rm -rf /tmp/build")
	if !g.Proceed || g.Outcome != manager.ApprovalAccepted {
		t.Fatalf("legacy confirm=true must proceed, got %+v", g)
	}
}

func TestGateMissingOrInvalidDecisionBlocks(t *testing.T) {
	cases := []map[string]any{
		nil,
		{"decision": "maybe"},
		{"decision": 1},
		{"decision": "similar"}, // not offered (no session key and allowSimilar false)
	}
	for _, content := range cases {
		s := &mockApprovalSession{sessionID: "s1", result: &mcp.ElicitationResult{
			ElicitationResponse: mcp.ElicitationResponse{Action: mcp.ElicitationResponseActionAccept, Content: content},
		}}
		g := approvalGate(ctxWithSession(s), server.NewMCPServer("test", "1.0.0", server.WithElicitation()), askConfig(), "rm -rf /tmp/build")
		if g.Proceed || g.Decline == nil || g.Outcome != manager.ApprovalDeclined {
			t.Fatalf("content %v must fail closed, got %+v", content, g)
		}
	}
}

func TestGateElicitationMessageCarriesCommandRiskAndReason(t *testing.T) {
	s := &mockApprovalSession{sessionID: "s1", result: acceptDecision("once")}
	_ = approvalGate(ctxWithSession(s), server.NewMCPServer("test", "1.0.0", server.WithElicitation()), askConfig(), "rm -rf /tmp/build")
	msg := s.requested.Params.Message
	for _, want := range []string{"prod", "rm -rf /tmp/build", "deletes files", "Risk: medium", "Category: delete"} {
		if !contains(msg, want) {
			t.Fatalf("elicitation message missing %q, got %q", want, msg)
		}
	}
}

func TestGateNoSimilarForCriticalOrUnknown(t *testing.T) {
	for _, cmd := range []string{"rm -rf /etc", "python3 -c 'print(1)'"} {
		s := &mockApprovalSession{sessionID: "s1", result: acceptDecision("similar")}
		g := approvalGate(ctxWithSession(s), server.NewMCPServer("test", "1.0.0", server.WithElicitation()), askConfig(), cmd)
		if g.Proceed || g.Outcome != manager.ApprovalDeclined {
			t.Fatalf("%q must not accept similar, got %+v", cmd, g)
		}
		// Schema must not offer similar for these commands.
		schema := s.requested.Params.RequestedSchema.(map[string]any)
		props := schema["properties"].(map[string]any)
		decision := props["decision"].(map[string]any)
		enum := decision["enum"].([]string)
		for _, v := range enum {
			if v == "similar" {
				t.Fatalf("%q offered similar in schema: %v", cmd, enum)
			}
		}
	}
}

func TestGateSimilarGrantScopesAndGenerations(t *testing.T) {
	m, err := manager.New(map[string]*config.SSHConfig{
		"prod": {Name: "prod", Host: "h", Username: "u", Port: 22, ApprovalMode: config.ApprovalModeAskDestructive},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	srv := server.NewMCPServer("test", "1.0.0", server.WithElicitation())
	s := &mockApprovalSession{sessionID: "sess-similar", result: acceptDecision("similar")}
	ctx := ctxWithSession(s)

	g := wrapWithGate(ctx, srv, m, "", "prod", "rm -rf /tmp/build")
	if !g.Proceed || g.Outcome != manager.ApprovalAcceptedSimilar || !contains(g.Note, "approval: accepted-similar") {
		t.Fatalf("similar decision must grant and proceed, got %+v", g)
	}
	if s.requests != 1 {
		t.Fatalf("expected one elicitation, got %d", s.requests)
	}
	if msg := s.requested.Params.Message; !contains(msg, `"similar"`) || !contains(msg, "/tmp/build") {
		t.Fatalf("similar offer must explain the scope, got %q", msg)
	}
	// A command whose scope is inside the granted directory reuses the grant.
	g = wrapWithGate(ctx, srv, m, "", "prod", "rm -rf /tmp/build/nested")
	if !g.Proceed || g.Outcome != manager.ApprovalAcceptedSimilar || s.requests != 1 {
		t.Fatalf("nested target must reuse the grant without asking, got %+v requests=%d", g, s.requests)
	}
	// A different temp directory is outside the grant and asks again.
	s.result = acceptDecision("once")
	g = wrapWithGate(ctx, srv, m, "", "prod", "rm -rf /tmp/other")
	if !g.Proceed || g.Outcome != manager.ApprovalAccepted || s.requests != 2 {
		t.Fatalf("target outside scope must ask again, got %+v requests=%d", g, s.requests)
	}
	// Another MCP session must not inherit the grant.
	s2 := &mockApprovalSession{sessionID: "sess-other", result: acceptDecision("once")}
	g = wrapWithGate(ctxWithSession(s2), srv, m, "", "prod", "rm -rf /tmp/build")
	if !g.Proceed || g.Outcome != manager.ApprovalAccepted || s2.requests != 1 {
		t.Fatalf("another client session must ask again, got %+v requests=%d", g, s2.requests)
	}
	// Disconnecting the connection bumps its generation and invalidates grants.
	m.Disconnect("prod")
	s3 := &mockApprovalSession{sessionID: "sess-similar", result: acceptDecision("once")}
	g = wrapWithGate(ctxWithSession(s3), srv, m, "", "prod", "rm -rf /tmp/build")
	if !g.Proceed || g.Outcome != manager.ApprovalAccepted || s3.requests != 1 {
		t.Fatalf("disconnect must invalidate the grant, got %+v requests=%d", g, s3.requests)
	}
}

func TestFileEditGateShowsPreviewWithoutSimilar(t *testing.T) {
	m, err := manager.New(map[string]*config.SSHConfig{
		"prod": {Name: "prod", Host: "h", Username: "u", Port: 22, ApprovalMode: config.ApprovalModeAskDestructive},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	srv := server.NewMCPServer("test", "1.0.0", server.WithElicitation())
	s := &mockApprovalSession{sessionID: "s1", result: acceptDecision("once")}
	g := fileEditApprovalGate(ctxWithSession(s), srv, m, "prod", "replace", "/tmp/app.conf", "", "Unified diff:\n--- a/tmp/app.conf\n+++ b/tmp/app.conf\n-a=1\n+a=2\n")
	if !g.Proceed || g.Outcome != manager.ApprovalAccepted || g.Assessment.Risk != approval.RiskMedium {
		t.Fatalf("file edit accept must proceed with medium risk, got %+v", g)
	}
	msg := s.requested.Params.Message
	for _, want := range []string{"File edit", "replace", "/tmp/app.conf", "Unified diff", "-a=1", "+a=2", "Risk: medium", "Category: file-replace"} {
		if !contains(msg, want) {
			t.Fatalf("file edit prompt missing %q, got %q", want, msg)
		}
	}
	schema := s.requested.Params.RequestedSchema.(map[string]any)
	props := schema["properties"].(map[string]any)
	enum := props["decision"].(map[string]any)["enum"].([]string)
	for _, v := range enum {
		if v == "similar" {
			t.Fatalf("file edits must never offer similar: %v", enum)
		}
	}
	// Even if a client wrongly returns similar, the gate refuses it.
	s.result = acceptDecision("similar")
	g = fileEditApprovalGate(ctxWithSession(s), srv, m, "prod", "write", "/tmp/app.conf", "", "new content")
	if g.Proceed || g.Outcome != manager.ApprovalDeclined {
		t.Fatalf("file edit similar must be rejected, got %+v", g)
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
	g := approvalGate(ctxWithSession(s), server.NewMCPServer("test", "1.0.0", server.WithElicitation()), askConfig(), "rm -rf /tmp/build")
	if g.Proceed || g.Note != "" || g.Decline == nil {
		t.Fatalf("timeout must fail closed, got proceed=%v note=%q decline=%v", g.Proceed, g.Note, g.Decline)
	}
	if g.Outcome != manager.ApprovalTimeout || g.Decider != manager.DeciderUser {
		t.Fatalf("timeout must audit timeout/user, got %q/%q", g.Outcome, g.Decider)
	}
	if text := resultText(t, g.Decline); !contains(text, "did not respond within") {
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
