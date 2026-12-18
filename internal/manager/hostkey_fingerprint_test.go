package manager

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"2native-ssh-mcp/internal/config"
)

func TestHostKeyMismatchCarriesFingerprintsFileAndLine(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "known_hosts")
	oldKey := testHostKey(t)
	newKey := testHostKey(t)
	content := "# leading comment shifts the line number\n" + knownhosts.Line([]string{"192.0.2.1:22"}, oldKey) + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.SSHConfig{HostKeyCheck: "strict", KnownHostsFile: path}
	cb, err := buildHostKeyCallback(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cbErr := cb("192.0.2.1:22", testRemoteAddr(), newKey)
	te, ok := cbErr.(*ToolError)
	if !ok {
		t.Fatalf("expected *ToolError, got %T: %v", cbErr, cbErr)
	}
	if te.Code != CodeSSHHostKeyMismatch {
		t.Fatalf("code = %s", te.Code)
	}
	oldFP := ssh.FingerprintSHA256(oldKey)
	newFP := ssh.FingerprintSHA256(newKey)
	for _, want := range []string{oldFP, newFP, oldKey.Type(), newKey.Type(), path, ":2", "hostkey forget 192.0.2.1"} {
		if !strings.Contains(te.Message, want) {
			t.Fatalf("mismatch message missing %q:\n%s", want, te.Message)
		}
	}
	if te.Details["expectedFingerprint"] != oldFP || te.Details["receivedFingerprint"] != newFP || te.Details["knownHostsLine"] != 2 {
		t.Fatalf("mismatch details wrong: %+v", te.Details)
	}
}

func TestHostKeyUnknownCarriesReceivedFingerprint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	key := testHostKey(t)
	cfg := &config.SSHConfig{HostKeyCheck: "strict", KnownHostsFile: path}
	cb, err := buildHostKeyCallback(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cbErr := cb("192.0.2.1:22", testRemoteAddr(), key)
	te, ok := cbErr.(*ToolError)
	if !ok {
		t.Fatalf("expected *ToolError, got %T: %v", cbErr, cbErr)
	}
	fp := ssh.FingerprintSHA256(key)
	if !strings.Contains(te.Message, fp) || !strings.Contains(te.Message, key.Type()) || !strings.Contains(te.Message, path) {
		t.Fatalf("unknown-host message must carry fingerprint, key type and path:\n%s", te.Message)
	}
	if te.Details["receivedFingerprint"] != fp {
		t.Fatalf("details missing receivedFingerprint: %+v", te.Details)
	}
}
