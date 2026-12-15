package tools

import (
	"context"
	"fmt"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"2native-ssh-mcp/internal/manager"
)

// registerFileEdit registers the file-edit tool: read a UTF-8 text file with
// raw hash/mode, atomically apply a strict single-file unified diff, or roll
// back a recorded change by changeId.
func registerFileEdit(s *server.MCPServer, m *manager.Manager) {
	tool := mcp.NewTool("file-edit",
		mcp.WithDescription("Read, atomically patch, or roll back a remote UTF-8 text file (max 256 KiB) over SFTP. read returns the raw sha256, mode and redacted text (when redactSecrets is on); patch requires ifSha256 and a single-file unified diff, checks hash/mode again before an atomic rename, and saves a local 0600 backup; rollback restores that backup by changeId. patch is rejected on connections with redactSecrets=true."),
		mcp.WithString("action", mcp.Required(), mcp.Description("File operation"), mcp.Enum("read", "patch", "rollback")),
		mcp.WithString("remotePath", mcp.Required(), mcp.Description("Remote absolute path (subject to the connection's remote path allowlist)")),
		mcp.WithString("connectionName", mcp.Description("SSH connection name or alias from list-servers; optional when a connection named 'default' is configured")),
		mcp.WithString("ifSha256", mcp.Description("For action=patch: required sha256 of the file as read; mismatch returns FILE_CONFLICT without writing")),
		mcp.WithString("patch", mcp.Description("For action=patch: single-file unified diff (exact context match, no fuzzy matching)")),
		mcp.WithString("changeId", mcp.Description("For action=rollback: changeId returned by patch")),
		mcp.WithString("idempotencyKey", mcp.Description("For action=patch: optional 1-128 byte key; retrying the same key with the same path/ifSha256/patch returns the recorded result (reused=true)")),
		mutatingAnnotation("Read, patch or roll back a remote text file", true),
	)
	s.AddTool(tool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := request.GetArguments()
		ctx = withElicitor(ctx, s)
		action, _ := args["action"].(string)
		if action != "read" && action != "patch" && action != "rollback" {
			return errorResult(manager.NewToolError(manager.CodeCommandValidationFailed,
				fmt.Sprintf("Invalid action %q: must be read, patch, or rollback", action), false)), nil
		}
		remotePath, _ := args["remotePath"].(string)
		connectionName, _ := args["connectionName"].(string)
		changeID, _ := args["changeId"].(string)
		approval := manager.ApprovalNone
		note := ""
		if action != "read" {
			patch, _ := args["patch"].(string)
			proceed, gateNote, outcome, decline := fileEditApprovalGate(ctx, s, m, connectionName, action, remotePath, changeID, patch)
			if !proceed {
				m.RecordFileEdit(connectionName, action, remotePath, changeID, "", "", "", outcome, 1, false, "APPROVAL_"+strings.ToUpper(outcome))
				return decline, nil
			}
			approval, note = outcome, gateNote
		}
		result, err := runFileEdit(ctx, m, action, args)
		auditFileEdit(m, connectionName, action, remotePath, approval, result, err)
		if err != nil {
			return appendNote(errorResult(err), note), nil
		}
		raw, _ := marshalResultJSON(result)
		return appendNote(mcp.NewToolResultText(raw), note), nil
	})
}

func runFileEdit(ctx context.Context, m *manager.Manager, action string, args map[string]any) (any, error) {
	remotePath, _ := args["remotePath"].(string)
	connectionName, _ := args["connectionName"].(string)
	switch action {
	case "read":
		return m.FileRead(ctx, remotePath, connectionName)
	case "patch":
		ifSha, _ := args["ifSha256"].(string)
		patch, _ := args["patch"].(string)
		idempotencyKey, _ := args["idempotencyKey"].(string)
		return m.FilePatch(ctx, remotePath, ifSha, patch, idempotencyKey, connectionName)
	case "rollback":
		changeID, _ := args["changeId"].(string)
		return m.FileRollback(ctx, remotePath, changeID, connectionName)
	}
	return nil, manager.NewToolError(manager.CodeCommandValidationFailed, "unknown file-edit action", false)
}

func auditFileEdit(m *manager.Manager, connectionName, action, remotePath, approval string, result any, err error) {
	if err != nil {
		te := manager.AsToolError(err)
		changeID, before, after, mode := "", "", "", ""
		if te.Details != nil {
			changeID, _ = te.Details["changeId"].(string)
			before, _ = te.Details["expectedSha256"].(string)
		}
		m.RecordFileEdit(connectionName, action, remotePath, changeID, before, after, mode, approval, 1, false, te.Code)
		return
	}
	switch r := result.(type) {
	case *manager.FileReadResult:
		m.RecordFileEdit(connectionName, action, r.RemotePath, "", r.Sha256, "", r.Mode, approval, 0, true, "")
	case *manager.FileEditResult:
		m.RecordFileEdit(connectionName, action, r.RemotePath, r.ChangeID, r.BeforeSha256, r.AfterSha256, r.Mode, approval, 0, true, "")
	default:
		m.RecordFileEdit(connectionName, action, remotePath, "", "", "", "", approval, 0, true, "")
	}
}
