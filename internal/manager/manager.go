// Package manager owns SSH connections: lazy connect, command execution,
// file transfer, idle-based keepalive and per-connection command history.
package manager

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"2native-ssh-mcp/internal/config"
	"2native-ssh-mcp/internal/logger"
)

// DefaultKeepAliveDuration is how long a connection stays alive after the
// last activity when the caller does not override it.
const DefaultKeepAliveDuration = 10 * time.Minute

// ToolError codes, mirroring the TypeScript implementation.
const (
	CodeCommandValidationFailed = "COMMAND_VALIDATION_FAILED"
	CodeCommandLintFailed       = "COMMAND_LINT_FAILED"
	CodeCommandStartUnconfirmed = "COMMAND_START_UNCONFIRMED"
	CodeCommandExecutionError   = "COMMAND_EXECUTION_ERROR"
	CodeOutputLimitExceeded     = "OUTPUT_LIMIT_EXCEEDED"
	CodeCommandTimeout          = "COMMAND_TIMEOUT"
	CodeSSHConnectionLost       = "SSH_CONNECTION_LOST"
	CodeSSHConnectionFailed     = "SSH_CONNECTION_FAILED"
	CodeSSHConnectionTimeout    = "SSH_CONNECTION_TIMEOUT"
	CodeSSHAuthMissing          = "SSH_AUTHENTICATION_MISSING"
	CodeSSHHostKeyMismatch      = "SSH_HOST_KEY_MISMATCH"
	CodeSSHHostKeyUnknown       = "SSH_HOST_KEY_UNKNOWN"
	CodeLocalPathNotAllowed     = "LOCAL_PATH_NOT_ALLOWED"
	CodeRemotePathNotAllowed    = "REMOTE_PATH_NOT_ALLOWED"
	CodeLocalFileReadFailed     = "LOCAL_FILE_READ_FAILED"
	CodeLocalFileWriteFailed    = "LOCAL_FILE_WRITE_FAILED"
	CodeOperationTimeout        = "OPERATION_TIMEOUT"
	CodeSFTPError               = "SFTP_ERROR"
	CodeUnsupportedInShellMode  = "UNSUPPORTED_IN_SHELL_MODE"
	CodeCancelled               = "OPERATION_CANCELLED"
	CodeIdempotencyConflict     = "IDEMPOTENCY_CONFLICT"
	CodeJobPurged               = "JOB_PURGED"
	CodeFileConflict            = "FILE_CONFLICT"
	CodeRemoteStateUnknown      = "REMOTE_STATE_UNKNOWN"
	CodeFileTooLarge            = "FILE_TOO_LARGE"
	CodeFileNotUTF8             = "FILE_NOT_UTF8"
	CodeUnknownError            = "UNKNOWN_ERROR"
	// CodeApprovalPrefix prefixes the synthetic error code recorded when the
	// approval gate refuses a file edit (APPROVAL_DECLINED / APPROVAL_TIMEOUT).
	CodeApprovalPrefix = "APPROVAL_"
)

// ToolError is a structured error surfaced to the MCP client.
type ToolError struct {
	Code      string
	Message   string
	Retriable bool
	// Details carries structured fields merged into the serialized error
	// payload (for example submissionState/admission/nextAction for a
	// background start whose remote outcome is unknown).
	Details map[string]any
}

func (e *ToolError) Error() string { return e.Message }

func newToolError(code, message string, retriable bool) *ToolError {
	return &ToolError{Code: code, Message: message, Retriable: retriable}
}

// withDetails attaches structured fields to an error and returns it. When
// err is not a ToolError it is wrapped in one.
func withDetails(err error, details map[string]any) error {
	te := AsToolError(err)
	if te.Details == nil {
		te.Details = map[string]any{}
	}
	for k, v := range details {
		te.Details[k] = v
	}
	return te
}

// NewToolError creates a structured ToolError, for callers outside the
// manager package (e.g. tool handlers validating arguments).
func NewToolError(code, message string, retriable bool) *ToolError {
	return newToolError(code, message, retriable)
}

func ctxToolError(ctx context.Context, timeoutCode, timeoutMsg string) error {
	if ctx.Err() == context.Canceled {
		return newToolError(CodeCancelled, "Operation cancelled", true)
	}
	return newToolError(timeoutCode, timeoutMsg, true)
}

// AsToolError converts any error into a ToolError.
func AsToolError(err error) *ToolError {
	var te *ToolError
	if errors.As(err, &te) {
		return te
	}
	return newToolError(CodeUnknownError, err.Error(), false)
}

// ServerInfo is the per-connection summary shown by list-servers.
type ServerInfo struct {
	Name        string        `json:"name"`
	Aliases     []string      `json:"aliases,omitempty"`
	Description string        `json:"description,omitempty"`
	Business    string        `json:"business,omitempty"`
	Notes       string        `json:"notes,omitempty"`
	Host        string        `json:"host"`
	Port        int           `json:"port"`
	Username    string        `json:"username"`
	Connected   bool          `json:"connected"`
	Status      *ServerStatus `json:"status,omitempty"`
	// RecentCommands holds the last few recorded commands (without output)
	// so an agent calling list-servers can resume context across sessions.
	RecentCommands []CommandLogEntry `json:"recentCommands,omitempty"`
	// ApprovalMode is the connection's destructive-command approval mode
	// ("auto" or "ask-destructive") so an agent knows before running
	// anything whether the human wants to be asked.
	ApprovalMode string `json:"approvalMode,omitempty"`
	// Via names the jump host connection this target dials through
	// (OpenSSH ProxyJump semantics): the agent must not assume the host is
	// directly reachable.
	Via string `json:"via,omitempty"`
	// Default reports that this connection is the one used when a tool call
	// omits connectionName; only set when a connection is literally named
	// "default".
	Default bool `json:"default,omitempty"`
	// Capabilities is the remote base64/jq probe result (nil until the
	// connection has been established once, or when autoProbe is off).
	Capabilities *RemoteCapabilities `json:"capabilities,omitempty"`
}

type connectState struct {
	done   chan struct{}
	err    error
	cancel context.CancelFunc
}

// Manager holds all SSH connections and their configuration.
type Manager struct {
	mu        sync.Mutex
	configs   map[string]*config.SSHConfig
	clients   map[string]*ssh.Client
	connected map[string]bool
	statuses  map[string]*ServerStatus
	pending   map[string]*connectState
	whitelist map[string][]*regexp.Regexp
	blacklist map[string][]*regexp.Regexp
	// capabilities caches the per-connection remote capability probe
	// (base64/jq), refreshed on every reconnect.
	capabilities map[string]*RemoteCapabilities
	shells       map[string]*shellSession
	commandLogs  map[string]*CommandLog
	idleTimers   map[string]*time.Timer
	aliases      map[string]string // alias -> canonical connection name
	sessions     map[string]*namedSession
	// inFlight counts active operations per connection key. While non-zero
	// the connection must not be torn down (idle timer, keepalive failure).
	inFlight map[string]int
	// unhealthy marks a connection whose keepalives failed while an
	// operation was in flight; it is disconnected once the operation ends.
	unhealthy map[string]bool
	// sftpPool caches open SFTP clients per connection (key, plus a "#cw"
	// suffix for the concurrent-writes client) with an idle TTL.
	sftpPool    map[string]*sftpPoolEntry
	sftpOpPools map[string]*sftpOpPool
	// traffic holds the inbound-traffic observer wrapping each live
	// connection's raw net.Conn, used by keepalive liveness checks.
	traffic     map[string]*trafficConn
	defaultName string
	// reloadMu serializes configuration reloads so two watcher callbacks
	// cannot interleave their validation and swap.
	reloadMu sync.Mutex
	// defaultLogDir is the process-level command log directory applied to
	// connections that do not override it; kept so hot-reloaded configs
	// create their logs the same way startup did.
	defaultLogDir string
	// globalResultFormat is the $global resultFormat default, used by calls
	// that name no connection at all (list-servers).
	globalResultFormat string
	// stateDir persists background-job idempotency/recovery records.
	stateDir string
	// stateMu guards bgJobs and disk persistence of the job registry.
	stateMu sync.Mutex
	bgJobs  map[string]*bgJobRecord
	// bgStartMu serializes keyed background starts so two concurrent calls
	// with the same idempotency key cannot both launch a job.
	bgStartMu sync.Mutex
	// fileMu serializes file-edit commits/rollbacks against changes.json and
	// guards fileEdits/fileMemBackups.
	fileMu         sync.Mutex
	fileEdits      map[string]*fileEditRecord
	fileMemBackups map[string][]byte
	// configGen increments on every reload; connGen increments whenever a
	// connection is disconnected or its configuration entry changes. Approval
	// similar grants bind to both so stale grants cannot survive either.
	configGen uint64
	connGen   map[string]uint64
}

// Option configures a Manager at construction.
type Option func(*Manager)

// WithGlobalResultFormat sets the format used by calls that name no
// connection: the $global resultFormat default ("" keeps text).
func WithGlobalResultFormat(format string) Option {
	return func(m *Manager) { m.globalResultFormat = format }
}

// WithStateDir sets the local directory for the persistent background-job
// registry and file-edit backups. An empty directory keeps idempotency
// state in memory only.
func WithStateDir(dir string) Option {
	return func(m *Manager) { m.stateDir = dir }
}

// New creates a Manager for the given configurations. defaultLogDir is the
// directory for per-connection command log files (overridable per
// connection); it may be empty to disable logging.
func New(configs map[string]*config.SSHConfig, defaultLogDir string, opts ...Option) (*Manager, error) {
	m := &Manager{
		configs:        configs,
		clients:        map[string]*ssh.Client{},
		connected:      map[string]bool{},
		statuses:       map[string]*ServerStatus{},
		pending:        map[string]*connectState{},
		whitelist:      map[string][]*regexp.Regexp{},
		blacklist:      map[string][]*regexp.Regexp{},
		capabilities:   map[string]*RemoteCapabilities{},
		shells:         map[string]*shellSession{},
		commandLogs:    map[string]*CommandLog{},
		idleTimers:     map[string]*time.Timer{},
		aliases:        map[string]string{},
		sessions:       map[string]*namedSession{},
		inFlight:       map[string]int{},
		unhealthy:      map[string]bool{},
		sftpPool:       map[string]*sftpPoolEntry{},
		sftpOpPools:    map[string]*sftpOpPool{},
		traffic:        map[string]*trafficConn{},
		bgJobs:         map[string]*bgJobRecord{},
		fileEdits:      map[string]*fileEditRecord{},
		fileMemBackups: map[string][]byte{},
		connGen:        map[string]uint64{},
	}

	m.defaultLogDir = defaultLogDir
	tables, err := compileConfigTables(configs)
	if err != nil {
		return nil, err
	}
	m.whitelist = tables.whitelist
	m.blacklist = tables.blacklist
	m.aliases = tables.aliases
	m.defaultName = tables.defaultName
	for name, cfg := range configs {
		log, err := newCommandLogFor(name, cfg, defaultLogDir)
		if err != nil {
			return nil, err
		}
		if log != nil {
			m.commandLogs[name] = log
		}
	}
	for _, opt := range opts {
		opt(m)
	}
	m.loadJobRegistry()
	m.loadFileEdits()
	return m, nil
}

// GlobalResultFormat reports the $global resultFormat default, used by calls
// that name no connection at all (list-servers).
func (m *Manager) GlobalResultFormat() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.globalResultFormat
}

func compilePatterns(patterns []string, name, kind string) ([]*regexp.Regexp, error) {
	out := make([]*regexp.Regexp, 0, len(patterns))
	for _, pattern := range patterns {
		re, err := regexp.Compile(pattern)
		if err != nil {
			return nil, fmt.Errorf("invalid %s pattern for '%s': %s (%v)", kind, name, pattern, err)
		}
		out = append(out, re)
	}
	return out, nil
}

func (m *Manager) resolveName(name string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.resolveNameLocked(name)
}

func (m *Manager) resolveNameLocked(name string) string {
	if name == "" {
		return m.defaultName
	}
	if _, ok := m.configs[name]; ok {
		return name
	}
	if canonical, ok := m.aliases[name]; ok {
		return canonical
	}
	return name
}

// configSnapshot returns the current config for key (canonical or alias).
// Config values are immutable after publication: a reload replaces the map
// entries, never mutates a pointed-to SSHConfig in place.
func (m *Manager) configSnapshot(name string) *config.SSHConfig {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.configs[m.resolveNameLocked(name)]
}

func (m *Manager) getConfig(name string) (*config.SSHConfig, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.getConfigLocked(name)
}

func (m *Manager) getConfigLocked(name string) (*config.SSHConfig, error) {
	key := m.resolveNameLocked(name)
	cfg, ok := m.configs[key]
	if !ok {
		if key == "" {
			return nil, newToolError(CodeCommandValidationFailed,
				fmt.Sprintf("connectionName is required: no connection named 'default' is configured; available connections: %s",
					strings.Join(m.sortedConfigNamesLocked(), ", ")), false)
		}
		return nil, fmt.Errorf("SSH configuration for '%s' not set", key)
	}
	return cfg, nil
}

func (m *Manager) sortedConfigNamesLocked() []string {
	names := make([]string, 0, len(m.configs))
	for name := range m.configs {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// ConfigFor resolves the effective connection config for a tool request: the
// named session's underlying connection when sessionName is set, else the
// connection name (empty means the default connection). Returns nil when
// neither resolves; callers treat nil as approval mode "auto".
func (m *Manager) ConfigFor(sessionName, connectionName string) *config.SSHConfig {
	key := connectionName
	if sessionName != "" {
		m.mu.Lock()
		ns, ok := m.sessions[sessionName]
		if ok {
			key = ns.connectionKey
		}
		m.mu.Unlock()
		if !ok {
			return nil
		}
	}
	cfg, err := m.getConfig(key)
	if err != nil {
		return nil
	}
	return cfg
}

// ResolveConnection returns the connection key a tool call targets: the named
// session's connection when sessionName is set, otherwise connectionName
// resolved through aliases (empty means the default connection, which must
// exist). It fails with the same error the execution paths produce, so a call
// that cannot be routed fails before anything is staged or sent.
func (m *Manager) ResolveConnection(sessionName, connectionName string) (string, error) {
	key := connectionName
	if sessionName != "" {
		m.mu.Lock()
		ns, ok := m.sessions[sessionName]
		if ok {
			key = ns.connectionKey
		}
		m.mu.Unlock()
		if !ok {
			return "", newToolError(CodeCommandValidationFailed,
				fmt.Sprintf("session %q not found; call session action=open first", sessionName), false)
		}
	}
	if _, err := m.getConfig(key); err != nil {
		return "", err
	}
	return m.resolveName(key), nil
}

// ConfigNames returns all configured connection names.
func (m *Manager) ConfigNames() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	names := make([]string, 0, len(m.configs))
	for name := range m.configs {
		names = append(names, name)
	}
	return names
}

// IsConnected reports whether the named connection is currently usable.
func (m *Manager) IsConnected(name string) bool {
	key := m.resolveName(name)
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.connected[key] && m.clients[key] != nil
}

// Connect establishes the SSH connection lazily. Concurrent callers share
// the same in-flight connection attempt. The context carries the Elicitor
// for keyboard-interactive prompts; dialing runs without the Manager lock,
// so a prompt blocking on the human never blocks other connections.
func (m *Manager) Connect(ctx context.Context, name string) error {
	key := m.resolveName(name)
	if m.hasUsableConnection(key) {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	m.mu.Lock()
	if p, ok := m.pending[key]; ok {
		m.mu.Unlock()
		select {
		case <-p.done:
			return p.err
		case <-ctx.Done():
			return ctxToolError(ctx, CodeOperationTimeout, "SSH connection cancelled")
		}
	}
	st := &connectState{done: make(chan struct{})}
	dialCtx, cancel := context.WithCancel(ctx)
	st.cancel = cancel
	m.pending[key] = st
	gen := m.connGen[key]
	m.mu.Unlock()

	var retErr error
	defer func() {
		cancel()
		m.mu.Lock()
		if m.pending[key] == st {
			delete(m.pending, key)
		}
		st.err = retErr
		close(st.done)
		m.mu.Unlock()
	}()

	cfg, err := m.getConfig(key)
	if err != nil {
		return err
	}
	client, tracker, err := m.dial(dialCtx, key, cfg)
	if err != nil {
		return err
	}
	if m.connectStale(key, gen) {
		client.Close()
		return newToolError(CodeSSHConnectionFailed,
			fmt.Sprintf("SSH connection [%s] was superseded by a configuration change during dial; retry", key), true)
	}
	if cfg.TransportMode == "shell" {
		if err := m.initShell(key, client, cfg); err != nil {
			client.Close()
			return err
		}
	}

	m.mu.Lock()
	if m.connGen[key] != gen || m.configs[key] == nil || m.pending[key] != st {
		sh := m.shells[key]
		delete(m.shells, key)
		m.mu.Unlock()
		client.Close()
		if sh != nil {
			sh.close()
		}
		return newToolError(CodeSSHConnectionFailed,
			fmt.Sprintf("SSH connection [%s] was superseded by a configuration change during connect; retry", key), true)
	}
	m.clients[key] = client
	m.connected[key] = true
	m.traffic[key] = tracker
	m.mu.Unlock()

	m.startHeartbeat(key, client, cfg, tracker)
	m.Touch(key, DefaultKeepAliveDuration)
	m.scheduleStatus(key)
	m.scheduleCapabilityProbe(key)

	logger.Info("Successfully connected to SSH server [%s] %s:%d", key, cfg.Host, cfg.Port)
	return nil
}

// connectStale reports whether the connection generation or config table
// changed while a dial was in flight. A removed/changed connection must not
// be written back into the live table after the reload already returned.
func (m *Manager) connectStale(key string, gen uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.connGen[key] != gen || m.configs[key] == nil
}

// cancelPendingDial cancels the in-flight dial for key, if any. Called by
// Disconnect and hot reload so a removed or reconfigured connection stops
// dialing instead of succeeding later against the old config.
func (m *Manager) cancelPendingDial(key string) {
	m.mu.Lock()
	st := m.pending[key]
	m.mu.Unlock()
	if st != nil && st.cancel != nil {
		st.cancel()
	}
}

// EnsureConnected returns a usable client, connecting if necessary. The
// context carries the Elicitor for keyboard-interactive prompts triggered
// by this call.
func (m *Manager) EnsureConnected(ctx context.Context, name string) (*ssh.Client, error) {
	key := m.resolveName(name)
	if !m.hasUsableConnection(key) {
		if err := m.Connect(ctx, key); err != nil {
			return nil, err
		}
	}
	m.mu.Lock()
	client := m.clients[key]
	m.mu.Unlock()
	if client == nil {
		return nil, fmt.Errorf("SSH client for '%s' not initialized", key)
	}
	return client, nil
}

func (m *Manager) hasUsableConnection(key string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	client := m.clients[key]
	if client == nil || !m.connected[key] {
		return false
	}
	cfg := m.configs[key]
	if cfg != nil && cfg.TransportMode == "shell" {
		sh := m.shells[key]
		return sh != nil && sh.ready
	}
	return true
}

// Touch resets the idle timer for the connection. When the timer fires the
// connection is closed. A zero duration disables the timer. The effective
// duration is never shorter than the TTL of any active named session on the
// connection, and while an operation or background job is in flight the
// timer is re-armed instead of disconnecting.
func (m *Manager) Touch(name string, duration time.Duration) {
	key := m.resolveName(name)
	m.mu.Lock()
	defer m.mu.Unlock()
	if t, ok := m.idleTimers[key]; ok {
		t.Stop()
	}
	if duration <= 0 {
		delete(m.idleTimers, key)
		return
	}
	// The connection idle timer must not be shorter than any active
	// session's TTL, otherwise the connection would be torn down while a
	// named session still needs its shell.
	for _, ns := range m.sessions {
		if ns.connectionKey != key {
			continue
		}
		ttl := defaultSessionIdleTTL
		if ns.background {
			ttl = bgSessionIdleTTL
		}
		if ttl > duration {
			duration = ttl
		}
	}
	var t *time.Timer
	t = time.AfterFunc(duration, func() {
		m.mu.Lock()
		current := m.idleTimers[key]
		m.mu.Unlock()
		if current != t {
			return
		}
		if m.hasActiveWork(key) {
			// An operation or background job is in flight; keep the
			// connection alive instead of tearing it down.
			m.Touch(key, duration)
			return
		}
		logger.Info("Connection [%s] idle for %s, disconnecting", key, duration)
		m.Disconnect(key)
	})
	m.idleTimers[key] = t
}

// hasActiveWork reports whether the connection has an operation in flight or
// a running background job, in which case it must not be disconnected.
func (m *Manager) hasActiveWork(key string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.inFlight[key] > 0 {
		return true
	}
	for _, ns := range m.sessions {
		if ns.connectionKey == key && ns.bgRunning {
			return true
		}
	}
	return false
}

// Disconnect closes the connection immediately.
func (m *Manager) Disconnect(name string) {
	m.disconnectKey(m.resolveName(name))
}

// ConfigGeneration returns the current configuration generation. It advances
// on every hot reload; approval grants carry it so reloads invalidate them.
func (m *Manager) ConfigGeneration() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.configGen
}

// ConnectionGeneration returns the disconnection/change generation for a
// connection (resolving aliases). It advances when the connection is closed
// or its config entry changes, invalidating session-similar approval grants.
func (m *Manager) ConnectionGeneration(name string) uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.connGen[m.resolveNameLocked(name)]
}

// disconnectKey closes the connection for a canonical connection key. It is
// separate from Disconnect so hot reload can tear down a removed connection
// whose old name now happens to be an alias of another connection.
func (m *Manager) disconnectKey(key string) {
	m.mu.Lock()
	m.connGen[key]++
	var pendingCancel context.CancelFunc
	if st := m.pending[key]; st != nil {
		pendingCancel = st.cancel
	}
	client := m.clients[key]
	delete(m.clients, key)
	delete(m.connected, key)
	delete(m.traffic, key)
	// The probe result describes this connection; a later reconnect re-probes.
	delete(m.capabilities, key)
	if t, ok := m.idleTimers[key]; ok {
		t.Stop()
		delete(m.idleTimers, key)
	}
	if sh := m.shells[key]; sh != nil {
		sh.close()
		delete(m.shells, key)
	}
	// Pooled SFTP clients are attached to this connection and are now stale.
	// Entries tagged dedicatedPoolTag also carry a dedicated SSH connection
	// (sftpDedicatedConn) that must be closed with them.
	var pooled []*sftpPoolEntry
	for k, e := range m.sftpPool {
		if e.client != nil && (k == key || strings.HasPrefix(k, key+"#")) {
			delete(m.sftpPool, k)
			if e.timer != nil {
				e.timer.Stop()
			}
			pooled = append(pooled, e)
		}
	}
	var opPools []*sftpOpPool
	for k, p := range m.sftpOpPools {
		if k == key || strings.HasPrefix(k, key+"#") {
			delete(m.sftpOpPools, k)
			opPools = append(opPools, p)
		}
	}
	m.mu.Unlock()
	if pendingCancel != nil {
		pendingCancel()
	}
	for _, p := range opPools {
		p.closeAll()
	}
	m.closeSessionsForConnection(key)
	for _, e := range pooled {
		_ = e.client.Close()
		if e.ssh != nil {
			_ = e.ssh.Close()
		}
	}
	if client != nil {
		client.Close()
		logger.Info("SSH connection [%s] closed", key)
	}
}

// DisconnectAll closes every connection and flushes the audit logs so a
// graceful shutdown never leaves records in the write buffer.
func (m *Manager) DisconnectAll() {
	m.mu.Lock()
	names := make([]string, 0, len(m.configs))
	for name := range m.configs {
		names = append(names, name)
	}
	logs := make([]*CommandLog, 0, len(m.commandLogs))
	for _, l := range m.commandLogs {
		logs = append(logs, l)
	}
	m.mu.Unlock()
	for _, name := range names {
		m.disconnectKey(name)
	}
	for _, l := range logs {
		l.Close()
	}
}

// GetAllServerInfos returns the summary for every configured connection.
// recentCommandsInList is how many recent commands list-servers surfaces per
// connection: enough to resume context after a session boundary without
// bloating every inventory call.
const recentCommandsInList = 3

// GetAllServerInfos returns a snapshot of every configured connection,
// including the last few recorded commands when the command log is enabled.
func (m *Manager) GetAllServerInfos() []ServerInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	infos := make([]ServerInfo, 0, len(m.configs))
	for name, cfg := range m.configs {
		aliases := append([]string(nil), cfg.Aliases...)
		infos = append(infos, ServerInfo{
			Name:           name,
			Aliases:        aliases,
			Description:    cfg.Description,
			Business:       cfg.Business,
			Notes:          cfg.Notes,
			Host:           cfg.Host,
			Port:           cfg.Port,
			Username:       cfg.Username,
			Connected:      m.connected[name],
			Status:         m.statuses[name],
			ApprovalMode:   cfg.ApprovalMode,
			Via:            cfg.Via,
			Default:        name == m.defaultName && m.defaultName != "",
			Capabilities:   m.capabilities[name],
			RecentCommands: m.commandLogs[name].Recent(recentCommandsInList),
		})
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].Name < infos[j].Name })
	return infos
}

// beginOp marks an operation as in flight on a connection. While in flight
// the connection must not be torn down by the idle timer or keepalive
// failure. Callers must pair it with endOp via defer.
func (m *Manager) beginOp(key string) {
	m.mu.Lock()
	m.inFlight[key]++
	m.mu.Unlock()
}

// endOp marks an operation as finished. If the connection was marked
// unhealthy while the operation was in flight and nothing else is in flight,
// it is disconnected now.
func (m *Manager) endOp(key string) {
	m.mu.Lock()
	m.inFlight[key]--
	if m.inFlight[key] < 0 {
		m.inFlight[key] = 0
	}
	unhealthy := m.unhealthy[key] && m.inFlight[key] == 0
	if unhealthy {
		delete(m.unhealthy, key)
	}
	m.mu.Unlock()
	if unhealthy {
		logger.Info("Connection [%s] was marked unhealthy during an operation; disconnecting now", key)
		m.Disconnect(key)
	}
}

// validateCommand checks the command against the whitelist and blacklist.
func (m *Manager) validateCommand(command, name string) error {
	key := m.resolveName(name)
	m.mu.Lock()
	whitelist := m.whitelist[key]
	blacklist := m.blacklist[key]
	m.mu.Unlock()

	for _, re := range whitelist {
		if re.MatchString(command) {
			return nil
		}
	}
	if len(whitelist) > 0 {
		return newToolError(CodeCommandValidationFailed,
			"Command validation failed: Command not in whitelist, execution forbidden", false)
	}
	for _, re := range blacklist {
		if re.MatchString(command) {
			return newToolError(CodeCommandValidationFailed,
				"Command validation failed: Command matches blacklist, execution forbidden", false)
		}
	}
	return nil
}

// recordAudit appends one record to the connection's audit chain (no-op when
// the log is disabled). Write failures are reported on stderr by the log and
// never affect the command that already ran. window adds the record to the
// in-memory recent-commands window (execute-command outcomes only).
func (m *Manager) recordAudit(key string, r AuditRecord, window bool) {
	m.mu.Lock()
	log := m.commandLogs[key]
	m.mu.Unlock()
	if log == nil {
		return
	}
	log.AddAudit(r, window)
}

// RecordCommand appends an execute-command entry to the connection's command
// log file.
func (m *Manager) RecordCommand(name, command string, exitCode int, success bool) {
	m.recordAudit(m.resolveName(name), AuditRecord{
		Tool:     "execute-command",
		Command:  command,
		ExitCode: exitCode,
		Success:  success,
	}, true)
}

// RecordAudit appends a fully described audit record for the named
// connection (tool, approval outcome, exit code, error code).
func (m *Manager) RecordAudit(name string, r AuditRecord) {
	m.recordAudit(m.resolveName(name), r, r.Tool == "execute-command")
}

// RecordRejectedCommand records a command that the approval gate refused
// before it reached the remote host (approval=declined/timeout). Disk only:
// the recent-commands window keeps showing what actually ran.
func (m *Manager) RecordRejectedCommand(sessionName, connectionName, command, approval, risk, category, decider string) {
	key := ""
	if sessionName != "" {
		m.mu.Lock()
		if ns, ok := m.sessions[sessionName]; ok {
			key = ns.connectionKey
		}
		m.mu.Unlock()
	}
	if key == "" {
		key = m.resolveName(connectionName)
	}
	if key == "" {
		return
	}
	m.recordAudit(key, AuditRecord{
		Tool:     "execute-command",
		Command:  command,
		Approval: approval,
		Risk:     risk,
		Category: category,
		Decider:  decider,
		Success:  false,
	}, false)
}

// RecordFileTransfer records one file-transfer call as a single audit
// record: per call, not per file; the summary carries the remote path only.
func (m *Manager) RecordFileTransfer(connectionName, action, remotePath string, exitCode int, success bool, errorCode string) {
	m.recordAudit(m.resolveName(connectionName), AuditRecord{
		Tool:      "file-transfer",
		Command:   action + " " + remotePath,
		Approval:  ApprovalNone,
		ExitCode:  exitCode,
		Success:   success,
		ErrorCode: errorCode,
	}, false)
}

// FileEditAudit carries the optional metadata of one file-edit audit record.
// Content is never included; hashes, diff statistics, risk and duration let
// a reviewer correlate the audit record with the local backup.
type FileEditAudit struct {
	Action       string
	RemotePath   string
	ChangeID     string
	BeforeSha256 string
	AfterSha256  string
	Mode         string
	Approval     string
	Risk         string
	Category     string
	Decider      string
	DurationMs   int64
	DiffSha256   string
	DiffAdded    int
	DiffRemoved  int
	ExitCode     int
	Success      bool
	ErrorCode    string
}

// RecordFileEdit records one file-edit read/write/replace/rollback call.
func (m *Manager) RecordFileEdit(connectionName string, e FileEditAudit) {
	key := m.resolveName(connectionName)
	if key == "" {
		return
	}
	if e.Approval == "" {
		e.Approval = ApprovalNone
	}
	if e.Decider == "" {
		e.Decider = deciderForApproval(e.Approval)
	}
	m.recordAudit(key, AuditRecord{
		Tool:         "file-edit",
		Command:      e.Action + " " + e.RemotePath,
		Approval:     e.Approval,
		Risk:         e.Risk,
		Category:     e.Category,
		Decider:      e.Decider,
		DurationMs:   e.DurationMs,
		ExitCode:     e.ExitCode,
		Success:      e.Success,
		ErrorCode:    e.ErrorCode,
		RemotePath:   e.RemotePath,
		ChangeID:     e.ChangeID,
		BeforeSha256: e.BeforeSha256,
		AfterSha256:  e.AfterSha256,
		Mode:         e.Mode,
		DiffSha256:   e.DiffSha256,
		DiffAdded:    e.DiffAdded,
		DiffRemoved:  e.DiffRemoved,
	}, false)
}

// recordSessionEvent records a named-session open/close as one audit record.
func (m *Manager) recordSessionEvent(key, session, action string) {
	m.recordAudit(key, AuditRecord{
		Tool:     "session",
		Command:  action,
		Session:  session,
		Approval: ApprovalNone,
		Success:  true,
	}, false)
}

// RecentCommands returns the last n recorded commands for a connection, or
// nil when the command log is disabled for it.
func (m *Manager) RecentCommands(name string, n int) []CommandLogEntry {
	key := m.resolveName(name)
	m.mu.Lock()
	log := m.commandLogs[key]
	m.mu.Unlock()
	if log == nil {
		return nil
	}
	return log.Recent(n)
}

// --- path validation ---

func (m *Manager) validateLocalPath(localPath, name string, purpose string) (string, error) {
	if localPath == "" {
		return "", newToolError(CodeLocalPathNotAllowed, "Local path must be a non-empty string.", false)
	}
	if strings.ContainsRune(localPath, 0) {
		return "", newToolError(CodeLocalPathNotAllowed, "Local path must not contain null bytes.", false)
	}

	resolved, err := filepath.Abs(localPath)
	if err != nil {
		return "", newToolError(CodeLocalPathNotAllowed, fmt.Sprintf("Failed to resolve local path: %v", err), false)
	}

	cfg, err := m.getConfig(name)
	if err != nil {
		return "", err
	}

	// "any" mode disables the local path restriction entirely.
	if cfg.LocalPathMode == config.LocalPathModeAny {
		return resolved, nil
	}

	allowedRoots := []string{}
	if cfg.LocalPathMode != config.LocalPathModeList {
		if cwd, err := os.Getwd(); err == nil {
			allowedRoots = append(allowedRoots, cwd)
		}
	}
	for _, p := range cfg.AllowedLocalPaths {
		if strings.TrimSpace(p) != "" {
			allowedRoots = append(allowedRoots, p)
		}
	}
	realRoots := make([]string, 0, len(allowedRoots))
	for _, root := range allowedRoots {
		abs, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		if real, err := filepath.EvalSymlinks(abs); err == nil {
			abs = real
		}
		realRoots = append(realRoots, abs)
	}

	parent := filepath.Dir(resolved)
	parentReal, _ := filepath.EvalSymlinks(parent)
	existing, _ := filepath.EvalSymlinks(resolved)

	pathToCheck := existing
	if pathToCheck == "" && parentReal != "" {
		pathToCheck = filepath.Join(parentReal, filepath.Base(resolved))
	}
	if pathToCheck == "" {
		pathToCheck = resolved
	}

	if purpose == "write" && parentReal == "" {
		return "", newToolError(CodeLocalPathNotAllowed,
			fmt.Sprintf("Local path parent directory must exist and be within an allowed local path. Resolved to: %s. %s",
				resolved, describeAllowedRoots("local", realRoots)), false)
	}

	for _, root := range realRoots {
		if isPathWithinRoot(pathToCheck, root) {
			return resolved, nil
		}
	}
	return "", newToolError(CodeLocalPathNotAllowed,
		localPathDeniedMessage(localPath, pathToCheck, realRoots), false)
}

// localPathDeniedMessage distinguishes a path traversal attempt from a plain
// whitelist miss so the caller can tell an attack from a config issue.
func localPathDeniedMessage(raw, resolved string, roots []string) string {
	allowed := describeAllowedRoots("local", roots)
	if hasDotDotSegment(raw) {
		return fmt.Sprintf("Path traversal rejected. Local path resolved to: %s. %s", resolved, allowed)
	}
	return fmt.Sprintf("Local path is not within the allowed local paths for this connection. Resolved to: %s. %s",
		resolved, allowed)
}

// hasDotDotSegment reports whether any path component is exactly "..",
// accepting both / and \ separators on every platform (so foo..bar is not a
// false positive, and Windows-style paths are caught on Unix too).
func hasDotDotSegment(p string) bool {
	for _, part := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }) {
		if part == ".." {
			return true
		}
	}
	return false
}

func (m *Manager) validateRemotePath(remotePath, name string) (string, error) {
	if remotePath == "" {
		return "", newToolError(CodeRemotePathNotAllowed, "Remote path must be a non-empty string.", false)
	}
	if strings.ContainsRune(remotePath, 0) {
		return "", newToolError(CodeRemotePathNotAllowed, "Remote path must not contain null bytes.", false)
	}
	if !posixIsAbs(remotePath) {
		return "", newToolError(CodeRemotePathNotAllowed,
			fmt.Sprintf("Remote path must be an absolute POSIX path, got: %s", remotePath), false)
	}

	resolved := posixClean(remotePath)
	cfg, err := m.getConfig(name)
	if err != nil {
		return "", err
	}
	allowedRoots := cfg.AllowedRemotePaths
	if len(allowedRoots) == 0 {
		return resolved, nil
	}
	for _, root := range allowedRoots {
		if posixWithinRoot(resolved, root) {
			return resolved, nil
		}
	}
	return "", newToolError(CodeRemotePathNotAllowed,
		fmt.Sprintf("Remote path is not within the configured allowedRemotePaths. Resolved to: %s. %s",
			resolved, describeAllowedRoots("remote", allowedRoots)), false)
}

func describeAllowedRoots(kind string, roots []string) string {
	if len(roots) == 0 {
		return fmt.Sprintf("No allowed %s paths for this connection.", kind)
	}
	return fmt.Sprintf("Allowed %s paths for this connection: %s.", kind, strings.Join(roots, ", "))
}

func isPathWithinRoot(candidate, root string) bool {
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

// shellQuote quotes a string for POSIX shell single-quote semantics.
func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// applyCommandTemplate substitutes <command> and <quotedCommand>.
func applyCommandTemplate(template, command string) string {
	quoted := shellQuote(command)
	out := strings.ReplaceAll(template, "<quotedCommand>", quoted)
	out = strings.ReplaceAll(out, "'<command>'", quoted)
	out = strings.ReplaceAll(out, `"<command>"`, quoted)
	return strings.ReplaceAll(out, "<command>", command)
}

// randomID returns a cryptographically random id. Used for markers in shell
// output and for /tmp file suffixes, so the remote side must not be able to
// predict it.
func randomID(prefix string) string {
	var b [8]byte
	rand.Read(b[:]) // crypto/rand never returns an error (Go 1.24+)
	return fmt.Sprintf("%s_%x", prefix, b)
}
