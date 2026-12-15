package manager

import (
	"testing"
	"time"

	"2native-ssh-mcp/internal/config"
)

func testReloadConfig(host string, aliases ...string) *config.SSHConfig {
	return &config.SSHConfig{
		Name:                "x",
		Host:                host,
		Port:                22,
		Username:            "u",
		TransportMode:       config.DefaultTransportMode,
		Aliases:             aliases,
		CommandWhitelist:    nil,
		CommandBlacklist:    nil,
		CommandLogSize:      new(int),
		CommandLogDir:       "",
		KeepaliveIntervalMs: config.DefaultKeepaliveIntervalMs,
		KeepaliveCountMax:   config.DefaultKeepaliveCountMax,
	}
}

func TestReloadConfigsClassifiesAndKeepsUnchanged(t *testing.T) {
	a := testReloadConfig("h1")
	a.Description = "old"
	b := testReloadConfig("h2")
	m, err := New(map[string]*config.SSHConfig{"a": a, "b": b}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer m.DisconnectAll()

	// A is cosmetic-only (no reconnect), B changes host (reconnect),
	// B is removed instead below, C is added.
	newA := testReloadConfig("h1")
	newA.Description = "new"
	newC := testReloadConfig("h3")
	summary, err := m.ReloadConfigs(map[string]*config.SSHConfig{"a": newA, "c": newC}, config.ResultFormatJSON)
	if err != nil {
		t.Fatal(err)
	}
	if len(summary.Added) != 1 || summary.Added[0] != "c" {
		t.Fatalf("added = %v", summary.Added)
	}
	if len(summary.Removed) != 1 || summary.Removed[0] != "b" {
		t.Fatalf("removed = %v", summary.Removed)
	}
	if len(summary.Changed) != 1 || summary.Changed[0] != "a" {
		t.Fatalf("changed = %v", summary.Changed)
	}
	if len(summary.Reconnected) != 0 {
		t.Fatalf("cosmetic change must not reconnect: %v", summary.Reconnected)
	}
	if got := m.GlobalResultFormat(); got != config.ResultFormatJSON {
		t.Fatalf("global format = %q", got)
	}
	cfg, err := m.getConfig("c")
	if err != nil || cfg.Host != "h3" {
		t.Fatalf("new config not published: %v %v", cfg, err)
	}
	if _, err := m.getConfig("b"); err == nil {
		t.Fatal("removed config still resolvable")
	}
}

func TestReloadConfigsReconnectsAndDropsSessions(t *testing.T) {
	a := testReloadConfig("h1")
	b := testReloadConfig("h2")
	m, err := New(map[string]*config.SSHConfig{"a": a, "b": b}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer m.DisconnectAll()
	m.mu.Lock()
	m.sessions["sa"] = &namedSession{name: "sa", connectionKey: "a", lastUsed: time.Now()}
	m.sessions["sb"] = &namedSession{name: "sb", connectionKey: "b", lastUsed: time.Now()}
	m.connected["a"] = true
	m.connected["b"] = true
	m.mu.Unlock()

	newA := testReloadConfig("changed-host")
	// b removed
	summary, err := m.ReloadConfigs(map[string]*config.SSHConfig{"a": newA}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(summary.Reconnected) != 1 || summary.Reconnected[0] != "a" {
		t.Fatalf("reconnected = %v", summary.Reconnected)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.connected["a"] {
		t.Fatal("changed transport config must disconnect the live connection")
	}
	if m.sessions["sa"] == nil || !m.sessions["sa"].disconnected {
		t.Fatal("changed connection session should survive as disconnected for reattach")
	}
	if m.sessions["sb"] != nil {
		t.Fatal("removed connection session must be dropped")
	}
}

func TestReloadConfigsIsAtomicOnValidationError(t *testing.T) {
	a := testReloadConfig("h1")
	m, err := New(map[string]*config.SSHConfig{"a": a}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer m.DisconnectAll()

	bad := testReloadConfig("h2", "dup")
	bad.CommandWhitelist = []string{"["}
	if _, err := m.ReloadConfigs(map[string]*config.SSHConfig{"a": bad}, ""); err == nil {
		t.Fatal("invalid whitelist should fail reload")
	}
	cfg, err := m.getConfig("a")
	if err != nil || cfg.Host != "h1" {
		t.Fatalf("failed reload mutated live config: %v %v", cfg, err)
	}

	// Alias collision must also be rejected without publishing.
	b := testReloadConfig("hb", "a")
	if _, err := m.ReloadConfigs(map[string]*config.SSHConfig{"a": a, "b": b}, ""); err == nil {
		t.Fatal("alias colliding with connection name should fail reload")
	}
}

func TestRequiresReconnect(t *testing.T) {
	oldCfg := testReloadConfig("h1")
	policy := *oldCfg
	policy.Description = "note"
	policy.CommandWhitelist = []string{"^ls"}
	if requiresReconnect(oldCfg, &policy) {
		t.Fatal("policy/description edits should not require reconnect")
	}
	cred := *oldCfg
	cred.Password = "new"
	if !requiresReconnect(oldCfg, &cred) {
		t.Fatal("credential edit must require reconnect")
	}
}
