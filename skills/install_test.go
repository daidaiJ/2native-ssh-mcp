package skills

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func mkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestAllEmbeddedSkillsValidity(t *testing.T) {
	all, err := All()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("expected 2 embedded skills, got %d", len(all))
	}
	for _, s := range all {
		if !strings.Contains(s.Content, ManagedMarker(s.Name)) {
			t.Fatalf("skill %s missing its marker", s.Name)
		}
		if s.Description == "" {
			t.Fatalf("skill %s missing description", s.Name)
		}
		if !IsManagedBy(s.Content, s.Name) || IsManagedBy(s.Content, "other-skill") {
			t.Fatalf("ownership check wrong for %s", s.Name)
		}
	}
}

func TestInstallTargetsExistingRootsOnlyAndStatus(t *testing.T) {
	home := t.TempDir()
	mkdir(t, filepath.Join(home, ".claude"))
	mkdir(t, filepath.Join(home, ".agents"))
	var out bytes.Buffer
	if err := Run(InstallOptions{HomeDir: home, Out: &out}); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, want := range []string{
		"claude 2native-ssh-mcp-agent: installed",
		"agents 2native-ssh-mcp-helper: installed",
		"codex 2native-ssh-mcp-agent: unavailable",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("install output missing %q:\n%s", want, text)
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".codex")); !os.IsNotExist(err) {
		t.Fatalf("install-skill must not create missing client roots: %v", err)
	}
	all, _ := All()
	for _, s := range all {
		got, err := os.ReadFile(filepath.Join(home, ".claude", "skills", s.Name, "SKILL.md"))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != s.Content {
			t.Fatalf("installed content differs for %s", s.Name)
		}
	}
	out.Reset()
	if err := Run(InstallOptions{HomeDir: home, Status: true, Out: &out}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "claude 2native-ssh-mcp-agent: up-to-date") {
		t.Fatalf("status must report up-to-date:\n%s", out.String())
	}
}

func TestStaleRefreshConflictAndRemoveSafety(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".claude")
	mkdir(t, root)
	var out bytes.Buffer
	if err := Run(InstallOptions{HomeDir: home, Target: "claude", Out: &out}); err != nil {
		t.Fatal(err)
	}
	agentPath := filepath.Join(root, "skills", "2native-ssh-mcp-agent", "SKILL.md")
	stale := "<!-- managed-by: 2native-ssh-mcp skill=2native-ssh-mcp-agent -->\nstale content\n"
	if err := os.WriteFile(agentPath, []byte(stale), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := Run(InstallOptions{HomeDir: home, Target: "claude", Status: true, Out: &out}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "2native-ssh-mcp-agent: stale") {
		t.Fatalf("status must report stale:\n%s", out.String())
	}
	out.Reset()
	if err := Run(InstallOptions{HomeDir: home, Target: "claude", Out: &out}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "updated stale -> current") {
		t.Fatalf("install must refresh stale managed files:\n%s", out.String())
	}
	got, _ := os.ReadFile(agentPath)
	all, _ := All()
	if string(got) != all[0].Content {
		t.Fatal("stale file was not refreshed to embedded content")
	}

	// A user-owned file (no marker) is never overwritten or removed.
	userPath := filepath.Join(root, "skills", "2native-ssh-mcp-helper", "SKILL.md")
	if err := os.WriteFile(userPath, []byte("my own skill\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := Run(InstallOptions{HomeDir: home, Target: "claude", Out: &out}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "2native-ssh-mcp-helper: conflict") {
		t.Fatalf("user file must be reported as conflict:\n%s", out.String())
	}
	if data, _ := os.ReadFile(userPath); string(data) != "my own skill\n" {
		t.Fatalf("user file was overwritten: %q", data)
	}
	out.Reset()
	if err := Run(InstallOptions{HomeDir: home, Target: "claude", Remove: true, Out: &out}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "2native-ssh-mcp-helper: conflict") {
		t.Fatalf("remove must refuse user file:\n%s", out.String())
	}
	if data, _ := os.ReadFile(userPath); string(data) != "my own skill\n" {
		t.Fatalf("remove touched user file: %q", data)
	}
	if _, err := os.Stat(agentPath); !os.IsNotExist(err) {
		t.Fatalf("managed file must be removed: %v", err)
	}
}

func TestWrongSkillMarkerIsConflict(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".claude")
	path := filepath.Join(root, "skills", "2native-ssh-mcp-agent", "SKILL.md")
	mkdir(t, filepath.Dir(path))
	if err := os.WriteFile(path, []byte("<!-- managed-by: 2native-ssh-mcp skill=someone-else -->\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := Run(InstallOptions{HomeDir: home, Target: "claude", Out: &out}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "2native-ssh-mcp-agent: conflict") {
		t.Fatalf("marker for a different skill must conflict:\n%s", out.String())
	}
	if data, _ := os.ReadFile(path); !strings.Contains(string(data), "someone-else") {
		t.Fatalf("conflicting file overwritten: %q", data)
	}
}

func TestSymlinkRejected(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".agents")
	mkdir(t, root)
	outside := t.TempDir()
	link := filepath.Join(root, "skills")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink not available: %v", err)
	}
	var out bytes.Buffer
	if err := Run(InstallOptions{HomeDir: home, Target: "agents", Out: &out}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "conflict (symlink not allowed") {
		t.Fatalf("symlink must be rejected as conflict:\n%s", out.String())
	}
	if _, err := os.Stat(filepath.Join(outside, "2native-ssh-mcp-agent", "SKILL.md")); !os.IsNotExist(err) {
		t.Fatalf("install followed a symlink into %s", outside)
	}
}

func TestStatusAndRemoveMutuallyExclusive(t *testing.T) {
	if err := Run(InstallOptions{HomeDir: t.TempDir(), Status: true, Remove: true, Out: &bytes.Buffer{}}); err == nil {
		t.Fatal("--status and --remove together must error")
	}
}
