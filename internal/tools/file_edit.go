package tools

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"2native-ssh-mcp/internal/approval"
	"2native-ssh-mcp/internal/manager"
)

// registerFileEdit registers the file-edit tool: read a UTF-8 text file with
// raw hash/mode, write (create or atomically replace) or replace a unique
// substring atomically, or roll back a recorded change by changeId.
func registerFileEdit(s *server.MCPServer, m *manager.Manager) {
	tool := mcp.NewTool("file-edit",
		mcp.WithDescription("Read, write, replace, or roll back a small remote UTF-8 text file (max 256 KiB) over SFTP (exec mode). read returns raw sha256/mode and text (redacted when redactSecrets is on); write creates a new file (omit ifSha256) or atomically overwrites an existing one (requires ifSha256 from read) using content; replace atomically replaces one unique oldText occurrence (requires ifSha256); rollback restores the local backup or removes a file created by write, by changeId. Existing modes are preserved, new files are 0600, and local backups may contain secrets."),
		mcp.WithString("action", mcp.Required(), mcp.Description("File operation"), mcp.Enum("read", "write", "replace", "rollback")),
		mcp.WithString("remotePath", mcp.Required(), mcp.Description("Remote absolute path (subject to the connection's remote path allowlist)")),
		mcp.WithString("connectionName", mcp.Description("SSH connection name or alias from list-servers; optional when a connection named 'default' is configured")),
		mcp.WithString("ifSha256", mcp.Description("For write (required to overwrite an existing file) and replace (required): raw sha256 from read; mismatch returns FILE_CONFLICT without writing")),
		mcp.WithString("content", mcp.Description("For action=write: full UTF-8 file content; empty string creates or overwrites with an empty file")),
		mcp.WithString("oldText", mcp.Description("For action=replace: exact text to replace; must occur exactly once in the file")),
		mcp.WithString("newText", mcp.Description("For action=replace: replacement text (may be empty to delete oldText)")),
		mcp.WithString("changeId", mcp.Description("For action=rollback: changeId returned by write or replace")),
		mcp.WithString("idempotencyKey", mcp.Description("For write/replace: optional 1-128 byte key; retrying the same key with the same request returns the recorded result (reused=true)")),
		mutatingAnnotation("Read, write, replace or roll back a remote text file", true),
	)
	s.AddTool(tool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := request.GetArguments()
		ctx = withElicitor(ctx, s)
		action, _ := args["action"].(string)
		if action != "read" && action != "write" && action != "replace" && action != "rollback" {
			return errorResult(manager.NewToolError(manager.CodeCommandValidationFailed,
				fmt.Sprintf("Invalid action %q: must be read, write, replace, or rollback", action), false)), nil
		}
		remotePath, _ := args["remotePath"].(string)
		connectionName, _ := args["connectionName"].(string)
		changeID, _ := args["changeId"].(string)
		result, gateInfo, err := executeFileEdit(ctx, s, m, action, remotePath, connectionName, changeID, args)
		if !gateInfo.proceeded {
			return gateInfo.decline, nil
		}
		if err != nil {
			return appendNote(errorResult(err), gateInfo.note), nil
		}
		raw, _ := marshalResultJSON(result)
		return appendNote(mcp.NewToolResultText(raw), gateInfo.note), nil
	})
}

// fileEditGateInfo carries the approval outcome through the handler so the
// execution and audit steps stay in one place.
type fileEditGateInfo struct {
	proceeded bool
	note      string
	outcome   string
	decider   string
	risk      string
	category  string
	decline   *mcp.CallToolResult
	stats     *diffStats
}

func executeFileEdit(ctx context.Context, s *server.MCPServer, m *manager.Manager, action, remotePath, connectionName, changeID string, args map[string]any) (any, fileEditGateInfo, error) {
	info := fileEditGateInfo{
		proceeded: true,
		outcome:   manager.ApprovalNone,
		decider:   manager.DeciderPolicy,
		risk:      string(approval.RiskReadonly),
		category:  "file-read",
	}
	if action != "read" {
		cfg := m.ConfigFor("", connectionName)
		preview, stats := buildFileEditPreview(ctx, m, cfg, action, connectionName, args)
		gate := fileEditApprovalGate(ctx, s, m, connectionName, action, remotePath, changeID, preview)
		info.outcome, info.decider = gate.Outcome, gate.Decider
		info.risk, info.category = string(gate.Assessment.Risk), gate.Assessment.Category
		info.note, info.stats = gate.Note, stats
		if !gate.Proceed {
			info.proceeded = false
			info.decline = gate.Decline
			m.RecordFileEdit(connectionName, fileEditAuditRecord(action, remotePath, changeID, info, 0, nil, manager.CodeApprovalPrefix+strings.ToUpper(gate.Outcome)))
			return nil, info, nil
		}
	}
	started := time.Now()
	result, err := runFileEdit(ctx, m, action, args)
	auditFileEdit(m, connectionName, action, remotePath, info, time.Since(started), result, err)
	return result, info, err
}

func runFileEdit(ctx context.Context, m *manager.Manager, action string, args map[string]any) (any, error) {
	remotePath, _ := args["remotePath"].(string)
	connectionName, _ := args["connectionName"].(string)
	switch action {
	case "read":
		return m.FileRead(ctx, remotePath, connectionName)
	case "write":
		ifSha, _ := args["ifSha256"].(string)
		content, _ := args["content"].(string)
		idempotencyKey, _ := args["idempotencyKey"].(string)
		return m.FileWrite(ctx, remotePath, ifSha, content, idempotencyKey, connectionName)
	case "replace":
		ifSha, _ := args["ifSha256"].(string)
		oldText, _ := args["oldText"].(string)
		newText, _ := args["newText"].(string)
		idempotencyKey, _ := args["idempotencyKey"].(string)
		return m.FileReplace(ctx, remotePath, ifSha, oldText, newText, idempotencyKey, connectionName)
	case "rollback":
		changeID, _ := args["changeId"].(string)
		return m.FileRollback(ctx, remotePath, changeID, connectionName)
	}
	return nil, manager.NewToolError(manager.CodeCommandValidationFailed, "unknown file-edit action", false)
}

func applyDiffStats(rec *manager.FileEditAudit, stats *diffStats) {
	if stats == nil {
		return
	}
	rec.DiffSha256 = stats.Sha256
	rec.DiffAdded = stats.Added
	rec.DiffRemoved = stats.Removed
}

func fileEditAuditRecord(action, remotePath, changeID string, info fileEditGateInfo, duration time.Duration, stats *diffStats, errorCode string) manager.FileEditAudit {
	if stats == nil {
		stats = info.stats
	}
	rec := manager.FileEditAudit{
		Action:     action,
		RemotePath: remotePath,
		ChangeID:   changeID,
		Approval:   info.outcome,
		Risk:       info.risk,
		Category:   info.category,
		Decider:    info.decider,
		DurationMs: duration.Milliseconds(),
		Success:    errorCode == "",
		ErrorCode:  errorCode,
	}
	if errorCode != "" {
		rec.ExitCode = 1
	}
	applyDiffStats(&rec, stats)
	return rec
}

func auditFileEdit(m *manager.Manager, connectionName, action, remotePath string, info fileEditGateInfo, duration time.Duration, result any, err error) {
	if err != nil {
		te := manager.AsToolError(err)
		rec := fileEditAuditRecord(action, remotePath, "", info, duration, nil, te.Code)
		if te.Details != nil {
			rec.ChangeID, _ = te.Details["changeId"].(string)
			rec.BeforeSha256, _ = te.Details["expectedSha256"].(string)
		}
		m.RecordFileEdit(connectionName, rec)
		return
	}
	rec := fileEditAuditRecord(action, remotePath, "", info, duration, nil, "")
	switch r := result.(type) {
	case *manager.FileReadResult:
		rec.RemotePath, rec.BeforeSha256, rec.Mode = r.RemotePath, r.Sha256, r.Mode
	case *manager.FileEditResult:
		rec.RemotePath, rec.ChangeID = r.RemotePath, r.ChangeID
		rec.BeforeSha256, rec.AfterSha256, rec.Mode = r.BeforeSha256, r.AfterSha256, r.Mode
	}
	m.RecordFileEdit(connectionName, rec)
}
