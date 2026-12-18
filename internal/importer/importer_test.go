package importer

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"2native-ssh-mcp/internal/sshconfig"
)

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func sampleSSHConfig(t *testing.T, dir string) string {
	t.Helper()
	keyPath := filepath.Join(dir, "id_web")
	writeFile(t, keyPath, "not-a-real-key\n", 0o600)
	cfg := `Host web1
    HostName 10.0.0.11
    User deploy
    Port 2222
    IdentityFile ` + keyPath + `
Host web2
    HostName 10.0.0.12
    User deploy
    ProxyCommand ssh -W %h:%p gate
Host db
    HostName 10.0.0.21
    User dba
    ProxyJump web1
Host *.example.com
    User wildcard
Match host bastion
    User wrong
`
	path := filepath.Join(dir, "ssh_config")
	writeFile(t, path, cfg, 0o600)
	return path
}

func TestPreviewDoesNotWriteAndShowsMappingAndWarnings(t *testing.T) {
	dir := t.TempDir()
	sshPath := sampleSSHConfig(t, dir)
	target := filepath.Join(dir, "mcp.json")
	var out bytes.Buffer
	err := Run(Options{
		SSHConfigFile: sshPath,
		ConfigFile:    target,
		Out:           &out,
	})
	if err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, want := range []string{
		"web1", "web2", "db", "host=10.0.0.11", "port=2222", "user=deploy",
		"via=web1", "jumpChain: web1", "skipped directive proxycommand",
		"Preview only: no files were written.",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("preview missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "*.example.com") || strings.Contains(text, "wildcard") {
		t.Fatalf("wildcard host must not be imported:\n%s", text)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("preview must not create the config file, stat err=%v", err)
	}
}

func TestWriteObjectMergePreservesGlobalUnknownAndConflicts(t *testing.T) {
	dir := t.TempDir()
	sshPath := filepath.Join(dir, "ssh_config")
	keyPath := filepath.Join(dir, "id_fresh")
	writeFile(t, keyPath, "key\n", 0o600)
	writeFile(t, sshPath, `Host web1
    HostName 10.0.0.99
    User newuser
    Port 2200
Host fresh
    HostName 10.0.0.50
    User ops
    IdentityFile `+keyPath+`
Host prod-alias
    HostName 10.0.0.60
    User ops
`, 0o600)
	target := filepath.Join(dir, "mcp.json")
	writeFile(t, target, `{
  "$global": {"commandTimeoutMs": 45000},
  "web1": {"host": "old.example", "port": 22, "username": "olduser", "notes": "keep me"},
  "prod": {"host": "prod.example", "port": 22, "username": "produser", "aliases": ["prod-alias"], "customField": "preserve"},
  "legacy": {"host": "legacy.example", "port": 22, "username": "legacyuser", "unknownNested": {"a": 1}}
}
`, 0o600)

	// skip: conflicting web1 and prod-alias are skipped, only fresh added.
	var out bytes.Buffer
	err := Run(Options{SSHConfigFile: sshPath, ConfigFile: target, Write: true, Conflict: ConflictSkip, Out: &out})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "skip: conflicts with existing connection") {
		t.Fatalf("preview must show skipped conflicts:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "Wrote 1 connection(s)") {
		t.Fatalf("expected only one new connection written:\n%s", out.String())
	}
	data := readJSON(t, target)
	obj := data.(map[string]any)
	if obj["$global"].(map[string]any)["commandTimeoutMs"].(float64) != 45000 {
		t.Fatalf("$global must be preserved: %+v", obj["$global"])
	}
	web1 := obj["web1"].(map[string]any)
	if web1["host"] != "old.example" || web1["notes"] != "keep me" {
		t.Fatalf("skip must leave existing connection untouched: %+v", web1)
	}
	if obj["legacy"].(map[string]any)["unknownNested"] == nil {
		t.Fatalf("unknown fields of untouched entries must be preserved: %+v", obj["legacy"])
	}
	fresh := obj["fresh"].(map[string]any)
	if fresh["host"] != "10.0.0.50" || fresh["username"] != "ops" || fresh["privateKey"] != keyPath {
		t.Fatalf("fresh mapping wrong: %+v", fresh)
	}
	if raw, ok := fresh["password"]; ok && raw != "" {
		t.Fatalf("password must never be imported: %+v", fresh)
	}
	if obj["prod"].(map[string]any)["customField"] != "preserve" {
		t.Fatalf("untouched custom fields lost: %+v", obj["prod"])
	}
	// Backup, permissions, chain verifiability of output config shape.
	backups, _ := filepath.Glob(target + ".bak.*")
	if len(backups) != 1 {
		t.Fatalf("expected one backup file, got %v", backups)
	}
	assertMode0600(t, target)
	assertMode0600(t, backups[0])
	var parsed map[string]any
	if err := json.Unmarshal(mustRead(t, target), &parsed); err != nil {
		t.Fatal(err)
	}
}

func TestWriteOverwriteByAliasAndRename(t *testing.T) {
	dir := t.TempDir()
	sshPath := filepath.Join(dir, "ssh_config")
	writeFile(t, sshPath, "Host web1\n    HostName 10.0.0.99\n    User newuser\nHost alias-one\n    HostName 10.0.0.50\n    User ops\n", 0o600)
	target := filepath.Join(dir, "mcp.json")
	writeFile(t, target, `{"web1": {"host": "old", "port": 22, "username": "olduser", "notes": "replaced"}, "prod": {"host": "p", "port": 22, "username": "pu", "aliases": ["alias-one"]}}`, 0o600)

	// overwrite: web1 replaced, alias-one overwrites prod (matched by alias).
	var out bytes.Buffer
	if err := Run(Options{SSHConfigFile: sshPath, ConfigFile: target, Write: true, Conflict: ConflictOverwrite, Out: &out}); err != nil {
		t.Fatal(err)
	}
	obj := readJSON(t, target).(map[string]any)
	if _, exists := obj["prod"]; exists {
		t.Fatalf("overwrite by alias must replace the matched existing connection: %+v", obj)
	}
	if obj["web1"].(map[string]any)["host"] != "10.0.0.99" {
		t.Fatalf("web1 not overwritten: %+v", obj["web1"])
	}
	alias := obj["alias-one"].(map[string]any)
	if alias["host"] != "10.0.0.50" || alias["username"] != "ops" {
		t.Fatalf("alias-one must be written under its imported name: %+v", alias)
	}

	// rename: conflicting alias gets alias-one-2 while existing prod stays.
	target2 := filepath.Join(dir, "mcp2.json")
	writeFile(t, target2, `{"prod": {"host": "p", "port": 22, "username": "pu", "aliases": ["alias-one"]}}`, 0o600)
	out.Reset()
	if err := Run(Options{SSHConfigFile: sshPath, ConfigFile: target2, Write: true, Conflict: ConflictRename, Hosts: []string{"alias-one"}, Out: &out}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"alias-one-2"`) {
		t.Fatalf("rename preview must list the new name:\n%s", out.String())
	}
	obj2 := readJSON(t, target2).(map[string]any)
	if obj2["alias-one-2"] == nil {
		t.Fatalf("renamed connection missing: %+v", obj2)
	}
	if obj2["prod"].(map[string]any)["host"] != "p" {
		t.Fatalf("rename must preserve existing connection: %+v", obj2["prod"])
	}
}

func TestWriteArrayConfigMerge(t *testing.T) {
	dir := t.TempDir()
	sshPath := filepath.Join(dir, "ssh_config")
	writeFile(t, sshPath, "Host web1\n    HostName 10.0.0.99\n    User newuser\nHost fresh\n    HostName 10.0.0.50\n    User ops\n", 0o600)
	target := filepath.Join(dir, "mcp.json")
	writeFile(t, target, `[{"name": "web1", "host": "old", "port": 22, "username": "olduser", "keepField": true}, {"name": "other", "host": "o", "port": 22, "username": "ou"}]`, 0o600)
	var out bytes.Buffer
	if err := Run(Options{SSHConfigFile: sshPath, ConfigFile: target, Write: true, Conflict: ConflictOverwrite, Out: &out}); err != nil {
		t.Fatal(err)
	}
	var arr []map[string]any
	if err := json.Unmarshal(mustRead(t, target), &arr); err != nil {
		t.Fatal(err)
	}
	if len(arr) != 3 {
		t.Fatalf("expected 3 connections in array, got %d: %+v", len(arr), arr)
	}
	byName := map[string]map[string]any{}
	for _, item := range arr {
		byName[item["name"].(string)] = item
	}
	if byName["web1"]["host"] != "10.0.0.99" || byName["fresh"]["host"] != "10.0.0.50" {
		t.Fatalf("array merge wrong: %+v", byName)
	}
	if byName["other"]["host"] != "o" {
		t.Fatalf("untouched array item lost: %+v", byName["other"])
	}
}

func TestWriteMultiHopProxyJumpChainAndUnresolvedSkip(t *testing.T) {
	dir := t.TempDir()
	sshPath := filepath.Join(dir, "ssh_config")
	writeFile(t, sshPath, `Host jump1
    HostName 10.0.0.1
    User ops
Host jump2
    HostName 10.0.0.2
    User ops
Host target
    HostName 10.0.0.9
    User ops
    ProxyJump jump1,jump2
Host orphan
    HostName 10.0.0.77
    User ops
    ProxyJump nowhere
`, 0o600)
	target := filepath.Join(dir, "mcp.json")
	var out bytes.Buffer
	if err := Run(Options{SSHConfigFile: sshPath, ConfigFile: target, Write: true, Out: &out}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "does not resolve") {
		t.Fatalf("unresolved ProxyJump hop must be reported:\n%s", out.String())
	}
	obj := readJSON(t, target).(map[string]any)
	if _, exists := obj["orphan"]; exists {
		t.Fatalf("unresolved host must be skipped: %+v", obj)
	}
	if obj["jump1"].(map[string]any)["via"] != nil {
		t.Fatalf("first hop must have no via: %+v", obj["jump1"])
	}
	if obj["jump2"].(map[string]any)["via"] != "jump1" {
		t.Fatalf("intermediate hop must chain via jump1: %+v", obj["jump2"])
	}
	if obj["target"].(map[string]any)["via"] != "jump2" {
		t.Fatalf("target must point at last hop: %+v", obj["target"])
	}
}

func TestInvalidTargetConfigRefusesWithSnippet(t *testing.T) {
	dir := t.TempDir()
	sshPath := sampleSSHConfig(t, dir)
	target := filepath.Join(dir, "bad.json")
	writeFile(t, target, `{not valid json`, 0o600)
	var out bytes.Buffer
	err := Run(Options{SSHConfigFile: sshPath, ConfigFile: target, Write: true, Out: &out})
	if err == nil {
		t.Fatal("invalid target config must be refused")
	}
	if !strings.Contains(err.Error(), "not valid JSON") || !strings.Contains(err.Error(), `"web1"`) || !strings.Contains(err.Error(), `"host": "10.0.0.11"`) {
		t.Fatalf("error must explain refusal and carry a pasteable snippet, got: %v", err)
	}
}

func TestIdentityFileMappingSelectsFirstReadableAndWarns(t *testing.T) {
	dir := t.TempDir()
	key2 := filepath.Join(dir, "id_second")
	writeFile(t, key2, "key\n", 0o600)
	sshPath := filepath.Join(dir, "ssh_config")
	writeFile(t, sshPath, `Host app
    HostName 10.0.0.5
    User ops
    IdentityFile `+filepath.Join(dir, "missing_key")+`
    IdentityFile `+key2+`
    IdentitiesOnly yes
`, 0o600)
	plans, err := buildPlansFrom(t, sshPath, "", ConflictSkip)
	if err != nil {
		t.Fatal(err)
	}
	if len(plans) != 1 {
		t.Fatalf("expected one plan, got %d", len(plans))
	}
	p := plans[0]
	if p.PrivateKey != key2 {
		t.Fatalf("must pick the first readable IdentityFile %q, got %q", key2, p.PrivateKey)
	}
	joined := strings.Join(p.Notes, "\n")
	if !strings.Contains(joined, "IdentityFile #1 not imported") || !strings.Contains(joined, "IdentitiesOnly=yes") {
		t.Fatalf("notes missing identity warnings: %s", joined)
	}
}

func buildPlansFrom(t *testing.T, sshPath, configFile, conflict string) ([]*Plan, error) {
	t.Helper()
	entries, err := sshconfig.ListHosts(sshPath)
	if err != nil {
		return nil, err
	}
	existing := loadExisting(configFile)
	return buildPlans(entries, existing, conflict)
}

func readJSON(t *testing.T, path string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(mustRead(t, path), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func assertMode0600(t *testing.T, path string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("%s mode = %o, want 0600", path, perm)
	}
}
