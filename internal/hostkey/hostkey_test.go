package hostkey

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestParseTarget(t *testing.T) {
	cases := []struct {
		in      string
		host    string
		port    int
		display string
		wantErr bool
	}{
		{in: "host.example.com", host: "host.example.com", port: 22, display: "host.example.com"},
		{in: "host.example.com:2222", host: "host.example.com", port: 2222, display: "host.example.com:2222"},
		{in: "[2001:db8::1]:2200", host: "2001:db8::1", port: 2200, display: "[2001:db8::1]:2200"},
		{in: "2001:db8::1", host: "2001:db8::1", port: 22, display: "2001:db8::1"},
		{in: "", wantErr: true},
		{in: "host:notaport", wantErr: true},
		{in: "host:0", wantErr: true},
		{in: "[::1:22", wantErr: true},
	}
	for _, tc := range cases {
		got, err := ParseTarget(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseTarget(%q) expected error, got %+v", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseTarget(%q): %v", tc.in, err)
			continue
		}
		if got.Host != tc.host || got.Port != tc.port || got.Display() != tc.display {
			t.Errorf("ParseTarget(%q) = %+v display %q, want %s/%d display %q", tc.in, got, got.Display(), tc.host, tc.port, tc.display)
		}
	}
}

func TestForgetPlainAndBracketedLines(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "known_hosts")
	content := "# keep this comment\n" +
		"192.0.2.1 ssh-ed25519 AAAA1\n" +
		"192.0.2.2 ssh-ed25519 AAAA2\n" +
		"[192.0.2.3]:2222 ssh-rsa AAAA3\n" +
		"host.example.com,192.0.2.4 ssh-ed25519 AAAA4\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	removed, err := Forget(path, "192.0.2.1", 22)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || removed[0] != 2 {
		t.Fatalf("expected line 2 removed, got %v", removed)
	}
	data, _ := os.ReadFile(path)
	text := string(data)
	if strings.Contains(text, "192.0.2.1 ssh-ed25519") || !strings.Contains(text, "# keep this comment") || !strings.Contains(text, "192.0.2.2 ssh-ed25519") {
		t.Fatalf("unexpected file after forget:\n%s", text)
	}
	if !strings.HasSuffix(text, "\n") {
		t.Fatal("trailing newline must be preserved")
	}
	if runtime.GOOS != "windows" {
		info, _ := os.Stat(path)
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("known_hosts mode = %o, want 0600", info.Mode().Perm())
		}
	}

	removed, err = Forget(path, "192.0.2.3", 2222)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || removed[0] != 3 {
		t.Fatalf("bracket host line 3 expected, got %v", removed)
	}
	removed, err = Forget(path, "192.0.2.4", 22)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || removed[0] != 3 {
		t.Fatalf("comma-separated host line 3 expected, got %v", removed)
	}
	removed, err = Forget(path, "absent.example.com", 22)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 0 {
		t.Fatalf("absent host must remove nothing, got %v", removed)
	}
}

func hashToken(t *testing.T, host string) string {
	t.Helper()
	salt := []byte("knownhosts-test-salt")
	mac := hmac.New(sha1.New, salt)
	_, _ = mac.Write([]byte(host))
	return "|1|" + base64.StdEncoding.EncodeToString(salt) + "|" + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func TestForgetHashedHostname(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "known_hosts")
	content := hashToken(t, "hashed.example.com") + " ssh-ed25519 AAAA1\n" +
		hashToken(t, "other.example.com") + " ssh-ed25519 AAAA2\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	removed, err := Forget(path, "hashed.example.com", 22)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || removed[0] != 1 {
		t.Fatalf("expected hashed line 1 removed, got %v", removed)
	}
	data, _ := os.ReadFile(path)
	text := string(data)
	if strings.Contains(text, "AAAA1") || !strings.Contains(text, "AAAA2") {
		t.Fatalf("wrong hashed line removed:\n%s", text)
	}
}

func TestForgetMissingFile(t *testing.T) {
	if _, err := Forget(filepath.Join(t.TempDir(), "missing"), "host", 22); !os.IsNotExist(err) {
		t.Fatalf("expected not-exist error, got %v", err)
	}
}
