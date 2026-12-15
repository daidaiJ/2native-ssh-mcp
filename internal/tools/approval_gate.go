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

// approvalGate sits between the tool arguments and the SSH execution for
// destructive commands. It is a server-side best-effort second gate on top of
// the client's own auto-approve lists: clients that tick "always allow
// execute-command" still hit the elicitation prompt here.
//
// Semantics (issue #5):
//   - approvalMode "auto" (default): gate is a no-op, behavior unchanged.
//   - "ask-destructive" + client supports elicitation: destructive commands
//     (built-in classifier, widened by approvalPatterns, relaxed by
//     approvalExemptPatterns) wait for the human to accept.
//   - "ask-destructive" + client does not support elicitation: fail-open —
//     the command runs and the result carries an advisory note telling the
//     agent to consult the user before destructive actions on this
//     connection. A client capability gap must not lock the user out.
//
// The returned approval string is the audit outcome: manager.ApprovalAuto
// (mode auto), manager.ApprovalNone (gate not needed), accepted / declined /
// timeout / fail-open.
//
// It only gates execute-command; file transfers take structured, visible
// arguments and carry no free-text risk surface.
func approvalGate(
	ctx context.Context,
	srv *server.MCPServer,
	cfg *config.SSHConfig,
	cmdString string,
) (proceed bool, note string, outcome string, decline *mcp.CallToolResult) {
	if cfg == nil || cfg.ApprovalMode != config.ApprovalModeAskDestructive {
		return true, "", manager.ApprovalAuto, nil
	}
	destructive, reason := approval.IsDestructive(cmdString, cfg.ApprovalPatterns, cfg.ApprovalExemptPatterns)
	if !destructive {
		return true, "", manager.ApprovalNone, nil
	}

	return requestConfirmation(ctx, srv, cfg, confirmationRequest(cfg, cmdString, reason))
}

// requestConfirmation sends an elicitation and applies the shared approval
// semantics (accept/decline/timeout/fail-open) used by command and file-edit
// gates.
func requestConfirmation(ctx context.Context, srv *server.MCPServer, cfg *config.SSHConfig, req mcp.ElicitationRequest) (proceed bool, note string, outcome string, decline *mcp.CallToolResult) {
	elicitationCtx, cancel := context.WithTimeout(ctx, elicitationTimeout)
	defer cancel()
	result, err := srv.RequestElicitation(elicitationCtx, req)
	switch {
	case err == nil:
		if result.Action != mcp.ElicitationResponseActionAccept || confirmDeclined(result) {
			verb, ok := map[mcp.ElicitationResponseAction]string{
				mcp.ElicitationResponseActionDecline: "declined",
				mcp.ElicitationResponseActionCancel:  "cancelled",
			}[result.Action]
			if !ok {
				verb = "did not approve"
			}
			return false, "", manager.ApprovalDeclined, declinedResult(verb)
		}
		return true, "", manager.ApprovalAccepted, nil
	case ctx.Err() != nil:
		// The caller's context is gone (client disconnected): fail-open like
		// any other transport failure.
		return true, advisoryNote(cfg.Name, "elicitation aborted: client disconnected"), manager.ApprovalFailOpen, nil
	case elicitationCtx.Err() == context.DeadlineExceeded:
		// The user did not answer in time: fail closed. A silent timeout must
		// never green-light a destructive command.
		return false, "", manager.ApprovalTimeout, declinedResult(fmt.Sprintf("did not respond within %s to", elicitationTimeout))
	case errors.Is(err, server.ErrNoActiveSession), errors.Is(err, server.ErrElicitationNotSupported):
		// The client never advertised elicitation: fail-open with advice.
		return true, advisoryNote(cfg.Name, "the client does not support MCP elicitation"), manager.ApprovalFailOpen, nil
	default:
		// A transport error in an already-requested elicitation is treated
		// the same way: the design decision is that approval is best-effort.
		return true, advisoryNote(cfg.Name, fmt.Sprintf("elicitation failed: %v", err)), manager.ApprovalFailOpen, nil
	}
}

// confirmationRequest builds the elicitation shown to the human. The message
// carries the host as well as the connection name: a human asked to approve a
// destructive command must be able to verify which machine it will hit, not
// just which configured alias.
func confirmationRequest(cfg *config.SSHConfig, cmdString, reason string) mcp.ElicitationRequest {
	target := cfg.Name
	if cfg.Host != "" {
		target = fmt.Sprintf("%q (host %s:%d)", cfg.Name, cfg.Host, cfg.Port)
	}
	message := fmt.Sprintf(
		"Destructive command on SSH connection %s\n%s\nReason: %s\nAllow execution?",
		target, truncateRunes(cmdString, 500), reason)
	return confirmationRequestWithMessage(message)
}

func confirmationRequestWithMessage(message string) mcp.ElicitationRequest {
	return mcp.ElicitationRequest{
		Params: mcp.ElicitationParams{
			Message:         message,
			RequestedSchema: confirmationSchema(),
		},
	}
}

func confirmationSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"confirm": map[string]any{
				"type":        "boolean",
				"title":       "Allow execution",
				"description": "true runs the action on the remote host",
				"default":     true,
			},
		},
		"required": []string{"confirm"},
	}
}

// confirmDeclined honors a client that returns accept with confirm=false
// instead of declining.
func confirmDeclined(result *mcp.ElicitationResult) bool {
	if result == nil || result.Content == nil {
		return false
	}
	content, ok := result.Content.(map[string]any)
	if !ok {
		return false
	}
	confirm, ok := content["confirm"].(bool)
	return ok && !confirm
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

// appendNote adds the fail-open advisory to a successful result's text.
func appendNote(res *mcp.CallToolResult, note string) *mcp.CallToolResult {
	if note == "" || res == nil || len(res.Content) == 0 {
		return res
	}
	if text, ok := res.Content[0].(mcp.TextContent); ok {
		res.Content[0] = mcp.NewTextContent(strings.TrimRight(text.Text, "\n") + "\n\n" + note)
	}
	return res
}

// wrapWithGate resolves the request's connection and runs approvalGate,
// returning (proceed, note, approval-outcome, decline-result).
func wrapWithGate(ctx context.Context, srv *server.MCPServer, m *manager.Manager, sessionName, connectionName, cmdString string) (bool, string, string, *mcp.CallToolResult) {
	cfg := m.ConfigFor(sessionName, connectionName)
	if cfg == nil {
		// A session that does not exist yet (session action=open with a new
		// name, or execute-command background with a new name) cannot resolve
		// through the session map. Resolve the target connection directly so
		// the policy check still sees its approval mode before the session is
		// created.
		cfg = m.ConfigFor("", connectionName)
	}
	return approvalGate(ctx, srv, cfg, cmdString)
}

// fileEditApprovalGate gates file-edit write/replace/rollback when the
// connection is in ask-destructive mode. The prompt shows the remote path and
// a bounded preview (new content or old/new text for write/replace;
// changeId/restore note for rollback).
func fileEditApprovalGate(ctx context.Context, srv *server.MCPServer, m *manager.Manager, connectionName, action, remotePath, changeID, preview string) (bool, string, string, *mcp.CallToolResult) {
	cfg := m.ConfigFor("", connectionName)
	if cfg == nil || cfg.ApprovalMode != config.ApprovalModeAskDestructive {
		return true, "", manager.ApprovalAuto, nil
	}
	target := cfg.Name
	if cfg.Host != "" {
		target = fmt.Sprintf("%q (host %s:%d)", cfg.Name, cfg.Host, cfg.Port)
	}
	body := fmt.Sprintf("File edit on SSH connection %s\nAction: %s\nRemote path: %s\n",
		target, action, remotePath)
	if action == "rollback" {
		body += fmt.Sprintf("Restore local backup (or remove a created file) for changeId: %s\n", changeID)
	} else if preview != "" {
		body += "Change preview:\n" + truncateRunes(preview, 1500) + "\n"
	}
	body += "Allow this file modification?"
	return requestConfirmation(ctx, srv, cfg, confirmationRequestWithMessage(body))
}
