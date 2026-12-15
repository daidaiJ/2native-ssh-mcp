package manager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"2native-ssh-mcp/internal/logger"
)

const (
	bgRegistryVersion = 1
	// bgRegistryTTL bounds how long finished/purged/unknown records (and
	// recovered sessions) stay available before cleanup.
	bgRegistryTTL = 7 * 24 * time.Hour

	bgStateStarting = "starting"
	bgStateRunning  = "running"
	bgStateUnknown  = "unknown"
	bgStateFinished = "finished"
	bgStatePurged   = "purged"
	bgStateFailed   = "failed"
)

// bgJobRecord is the persistent intent/log for one background job. It stores
// the command hash and remote file paths, never the command body.
type bgJobRecord struct {
	Key         string    `json:"key,omitempty"`
	Connection  string    `json:"connection"`
	CommandHash string    `json:"commandHash"`
	SessionName string    `json:"sessionName"`
	LogPath     string    `json:"logPath"`
	PIDPath     string    `json:"pidPath"`
	ExitPath    string    `json:"exitPath"`
	HeadPath    string    `json:"headPath"`
	DropPath    string    `json:"dropPath"`
	State       string    `json:"state"`
	ExitCode    *int      `json:"exitCode,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

type bgRegistryFile struct {
	Version int                     `json:"version"`
	Jobs    map[string]*bgJobRecord `json:"jobs"`
}

func bgRecordMapKey(idempotencyKey, sessionName string) string {
	if idempotencyKey != "" {
		return idempotencyKey
	}
	return "session:" + sessionName
}

func (m *Manager) registryPath() string {
	if m.stateDir == "" {
		return ""
	}
	return filepath.Join(m.stateDir, "background-jobs.json")
}

func (m *Manager) loadJobRegistry() {
	path := m.registryPath()
	if path == "" {
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			logger.Warn("Could not read background job registry %s: %v", path, err)
		}
		return
	}
	var file bgRegistryFile
	if err := json.Unmarshal(data, &file); err != nil {
		logger.Warn("Ignoring unreadable background job registry %s: %v", path, err)
		return
	}
	now := time.Now()
	valid := map[string]*bgJobRecord{}
	for key, rec := range file.Jobs {
		if rec == nil || rec.SessionName == "" || rec.Connection == "" {
			continue
		}
		ts := rec.UpdatedAt
		if ts.IsZero() {
			ts = rec.CreatedAt
		}
		if !ts.IsZero() && now.Sub(ts) > bgRegistryTTL {
			continue
		}
		valid[key] = rec
	}
	m.stateMu.Lock()
	m.bgJobs = valid
	m.stateMu.Unlock()

	for _, rec := range valid {
		if rec.State == bgStatePurged || rec.State == bgStateFailed {
			continue
		}
		m.recoverJobSession(rec)
	}
}

// recoverJobSession rebuilds a logical background session from a registry
// record without dialing. Output can be read or the job closed later through
// the normal session actions.
func (m *Manager) recoverJobSession(rec *bgJobRecord) *namedSession {
	m.mu.Lock()
	if existing, exists := m.sessions[rec.SessionName]; exists {
		m.mu.Unlock()
		return existing
	}
	if _, ok := m.configs[rec.Connection]; !ok {
		m.mu.Unlock()
		return nil
	}
	running := rec.State == bgStateStarting || rec.State == bgStateRunning || rec.State == bgStateUnknown
	ns := &namedSession{
		name:            rec.SessionName,
		connectionKey:   rec.Connection,
		background:      true,
		bgLogPath:       rec.LogPath,
		bgPIDPath:       rec.PIDPath,
		bgExitPath:      rec.ExitPath,
		bgHeadPath:      rec.HeadPath,
		bgDropPath:      rec.DropPath,
		bgRunning:       running,
		bgExitCode:      rec.ExitCode,
		idempotencyKey:  rec.Key,
		submissionState: rec.State,
	}
	ns.lastUsed = time.Now()
	m.sessions[rec.SessionName] = ns
	m.mu.Unlock()
	ns.resetIdleTimer(m)
	return ns
}

func (m *Manager) saveJobRegistryLocked() error {
	if m.stateDir == "" {
		return nil
	}
	now := time.Now()
	for key, rec := range m.bgJobs {
		ts := rec.UpdatedAt
		if ts.IsZero() {
			ts = rec.CreatedAt
		}
		if !ts.IsZero() && now.Sub(ts) > bgRegistryTTL {
			delete(m.bgJobs, key)
		}
	}
	if err := os.MkdirAll(m.stateDir, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(m.stateDir, 0o700)
	data, err := json.MarshalIndent(bgRegistryFile{Version: bgRegistryVersion, Jobs: m.bgJobs}, "", "  ")
	if err != nil {
		return err
	}
	path := m.registryPath()
	tmp := fmt.Sprintf("%s.tmp-%d-%d", path, os.Getpid(), time.Now().UnixNano())
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	_ = os.Chmod(path, 0o600)
	return nil
}

func (m *Manager) putJobRecord(rec *bgJobRecord) error {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	rec.UpdatedAt = time.Now()
	m.bgJobs[bgRecordMapKey(rec.Key, rec.SessionName)] = rec
	return m.saveJobRegistryLocked()
}

func (m *Manager) getJobRecord(idempotencyKey string) (*bgJobRecord, bool) {
	if idempotencyKey == "" {
		return nil, false
	}
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	rec, ok := m.bgJobs[idempotencyKey]
	if !ok {
		return nil, false
	}
	copyRec := *rec
	if rec.ExitCode != nil {
		c := *rec.ExitCode
		copyRec.ExitCode = &c
	}
	return &copyRec, true
}

// updateJobRecordBySession mutates the record attached to sessionName.
// fn returns true when it changed something that should be persisted. A
// persistence error is logged (the in-memory state remains authoritative for
// this process).
func (m *Manager) updateJobRecordBySession(sessionName string, fn func(*bgJobRecord) bool) {
	if sessionName == "" {
		return
	}
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	for _, rec := range m.bgJobs {
		if rec.SessionName != sessionName {
			continue
		}
		if !fn(rec) {
			return
		}
		rec.UpdatedAt = time.Now()
		if err := m.saveJobRegistryLocked(); err != nil {
			logger.Warn("Could not persist background job registry: %v", err)
		}
		return
	}
}

func (m *Manager) deleteJobRecord(idempotencyKey, sessionName string) {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	key := bgRecordMapKey(idempotencyKey, sessionName)
	if _, ok := m.bgJobs[key]; !ok {
		return
	}
	delete(m.bgJobs, key)
	if err := m.saveJobRegistryLocked(); err != nil {
		logger.Warn("Could not persist background job registry: %v", err)
	}
}

func validateIdempotencyKey(key string) error {
	if key == "" {
		return newToolError(CodeCommandValidationFailed, "idempotencyKey must be 1-128 bytes", false)
	}
	if len(key) > 128 {
		return newToolError(CodeCommandValidationFailed,
			fmt.Sprintf("idempotencyKey must be 1-128 bytes (got %d)", len(key)), false)
	}
	if strings.TrimSpace(key) == "" {
		return newToolError(CodeCommandValidationFailed, "idempotencyKey must not be blank", false)
	}
	return nil
}

// bgCommandHash is the submission digest for idempotency comparison. It
// covers the readable command and working directory, and deliberately
// excludes labels, connection name and the key itself.
func bgCommandHash(opts SessionOpenOptions) string {
	text := auditTextFor(opts.CmdString, opts.AuditCommand)
	sum := sha256.Sum256([]byte(text + "\x00" + opts.Directory))
	return hex.EncodeToString(sum[:])
}

func idempotencyConflictError(key string) error {
	return newToolError(CodeIdempotencyConflict,
		fmt.Sprintf("idempotencyKey %q was already used with a different command or directory; use a new key for a different job", key), false)
}

func jobPurgedError(key, sessionName string) error {
	return withDetails(newToolError(CodeJobPurged,
		fmt.Sprintf("background job for idempotencyKey %q (session %q) was already closed/purged; start a new job with a new key", key, sessionName), false),
		map[string]any{
			"idempotencyKey": key,
			"sessionName":    sessionName,
			"stage":          "idempotency",
			"admission":      "rejected",
			"nextAction":     "use a new idempotencyKey to launch a new background job",
		})
}

// idempotentReuse resolves an existing idempotency key. It returns
// handled=false when the key is new and the caller should start a job.
func (m *Manager) idempotentReuse(ctx context.Context, key, hash string) (*SessionInfo, bool, error) {
	rec, ok := m.getJobRecord(key)
	if !ok {
		return nil, false, nil
	}
	if rec.CommandHash != hash {
		return nil, true, idempotencyConflictError(key)
	}
	if rec.State == bgStatePurged || rec.State == bgStateFailed {
		return nil, true, jobPurgedError(key, rec.SessionName)
	}
	m.mu.Lock()
	ns := m.sessions[rec.SessionName]
	m.mu.Unlock()
	if ns == nil {
		ns = m.recoverJobSession(rec)
	}
	if ns == nil {
		return nil, true, withDetails(newToolError(CodeCommandValidationFailed,
			fmt.Sprintf("background session %q for idempotencyKey %q could not be restored (connection %q is not configured)", rec.SessionName, key, rec.Connection), false),
			map[string]any{"idempotencyKey": key, "sessionName": rec.SessionName, "stage": "recover", "admission": "rejected"})
	}
	// Best-effort remote check: pid/exit/log determine the live state. A
	// connection error leaves the recovered view unchanged so the caller
	// can still retry later.
	if rec.State != bgStateFinished {
		m.refreshJobSessionStatus(ctx, ns)
	}
	m.mu.Lock()
	info := m.sessionInfoLocked(ns)
	m.mu.Unlock()
	info.Reused = true
	info.IdempotencyKey = key
	if info.SubmissionState == "" {
		info.SubmissionState = rec.State
	}
	return info, true, nil
}

var bgStatusPattern = regexp.MustCompile(`__MCP_BG_STATUS__ running=(\d+) exit=([^\s]*)`)

func buildBGStatusScript(pidPath, exitPath string) string {
	return fmt.Sprintf(
		"PIDF=%s\nEXITF=%s\nRUN=0; EXIT=\n"+
			"if [ -f \"$PIDF\" ]; then PID=$(cat \"$PIDF\" 2>/dev/null); "+
			"if [ -n \"$PID\" ] && kill -0 \"$PID\" 2>/dev/null; then RUN=1; fi; fi\n"+
			"if [ -f \"$EXITF\" ]; then EXIT=$(cat \"$EXITF\" 2>/dev/null); fi\n"+
			"if [ -n \"$EXIT\" ]; then RUN=0; fi\n"+
			"printf '__MCP_BG_STATUS__ running=%%s exit=%%s\\n' \"$RUN\" \"$EXIT\"\n",
		shellQuote(pidPath), shellQuote(exitPath),
	)
}

func (m *Manager) refreshJobSessionStatus(ctx context.Context, ns *namedSession) {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	connKey := ns.connectionKey
	pidPath := ns.bgPIDPath
	exitPath := ns.bgExitPath
	background := ns.background
	m.mu.Unlock()
	if !background || pidPath == "" {
		return
	}
	client, err := m.EnsureConnected(ctx, connKey)
	if err != nil {
		return
	}
	execCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	output, err := m.runDetachedExec(execCtx, client, buildBGStatusScript(pidPath, exitPath), 15*time.Second)
	if err != nil {
		return
	}
	match := bgStatusPattern.FindStringSubmatch(output)
	if len(match) < 3 {
		return
	}
	running := match[1] == "1"
	var exitCode *int
	if match[2] != "" {
		if v, convErr := strconv.Atoi(match[2]); convErr == nil {
			exitCode = &v
		}
	}
	state := bgStateRunning
	if exitCode != nil || !running {
		state = bgStateFinished
		if !running && exitCode == nil {
			state = bgStateUnknown
		}
	}
	m.mu.Lock()
	if m.sessions[ns.name] == ns {
		ns.bgRunning = running
		if exitCode != nil {
			ns.bgExitCode = exitCode
		}
		if ns.submissionState != bgStatePurged {
			ns.submissionState = state
		}
	}
	m.mu.Unlock()
	m.updateJobRecordBySession(ns.name, func(rec *bgJobRecord) bool {
		if rec.State == state && sameExitCode(rec.ExitCode, exitCode) {
			return false
		}
		rec.State = state
		rec.ExitCode = exitCode
		return true
	})
}

func sameExitCode(a, b *int) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// bgErrorDetails builds the structured error for an uncertain/background
// startup failure so the caller can decide whether to reuse the key.
func bgErrorDetails(key, sessionName, stage, admission, nextAction string, paths map[string]string) map[string]any {
	details := map[string]any{
		"stage":      stage,
		"admission":  admission,
		"nextAction": nextAction,
	}
	if key != "" {
		details["idempotencyKey"] = key
	}
	if sessionName != "" {
		details["sessionName"] = sessionName
	}
	for k, v := range paths {
		if v != "" {
			details[k] = v
		}
	}
	return details
}
