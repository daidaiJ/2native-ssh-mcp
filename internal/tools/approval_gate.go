package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"2native-ssh-mcp/internal/approval"
	"2native-ssh-mcp/internal/config"
	"2native-ssh-mcp/internal/manager"
)

// elicitationTimeout bounds the approval prompt: a client that advertised
// elicitation but never answers must not wedge the tool call forever. Var so
// tests can shorten it.
var elicitationTimeout = 5 * time.Minute

// gateResult is the outcome of one approval check: whether the call may
// proceed, the audit outcome/decider, the classification shown to the human
// and, when refused, the result returned to the caller.
type gateResult struct {
	Proceed    bool
	Note       string
	Outcome    string
	Decider    string
	Assessment approval.Assessment
	Decline    *mcp.CallToolResult
}

// approvalGate gates a command without session grant context (mode auto,
// safe commands and unit tests). It still returns the classification so
// callers can record risk/category in the audit log.
func approvalGate(ctx context.Context, srv *server.MCPServer, cfg *config.SSHConfig, cmdString string) gateResult {
	return approvalGateWithGrants(ctx, srv, cfg, cmdString, similarGrantKey{})
}

// approvalGateWithGrants assesses cmdString, applies an existing session
// similar grant when one covers the command, otherwise elicits once/similar/
// deny from the human. Behavior for auto mode and non-destructive commands is
// unchanged: they pass silently, with the classification still reported.
func approvalGateWithGrants(ctx context.Context, srv *server.MCPServer, cfg *config.SSHConfig, cmdString string, key similarGrantKey) gateResult {
	if cfg == nil {
		return gateResult{
			Proceed:    true,
			Outcome:    manager.ApprovalAuto,
			Decider:    manager.DeciderPolicy,
			Assessment: approval.Assess(cmdString, nil, nil),
		}
	}
	a := approval.Assess(cmdString, cfg.ApprovalPatterns, cfg.ApprovalExemptPatterns)
	res := gateResult{Proceed: true, Decider: manager.DeciderPolicy, Assessment: a}
	if cfg.ApprovalMode != config.ApprovalModeAskDestructive {
		res.Outcome = manager.ApprovalAuto
		return res
	}
	if !a.Destructive() {
		res.Outcome = manager.ApprovalNone
		return res
	}
	allowSimilar := canGrantSimilar(a) && key.Session != ""
	if allowSimilar && similarGrants.allowed(key, a.Category, a.Scope) {
		res.Outcome = manager.ApprovalAcceptedSimilar
		res.Decider = manager.DeciderUser
		res.Note = similarGrantNote(cfg.Name, a)
		return res
	}
	d := elicitDecision(ctx, srv, cfg, commandMessage(cfg, cmdString, a, allowSimilar), allowSimilar)
	res.Proceed, res.Note, res.Outcome, res.Decider, res.Decline = d.proceed, d.note, d.outcome, d.decider, d.decline
	if d.decision == "similar" {
		similarGrants.add(key, a.Category, a.Scope)
		res.Outcome = manager.ApprovalAcceptedSimilar
		res.Decider = manager.DeciderUser
		res.Note = similarGrantNote(cfg.Name, a)
	}
	return res
}

func similarGrantNote(connName string, a approval.Assessment) string {
	return fmt.Sprintf(
		"Note: approval: accepted-similar for connection %q (category %q, scope %q) for this MCP session.",
		connName, a.Category, a.Scope)
}

// wrapWithGate resolves the request's connection and runs the approval gate
// with the grant identity for this connection, MCP session and generations.
func wrapWithGate(ctx context.Context, srv *server.MCPServer, m *manager.Manager, sessionName, connectionName, cmdString string) gateResult {
	cfg := m.ConfigFor(sessionName, connectionName)
	if cfg == nil {
		// A session that does not exist yet (session action=open with a new
		// name, or execute-command background with a new name) cannot resolve
		// through the session map. Resolve the target connection directly so
		// the policy check still sees its approval mode before the session is
		// created.
		cfg = m.ConfigFor("", connectionName)
	}
	if cfg == nil {
		return approvalGate(ctx, srv, nil, cmdString)
	}
	key := similarGrantKey{Connection: cfg.Name}
	if k, err := m.ResolveConnection(sessionName, connectionName); err == nil {
		key.Connection = k
	} else if k, err := m.ResolveConnection("", connectionName); err == nil {
		key.Connection = k
	}
	if session := server.ClientSessionFromContext(ctx); session != nil {
		key.Session = session.SessionID()
	}
	key.ConfigGen = m.ConfigGeneration()
	key.ConnGen = m.ConnectionGeneration(key.Connection)
	return approvalGateWithGrants(ctx, srv, cfg, cmdString, key)
}

// decisionResult is the raw elicitation outcome before category/scope are
// turned into a stored similar grant.
type decisionResult struct {
	decision string
	proceed  bool
	note     string
	outcome  string
	decider  string
	decline  *mcp.CallToolResult
}

// elicitDecision sends the one/once-similar/deny elicitation and applies the
// shared approval semantics (accept/decline/timeout/fail-open).
func elicitDecision(ctx context.Context, srv *server.MCPServer, cfg *config.SSHConfig, message string, allowSimilar bool) decisionResult {
	elicitationCtx, cancel := context.WithTimeout(ctx, elicitationTimeout)
	defer cancel()
	result, err := srv.RequestElicitation(elicitationCtx, confirmationRequestWithSchema(message, confirmationSchema(allowSimilar)))
	switch {
	case err == nil:
		return interpretElicitation(result, allowSimilar)
	case ctx.Err() != nil:
		// The caller's context is gone (client disconnected): fail-open like
		// any other transport failure.
		return failOpenDecision(cfg.Name, "elicitation aborted: client disconnected")
	case elicitationCtx.Err() == context.DeadlineExceeded:
		// The user did not answer in time: fail closed. A silent timeout must
		// never green-light a destructive command.
		return decisionResult{
			outcome: manager.ApprovalTimeout,
			decider: manager.DeciderUser,
			decline: declinedResult(fmt.Sprintf("did not respond within %s to", elicitationTimeout)),
		}
	case errors.Is(err, server.ErrNoActiveSession), errors.Is(err, server.ErrElicitationNotSupported):
		// The client never advertised elicitation: fail-open with advice.
		return failOpenDecision(cfg.Name, "the client does not support MCP elicitation")
	default:
		// A transport error in an already-requested elicitation is treated
		// the same way: the design decision is that approval is best-effort.
		return failOpenDecision(cfg.Name, fmt.Sprintf("elicitation failed: %v", err))
	}
}

func failOpenDecision(connName, why string) decisionResult {
	return decisionResult{
		proceed: true,
		note:    advisoryNote(connName, why),
		outcome: manager.ApprovalFailOpen,
		decider: manager.DeciderPolicy,
	}
}

func interpretElicitation(result *mcp.ElicitationResult, allowSimilar bool) decisionResult {
	if result == nil {
		return invalidDecision()
	}
	if result.Action != mcp.ElicitationResponseActionAccept {
		verb, ok := map[mcp.ElicitationResponseAction]string{
			mcp.ElicitationResponseActionDecline: "declined",
			mcp.ElicitationResponseActionCancel:  "cancelled",
		}[result.Action]
		if !ok {
			verb = "did not approve"
		}
		return declinedDecision(verb)
	}
	decision, ok := parseDecision(result)
	if !ok || (decision == "similar" && !allowSimilar) {
		return invalidDecision()
	}
	switch decision {
	case "deny":
		return declinedDecision("declined")
	case "similar":
		return decisionResult{decision: "similar", proceed: true, outcome: manager.ApprovalAcceptedSimilar, decider: manager.DeciderUser}
	default: // "once"
		return decisionResult{decision: "once", proceed: true, outcome: manager.ApprovalAccepted, decider: manager.DeciderUser}
	}
}

func invalidDecision() decisionResult {
	return declinedDecision("did not approve (missing or invalid decision)")
}

func declinedDecision(verb string) decisionResult {
	return decisionResult{
		outcome: manager.ApprovalDeclined,
		decider: manager.DeciderUser,
		decline: declinedResult(verb),
	}
}

// parseDecision reads the strict decision enum, falling back to the legacy
// confirm boolean for clients from before the multi-choice schema. Missing or
// unrecognized content is rejected by the caller.
func parseDecision(result *mcp.ElicitationResult) (string, bool) {
	if result == nil || result.Content == nil {
		return "", false
	}
	content, ok := result.Content.(map[string]any)
	if !ok {
		return "", false
	}
	if raw, exists := content["decision"]; exists {
		s, ok := raw.(string)
		if !ok {
			return "", false
		}
		switch s {
		case "once", "similar", "deny":
			return s, true
		default:
			return "", false
		}
	}
	if confirm, ok := content["confirm"].(bool); ok {
		if confirm {
			return "once", true
		}
		return "deny", true
	}
	return "", false
}

// commandMessage builds the elicitation text: connection name and host:port,
// the readable equivalent command, risk/category/reason and, when offered,
// what a session-similar grant covers.
func commandMessage(cfg *config.SSHConfig, cmdString string, a approval.Assessment, allowSimilar bool) string {
	target := targetLabel(cfg)
	category := a.Category
	if category == "" {
		category = "unclassified"
	}
	reason := a.Reason
	if reason == "" {
		reason = "classified as destructive"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Destructive command on SSH connection %s\nRisk: %s | Category: %s\nReason: %s\nReadable command:\n%s\n",
		target, a.Risk, category, reason, truncateRunes(cmdString, 500))
	if allowSimilar {
		fmt.Fprintf(&b,
			"Choose \"similar\" to allow further medium-risk %q actions within %q on this connection for this MCP session; \"once\" allows only this command; \"deny\" refuses.\n",
			a.Category, a.Scope)
	}
	b.WriteString("Allow execution?")
	return b.String()
}

func targetLabel(cfg *config.SSHConfig) string {
	if cfg.Host != "" {
		return fmt.Sprintf("%q (host %s:%d)", cfg.Name, cfg.Host, cfg.Port)
	}
	return fmt.Sprintf("%q", cfg.Name)
}

func confirmationRequest(cfg *config.SSHConfig, cmdString, reason string) mcp.ElicitationRequest {
	a := approval.Assessment{Risk: approval.RiskMedium, Reason: reason}
	return confirmationRequestWithSchema(commandMessage(cfg, cmdString, a, false), confirmationSchema(false))
}

func confirmationRequestWithSchema(message string, schema map[string]any) mcp.ElicitationRequest {
	return mcp.ElicitationRequest{
		Params: mcp.ElicitationParams{
			Message:         message,
			RequestedSchema: schema,
		},
	}
}

func confirmationSchema(allowSimilar bool) map[string]any {
	decisions := []string{"once", "deny"}
	if allowSimilar {
		decisions = []string{"once", "similar", "deny"}
	}
	desc := "once runs only this command; deny refuses it"
	if allowSimilar {
		desc = "once runs only this command; similar allows the shown category within the shown scope for this MCP session; deny refuses"
	}
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"decision": map[string]any{
				"type":        "string",
				"title":       "Decision",
				"description": desc,
				"enum":        decisions,
			},
			"confirm": map[string]any{
				"type":        "boolean",
				"title":       "Allow execution (legacy clients)",
				"description": "Used only when decision is absent; true runs the action on the remote host",
				"default":     true,
			},
		},
		"required": []string{"decision"},
	}
}

// declinedResult tells the agent the human refused (or did not answer in
// time), as data rather than an error so the agent adapts instead of retrying.
func declinedResult(verb string) *mcp.CallToolResult {
	payload := map[string]any{
		"executed": false,
		"reason": fmt.Sprintf(
			"the user %s the request to run this destructive command; do not retry it without asking them what to do instead",
			verb),
	}
	text, _ := marshalResultJSON(payload)
	return mcp.NewToolResultText(text)
}

// advisoryNote is the fail-open message appended to a result that ran without
// the configured approval.
func advisoryNote(connName, why string) string {
	return fmt.Sprintf(
		"Note: connection %q has approvalMode \"ask-destructive\" but %s, so this command ran without confirmation. Ask the user for confirmation before destructive actions on this connection.",
		connName, why)
}

// appendNote adds the fail-open advisory or grant note to a result's text.
func appendNote(res *mcp.CallToolResult, note string) *mcp.CallToolResult {
	if note == "" || res == nil || len(res.Content) == 0 {
		return res
	}
	if text, ok := res.Content[0].(mcp.TextContent); ok {
		res.Content[0] = mcp.NewTextContent(strings.TrimRight(text.Text, "\n") + "\n\n" + note)
	}
	return res
}

// fileEditApprovalGate gates file-edit write/replace/rollback when the
// connection is in ask-destructive mode. File writes always ask per edit and
// never offer a session-similar grant. The prompt shows the remote path and
// the bounded preview (unified diff for overwrite/replace when the current
// file could be read; full content for a new file).
func fileEditApprovalGate(ctx context.Context, srv *server.MCPServer, m *manager.Manager, connectionName, action, remotePath, changeID, preview string) gateResult {
	cfg := m.ConfigFor("", connectionName)
	a := approval.Assessment{
		Risk:     approval.RiskMedium,
		Category: "file-" + action,
		Reason:   fmt.Sprintf("file-edit %s modifies a remote file", action),
	}
	res := gateResult{Proceed: true, Decider: manager.DeciderPolicy, Assessment: a}
	if cfg == nil || cfg.ApprovalMode != config.ApprovalModeAskDestructive {
		res.Outcome = manager.ApprovalAuto
		return res
	}
	body := fmt.Sprintf("File edit on SSH connection %s\nAction: %s\nRemote path: %s\nRisk: %s | Category: %s\n",
		targetLabel(cfg), action, remotePath, a.Risk, a.Category)
	if action == "rollback" {
		body += fmt.Sprintf("Restore local backup (or remove a created file) for changeId: %s\n", changeID)
	} else if preview != "" {
		body += "Change preview:\n" + preview + "\n"
	}
	body += "Allow this file modification?"
	d := elicitDecision(ctx, srv, cfg, body, false)
	res.Proceed, res.Note, res.Outcome, res.Decider, res.Decline = d.proceed, d.note, d.outcome, d.decider, d.decline
	if d.decision == "similar" {
		// File edits never accept "similar"; interpretElicitation already
		// rejects it because allowSimilar is false.
		res.Proceed = false
		res.Outcome = manager.ApprovalDeclined
		res.Decider = manager.DeciderUser
		res.Decline = declinedResult("did not approve (missing or invalid decision)")
	}
	return res
}
