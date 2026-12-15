package manager

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"2native-ssh-mcp/internal/config"
)

func TestFileBackupPersistsAndReloads(t *testing.T) {
	stateDir := t.TempDir()
	cfg := testReloadConfig("h1")
	m1, err := New(map[string]*config.SSHConfig{"a": cfg}, "", WithStateDir(stateDir))
	if err != nil {
		t.Fatal(err)
	}
	before := []byte("hello\nworld\n")
	rec := &fileEditRecord{
		ChangeID:     "edit_test1",
		Connection:   "a",
		RemotePath:   "/tmp/x.txt",
		Mode:         "0644",
		BeforeSha256: hashHex(before),
		AfterSha256:  hashHex([]byte("hello\nthere\n")),
		BeforeSize:   int64(len(before)),
		CreatedAt:    time.Now(),
	}
	m1.fileMu.Lock()
	err = m1.saveFileEditLocked(rec, before)
	m1.fileMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	bak := filepath.Join(stateDir, "file-backups", "edit_test1.bak")
	if fi, err := os.Stat(bak); err != nil {
		t.Fatalf("backup missing: %v", err)
	} else if os.PathSeparator == '/' && fi.Mode().Perm()&0o077 != 0 {
		t.Fatalf("backup mode = %o, want 0600", fi.Mode().Perm())
	}

	m2, err := New(map[string]*config.SSHConfig{"a": cfg}, "", WithStateDir(stateDir))
	if err != nil {
		t.Fatal(err)
	}
	m2.fileMu.Lock()
	loaded, ok := m2.fileEdits["edit_test1"]
	var data []byte
	if ok {
		data, err = m2.readFileBackupLocked(loaded)
	}
	m2.fileMu.Unlock()
	if !ok || err != nil || string(data) != string(before) {
		t.Fatalf("reloaded record/backup wrong: ok=%v err=%v data=%q", ok, err, data)
	}
}

func TestFileBackupPrunesExpiredRecords(t *testing.T) {
	stateDir := t.TempDir()
	cfg := testReloadConfig("h1")
	m, err := New(map[string]*config.SSHConfig{"a": cfg}, "", WithStateDir(stateDir))
	if err != nil {
		t.Fatal(err)
	}
	old := &fileEditRecord{
		ChangeID: "old_edit", Connection: "a", RemotePath: "/tmp/old", Mode: "0600",
		BeforeSize: 3, CreatedAt: time.Now().Add(-fileBackupTTL - time.Hour),
	}
	m.fileMu.Lock()
	if err := m.saveFileEditLocked(old, []byte("abc")); err != nil {
		m.fileMu.Unlock()
		t.Fatal(err)
	}
	// saveFileEditLocked persists after adding; prune runs on the next persist.
	if err := m.persistFileEditsLocked(); err != nil {
		m.fileMu.Unlock()
		t.Fatal(err)
	}
	_, present := m.fileEdits["old_edit"]
	m.fileMu.Unlock()
	if present {
		t.Fatal("expired edit record must be pruned")
	}
	if _, err := os.Stat(filepath.Join(stateDir, "file-backups", "old_edit.bak")); !os.IsNotExist(err) {
		t.Fatalf("expired backup file must be removed, stat err=%v", err)
	}
}
