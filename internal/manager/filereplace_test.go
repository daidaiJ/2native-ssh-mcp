package manager

import (
	"testing"
)

func TestReplaceExactTextReplacesUniqueOccurrence(t *testing.T) {
	got, err := replaceExactText([]byte("alpha\nbeta\ngamma\n"), "beta", "BETA")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "alpha\nBETA\ngamma\n" {
		t.Fatalf("result = %q", string(got))
	}
}

func TestReplaceExactTextSupportsMultilineAndEmptyReplacement(t *testing.T) {
	src := "keep\ndrop\ndrop2\nkeep\n"
	got, err := replaceExactText([]byte(src), "drop\ndrop2\n", "")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "keep\nkeep\n" {
		t.Fatalf("result = %q", string(got))
	}
}

func TestReplaceExactTextRejectsMissingOrAmbiguousOccurrences(t *testing.T) {
	src := []byte("a\nb\na\n")
	for _, tc := range []struct {
		old  string
		want int
	}{
		{"missing", 0},
		{"a", 2},
	} {
		_, err := replaceExactText(src, tc.old, "x")
		if err == nil || AsToolError(err).Code != CodeFileConflict {
			t.Fatalf("oldText %q: want FILE_CONFLICT, got %v", tc.old, err)
		}
		te := AsToolError(err)
		if te.Details == nil || te.Details["occurrences"] != tc.want {
			t.Fatalf("oldText %q: occurrences detail = %v, want %d", tc.old, te.Details, tc.want)
		}
	}
}

func TestReplaceExactTextRejectsEmptyOldText(t *testing.T) {
	if _, err := replaceExactText([]byte("a\n"), "", "x"); err == nil {
		t.Fatal("empty oldText must be rejected")
	}
}
