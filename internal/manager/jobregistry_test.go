package manager

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"2native-ssh-mcp/internal/config"
)

func TestValidateIdempotencyKey(t *testing.T) {
	if err := validateIdempotencyKey(""); err == nil {
		t.Fatal("empty key must be rejected")
	}
	if err := validateIdempotencyKey(strings.Repeat("k", 129)); err == nil {
		t.Fatal("overlong key must be rejected")
	}
	if err := validateIdempotencyKey("   "); err == nil {
		t.Fatal("blank key must be rejected")
	}
	if err := validateIdempotencyKey("deploy-2026-12-15"); err != nil {
		t.Fatalf("valid key rejected: %v", err)
	}
}

func TestBGCommandHashCoversCommandAndDirectory(t *testing.T) {
	a := SessionOpenOptions{CmdString: "make deploy", Directory: "/srv/app"}
	b := SessionOpenOptions{CmdString: "make deploy", Directory: "/srv/app"}
	c := SessionOpenOptions{CmdString: "make deploy", Directory: "/srv/other"}
	d := SessionOpenOptions{CmdString: "make test", Directory: "/srv/app"}
	if bgCommandHash(a) != bgCommandHash(b) {
		t.Fatal("same command/directory must hash identically")
	}
	if bgCommandHash(a) == bgCommandHash(c) {
		t.Fatal("directory change must change the submission hash")
	}
	if bgCommandHash(a) == bgCommandHash(d) {
		t.Fatal("command change must change the submission hash")
	}
}

func newRecoveredJobManager(t *testing.T, stateDir string, cfg *config.SSHConfig, rec *bgJobRecord) *Manager {
	t.Helper()
	m1, err := New(map[string]*config.SSHConfig{"a": cfg}, "", WithStateDir(stateDir))
	if err != nil {
		t.Fatal(err)
	}
	if err := m1.putJobRecord(rec); err != nil {
		t.Fatalf("persist: %v", err)
	}
	m2, err := New(map[string]*config.SSHConfig{"a": cfg}, "", WithStateDir(stateDir))
	if err != nil {
		t.Fatal(err)
	}
	return m2
}

func TestJobRegistryPersistsAndRecoversAfterRestart(t *testing.T) {
	stateDir := t.TempDir()
	cfg := testReloadConfig("h1")
	rec := &bgJobRecord{
		Key:         "job-1",
		Connection:  "a",
		CommandHash: bgCommandHash(SessionOpenOptions{CmdString: "echo hi"}),
		SessionName: "jobone",
		LogPath:     "/tmp/x.log",
		PIDPath:     "/tmp/x.pid",
		ExitPath:    "/tmp/x.exit",
		HeadPath:    "/tmp/x.head",
		DropPath:    "/tmp/x.drop",
		State:       bgStateFinished,
		CreatedAt:   time.Now(),
	}
	m2 := newRecoveredJobManager(t, stateDir, cfg, rec)

	path := filepath.Join(stateDir, "background-jobs.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("registry file missing: %v", err)
	}
	if strings.Contains(string(data), "echo hi") {
		t.Fatal("registry must not store the command body")
	}
	if fi, err := os.Stat(path); err == nil && os.PathSeparator == '/' && fi.Mode().Perm()&0o077 != 0 {
		t.Fatalf("registry file mode = %o, want no group/other access", fi.Mode().Perm())
	}

	m2.mu.Lock()
	ns := m2.sessions["jobone"]
	m2.mu.Unlock()
	if ns == nil || !ns.background || ns.connectionKey != "a" || ns.bgLogPath != "/tmp/x.log" {
		t.Fatalf("recovered session missing or wrong: %+v", ns)
	}
	info, handled, err := m2.idempotentReuse(context.Background(), "job-1", rec.CommandHash)
	if err != nil || !handled || info == nil {
		t.Fatalf("reuse: handled=%v info=%v err=%v", handled, info, err)
	}
	if !info.Reused || info.Name != "jobone" || info.IdempotencyKey != "job-1" {
		t.Fatalf("reused info wrong: %+v", info)
	}
}

func TestJobRegistryConflictAndPurge(t *testing.T) {
	stateDir := t.TempDir()
	cfg := testReloadConfig("h1")
	rec := &bgJobRecord{
		Key: "job-2", Connection: "a", CommandHash: "hash-a", SessionName: "jobtwo",
		LogPath: "/tmp/y.log", State: bgStateFinished, CreatedAt: time.Now(),
	}
	m := newRecoveredJobManager(t, stateDir, cfg, rec)
	_, handled, err := m.idempotentReuse(context.Background(), "job-2", "different-hash")
	if !handled || AsToolError(err).Code != CodeIdempotencyConflict {
		t.Fatalf("want IDEMPOTENCY_CONFLICT, handled=%v err=%v", handled, err)
	}
	m.updateJobRecordBySession("jobtwo", func(r *bgJobRecord) bool {
		r.State = bgStatePurged
		return true
	})
	_, handled, err = m.idempotentReuse(context.Background(), "job-2", "hash-a")
	if !handled || AsToolError(err).Code != CodeJobPurged {
		t.Fatalf("want JOB_PURGED, handled=%v err=%v", handled, err)
	}
}

func TestJobRegistrySkipsExpiredRecords(t *testing.T) {
	stateDir := t.TempDir()
	cfg := testReloadConfig("h1")
	m, err := New(map[string]*config.SSHConfig{"a": cfg}, "", WithStateDir(stateDir))
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-bgRegistryTTL - time.Hour)
	rec := &bgJobRecord{
		Key: "old", Connection: "a", CommandHash: "h", SessionName: "oldjob",
		State: bgStateFinished, CreatedAt: old,
	}
	m.stateMu.Lock()
	m.bgJobs["old"] = rec
	rec.UpdatedAt = old
	if err := m.saveJobRegistryLocked(); err != nil {
		m.stateMu.Unlock()
		t.Fatal(err)
	}
	_, present := m.bgJobs["old"]
	m.stateMu.Unlock()
	if present {
		t.Fatal("expired record must be pruned on save")
	}
}
