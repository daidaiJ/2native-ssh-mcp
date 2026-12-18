package manager

import (
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strings"

	"2native-ssh-mcp/internal/config"
	"2native-ssh-mcp/internal/logger"
)

// ReloadSummary lists what a ReloadConfigs call changed. Names are sorted.
type ReloadSummary struct {
	Added       []string `json:"added,omitempty"`
	Changed     []string `json:"changed,omitempty"`
	Removed     []string `json:"removed,omitempty"`
	Reconnected []string `json:"reconnected,omitempty"`
}

// String renders the summary as a compact log line.
func (s ReloadSummary) String() string {
	part := func(label string, names []string) string {
		if len(names) == 0 {
			return ""
		}
		return label + "=" + strings.Join(names, ",")
	}
	var parts []string
	for _, p := range []string{
		part("added", s.Added),
		part("changed", s.Changed),
		part("removed", s.Removed),
		part("reconnected", s.Reconnected),
	} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		return "no connection changes"
	}
	return strings.Join(parts, " ")
}

// compiledConfigTables are the derived indices that must be validated for a
// whole connection table before any of it is published.
type compiledConfigTables struct {
	whitelist   map[string][]*regexp.Regexp
	blacklist   map[string][]*regexp.Regexp
	aliases     map[string]string
	defaultName string
}

func compileConfigTables(configs map[string]*config.SSHConfig) (*compiledConfigTables, error) {
	if err := config.ValidateVias(configs); err != nil {
		return nil, err
	}
	t := &compiledConfigTables{
		whitelist: map[string][]*regexp.Regexp{},
		blacklist: map[string][]*regexp.Regexp{},
		aliases:   map[string]string{},
	}
	names := make([]string, 0, len(configs))
	for name := range configs {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		cfg := configs[name]
		wl, err := compilePatterns(cfg.CommandWhitelist, name, "whitelist")
		if err != nil {
			return nil, err
		}
		bl, err := compilePatterns(cfg.CommandBlacklist, name, "blacklist")
		if err != nil {
			return nil, err
		}
		t.whitelist[name] = wl
		t.blacklist[name] = bl
	}
	// Only an explicitly configured connection named "default" is the
	// default. Silently falling back to the first connection makes agents
	// run commands against the wrong host without noticing.
	if _, ok := configs["default"]; ok {
		t.defaultName = "default"
	}
	for _, name := range names {
		for _, alias := range configs[name].Aliases {
			if alias == name {
				continue
			}
			if _, exists := configs[alias]; exists {
				return nil, fmt.Errorf("alias %q of connection %q conflicts with an existing connection name", alias, name)
			}
			if other, ok := t.aliases[alias]; ok {
				return nil, fmt.Errorf("alias %q is used by both %q and %q", alias, other, name)
			}
			t.aliases[alias] = name
		}
	}
	return t, nil
}

func newCommandLogFor(name string, cfg *config.SSHConfig, defaultLogDir string) (*CommandLog, error) {
	if cfg == nil || cfg.CommandLogSize == nil || *cfg.CommandLogSize <= 0 {
		return nil, nil
	}
	logDir := cfg.CommandLogDir
	if logDir == "" {
		logDir = defaultLogDir
	}
	if logDir == "" {
		return nil, nil
	}
	flushMs := config.DefaultCommandLogFlushMs
	if cfg.CommandLogFlushMs != nil {
		flushMs = *cfg.CommandLogFlushMs
	}
	log, err := NewCommandLog(logDir, name, *cfg.CommandLogSize, cfg.CommandLogOnlySuccess, flushMs)
	if err != nil {
		return nil, fmt.Errorf("failed to create command log for '%s': %w", name, err)
	}
	return log, nil
}

func commandLogSettingsEqual(a, b *config.SSHConfig) bool {
	if a == nil || b == nil {
		return false
	}
	size := func(c *config.SSHConfig) int {
		if c.CommandLogSize == nil {
			return 0
		}
		return *c.CommandLogSize
	}
	flush := func(c *config.SSHConfig) int {
		if c.CommandLogFlushMs == nil {
			return config.DefaultCommandLogFlushMs
		}
		return *c.CommandLogFlushMs
	}
	return size(a) == size(b) &&
		a.CommandLogDir == b.CommandLogDir &&
		a.CommandLogOnlySuccess == b.CommandLogOnlySuccess &&
		flush(a) == flush(b)
}

// transportProjection holds only the settings the live SSH transport and
// heartbeat were built from. Policy, formatting, timeout and annotation
// edits take effect on the next call without dropping the connection.
type transportProjection struct {
	Host                string
	Port                int
	Username            string
	Password            string
	PrivateKey          string
	Passphrase          string
	Agent               string
	TryKeyboard         bool
	Proxy               string
	SocksProxy          string
	Via                 string
	TransportMode       string
	HostKeyCheck        string
	KnownHostsFile      string
	KeepaliveIntervalMs int
	KeepaliveCountMax   int
	Algorithms          *config.Algorithms
	AutoProbe           *bool
	SftpDedicatedConn   *bool
}

func transportOf(cfg *config.SSHConfig) transportProjection {
	return transportProjection{
		Host:                cfg.Host,
		Port:                cfg.Port,
		Username:            cfg.Username,
		Password:            cfg.Password,
		PrivateKey:          cfg.PrivateKey,
		Passphrase:          cfg.Passphrase,
		Agent:               cfg.Agent,
		TryKeyboard:         cfg.TryKeyboard,
		Proxy:               cfg.Proxy,
		SocksProxy:          cfg.SocksProxy,
		Via:                 cfg.Via,
		TransportMode:       cfg.TransportMode,
		HostKeyCheck:        cfg.HostKeyCheck,
		KnownHostsFile:      cfg.KnownHostsFile,
		KeepaliveIntervalMs: cfg.KeepaliveIntervalMs,
		KeepaliveCountMax:   cfg.KeepaliveCountMax,
		Algorithms:          cfg.Algorithms,
		AutoProbe:           cfg.AutoProbe,
		SftpDedicatedConn:   cfg.SftpDedicatedConn,
	}
}

func requiresReconnect(oldCfg, newCfg *config.SSHConfig) bool {
	if oldCfg == nil || newCfg == nil {
		return true
	}
	return !reflect.DeepEqual(transportOf(oldCfg), transportOf(newCfg))
}

// reloadPlan is the validated outcome of comparing old and new tables, with
// all potentially failing work (command-log setup) already done.
type reloadPlan struct {
	summary     ReloadSummary
	toReconnect []string
	newLogs     map[string]*CommandLog
	retired     []*CommandLog
}

func snapshotConfigs(configs map[string]*config.SSHConfig) map[string]*config.SSHConfig {
	out := make(map[string]*config.SSHConfig, len(configs))
	for name, cfg := range configs {
		out[name] = cfg
	}
	return out
}

func snapshotLogs(logs map[string]*CommandLog) map[string]*CommandLog {
	out := make(map[string]*CommandLog, len(logs))
	for name, log := range logs {
		out[name] = log
	}
	return out
}

func sortedConfigKeys(configs map[string]*config.SSHConfig) []string {
	names := make([]string, 0, len(configs))
	for name := range configs {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func classifyReload(oldConfigs, configs map[string]*config.SSHConfig) (ReloadSummary, []string) {
	var summary ReloadSummary
	var toReconnect []string
	for _, name := range sortedConfigKeys(configs) {
		oldCfg, existed := oldConfigs[name]
		if !existed {
			summary.Added = append(summary.Added, name)
			continue
		}
		if reflect.DeepEqual(oldCfg, configs[name]) {
			continue
		}
		summary.Changed = append(summary.Changed, name)
		if requiresReconnect(oldCfg, configs[name]) {
			toReconnect = append(toReconnect, name)
			summary.Reconnected = append(summary.Reconnected, name)
		}
	}
	for _, name := range sortedConfigKeys(oldConfigs) {
		if _, ok := configs[name]; !ok {
			summary.Removed = append(summary.Removed, name)
		}
	}
	return summary, toReconnect
}

func prepareReloadLogs(oldConfigs map[string]*config.SSHConfig, oldLogs map[string]*CommandLog, configs map[string]*config.SSHConfig, defaultLogDir string) (map[string]*CommandLog, []*CommandLog, error) {
	newLogs := make(map[string]*CommandLog, len(configs))
	var created []*CommandLog
	rollback := func() {
		for _, log := range created {
			log.Retire()
		}
	}
	for _, name := range sortedConfigKeys(configs) {
		cfg := configs[name]
		oldCfg, hadOld := oldConfigs[name]
		oldLog := oldLogs[name]
		if hadOld && oldLog != nil && oldCfg.CommandLogDir == cfg.CommandLogDir && cfg.CommandLogSize != nil && *cfg.CommandLogSize > 0 {
			// Same file and live log: apply window/flush changes in
			// place so the hash chain is never reloaded from a file
			// that still has pending buffered records.
			if !commandLogSettingsEqual(oldCfg, cfg) {
				flushMs := config.DefaultCommandLogFlushMs
				if cfg.CommandLogFlushMs != nil {
					flushMs = *cfg.CommandLogFlushMs
				}
				oldLog.Reconfigure(*cfg.CommandLogSize, cfg.CommandLogOnlySuccess, flushMs)
			}
			newLogs[name] = oldLog
			continue
		}
		log, err := newCommandLogFor(name, cfg, defaultLogDir)
		if err != nil {
			rollback()
			return nil, nil, err
		}
		if log != nil {
			newLogs[name] = log
			created = append(created, log)
		}
	}
	return newLogs, created, nil
}

func makeReloadPlan(oldConfigs map[string]*config.SSHConfig, oldLogs map[string]*CommandLog, configs map[string]*config.SSHConfig, defaultLogDir string) (*reloadPlan, error) {
	summary, toReconnect := classifyReload(oldConfigs, configs)
	newLogs, _, err := prepareReloadLogs(oldConfigs, oldLogs, configs, defaultLogDir)
	if err != nil {
		return nil, err
	}
	reused := make(map[*CommandLog]bool, len(newLogs))
	for _, log := range newLogs {
		reused[log] = true
	}
	var retired []*CommandLog
	for _, log := range oldLogs {
		if log != nil && !reused[log] {
			retired = append(retired, log)
		}
	}
	return &reloadPlan{summary: summary, toReconnect: toReconnect, newLogs: newLogs, retired: retired}, nil
}

// ReloadConfigs validates a complete new connection table and publishes it
// atomically. Any validation or command-log setup error leaves the running
// configuration untouched. Connections whose transport settings changed are
// disconnected so the next use dials with the new config; removed
// connections lose their named sessions; unchanged connections stay up.
func (m *Manager) ReloadConfigs(configs map[string]*config.SSHConfig, globalResultFormat string) (ReloadSummary, error) {
	m.reloadMu.Lock()
	defer m.reloadMu.Unlock()

	if configs == nil {
		configs = map[string]*config.SSHConfig{}
	}
	tables, err := compileConfigTables(configs)
	if err != nil {
		return ReloadSummary{}, err
	}
	m.mu.Lock()
	oldConfigs := snapshotConfigs(m.configs)
	oldLogs := snapshotLogs(m.commandLogs)
	m.mu.Unlock()

	plan, err := makeReloadPlan(oldConfigs, oldLogs, configs, m.defaultLogDir)
	if err != nil {
		return ReloadSummary{}, err
	}

	m.mu.Lock()
	m.configs = configs
	m.whitelist = tables.whitelist
	m.blacklist = tables.blacklist
	m.aliases = tables.aliases
	m.defaultName = tables.defaultName
	m.commandLogs = plan.newLogs
	m.globalResultFormat = globalResultFormat
	m.configGen++
	for _, name := range append(append([]string{}, plan.summary.Changed...), plan.summary.Added...) {
		m.connGen[name]++
	}
	for _, name := range plan.summary.Removed {
		m.connGen[name]++
	}
	m.mu.Unlock()

	for _, log := range plan.retired {
		log.Retire()
	}
	for _, name := range plan.summary.Changed {
		m.cancelPendingDial(name)
	}
	for _, name := range plan.summary.Removed {
		m.cancelPendingDial(name)
	}
	for _, name := range plan.summary.Removed {
		m.disconnectKey(name)
		m.removeSessionsForConnection(name)
	}
	for _, name := range plan.toReconnect {
		m.disconnectKey(name)
	}
	if len(plan.summary.Changed) > 0 || len(plan.summary.Added) > 0 || len(plan.summary.Removed) > 0 {
		logger.Info("Configuration reloaded: %s", plan.summary.String())
	}
	return plan.summary, nil
}

// removeSessionsForConnection drops the logical named sessions of a
// connection that no longer exists. Physical shells were already closed by
// disconnectKey; background jobs cannot be stopped through a removed
// connection, so they are reported as left behind.
func (m *Manager) removeSessionsForConnection(connKey string) {
	m.mu.Lock()
	var names []string
	var background []string
	for name, ns := range m.sessions {
		if ns.connectionKey != connKey {
			continue
		}
		ns.idleGen++
		if ns.idleTimer != nil {
			ns.idleTimer.Stop()
			ns.idleTimer = nil
		}
		if ns.background {
			background = append(background, name)
		}
		names = append(names, name)
	}
	for _, name := range names {
		delete(m.sessions, name)
	}
	m.mu.Unlock()
	if len(background) > 0 {
		logger.Warn("Connection [%s] was removed from config; background sessions %s were dropped from tracking (remote jobs may still be running)",
			connKey, strings.Join(background, ", "))
	}
}
