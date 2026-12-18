package manager

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestAuditCanonicalJSONOmitsNewFieldsForOldRecords(t *testing.T) {
	oldRecord := AuditRecord{V: 1, TS: "2026-01-01T00:00:00Z", Connection: "c", Command: "id", Success: true, PrevHash: zeroHash}
	raw, err := oldRecord.canonicalJSON()
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"risk", "category", "decider", "durationMs", "outputBytes", "diffSha256", "diffAdded", "diffRemoved"} {
		if strings.Contains(string(raw), `"`+key+`"`) {
			t.Fatalf("zero-valued optional field %q must stay out of canonical JSON: %s", key, raw)
		}
	}
	rich := oldRecord
	rich.Risk = "high"
	rich.Category = "delete"
	rich.Decider = DeciderUser
	rich.DurationMs = 42
	rich.OutputBytes = 99
	rich.DiffSha256 = strings.Repeat("a", 64)
	rich.DiffAdded = 3
	rich.DiffRemoved = 1
	raw, err = rich.canonicalJSON()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"risk":"high"`, `"category":"delete"`, `"decider":"user"`, `"durationMs":42`, `"outputBytes":99`, `"diffAdded":3`, `"diffRemoved":1`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("rich record missing %s: %s", want, raw)
		}
	}
	// Two records differing only in optional metadata must seal differently.
	if err := oldRecord.seal(); err != nil {
		t.Fatal(err)
	}
	if err := rich.seal(); err != nil {
		t.Fatal(err)
	}
	if oldRecord.Hash == rich.Hash {
		t.Fatal("optional metadata must participate in the record hash")
	}
}

func TestAuditRecordFileEditAndRejectedMetadataRoundTrip(t *testing.T) {
	dir := t.TempDir()
	log, err := NewCommandLog(dir, "conn", 10, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	if runtime.GOOS != "windows" {
		info, statErr := os.Stat(dir)
		if statErr != nil {
			t.Fatal(statErr)
		}
		if perm := info.Mode().Perm(); perm != 0o700 {
			t.Fatalf("audit dir mode = %o, want 0700", perm)
		}
	}
	log.AddAudit(AuditRecord{
		V: auditVersion, Type: AuditTypeCommand, Tool: "file-edit", Command: "write /tmp/app.conf",
		Approval: ApprovalAccepted, Risk: "medium", Category: "file-write", Decider: DeciderUser,
		DurationMs: 15, Success: true, DiffSha256: strings.Repeat("b", 64), DiffAdded: 2, DiffRemoved: 1,
	}, false)
	log.Flush()
	data, err := os.ReadFile(filepath.Join(dir, "conn.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var rec AuditRecord
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(data))), &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Risk != "medium" || rec.Category != "file-write" || rec.Decider != DeciderUser || rec.DurationMs != 15 || rec.DiffAdded != 2 || rec.DiffRemoved != 1 {
		t.Fatalf("audit metadata lost: %+v", rec)
	}
	if err := VerifyAuditFiles(AuditFilesForConnection(dir, "conn")); err != nil {
		t.Fatalf("new records must keep the chain verifiable: %v", err)
	}
}

func TestDeciderForApproval(t *testing.T) {
	if deciderForApproval(ApprovalAcceptedSimilar) != DeciderUser || deciderForApproval(ApprovalDeclined) != DeciderUser || deciderForApproval(ApprovalTimeout) != DeciderUser {
		t.Fatal("human decisions must map to decider=user")
	}
	if deciderForApproval(ApprovalAuto) != DeciderPolicy || deciderForApproval(ApprovalNone) != DeciderPolicy || deciderForApproval(ApprovalFailOpen) != DeciderPolicy {
		t.Fatal("policy outcomes must map to decider=policy")
	}
}
