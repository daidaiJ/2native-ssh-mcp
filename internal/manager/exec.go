package manager

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"

	"2native-ssh-mcp/internal/config"
)

// RunOptions controls a single command execution.
type RunOptions struct {
	Timeout time.Duration // overrides the connection's command timeout
	// Pty overrides the connection's pty setting for this exec command
	// (default: connection config, which itself defaults to no PTY). Not
	// reachable from the tool schema: the agent-visible knob is the
	// connection's pty setting.
	Pty          *bool
	Prevalidated bool // skip whitelist/blacklist (internal commands)
	// Approval is the destructive-command gate outcome for the audit log
	// ("accepted"/"accepted-similar"/"fail-open"; "" means the gate did not
	// need to ask). Risk, Category and Decider carry the assessment metadata.
	Approval string
	Risk     string
	Category string
	Decider  string
	// AuditCommand is the readable equivalent of the command that actually
	// runs, used for whitelist/blacklist matching and written to the audit
	// record when the executed text is a machine-generated rendering of what
	// the caller expressed (argv mode quotes every argument; a staged
	// scriptFile runs as `sh /tmp/....sh`). Empty means "the command text is
	// already readable".
	AuditCommand string
	// LintMode overrides the connection's lintMode for this call
	// ("off"/"warn"/"strict"); empty means use the connection's setting.
	LintMode string
	// Script is uploaded after whitelist/blacklist and lint pass, and
	// before the command runs, so a rejected call never leaves a temp file.
	Script *ScriptUpload
}

// ExecuteCommand runs a command on the named connection and returns a
// structured result. A non-zero exit is a normal result (Status=exited), not
// an error; errors are reserved for validation/connect failures and the
// statuses that must surface as MCP errors (timeout, output limit, cancelled,
// connection lost). After execution the connection is kept alive according to
// the keepAlive options (default: keep alive for 10 minutes).
func (m *Manager) ExecuteCommand(ctx context.Context, cmdString, directory, name string, opts RunOptions) (CommandResult, error) {
	started := time.Now()
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(cmdString) == "" {
		return CommandResult{}, newToolError(CodeCommandValidationFailed, "cmdString must be a non-empty command", false)
	}
	auditCommand := auditTextFor(cmdString, opts.AuditCommand)
	if !opts.Prevalidated {
		if err := m.validateCommand(auditCommand, name); err != nil {
			return CommandResult{}, err
		}
	}

	key := m.resolveName(name)
	m.beginOp(key)
	defer m.endOp(key)

	cfg, err := m.getConfig(name)
	if err != nil {
		return CommandResult{}, err
	}

	var lintFindings []string
	if !opts.Prevalidated {
		findings, lintErr := m.checkCommandLint(cmdString, LintModeFor(cfg, opts.LintMode))
		if lintErr != nil {
			return CommandResult{}, lintErr
		}
		lintFindings = findings
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		if cfg.TransportMode == "shell" {
			timeout = time.Duration(cfg.ShellCommandTimeoutMs) * time.Millisecond
		} else {
			timeout = time.Duration(cfg.CommandTimeoutMs) * time.Millisecond
		}
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	if err := m.stageUpload(ctx, key, opts.Script); err != nil {
		return CommandResult{}, err
	}

	client, err := m.EnsureConnected(ctx, name)
	if err != nil {
		return CommandResult{}, err
	}

	var result CommandResult
	if cfg.TransportMode == "shell" {
		result, err = m.runShellCommand(ctx, key, cmdString, directory, timeout)
	} else {
		result, err = m.runExecCommand(ctx, client, cfg, cmdString, directory, timeout, key, opts)
	}

	result, err = m.finalizeCommand(key, cfg, auditCommand, result, err, commandAudit{
		Approval: opts.Approval,
		Risk:     opts.Risk,
		Category: opts.Category,
		Decider:  opts.Decider,
		Duration: time.Since(started),
	})
	if len(lintFindings) > 0 {
		result.Lint = lintFindings
	}

	// Keep-alive policy belongs to the connection: a positive value is the
	// idle window after the command, -1 closes the connection right away.
	// Named sessions hold their connection regardless (see RunInSession).
	if keepAliveMs := cfg.GetKeepAliveMs(); keepAliveMs < 0 {
		m.Disconnect(key)
	} else {
		m.Touch(key, time.Duration(keepAliveMs)*time.Millisecond)
	}

	return result, err
}

// limitedBuffer captures up to max bytes and records overflow. When shared
// is non-nil, stdout and stderr share one byte budget so the combined output
// stays within max (plus at most one write chunk per stream, since the
// budget is consumed atomically but the check is not); the per-stream cap is
// only a safety bound. The budget is atomic because x/crypto/ssh copies
// stdout and stderr from separate goroutines.
type limitedBuffer struct {
	buf      bytes.Buffer
	max      int
	shared   *atomic.Int32 // shared remaining budget; nil for standalone buffers
	exceeded bool
	// dropped counts bytes discarded once the cap was hit, so the result
	// can report how much output was clipped. Written only by the single
	// copy goroutine feeding this buffer.
	dropped  int64
	onExceed func()
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.max <= 0 {
		return b.buf.Write(p)
	}
	if b.exceeded {
		b.dropped += int64(len(p))
		return len(p), nil
	}
	remaining := b.max - b.buf.Len()
	if b.shared != nil {
		remaining = int(b.shared.Load())
	}
	if len(p) > remaining {
		if remaining > 0 {
			b.buf.Write(p[:utf8SafeCutLen(p, remaining)])
			b.dropped += int64(len(p)) - int64(remaining)
		} else {
			b.dropped += int64(len(p))
		}
		if b.shared != nil {
			b.shared.Store(0)
		}
		b.exceeded = true
		if b.onExceed != nil {
			b.onExceed()
		}
		return len(p), nil
	}
	if b.shared != nil {
		b.shared.Add(-int32(len(p)))
	}
	return b.buf.Write(p)
}

func (b *limitedBuffer) String() string { return b.buf.String() }

// runExecCommand executes a command over a fresh exec channel.
func (m *Manager) runExecCommand(ctx context.Context, client *ssh.Client, cfg *config.SSHConfig,
	cmdString, directory string, timeout time.Duration, key string, opts RunOptions) (CommandResult, error) {

	commandToRun := cmdString
	if directory != "" {
		commandToRun = "cd -- " + shellQuote(directory) + " && " + cmdString
	}
	if cfg.CommandTemplate != "" {
		commandToRun = applyCommandTemplate(cfg.CommandTemplate, commandToRun)
	}

	usePty := cfg.GetPty()
	if opts.Pty != nil {
		usePty = *opts.Pty
	}

	// Internal commands run through "sh -s" with a POSIX script on stdin
	// (encoded in the exec request when a PTY is requested), so the login
	// shell only has to execute a portable command regardless of its syntax.
	// The wrapper prints a random start marker naming the process (group) id
	// used by timeout cleanup and proving the command started.
	tracker := newMarkerTracker()
	script := buildExecScript(commandToRun, tracker.prefixString(), usePty)

	session, err := client.NewSession()
	if err != nil {
		return CommandResult{}, newToolError(CodeCommandExecutionError,
			fmt.Sprintf("Command execution error: %v", err), true)
	}
	defer session.Close()

	if usePty {
		if err := session.RequestPty("xterm", 80, 24, ssh.TerminalModes{}); err != nil {
			return CommandResult{}, newToolError(CodeCommandExecutionError,
				fmt.Sprintf("PTY request failed: %v", err), true)
		}
	}

	maxOutput := cfg.MaxOutputBytes
	exceededCh := make(chan struct{}, 1)
	notifyExceed := func() {
		select {
		case exceededCh <- struct{}{}:
		default:
		}
	}
	var budget atomic.Int32
	budget.Store(int32(maxOutput))
	stdout := &limitedBuffer{max: maxOutput, shared: &budget, onExceed: notifyExceed}
	stderr := &limitedBuffer{max: maxOutput, shared: &budget, onExceed: notifyExceed}
	outMarker := newMarkerWriter(tracker, stdout)
	errMarker := newMarkerWriter(tracker, stderr)
	session.Stdout = outMarker
	session.Stderr = errMarker

	if usePty {
		err = session.Start(ptyExecCommand(script))
	} else {
		session.Stdin = strings.NewReader(script)
		err = session.Start("sh -s")
	}
	if err != nil {
		return CommandResult{}, newToolError(CodeCommandExecutionError,
			fmt.Sprintf("Command execution error: %v", err), true)
	}

	done := make(chan error, 1)
	go func() { done <- session.Wait() }()

	abort := func(status string, timeoutMsg string, limitMsg string) (CommandResult, error) {
		(&remoteCommandContext{client: client, session: session, tracker: tracker, done: done}).kill()
		session.Close()
		if status == StatusOutputLimit {
			res := buildCommandResult(stdout.String(), stderr.String(), -1, StatusOutputLimit, cfg)
			res.Truncated = true
			res.ClippedBytes = stdout.dropped + stderr.dropped
			return res, newToolError(CodeOutputLimitExceeded, limitMsg, false)
		}
		return buildCommandResult(stdout.String(), stderr.String(), -1, StatusTimeout, cfg),
			ctxToolError(ctx, CodeCommandTimeout, timeoutMsg)
	}

	select {
	case waitErr := <-done:
		return finishExecResult(stdout, stderr, outMarker, errMarker, tracker, waitErr, cfg)
	case <-exceededCh:
		limitMsg := fmt.Sprintf("[output truncated] Output exceeded maxOutputBytes=%d and was cut off; the returned output is incomplete (%d bytes discarded) and the command was aborted.",
			maxOutput, stdout.dropped+stderr.dropped)
		return abort(StatusOutputLimit, "", limitMsg)
	case <-ctx.Done():
		return abort(StatusTimeout, fmt.Sprintf("[timeout] Command timed out after %dms", timeout.Milliseconds()), "")
	}
}

// finishExecResult flushes the marker streams and turns the channel wait
// outcome into a CommandResult. A clean shell exit without a start marker
// means the wrapper never confirmed the command started.
func finishExecResult(stdout, stderr *limitedBuffer, outMarker, errMarker *markerWriter,
	tracker *markerTracker, waitErr error, cfg *config.SSHConfig) (CommandResult, error) {
	_, _ = outMarker.Finish()
	_, _ = errMarker.Finish()
	_, seen := tracker.snapshot()

	if stdout.exceeded || stderr.exceeded {
		res := buildCommandResult(stdout.String(), stderr.String(), -1, StatusOutputLimit, cfg)
		res.Truncated = true
		res.ClippedBytes = stdout.dropped + stderr.dropped
		return res, newToolError(CodeOutputLimitExceeded,
			fmt.Sprintf("[output truncated] Output exceeded maxOutputBytes=%d and was cut off; the returned output is incomplete (%d bytes discarded) and the command was aborted.",
				stdout.max, res.ClippedBytes), false)
	}
	if waitErr == nil {
		if !seen {
			return unconfirmedExecResult(stdout.String(), stderr.String(), 0, cfg)
		}
		return buildCommandResult(stdout.String(), stderr.String(), 0, StatusOK, cfg), nil
	}
	var exitErr *ssh.ExitError
	var missing *ssh.ExitMissingError
	switch {
	case errors.As(waitErr, &exitErr):
		if !seen {
			return unconfirmedExecResult(stdout.String(), stderr.String(), exitErr.ExitStatus(), cfg)
		}
		// Non-zero exit is a normal result, not a transport error.
		return buildCommandResult(stdout.String(), stderr.String(), exitErr.ExitStatus(), StatusExited, cfg), nil
	case errors.As(waitErr, &missing):
		// The remote never reported an exit status: treat it as a
		// connection failure.
		return buildCommandResult(stdout.String(), stderr.String(), -1, StatusConnectionLost, cfg), newToolError(CodeSSHConnectionLost,
			"SSH connection dropped during command; the remote process may still be running. Do not replay blindly.", false)
	default:
		return buildCommandResult(stdout.String(), stderr.String(), -1, StatusConnectionLost, cfg), newToolError(CodeSSHConnectionLost,
			"SSH connection dropped during command; the remote process may still be running. Do not replay blindly.", false)
	}
}

// unconfirmedExecResult reports a shell exit that never printed the wrapper's
// start marker: the user command may not have run at all.
func unconfirmedExecResult(stdout, stderr string, shellExit int, cfg *config.SSHConfig) (CommandResult, error) {
	res := buildCommandResult(stdout, stderr, -1, StatusStartUnconfirmed, cfg)
	return res, newToolError(CodeCommandStartUnconfirmed,
		fmt.Sprintf("[command not confirmed] The remote shell exited (%d) without a start marker from the command wrapper; the command may not have started. Check the remote state before retrying.", shellExit), false)
}

func compressOpts(cfg *config.SSHConfig) CompressOptions {
	if cfg == nil {
		return DefaultCompressOptions()
	}
	return CompressOptionsFromConfig(cfg.OutputCompressLight, cfg.OutputCompressThreshold)
}
