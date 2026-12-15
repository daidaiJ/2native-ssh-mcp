package manager

import (
	"strings"
	"testing"
)

func TestApplyUnifiedPatchReplacesLines(t *testing.T) {
	src := "alpha\nbeta\ngamma\ndelta\n"
	patch := `--- a/file.txt
+++ b/file.txt
@@ -2,3 +2,3 @@
 beta
-gamma
+GAMMA
 delta
`
	got, err := applyUnifiedPatch([]byte(src), patch)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "alpha\nbeta\nGAMMA\ndelta\n" {
		t.Fatalf("result = %q", got)
	}
}

func TestApplyUnifiedPatchHandlesNoNewlineMarker(t *testing.T) {
	src := "one\ntwo"
	patch := `--- a/x
+++ b/x
@@ -1,2 +1,2 @@
 one
-two
\ No newline at end of file
+TWO
\ No newline at end of file
`
	got, err := applyUnifiedPatch([]byte(src), patch)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "one\nTWO" {
		t.Fatalf("result = %q", got)
	}
}

func TestApplyUnifiedPatchAddsAndDeletes(t *testing.T) {
	src := "a\nb\nc\n"
	patch := `@@ -1,3 +1,3 @@
 a
-b
+B
 c
`
	got, err := applyUnifiedPatch([]byte(src), patch)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "a\nB\nc\n" {
		t.Fatalf("result = %q", got)
	}
}

func TestApplyUnifiedPatchConflictOnMismatch(t *testing.T) {
	src := "a\nCHANGED\nc\n"
	patch := `@@ -1,3 +1,3 @@
 a
-b
+B
 c
`
	_, err := applyUnifiedPatch([]byte(src), patch)
	if err == nil || AsToolError(err).Code != CodeFileConflict {
		t.Fatalf("want FILE_CONFLICT, got %v", err)
	}
}

func TestApplyUnifiedPatchRejectsMultiFileAndMalformed(t *testing.T) {
	src := "a\n"
	for i, patch := range []string{
		"not a diff",
		"@@ -1,2 +1,1 @@\n a\n",
		"@@ -1,1 +1,1 @@\n-a\n+b\n+++ b/other\n",
		"@@ -1,1 +1,1 @@\n?a\n",
	} {
		if _, err := applyUnifiedPatch([]byte(src), patch); err == nil {
			t.Fatalf("case %d: expected error", i)
		}
	}
}

func TestApplyUnifiedPatchTracksDrift(t *testing.T) {
	src := "1\n2\n3\n4\n"
	patch := `@@ -1,2 +1,3 @@
 1
+1.5
 2
@@ -3,2 +4,2 @@
 3
-4
+four
`
	got, err := applyUnifiedPatch([]byte(src), patch)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "1.5") || !strings.Contains(string(got), "four") {
		t.Fatalf("result = %q", got)
	}
}
