package sshconfig

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParserQuotesEscapesKeyValueAndComments(t *testing.T) {
	path := writeConfig(t, `
Host web
    HostName="10.0.0.1" # comment after quoted value
    User=deploy
    Port = 2200
    IdentityFile "~/keys/my key"
    ProxyCommand ssh "gateway #1"
`)
	entry, err := Lookup("web", path)
	if err != nil {
		t.Fatal(err)
	}
	if entry == nil {
		t.Fatal("expected entry")
	}
	if entry.HostName != "10.0.0.1" || entry.User != "deploy" || entry.Port != 2200 {
		t.Fatalf("unexpected entry: %+v", entry)
	}
	home, _ := os.UserHomeDir()
	wantIdentity := filepath.Join(home, "keys", "my key")
	if entry.IdentityFile != wantIdentity {
		t.Fatalf("IdentityFile = %q, want %q", entry.IdentityFile, wantIdentity)
	}
	if len(entry.Unsupported) != 1 || entry.Unsupported[0].Key != "proxycommand" || entry.Unsupported[0].Value != `ssh gateway #1` {
		t.Fatalf("expected proxycommand captured with quoted # preserved, got %+v", entry.Unsupported)
	}
}

func TestParserSkipsMatchBlocks(t *testing.T) {
	path := writeConfig(t, `
Host free
    User freeuser
Match host bastion exec "true"
    User wronguser
Host other
    User otheruser
`)
	free, err := Lookup("free", path)
	if err != nil {
		t.Fatal(err)
	}
	if free == nil || free.User != "freeuser" {
		t.Fatalf("Match block must not leak into previous Host: %+v", free)
	}
	other, err := Lookup("other", path)
	if err != nil {
		t.Fatal(err)
	}
	if other == nil || other.User != "otheruser" {
		t.Fatalf("Host after Match must open a fresh block: %+v", other)
	}
}

func TestParserIncludesInPlaceAndDepthLimit(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "extra.conf"), []byte("IdentityFile ~/.ssh/id_extra\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mainPath := filepath.Join(dir, "config")
	main := "Host web\n    User mainuser\nInclude extra.conf\n    Port 2222\nHost other\n    User otheruser\n"
	if err := os.WriteFile(mainPath, []byte(main), 0o644); err != nil {
		t.Fatal(err)
	}
	entry, err := Lookup("web", mainPath)
	if err != nil {
		t.Fatal(err)
	}
	if entry == nil || entry.User != "mainuser" || entry.Port != 2222 || !strings.HasSuffix(entry.IdentityFile, "id_extra") {
		t.Fatalf("Include must expand in place inside the Host block: %+v", entry)
	}

	// Chain 17 includes to exceed the depth ceiling of 16.
	deep := t.TempDir()
	for i := 0; i <= 17; i++ {
		name := filepath.Join(deep, fmt.Sprintf("c%d.conf", i))
		content := "User u\n"
		if i < 17 {
			content = fmt.Sprintf("Include c%d.conf\n", i+1)
		}
		if err := os.WriteFile(name, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := parseConfigFile(filepath.Join(deep, "c0.conf")); err == nil || !strings.Contains(err.Error(), "depth exceeds") {
		t.Fatalf("expected include depth error, got %v", err)
	}

	// Direct include cycle must be reported with a path.
	cyc := t.TempDir()
	_ = os.WriteFile(filepath.Join(cyc, "a.conf"), []byte("Include b.conf\n"), 0o644)
	_ = os.WriteFile(filepath.Join(cyc, "b.conf"), []byte("Include a.conf\n"), 0o644)
	if _, err := parseConfigFile(filepath.Join(cyc, "a.conf")); err == nil || !strings.Contains(err.Error(), "Include cycle") {
		t.Fatalf("expected include cycle error, got %v", err)
	}
}

func TestParserMultipleIdentityFilesTokensAndIdentitiesOnly(t *testing.T) {
	path := writeConfig(t, `
Host app
    HostName app.internal
    User deploy
    IdentityFile "/keys/%r/%h-%n-%d-%u-%%"
    IdentityFile "~/.ssh/id_second"
    IdentitiesOnly yes
Host app2
    HostName app2.internal
`)
	hosts, err := ListHosts(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(hosts) != 2 || hosts[0].Alias != "app" || hosts[1].Alias != "app2" {
		t.Fatalf("unexpected hosts: %+v", hosts)
	}
	entry := hosts[0].Entry
	if len(entry.IdentityFiles) != 2 || !entry.IdentitiesOnly {
		t.Fatalf("expected two identity files and IdentitiesOnly, got %+v", entry)
	}
	first := entry.IdentityFiles[0]
	for _, want := range []string{"/keys/deploy/app.internal-app-", "-%"} {
		if !strings.Contains(first, want) {
			t.Fatalf("token expansion missing %q in %q", want, first)
		}
	}
	home, _ := os.UserHomeDir()
	if entry.IdentityFiles[1] != filepath.Join(home, ".ssh", "id_second") {
		t.Fatalf("second IdentityFile = %q", entry.IdentityFiles[1])
	}
	if entry.IdentityFile != first {
		t.Fatal("legacy IdentityFile should be the first expanded entry")
	}
}

func TestParserProxyJumpChain(t *testing.T) {
	path := writeConfig(t, `
Host target
    HostName 10.1.1.9
    User ops
    ProxyJump "deploy@bastion1:2222, [2001:db8::1]:2200 bastion2"
`)
	hosts, err := ListHosts(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(hosts) != 1 {
		t.Fatalf("expected one host, got %+v", hosts)
	}
	entry := hosts[0].Entry
	if entry.ProxyJump == "" || len(entry.Hops) != 3 {
		t.Fatalf("expected three parsed hops, got raw=%q hops=%+v", entry.ProxyJump, entry.Hops)
	}
	if h := entry.Hops[0]; h.Alias != "bastion1" || h.User != "deploy" || h.Port != 2222 {
		t.Fatalf("unexpected hop 0: %+v", h)
	}
	if h := entry.Hops[1]; h.Alias != "2001:db8::1" || h.Port != 2200 {
		t.Fatalf("unexpected hop 1: %+v", h)
	}
	if h := entry.Hops[2]; h.Alias != "bastion2" {
		t.Fatalf("unexpected hop 2: %+v", h)
	}
	// Legacy Lookup keeps rejecting multi-hop values with guidance.
	if _, err := Lookup("target", path); err == nil || !strings.Contains(err.Error(), "multi-hop") {
		t.Fatalf("Lookup must still reject multi-hop ProxyJump, got %v", err)
	}
}

func TestParserUnsupportedDirectivesCarryLocation(t *testing.T) {
	path := writeConfig(t, `Host legacy
    HostName 10.0.0.9
    User old
    ProxyCommand ssh -W %h:%p gate
    HostKeyAlias legacy-key
`)
	entry, err := Lookup("legacy", path)
	if err != nil {
		t.Fatal(err)
	}
	if entry == nil || len(entry.Unsupported) != 2 {
		t.Fatalf("expected two unsupported directives, got %+v", entry)
	}
	u := entry.Unsupported[0]
	if u.Key != "proxycommand" || u.File != path || u.Line != 4 || u.Reason == "" {
		t.Fatalf("unsupported directive must carry key/value/file/line/reason, got %+v", u)
	}
}

func TestParserErrorsCarryPathAndLine(t *testing.T) {
	path := writeConfig(t, "Host ok\n    HostName 10.0.0.1\n    Port not-a-number\n")
	if _, err := Lookup("ok", path); err == nil || !strings.Contains(err.Error(), path+":3:") {
		t.Fatalf("expected path:line error for bad Port, got %v", err)
	}
	quotePath := writeConfig(t, "Host ok\n    User \"unterminated\n")
	if _, err := Lookup("ok", quotePath); err == nil || !strings.Contains(err.Error(), quotePath+":2:") {
		t.Fatalf("expected path:line error for unterminated quote, got %v", err)
	}
}
