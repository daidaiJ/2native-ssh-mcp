package manager

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"2native-ssh-mcp/internal/logger"
)

const (
	fileEditRegistryVersion = 1
	maxFileEditsPerState    = 200
	maxFileBackupBytes      = 64 << 20
	fileBackupTTL           = 7 * 24 * time.Hour
)

type fileEditRecord struct {
	Action         string     `json:"action,omitempty"`
	ChangeID       string     `json:"changeId"`
	Connection     string     `json:"connection"`
	RemotePath     string     `json:"remotePath"`
	Mode           string     `json:"mode"`
	Created        bool       `json:"created,omitempty"`
	BeforeSha256   string     `json:"beforeSha256"`
	AfterSha256    string     `json:"afterSha256"`
	BeforeSize     int64      `json:"beforeSize"`
	BackupFile     string     `json:"backupFile,omitempty"`
	IdempotencyKey string     `json:"idempotencyKey,omitempty"`
	InputSha256    string     `json:"inputSha256,omitempty"`
	ChangeHash     string     `json:"changeHash,omitempty"`
	CreatedAt      time.Time  `json:"createdAt"`
	RolledBackAt   *time.Time `json:"rolledBackAt,omitempty"`
}

type fileEditRegistryFile struct {
	Version int                        `json:"version"`
	Edits   map[string]*fileEditRecord `json:"edits"`
}

func (m *Manager) fileEditRegistryPath() string {
	if m.stateDir == "" {
		return ""
	}
	return filepath.Join(m.stateDir, "file-edits.json")
}

func (m *Manager) loadFileEdits() {
	m.fileMu.Lock()
	defer m.fileMu.Unlock()
	if m.fileEdits == nil {
		m.fileEdits = map[string]*fileEditRecord{}
	}
	path := m.fileEditRegistryPath()
	if path == "" {
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			logger.Warn("Could not read file-edit registry %s: %v", path, err)
		}
		return
	}
	var file fileEditRegistryFile
	if err := json.Unmarshal(data, &file); err != nil {
		logger.Warn("Ignoring unreadable file-edit registry %s: %v", path, err)
		return
	}
	now := time.Now()
	for id, rec := range file.Edits {
		if rec == nil || now.Sub(rec.CreatedAt) > fileBackupTTL {
			continue
		}
		m.fileEdits[id] = rec
	}
}

func (m *Manager) backupPath(rec *fileEditRecord) string {
	if m.stateDir == "" || rec.BackupFile == "" {
		return ""
	}
	return filepath.Join(m.stateDir, rec.BackupFile)
}

// saveFileEditLocked stores a backup and registers the change BEFORE the
// remote commit, so a rollback record exists even if the commit response is
// lost. Caller must hold m.fileMu.
func (m *Manager) saveFileEditLocked(rec *fileEditRecord, before []byte) error {
	if rec.Created {
		m.fileEdits[rec.ChangeID] = rec
		if err := m.persistFileEditsLocked(); err != nil {
			delete(m.fileEdits, rec.ChangeID)
			return newToolError(CodeLocalFileWriteFailed, fmt.Sprintf("Cannot persist file-edit registry: %v", err), false)
		}
		return nil
	}
	if m.stateDir == "" {
		m.fileEdits[rec.ChangeID] = rec
		m.fileMemBackups[rec.ChangeID] = append([]byte(nil), before...)
		return nil
	}
	backupDir := filepath.Join(m.stateDir, "file-backups")
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		return newToolError(CodeLocalFileWriteFailed, fmt.Sprintf("Cannot create file-edit backup directory: %v", err), false)
	}
	rel := filepath.Join("file-backups", rec.ChangeID+".bak")
	backupPath := filepath.Join(m.stateDir, rel)
	f, err := os.OpenFile(backupPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return newToolError(CodeLocalFileWriteFailed, fmt.Sprintf("Cannot write file-edit backup: %v", err), false)
	}
	if _, err := f.Write(before); err != nil {
		f.Close()
		_ = os.Remove(backupPath)
		return newToolError(CodeLocalFileWriteFailed, fmt.Sprintf("Cannot write file-edit backup: %v", err), false)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(backupPath)
		return newToolError(CodeLocalFileWriteFailed, fmt.Sprintf("Cannot write file-edit backup: %v", err), false)
	}
	rec.BackupFile = filepath.ToSlash(rel)
	m.fileEdits[rec.ChangeID] = rec
	if err := m.persistFileEditsLocked(); err != nil {
		delete(m.fileEdits, rec.ChangeID)
		_ = os.Remove(backupPath)
		return newToolError(CodeLocalFileWriteFailed, fmt.Sprintf("Cannot persist file-edit registry: %v", err), false)
	}
	return nil
}

func (m *Manager) removeFileEditLocked(changeID string) {
	rec, ok := m.fileEdits[changeID]
	if !ok {
		return
	}
	if p := m.backupPath(rec); p != "" {
		_ = os.Remove(p)
	}
	delete(m.fileEdits, changeID)
	delete(m.fileMemBackups, changeID)
	_ = m.persistFileEditsLocked()
}

func (m *Manager) readFileBackupLocked(rec *fileEditRecord) ([]byte, error) {
	if m.stateDir == "" {
		data, ok := m.fileMemBackups[rec.ChangeID]
		if !ok {
			return nil, newToolError(CodeFileConflict,
				fmt.Sprintf("backup for change %q is not available in this process; rollback is unavailable", rec.ChangeID), false)
		}
		return append([]byte(nil), data...), nil
	}
	path := m.backupPath(rec)
	if path == "" {
		return nil, newToolError(CodeFileConflict, fmt.Sprintf("change %q has no backup file", rec.ChangeID), false)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, newToolError(CodeFileConflict,
			fmt.Sprintf("backup for change %q is missing or expired (%v); rollback is unavailable", rec.ChangeID, err), false)
	}
	return data, nil
}

// persistFileEditsLocked prunes expired/excess records and atomically writes
// the registry. Caller must hold m.fileMu.
func (m *Manager) persistFileEditsLocked() error {
	m.pruneFileEditsLocked(time.Now())
	path := m.fileEditRegistryPath()
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(m.stateDir, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(m.stateDir, 0o700)
	data, err := json.MarshalIndent(fileEditRegistryFile{Version: fileEditRegistryVersion, Edits: m.fileEdits}, "", "  ")
	if err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp-%d-%d", path, os.Getpid(), time.Now().UnixNano())
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	_ = os.Chmod(path, 0o600)
	return nil
}

// pruneFileEditsLocked drops expired records and enforces count/byte bounds
// oldest-first. Rolled-back records stay until expiry so repeated rollback is
// idempotent.
func (m *Manager) pruneFileEditsLocked(now time.Time) {
	var totalBytes int64
	for _, rec := range m.fileEdits {
		if now.Sub(rec.CreatedAt) > fileBackupTTL {
			if p := m.backupPath(rec); p != "" {
				_ = os.Remove(p)
			}
			delete(m.fileEdits, rec.ChangeID)
			delete(m.fileMemBackups, rec.ChangeID)
			continue
		}
		totalBytes += rec.BeforeSize
	}
	if len(m.fileEdits) <= maxFileEditsPerState && totalBytes <= maxFileBackupBytes {
		return
	}
	ids := make([]string, 0, len(m.fileEdits))
	for id := range m.fileEdits {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		return m.fileEdits[ids[i]].CreatedAt.Before(m.fileEdits[ids[j]].CreatedAt)
	})
	for _, id := range ids {
		if len(m.fileEdits) <= maxFileEditsPerState && totalBytes <= maxFileBackupBytes {
			break
		}
		rec := m.fileEdits[id]
		if p := m.backupPath(rec); p != "" {
			_ = os.Remove(p)
		}
		totalBytes -= rec.BeforeSize
		delete(m.fileEdits, id)
		delete(m.fileMemBackups, id)
	}
}
