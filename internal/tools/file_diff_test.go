package tools

import (
	"strings"
	"testing"

	"2native-ssh-mcp/internal/config"
)

func TestBuildUnifiedDiffBasic(t *testing.T) {
	oldText := "one\ntwo\nthree\nfour\nfive\n"
	newText := "one\nTWO\nthree\nfour\nfive\n"
	diff, st, complete := buildUnifiedDiff(oldText, newText, "/tmp/app.txt")
	if !complete {
		t.Fatal("small diff must be complete")
	}
	for _, want := range []string{"--- a/tmp/app.txt", "+++ b/tmp/app.txt", "@@ -", "-two", "+TWO", " one", " five"} {
		if !strings.Contains(diff, want) {
			t.Fatalf("diff missing %q:\n%s", want, diff)
		}
	}
	if st.Added != 1 || st.Removed != 1 {
		t.Fatalf("added/removed = %d/%d, want 1/1", st.Added, st.Removed)
	}
	if st.Sha256 != sha256HexString(diff) || len(st.Sha256) != 64 {
		t.Fatalf("diff sha256 mismatch: %q", st.Sha256)
	}
}

func TestBuildUnifiedDiffSeparatesDistantHunks(t *testing.T) {
	oldLines := make([]string, 30)
	newLines := make([]string, 30)
	for i := range oldLines {
		oldLines[i] = "line"
		newLines[i] = "line"
	}
	oldLines[2] = "old-a"
	newLines[2] = "new-a"
	oldLines[25] = "old-b"
	newLines[25] = "new-b"
	diff, st, complete := buildUnifiedDiff(strings.Join(oldLines, "\n"), strings.Join(newLines, "\n"), "/tmp/long")
	if !complete {
		t.Fatal("30-line diff must be exact")
	}
	if strings.Count(diff, "@@ -") != 2 {
		t.Fatalf("expected two hunks, got:\n%s", diff)
	}
	if st.Added != 2 || st.Removed != 2 {
		t.Fatalf("added/removed = %d/%d, want 2/2", st.Added, st.Removed)
	}
}

func TestBuildUnifiedDiffLargeFallsBackToBlock(t *testing.T) {
	var oldB, newB strings.Builder
	for i := 0; i < 510; i++ {
		oldB.WriteString("old-" + strings.Repeat("x", i%5) + "\n")
		newB.WriteString("new-" + strings.Repeat("y", i%7) + "\n")
	}
	diff, st, complete := buildUnifiedDiff(oldB.String(), newB.String(), "/tmp/huge")
	if complete {
		t.Fatal("over the LCS cell ceiling must degrade to block-level")
	}
	if !strings.Contains(diff, "preview incomplete") || !strings.Contains(diff, "block-level") {
		t.Fatalf("fallback diff must label itself incomplete:\n%s", diff[:200])
	}
	if st.Added != 510 || st.Removed != 510 {
		t.Fatalf("fallback counts = %d/%d, want 510/510", st.Added, st.Removed)
	}
}

func TestTruncatePreviewMarksIncomplete(t *testing.T) {
	short := "hello"
	if got := truncatePreview(short, 20); got != short {
		t.Fatalf("short preview must be untouched, got %q", got)
	}
	got := truncatePreview(strings.Repeat("a", 100), 20)
	if !strings.Contains(got, "preview is incomplete") {
		t.Fatalf("clipped preview must state it is incomplete, got %q", got)
	}
}

func TestFileEditNewWritePreviewAndRedaction(t *testing.T) {
	redact := true
	cfg := &config.SSHConfig{Name: "prod", RedactSecrets: &redact}
	preview, stats := buildFileEditPreview(t.Context(), nil, cfg, "write", "prod", map[string]any{
		"remotePath": "/tmp/app.conf",
		"content":    "password=hunter2\nline2\n",
	})
	if stats == nil || stats.Added != 2 || stats.Removed != 0 {
		t.Fatalf("new write stats wrong: %+v", stats)
	}
	if !strings.Contains(preview, "New file content:") || !strings.Contains(preview, "password=[REDACTED]") {
		t.Fatalf("preview must show content and redact secrets, got:\n%s", preview)
	}
	if strings.Contains(preview, "hunter2") {
		t.Fatalf("preview leaked a secret:\n%s", preview)
	}
	if !strings.Contains(preview, "preview redacted") {
		t.Fatalf("preview must note redaction, got:\n%s", preview)
	}
}
