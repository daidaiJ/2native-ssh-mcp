package manager

import (
	"context"
	"fmt"
	"time"

	"golang.org/x/crypto/ssh"

	"2native-ssh-mcp/internal/logger"
)

// prepareBackgroundStart runs the checks that must pass before a background
// job is submitted: whitelist/blacklist, lint, and script staging.
func (m *Manager) prepareBackgroundStart(ctx context.Context, ns *namedSession, opts SessionOpenOptions) (string, []string, error) {
	auditText := auditTextFor(opts.CmdString, opts.AuditCommand)
	if err := m.validateCommand(auditText, ns.connectionKey); err != nil {
		return "", nil, err
	}
	cfg := m.configSnapshot(ns.connectionKey)
	lintFindings, lintErr := m.checkCommandLint(opts.CmdString, LintModeFor(cfg, opts.LintMode))
	if lintErr != nil {
		return "", nil, lintErr
	}
	if err := m.stageUpload(ctx, ns.connectionKey, opts.Script); err != nil {
		return "", nil, err
	}
	return auditText, lintFindings, nil
}

// buildBackgroundScript dials (if needed) and renders the detached starter
// script with the job's directory, command template and PTY choice.
func (m *Manager) buildBackgroundScript(ctx context.Context, ns *namedSession, opts SessionOpenOptions) (*ssh.Client, string, error) {
	cfg := m.configSnapshot(ns.connectionKey)
	body := opts.CmdString
	if opts.Directory != "" {
		body = "cd -- " + shellQuote(opts.Directory) + " && " + opts.CmdString
	}
	if cfg != nil && cfg.CommandTemplate != "" {
		body = applyCommandTemplate(cfg.CommandTemplate, body)
	}
	client, err := m.EnsureConnected(ctx, ns.connectionKey)
	if err != nil {
		return nil, "", err
	}
	usePty := cfg.GetPty()
	if opts.Pty != nil {
		usePty = *opts.Pty
	}
	script := buildBGStarterScript(bgJobSpec{
		logPath:     ns.bgLogPath,
		pidPath:     ns.bgPIDPath,
		exitPath:    ns.bgExitPath,
		headPath:    ns.bgHeadPath,
		dropPath:    ns.bgDropPath,
		body:        body,
		pty:         usePty,
		logMaxBytes: cfg.GetBackgroundLogMaxBytes(),
	})
	return client, script, nil
}

// persistBackgroundIntent writes the job record before the remote submit so
// a crash between submission and confirmation leaves enough information to
// recover instead of launching a duplicate.
func (m *Manager) persistBackgroundIntent(ns *namedSession, opts SessionOpenOptions) (map[string]string, error) {
	m.mu.Lock()
	logPath, pidPath, exitPath := ns.bgLogPath, ns.bgPIDPath, ns.bgExitPath
	headPath, dropPath := ns.bgHeadPath, ns.bgDropPath
	connKey := ns.connectionKey
	m.mu.Unlock()
	paths := map[string]string{"logPath": logPath, "pidPath": pidPath, "exitPath": exitPath}
	rec := &bgJobRecord{
		Key:         opts.IdempotencyKey,
		Connection:  connKey,
		CommandHash: bgCommandHash(opts),
		SessionName: ns.name,
		LogPath:     logPath,
		PIDPath:     pidPath,
		ExitPath:    exitPath,
		HeadPath:    headPath,
		DropPath:    dropPath,
		State:       bgStateStarting,
		CreatedAt:   time.Now(),
	}
	if err := m.putJobRecord(rec); err != nil {
		return paths, withDetails(newToolError(CodeCommandExecutionError,
			fmt.Sprintf("background command was not started: cannot persist job intent: %v", err), false),
			bgErrorDetails(opts.IdempotencyKey, ns.name, "persist", "rejected",
				"fix the state directory (permissions/space), then retry with the same idempotencyKey", paths))
	}
	return paths, nil
}

func (m *Manager) submitBackgroundJob(ctx context.Context, ns *namedSession, opts SessionOpenOptions, client *ssh.Client, script, auditText string, lintFindings []string) (*SessionInfo, error) {
	sessionName := ns.name
	paths, err := m.persistBackgroundIntent(ns, opts)
	if err != nil {
		return nil, err
	}
	execCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	output, err := m.runDetachedExec(execCtx, client, script, 15*time.Second)
	if err != nil {
		m.markBackgroundUnknown(ns, opts, sessionName)
		return nil, withDetails(err, bgErrorDetails(opts.IdempotencyKey, sessionName, "submit", "unknown",
			"retry with the same idempotencyKey (do not launch a new job blindly); then use session action=read or close", paths))
	}
	if pid := parseBGStartedPID(output); pid == 0 {
		m.deleteJobRecord(opts.IdempotencyKey, sessionName)
		return nil, withDetails(newToolError(CodeCommandExecutionError,
			"background command failed to start: the job is not alive on the remote host (check the command and that the log file is writable)", false),
			bgErrorDetails(opts.IdempotencyKey, sessionName, "confirm", "rejected",
				"fix the command and retry with the same idempotencyKey", paths))
	}

	m.mu.Lock()
	ns.background = true
	ns.bgCommand = opts.CmdString
	ns.bgOffset = 0
	ns.bgState = bgReadState{}
	ns.bgRunning = true
	ns.idempotencyKey = opts.IdempotencyKey
	if opts.IdempotencyKey != "" {
		ns.submissionState = "accepted"
	}
	m.mu.Unlock()
	m.updateJobRecordBySession(sessionName, func(rec *bgJobRecord) bool {
		rec.State = bgStateRunning
		return true
	})
	ns.resetIdleTimer(m)
	decider := opts.Decider
	if decider == "" {
		decider = deciderForApproval(opts.Approval)
	}
	m.recordAudit(ns.connectionKey, AuditRecord{
		Tool:     "execute-command",
		Command:  "[background] " + auditText,
		Session:  sessionName,
		Approval: opts.Approval,
		Risk:     opts.Risk,
		Category: opts.Category,
		Decider:  decider,
		Success:  true,
	}, true)
	m.mu.Lock()
	info := m.sessionInfoLocked(ns)
	m.mu.Unlock()
	info.Lint = lintFindings
	return info, nil
}

// markBackgroundUnknown records that the detached submit was sent but its
// outcome could not be confirmed: the job may be running, so keep the
// session and registry record recoverable instead of allowing a duplicate.
func (m *Manager) markBackgroundUnknown(ns *namedSession, opts SessionOpenOptions, sessionName string) {
	m.mu.Lock()
	ns.background = true
	ns.bgCommand = opts.CmdString
	ns.bgOffset = 0
	ns.bgState = bgReadState{}
	ns.bgRunning = true
	ns.idempotencyKey = opts.IdempotencyKey
	ns.submissionState = bgStateUnknown
	m.mu.Unlock()
	ns.resetIdleTimer(m)
	m.updateJobRecordBySession(sessionName, func(rec *bgJobRecord) bool {
		rec.State = bgStateUnknown
		return true
	})
}

// registerKeyForExistingBG maps a new idempotency key onto a background job
// that was already running on an explicitly reused session.
func (m *Manager) registerKeyForExistingBG(ns *namedSession, opts SessionOpenOptions) {
	m.mu.Lock()
	rec := &bgJobRecord{
		Key:         opts.IdempotencyKey,
		Connection:  ns.connectionKey,
		CommandHash: bgCommandHash(opts),
		SessionName: ns.name,
		LogPath:     ns.bgLogPath,
		PIDPath:     ns.bgPIDPath,
		ExitPath:    ns.bgExitPath,
		HeadPath:    ns.bgHeadPath,
		DropPath:    ns.bgDropPath,
		State:       bgStateRunning,
		CreatedAt:   time.Now(),
	}
	if !ns.bgRunning {
		rec.State = bgStateFinished
	}
	rec.ExitCode = ns.bgExitCode
	m.mu.Unlock()
	if err := m.putJobRecord(rec); err != nil {
		logger.Warn("Could not persist background job idempotency key: %v", err)
	}
}
