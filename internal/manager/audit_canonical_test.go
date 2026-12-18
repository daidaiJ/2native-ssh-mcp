package manager

import (
	"bytes"
	"encoding/json"
	"math/rand"
	"testing"
)

func legacyCanonicalJSONForTest(r AuditRecord) ([]byte, error) {
	m := map[string]any{
		"v": r.V, "type": r.Type, "ts": r.TS, "connection": r.Connection,
		"tool": r.Tool, "command": r.Command, "session": r.Session,
		"approval": r.Approval, "exitCode": r.ExitCode, "success": r.Success,
		"errorCode": r.ErrorCode, "prevHash": r.PrevHash,
	}
	for k, v := range map[string]string{
		"remotePath": r.RemotePath, "changeId": r.ChangeID,
		"beforeSha256": r.BeforeSha256, "afterSha256": r.AfterSha256,
		"mode": r.Mode, "risk": r.Risk, "category": r.Category,
		"decider": r.Decider, "diffSha256": r.DiffSha256,
	} {
		if v != "" {
			m[k] = v
		}
	}
	for k, v := range map[string]int64{"durationMs": r.DurationMs, "outputBytes": r.OutputBytes} {
		if v != 0 {
			m[k] = v
		}
	}
	for k, v := range map[string]int{"diffAdded": r.DiffAdded, "diffRemoved": r.DiffRemoved} {
		if v != 0 {
			m[k] = v
		}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		return nil, err
	}
	out := bytes.TrimRight(buf.Bytes(), "\n")
	if legacyWritesLiteralReplacement {
		// Go 1.27 encoding/json writes U+FFFD as literal UTF-8 for invalid
		// bytes, while the pinned legacy chains use the pre-1.27 \ufffd
		// escape. The corpus never contains a valid U+FFFD rune.
		out = bytes.ReplaceAll(out, []byte("\uFFFD"), []byte(`\ufffd`))
	}
	return out, nil
}

var legacyWritesLiteralReplacement = func() bool {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode("\xff")
	return bytes.Contains(buf.Bytes(), []byte("\uFFFD"))
}()

func TestAuditCanonicalJSONMatchesLegacyEncoder(t *testing.T) {
	weird := []string{
		"", "plain", "echo a > b && cat c < d | grep 'e&f'",
		"quote\" backslash\\ slash/ tab\t cr\r nl\n bell\b ff\f nul\x00",
		"unicode 你好 \u2028 \u2029 emoji 😀", "html <script>&\"'",
		"invalid \xff\xfe bytes", "mixed\x00\"\\\u2028\xff😀\n",
	}
	base := AuditRecord{
		V: auditVersion, Type: AuditTypeCommand, TS: "2026-12-18T12:00:00.123456789Z",
		Connection: "prod", Tool: "execute-command", Command: "kubectl get pods",
		Session: "s1", Approval: ApprovalAccepted, ExitCode: 2, Success: true,
		ErrorCode: "E1", PrevHash: zeroHash, RemotePath: "/tmp/x", ChangeID: "chg-1",
		BeforeSha256: "before", AfterSha256: "after", Mode: "0644",
		Risk: "medium", Category: "service", Decider: DeciderUser, DurationMs: 123,
		OutputBytes: 456, DiffSha256: "diff", DiffAdded: 2, DiffRemoved: 1,
	}
	records := []AuditRecord{{}, base}
	for _, s := range weird {
		r := base
		r.Command = s
		r.TS = s
		r.Connection = s
		r.Tool = s
		r.Session = s
		r.ErrorCode = s
		r.PrevHash = s
		r.RemotePath = s
		r.Risk = s
		records = append(records, r)
		r2 := AuditRecord{V: 1, Type: s, Command: "x", Success: true}
		records = append(records, r2)
	}
	rng := rand.New(rand.NewSource(42))
	alphabet := []byte("abcXYZ019 _-:=<>\"\\&\n\t\r\b\f\x00\x1f\x7f")
	for i := 0; i < 50; i++ {
		b := make([]byte, rng.Intn(40))
		for j := range b {
			b[j] = alphabet[rng.Intn(len(alphabet))]
		}
		s := string(b)
		r := AuditRecord{V: 1, Type: "command", Command: s, Session: s, PrevHash: s,
			DurationMs: int64(rng.Intn(3) - 1), OutputBytes: int64(rng.Intn(3)),
			DiffAdded: rng.Intn(3), DiffRemoved: rng.Intn(3), ExitCode: rng.Intn(3) - 1}
		records = append(records, r)
	}
	for i, r := range records {
		got, err := r.canonicalJSON()
		if err != nil {
			t.Fatalf("case %d: canonicalJSON: %v", i, err)
		}
		want, err := legacyCanonicalJSONForTest(r)
		if err != nil {
			t.Fatalf("case %d: legacy: %v", i, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("case %d mismatch:\n got: %s\nwant: %s", i, got, want)
		}
	}
}
