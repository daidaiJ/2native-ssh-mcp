package manager

import (
	"fmt"
	"strings"

	"2native-ssh-mcp/internal/config"
)

// Command status values. ok and exited are normal results (not MCP errors);
// the rest are surfaced as errors with their own codes.
const (
	StatusOK             = "ok"
	StatusExited         = "exited"
	StatusTimeout        = "timeout"
	StatusCancelled      = "cancelled"
	StatusConnectionLost = "connection_lost"
	StatusOutputLimit    = "output_limit"
	// StatusStartUnconfirmed means the shell exited without the wrapper's
	// start marker: the command may never have run.
	StatusStartUnconfirmed = "start_unconfirmed"
)

// Execution states tell the caller what the remote side can be assumed to
// have done when a command did not come back cleanly. They exist because
// "the call failed" and "the command did not run" are different facts, and an
// agent that conflates them re-runs work that already happened.
const (
	// ExecutionStarted: the command definitely started; its outcome is
	// unknown (timeout, output limit, cancellation).
	ExecutionStarted = "started"
	// ExecutionUnknown: the transport died around the command, so it may
	// never have started, may still be running, or may have finished.
	ExecutionUnknown = "unknown"
)

// CommandResult is the structured outcome of a command execution. Stdout and
// Stderr are already redacted and light-compressed — or, when the output was
// spilled to a file, Stdout only carries a short preview and OutputFile
// points at the full copy on the local disk.
type CommandResult struct {
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr,omitempty"`
	ExitCode int    `json:"exitCode"` // -1 when unknown
	Signal   string `json:"signal,omitempty"`
	Status   string `json:"status"`
	// Partial is true when the command was interrupted (timeout, output
	// limit, connection loss) and Stdout/Stderr may be incomplete.
	Partial bool `json:"partial,omitempty"`
	// ExecutionState is set on interrupted commands only (ExecutionStarted
	// or ExecutionUnknown); absent means the command ran to completion.
	ExecutionState string `json:"executionState,omitempty"`
	// Guidance is the actionable next step for an interrupted command:
	// check the remote state before retrying instead of replaying blindly.
	Guidance string `json:"guidance,omitempty"`
	// BastionGuidance is set when output/SFTP text matched a known
	// interactive bastion refusal marker (e.g. JumpServer): shell transport
	// with a commandTemplate or an operator selecting the asset is needed.
	BastionGuidance string `json:"bastionGuidance,omitempty"`
	// ReplaySafe is false when the command may have partially executed and
	// must not be blindly replayed.
	ReplaySafe bool `json:"replaySafe"`
	// CWD is the remote working directory captured from a named-session
	// shell after the command ran (empty for plain exec commands).
	CWD string `json:"cwd,omitempty"`
	// OutputFile is set when stdout+stderr reached outputSpillThreshold and
	// the full redacted output was written to this local file. The agent
	// should Read/Grep the file instead of re-running the command.
	OutputFile      string `json:"outputFile,omitempty"`
	OutputFileBytes int    `json:"outputFileBytes,omitempty"`
	OutputFileLines int    `json:"outputFileLines,omitempty"`
	// Truncated is true when output collection hit maxOutputBytes and the
	// command was aborted; ClippedBytes is how many bytes were discarded
	// after the cap (0/absent when unknown, e.g. shell-transport paths).
	Truncated    bool  `json:"truncated,omitempty"`
	ClippedBytes int64 `json:"clippedBytes,omitempty"`
	// NonUTF8 is true when stdout or stderr contained invalid UTF-8, which
	// sanitizeInvalidUTF8 replaced with \xNN byte escapes (utf8Sanitize,
	// default on). The remote output encoding is never assumed.
	NonUTF8 bool `json:"nonUtf8,omitempty"`
	// HistorySupplemented counts command-log entries appended to sparse
	// remote `history` output (historyFromLog, default off).
	HistorySupplemented int `json:"historySupplemented,omitempty"`
	// ConnectionIdentity is populated only when the call omitted
	// connectionName and the default connection served it, so the agent can
	// see which host actually ran the command.
	ConnectionIdentity
	// Lint holds the pre-execution lint findings (lintMode warn) that did not
	// block the command. Under lintMode strict an error-class finding returns
	// COMMAND_LINT_FAILED instead, so a result never carries one.
	Lint []string `json:"lint,omitempty"`
	// ScriptFile is set when the command came from a scriptFile argument: the
	// remote temp path the local script was staged to, the interpreter that
	// ran it and whether the temp file was removed afterwards.
	ScriptFile *ScriptRun `json:"scriptFile,omitempty"`
}

// ConnectionIdentity is the host a default-routed call actually reached.
// Empty on calls that named a connection or session.
type ConnectionIdentity struct {
	Connection string   `json:"connection,omitempty"`
	Host       string   `json:"host,omitempty"`
	Port       int      `json:"port,omitzero"`
	Aliases    []string `json:"aliases,omitempty"`
}

// Text renders the human-readable body for a normal (ok/exited) result.
func (r CommandResult) Text() string {
	var sections []string
	if r.Stdout != "" {
		sections = append(sections, r.Stdout)
	}
	if r.Stderr != "" {
		sections = append(sections, "[stderr]\n"+r.Stderr)
	}
	if r.ExitCode >= 0 {
		sections = append(sections, fmt.Sprintf("[exit code] %d", r.ExitCode))
	}
	if r.Signal != "" {
		sections = append(sections, "[signal] "+r.Signal)
	}
	if r.OutputFile != "" {
		sections = append(sections, fmt.Sprintf(
			"[output] full output written to %s (%d bytes, %d lines) — use local Read/Grep on this file; do not re-run the command or cat it remotely",
			r.OutputFile, r.OutputFileBytes, r.OutputFileLines))
	}
	if len(r.Lint) > 0 {
		sections = append(sections, "[lint]\n"+strings.Join(r.Lint, "\n"))
	}
	if r.ScriptFile != nil {
		sections = append(sections, r.ScriptFile.Summary())
	}
	if r.Truncated {
		note := "[output truncated] the output above is incomplete: it was cut off because it exceeded the output size limit and the remote command was aborted"
		if r.ClippedBytes > 0 {
			note += fmt.Sprintf(" (%d bytes were discarded)", r.ClippedBytes)
		}
		sections = append(sections, note)
	}
	if r.Guidance != "" {
		sections = append(sections, "[recovery] "+r.Guidance)
	}
	if r.BastionGuidance != "" {
		sections = append(sections, "[bastion] "+r.BastionGuidance)
	}
	return strings.Join(sections, "\n")
}

// interruptGuidance returns the execution state and the recovery advice for a
// status that did not come back cleanly, so a caller never has to read the
// difference between "the call failed" and "the command did not run" out of
// the status code. Normal results yield empty strings.
func interruptGuidance(status string) (state, guidance string) {
	switch status {
	case StatusTimeout:
		return ExecutionStarted, "the command was still running when the call timed out and may still be running on the remote host; check the remote state (process, service, or an idempotent query) before running it again"
	case StatusOutputLimit:
		return ExecutionStarted, "output collection stopped at maxOutputBytes and the remote command was aborted; check the remote state before re-running it, and prefer redirecting the output to a file on the remote host or filtering it with grep, head or tail"
	case StatusCancelled:
		return ExecutionStarted, "the call was cancelled and the remote command may still be running; check the remote state before running it again"
	case StatusConnectionLost:
		return ExecutionUnknown, "the connection dropped while the command was in flight, so it may never have started, may still be running, or may have finished; verify on the remote host before retrying, and never replay a command that is not safe to run twice"
	case StatusStartUnconfirmed:
		return ExecutionUnknown, "the remote shell finished without the start marker from the command wrapper, so the command may not have started; check the remote state before deciding whether to retry"
	}
	return "", ""
}

// buildCommandResult strips ANSI escapes (unless disabled), redacts
// stdout/stderr and either spills them to a local file (at or above
// outputSpillThreshold) or light-compresses them, then wraps everything in a
// CommandResult. Interrupted statuses (timeout, output limit, connection
// lost, cancelled) are marked partial and not replay-safe.
func buildCommandResult(stdout, stderr string, exitCode int, status string, cfg *config.SSHConfig) CommandResult {
	// The remote output encoding is never assumed: invalid UTF-8 becomes
	// \xNN byte escapes (default) so it survives JSON transport intact
	// instead of degrading into U+FFFD.
	nonUtf8 := false
	if cfg == nil || cfg.GetUtf8Sanitize() {
		var s1, s2 bool
		stdout, s1 = sanitizeInvalidUTF8(stdout)
		stderr, s2 = sanitizeInvalidUTF8(stderr)
		nonUtf8 = s1 || s2
	}
	if cfg == nil || cfg.GetStripAnsi() {
		stdout = stripANSI(stdout)
		stderr = stripANSI(stderr)
	}
	stdout = normalizeCR(stdout)
	stderr = normalizeCR(stderr)
	// Redaction is opt-in (redactSecrets): scanning secret-bearing output is
	// too expensive to run on every result by default.
	if cfg != nil && cfg.GetRedactSecrets() {
		stdout, stderr = redactCommandOutput(stdout, stderr)
	}
	replaySafe := status == StatusOK || status == StatusExited
	state, guidance := interruptGuidance(status)
	if info, spilled := spillCommandOutput(stdout, stderr, cfg); spilled {
		return CommandResult{
			Stdout:          spillPreview(stdout, stderr),
			ExitCode:        exitCode,
			Status:          status,
			Partial:         !replaySafe,
			ExecutionState:  state,
			Guidance:        guidance,
			ReplaySafe:      replaySafe,
			NonUTF8:         nonUtf8,
			OutputFile:      info.path,
			OutputFileBytes: info.bytes,
			OutputFileLines: info.lines,
		}
	}
	return CommandResult{
		Stdout:         FinalizeCommandOutput(stdout, compressOpts(cfg)),
		Stderr:         FinalizeCommandOutput(stderr, compressOpts(cfg)),
		ExitCode:       exitCode,
		Status:         status,
		Partial:        !replaySafe,
		ExecutionState: state,
		Guidance:       guidance,
		ReplaySafe:     replaySafe,
		NonUTF8:        nonUtf8,
	}
}
