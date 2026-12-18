package config

import (
	"os"
	"path/filepath"
	"testing"
)

// newConfigDir returns a temp dir with restrictive permissions. Go 1.24+
// t.TempDir() creates 0755 subdirectories, which fails the config file
// permission check (Unix 0700) on Linux CI.
func newConfigDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestParseArgsSingleHost(t *testing.T) {
	opts, err := ParseArgs([]string{
		"--host", "192.168.1.1", "--port", "2222",
		"--username", "root", "--password", "secret",
	})
	if err != nil {
		t.Fatalf("ParseArgs failed: %v", err)
	}
	conf, ok := opts.Configs["default"]
	if !ok {
		t.Fatal("expected 'default' connection")
	}
	if conf.Host != "192.168.1.1" || conf.Port != 2222 || conf.Username != "root" || conf.Password != "secret" {
		t.Fatalf("unexpected config: %+v", conf)
	}
	if conf.TransportMode != "exec" {
		t.Fatalf("expected default transport mode exec, got %s", conf.TransportMode)
	}
	if conf.CommandTimeoutMs != DefaultCommandTimeoutMs {
		t.Fatalf("expected default command timeout %d, got %d", DefaultCommandTimeoutMs, conf.CommandTimeoutMs)
	}
}

func TestParseArgsPositionals(t *testing.T) {
	opts, err := ParseArgs([]string{"1.2.3.4", "22", "alice", "pwd"})
	if err != nil {
		t.Fatalf("ParseArgs failed: %v", err)
	}
	conf := opts.Configs["default"]
	if conf.Host != "1.2.3.4" || conf.Username != "alice" || conf.Password != "pwd" {
		t.Fatalf("unexpected config: %+v", conf)
	}
}

func TestParseArgsConfigFile(t *testing.T) {
	dir := newConfigDir(t)
	path := filepath.Join(dir, "config.json")
	content := `{
		"dev": {"host": "10.0.0.1", "port": 22, "username": "root", "password": "x",
		         "commandLogSize": 20, "commandLogOnlySuccess": true, "sftpConcurrency": 8},
		"prod": {"host": "10.0.0.2", "port": "2222", "user": "deploy", "privateKey": "~/keys/id_rsa",
		         "hostKeyCheck": "strict", "knownHostsFile": "~/kh/known_hosts"}
	}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	opts, err := ParseArgs([]string{"--config-file", path})
	if err != nil {
		t.Fatalf("ParseArgs failed: %v", err)
	}
	if len(opts.Configs) != 2 {
		t.Fatalf("expected 2 configs, got %d", len(opts.Configs))
	}
	dev := opts.Configs["dev"]
	if *dev.CommandLogSize != 20 || !dev.CommandLogOnlySuccess || dev.SftpConcurrency != 8 {
		t.Fatalf("unexpected dev config: %+v", dev)
	}
	prod := opts.Configs["prod"]
	if prod.Port != 2222 || prod.Username != "deploy" {
		t.Fatalf("unexpected prod config: %+v", prod)
	}
	if prod.PrivateKey == "~/keys/id_rsa" {
		t.Fatal("privateKey should be home-expanded")
	}
	if prod.HostKeyCheck != "strict" || prod.KnownHostsFile == "~/kh/known_hosts" {
		t.Fatalf("host key config fields not mapped: check=%q knownHostsFile=%q", prod.HostKeyCheck, prod.KnownHostsFile)
	}
}

func TestParseArgsSSHParamJSON(t *testing.T) {
	opts, err := ParseArgs([]string{
		"--ssh", `{"name":"dev","host":"10.0.0.1","port":22,"username":"root","password":"x"}`,
		"--ssh", `{"name":"prod","host":"10.0.0.2","port":22,"username":"deploy","password":"y"}`,
	})
	if err != nil {
		t.Fatalf("ParseArgs failed: %v", err)
	}
	if len(opts.Configs) != 2 {
		t.Fatalf("expected 2 configs, got %d", len(opts.Configs))
	}
}

func TestParseArgsSSHParamLegacy(t *testing.T) {
	opts, err := ParseArgs([]string{
		"--ssh", "name=dev,host=10.0.0.1,port=22,user=root,password=x",
	})
	if err != nil {
		t.Fatalf("ParseArgs failed: %v", err)
	}
	conf := opts.Configs["dev"]
	if conf.Host != "10.0.0.1" || conf.Username != "root" {
		t.Fatalf("unexpected config: %+v", conf)
	}
}

func TestParseArgsCommandLogDefaults(t *testing.T) {
	opts, err := ParseArgs([]string{
		"--host", "1.2.3.4", "--username", "root", "--password", "x",
		"--command-log-size", "50", "--command-log-dir", "logs", "--command-log-only-success",
	})
	if err != nil {
		t.Fatalf("ParseArgs failed: %v", err)
	}
	conf := opts.Configs["default"]
	if *conf.CommandLogSize != 50 || conf.CommandLogDir != "logs" || !conf.CommandLogOnlySuccess {
		t.Fatalf("unexpected command log config: %+v", conf)
	}
}

func TestParseArgsInvalidTransportMode(t *testing.T) {
	_, err := ParseArgs([]string{
		"--host", "1.2.3.4", "--username", "root", "--password", "x",
		"--transport-mode", "bogus",
	})
	if err == nil {
		t.Fatal("expected error for invalid transport mode")
	}
}

func TestParseArgsMissingAuth(t *testing.T) {
	_, err := ParseArgs([]string{"--host", "1.2.3.4", "--username", "root"})
	if err == nil {
		t.Fatal("expected error for missing auth method")
	}
}

func TestParseArgsEnvVarReferences(t *testing.T) {
	t.Setenv("SSH_MCP_TEST_PASSWORD", "s3cret")
	t.Setenv("SSH_MCP_TEST_HOST", "10.9.9.9")
	dir := newConfigDir(t)
	path := filepath.Join(dir, "config.json")
	content := `{
		"dev": {"host": "${SSH_MCP_TEST_HOST}", "port": 22, "username": "root",
		        "password": "${SSH_MCP_TEST_PASSWORD}"}
	}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	opts, err := ParseArgs([]string{"--config-file", path})
	if err != nil {
		t.Fatalf("ParseArgs failed: %v", err)
	}
	conf := opts.Configs["dev"]
	if conf.Host != "10.9.9.9" || conf.Password != "s3cret" {
		t.Fatalf("env vars not expanded: %+v", conf)
	}
}

func TestParseArgsNoConfig(t *testing.T) {
	_, err := ParseArgs(nil)
	if err != nil {
		t.Fatalf("empty args should not error, got: %v", err)
	}
}

func TestLoadConfigFileGlobal(t *testing.T) {
	dir := newConfigDir(t)
	path := filepath.Join(dir, "config.json")
	content := `{
		"$global": {"allowInsecureConfigPerms": true},
		"dev": {"host": "10.0.0.1", "port": 22, "username": "root", "password": "x"}
	}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	configs, global, err := loadConfigFile(path)
	if err != nil {
		t.Fatalf("loadConfigFile failed: %v", err)
	}
	if !global.AllowInsecureConfigPerms {
		t.Fatal("expected $global.allowInsecureConfigPerms to be true")
	}
	if len(configs) != 1 || configs["dev"] == nil {
		t.Fatalf("expected only 'dev' connection, got %d configs", len(configs))
	}
}

func TestLoadConfigFileGlobalDefaults(t *testing.T) {
	dir := newConfigDir(t)
	path := filepath.Join(dir, "config.json")
	content := `{
		"$global": {},
		"dev": {"host": "10.0.0.1", "port": 22, "username": "root", "password": "x"}
	}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	_, global, err := loadConfigFile(path)
	if err != nil {
		t.Fatalf("loadConfigFile failed: %v", err)
	}
	if global.AllowInsecureConfigPerms {
		t.Fatal("expected $global.allowInsecureConfigPerms to default to false")
	}
}

func TestLoadConfigFileGlobalInvalidType(t *testing.T) {
	dir := newConfigDir(t)
	path := filepath.Join(dir, "config.json")
	content := `{
		"$global": ["not", "an", "object"],
		"dev": {"host": "10.0.0.1", "port": 22, "username": "root", "password": "x"}
	}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, _, err := loadConfigFile(path); err == nil {
		t.Fatal("expected error for non-object $global")
	}
}

func TestParseArgsGlobalConfig(t *testing.T) {
	dir := newConfigDir(t)
	path := filepath.Join(dir, "config.json")
	content := `{
		"$global": {"allowInsecureConfigPerms": true},
		"dev": {"host": "10.0.0.1", "port": 22, "username": "root", "password": "x"}
	}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	opts, err := ParseArgs([]string{"--config-file", path})
	if err != nil {
		t.Fatalf("ParseArgs failed: %v", err)
	}
	if len(opts.Configs) != 1 {
		t.Fatalf("expected 1 config, got %d", len(opts.Configs))
	}
	dev := opts.Configs["dev"]
	if dev.Host != "10.0.0.1" || dev.Username != "root" {
		t.Fatalf("unexpected config: %+v", dev)
	}
}

func TestNormalizeRejectsBothProxies(t *testing.T) {
	conf := &SSHConfig{Host: "h", Username: "u", Proxy: "socks5://1.2.3.4:1080", SocksProxy: "socks5://1.2.3.4:1080"}
	if err := conf.Normalize(); err == nil {
		t.Fatal("expected error for both proxy and socksProxy")
	}
}

func TestNormalizeSftpDefaults(t *testing.T) {
	conf := &SSHConfig{Host: "h", Username: "u"}
	if err := conf.Normalize(); err != nil {
		t.Fatal(err)
	}
	if conf.SftpConcurrency != DefaultSftpConcurrency || conf.SftpChunkSize != DefaultSftpChunkSize {
		t.Fatalf("unexpected sftp defaults: %+v", conf)
	}
}

func TestNormalizeLocalPathMode(t *testing.T) {
	conf := &SSHConfig{Host: "h", Username: "u"}
	if err := conf.Normalize(); err != nil {
		t.Fatal(err)
	}
	if conf.LocalPathMode != LocalPathModeCwd {
		t.Fatalf("default localPathMode must be %q, got: %q", LocalPathModeCwd, conf.LocalPathMode)
	}

	for _, mode := range []string{LocalPathModeCwd, LocalPathModeList, LocalPathModeAny} {
		conf := &SSHConfig{Host: "h", Username: "u", LocalPathMode: mode}
		if err := conf.Normalize(); err != nil {
			t.Fatalf("localPathMode %q must be accepted, got: %v", mode, err)
		}
	}

	conf = &SSHConfig{Host: "h", Username: "u", LocalPathMode: "bogus"}
	if err := conf.Normalize(); err == nil {
		t.Fatal("invalid localPathMode must be rejected")
	}
}

func TestParseArgsLocalPathModeFlag(t *testing.T) {
	opts, err := ParseArgs([]string{
		"--host", "192.0.2.1", "--username", "u", "--password", "x",
		"--local-path-mode", "any",
	})
	if err != nil {
		t.Fatalf("ParseArgs failed: %v", err)
	}
	conf := opts.Configs["default"]
	if conf == nil {
		t.Fatal("expected a default connection")
	}
	if conf.LocalPathMode != "any" {
		t.Fatalf("unexpected localPathMode: %q", conf.LocalPathMode)
	}
}

func TestParseArgsMetadata(t *testing.T) {
	dir := newConfigDir(t)
	path := filepath.Join(dir, "config.json")
	content := `{
		"centos": {
			"host": "192.0.2.1", "port": 22, "username": "testuser", "password": "x",
			"description": "CentOS 测试机",
			"business": "MCP 联调",
			"aliases": ["CentOS", "dev1"],
			"notes": "测试环境，勿做破坏性操作"
		}
	}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	opts, err := ParseArgs([]string{"--config-file", path})
	if err != nil {
		t.Fatalf("ParseArgs failed: %v", err)
	}
	conf := opts.Configs["centos"]
	if conf.Description != "CentOS 测试机" || conf.Business != "MCP 联调" || conf.Notes == "" {
		t.Fatalf("metadata not parsed: %+v", conf)
	}
	if len(conf.Aliases) != 2 || conf.Aliases[0] != "CentOS" {
		t.Fatalf("aliases not parsed: %+v", conf.Aliases)
	}
}

func TestExpandEnvVarsOnlyBraced(t *testing.T) {
	os.Setenv("SSH_MCP_PASSWORD", "s3cret")
	os.Setenv("HOME", "/home/testuser")
	defer os.Unsetenv("SSH_MCP_PASSWORD")
	defer os.Unsetenv("HOME")

	cases := []struct {
		in   string
		want string
	}{
		{"abc$HOME", "abc$HOME"},              // unbraced stays literal
		{"${SSH_MCP_PASSWORD}", "s3cret"},     // braced expands
		{"${UNSET_VAR_XYZ}", ""},              // unset braced -> empty
		{"$HOME/keys", "$HOME/keys"},          // unbraced path stays literal
		{"$$", "$$"},                          // double dollar stays literal
		{"a${SSH_MCP_PASSWORD}b", "as3cretb"}, // inline expansion
		{"${HOME}/x", "/home/testuser/x"},     // braced path expands
	}
	for _, tc := range cases {
		if got := expandEnvVars(tc.in); got != tc.want {
			t.Errorf("expandEnvVars(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestNormalizeOutputSpillDefaults(t *testing.T) {
	conf := &SSHConfig{Host: "h", Username: "u"}
	if err := conf.Normalize(); err != nil {
		t.Fatal(err)
	}
	if conf.OutputSpillThreshold != DefaultOutputSpillThreshold {
		t.Fatalf("default outputSpillThreshold must be %d, got: %d", DefaultOutputSpillThreshold, conf.OutputSpillThreshold)
	}
	if conf.OutputSpillDir != DefaultOutputSpillDir {
		t.Fatalf("default outputSpillDir must be %q, got: %q", DefaultOutputSpillDir, conf.OutputSpillDir)
	}
}

func TestNormalizeOutputSpillDisableAndCustom(t *testing.T) {
	conf := &SSHConfig{Host: "h", Username: "u", OutputSpillThreshold: -1}
	if err := conf.Normalize(); err != nil {
		t.Fatal(err)
	}
	if conf.OutputSpillThreshold != -1 {
		t.Fatalf("-1 must disable spilling, got: %d", conf.OutputSpillThreshold)
	}

	conf = &SSHConfig{Host: "h", Username: "u", OutputSpillThreshold: -7}
	if err := conf.Normalize(); err != nil {
		t.Fatal(err)
	}
	if conf.OutputSpillThreshold != -1 {
		t.Fatalf("any negative value must normalize to -1, got: %d", conf.OutputSpillThreshold)
	}

	conf = &SSHConfig{Host: "h", Username: "u", OutputSpillThreshold: 4096, OutputSpillDir: "~/spill"}
	if err := conf.Normalize(); err != nil {
		t.Fatal(err)
	}
	if conf.OutputSpillThreshold != 4096 {
		t.Fatalf("custom threshold must be kept, got: %d", conf.OutputSpillThreshold)
	}
	if !filepath.IsAbs(conf.OutputSpillDir) {
		t.Fatalf("~ in outputSpillDir must be expanded to an absolute path, got: %q", conf.OutputSpillDir)
	}

	t.Run("emptyHomeStillAbsolute", func(t *testing.T) {
		t.Setenv("HOME", "")
		t.Setenv("USERPROFILE", "")
		conf := &SSHConfig{Host: "h", Username: "u", OutputSpillThreshold: 4096, OutputSpillDir: "~/spill"}
		if err := conf.Normalize(); err != nil {
			t.Fatal(err)
		}
		if !filepath.IsAbs(conf.OutputSpillDir) {
			t.Fatalf("~/spill must normalize to an absolute path even without HOME, got: %q", conf.OutputSpillDir)
		}
	})
}

func TestRedactSecretsDefaultOff(t *testing.T) {
	conf := &SSHConfig{Host: "h", Username: "u"}
	if conf.GetRedactSecrets() {
		t.Fatal("redactSecrets must default to false (opt-in for its scanning cost)")
	}
	yes := true
	conf.RedactSecrets = &yes
	if !conf.GetRedactSecrets() {
		t.Fatal("explicit redactSecrets=true must be kept")
	}
}

func TestCommandLogSizeDefaultOn(t *testing.T) {
	conf := &SSHConfig{Host: "h", Username: "u"}
	if err := conf.Normalize(); err != nil {
		t.Fatal(err)
	}
	if conf.CommandLogSize == nil || *conf.CommandLogSize != DefaultCommandLogSize {
		t.Fatalf("unset commandLogSize must default to %d, got: %v", DefaultCommandLogSize, conf.CommandLogSize)
	}
}

func TestCommandLogSizeExplicitZeroDisables(t *testing.T) {
	zero := 0
	conf := &SSHConfig{Host: "h", Username: "u", CommandLogSize: &zero}
	if err := conf.Normalize(); err != nil {
		t.Fatal(err)
	}
	if conf.CommandLogSize == nil || *conf.CommandLogSize != 0 {
		t.Fatalf("explicit commandLogSize=0 must stay 0 (disabled), got: %v", conf.CommandLogSize)
	}
}

func TestCommandLogSizeNegativeRejected(t *testing.T) {
	neg := -1
	conf := &SSHConfig{Host: "h", Username: "u", CommandLogSize: &neg}
	if err := conf.Normalize(); err == nil {
		t.Fatal("negative commandLogSize must be rejected")
	}
}

func TestParseArgsPTYFlagReachesSingleHostConfig(t *testing.T) {
	// An explicit empty ssh config keeps the test off ~/.ssh/config, which
	// the empty-configFilePath default resolves through $HOME.
	sshConfig := filepath.Join(newConfigDir(t), "ssh_config")
	if err := os.WriteFile(sshConfig, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	opts, err := ParseArgs([]string{"--ssh-config-file", sshConfig, "--host", "192.168.1.1", "--username", "root", "--password", "secret", "--pty=false"})
	if err != nil {
		t.Fatalf("ParseArgs failed: %v", err)
	}
	conf := opts.Configs["default"]
	if conf.Pty == nil || *conf.Pty {
		t.Fatalf("expected --pty=false to reach the connection, got %v", conf.Pty)
	}

	opts, err = ParseArgs([]string{"--ssh-config-file", sshConfig, "--host", "192.168.1.1", "--username", "root", "--password", "secret"})
	if err != nil {
		t.Fatalf("ParseArgs failed: %v", err)
	}
	if conf := opts.Configs["default"]; conf.Pty != nil {
		t.Fatalf("expected an unset --pty to leave the connection default alone, got %v", *conf.Pty)
	}
}
