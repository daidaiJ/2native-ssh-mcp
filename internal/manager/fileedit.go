package manager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/pkg/sftp"

	"2native-ssh-mcp/internal/config"
	"2native-ssh-mcp/internal/logger"
)

// maxFileEditTextBytes is the UTF-8 text ceiling for read/write/replace/rollback.
const maxFileEditTextBytes = 256 * 1024

// FileReadResult is the structured result of file-edit action=read.
type FileReadResult struct {
	Action     string `json:"action"`
	RemotePath string `json:"remotePath"`
	Sha256     string `json:"sha256"`
	Mode       string `json:"mode"`
	Size       int64  `json:"size"`
	Text       string `json:"text"`
	Redacted   bool   `json:"redacted,omitempty"`
}

// FileEditResult is the structured result of write/replace/rollback.
type FileEditResult struct {
	Action       string `json:"action"`
	ChangeID     string `json:"changeId"`
	RemotePath   string `json:"remotePath"`
	BeforeSha256 string `json:"beforeSha256"`
	AfterSha256  string `json:"afterSha256"`
	Mode         string `json:"mode"`
	BackupPath   string `json:"backupPath,omitempty"`
	Created      bool   `json:"created,omitempty"`
	Reused       bool   `json:"reused,omitempty"`
	RolledBack   bool   `json:"rolledBack,omitempty"`
	Deleted      bool   `json:"deleted,omitempty"`
}

func hashHex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func formatFileMode(m os.FileMode) string {
	return fmt.Sprintf("%04o", m.Perm())
}

func validateSha256(value, field string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(value))
	if len(v) != 64 {
		return "", newToolError(CodeCommandValidationFailed,
			fmt.Sprintf("%s must be a 64-character hex sha256 value", field), false)
	}
	if _, err := hex.DecodeString(v); err != nil {
		return "", newToolError(CodeCommandValidationFailed,
			fmt.Sprintf("%s must be a hex sha256 value: %v", field, err), false)
	}
	return v, nil
}

func requireSha256(value, field string) (string, error) {
	v := strings.TrimSpace(value)
	if v == "" {
		return "", newToolError(CodeCommandValidationFailed,
			fmt.Sprintf("%s is required for this action", field), false)
	}
	return validateSha256(v, field)
}

func optionalSha256(value, field string) (string, error) {
	if strings.TrimSpace(value) == "" {
		return "", nil
	}
	return validateSha256(value, field)
}

// resolveFileEditTarget applies the same connection/path-scope checks as the
// transfer tools before any SFTP operation.
func (m *Manager) resolveFileEditTarget(remotePath, name string) (*config.SSHConfig, string, string, error) {
	cfg, err := m.getConfig(name)
	if err != nil {
		return nil, "", "", err
	}
	key := m.resolveName(name)
	if cfg.TransportMode == "shell" {
		return nil, "", "", newToolError(CodeUnsupportedInShellMode,
			"Current bastion shell mode does not support SFTP file edits.", false)
	}
	validated, err := m.validateRemotePath(remotePath, name)
	if err != nil {
		return nil, "", "", err
	}
	return cfg, key, validated, nil
}

// withEditSftp runs fn with a pooled SFTP client and the same success/failure
// ownership rules as TransferFile.
func (m *Manager) withEditSftp(ctx context.Context, cfg *config.SSHConfig, key, name string, fn func(*sftp.Client) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	m.beginOp(key)
	defer m.endOp(key)
	client, err := m.EnsureConnected(ctx, key)
	if err != nil {
		return err
	}
	tctx, cancel := context.WithCancel(ctx)
	defer cancel()
	timeout := time.Duration(cfg.SftpTimeoutMs) * time.Millisecond
	if timeout > 0 {
		timer := time.AfterFunc(timeout, cancel)
		defer timer.Stop()
	}
	sftpClient, backing, err := m.acquireSftp(tctx, client, key, cfg, false)
	if err != nil {
		return err
	}
	succeeded := false
	defer func() {
		if tctx.Err() != nil || !succeeded {
			_ = sftpClient.Close()
			return
		}
		m.releaseSftp(key, cfg, false, sftpClient, backing)
	}()
	stop := context.AfterFunc(tctx, func() { _ = sftpClient.Close() })
	defer stop()
	err = fn(sftpClient)
	if err != nil {
		if ctx.Err() != nil {
			return ctxToolError(ctx, CodeOperationTimeout, "File edit cancelled")
		}
		if tctx.Err() != nil {
			return ctxToolError(tctx, CodeOperationTimeout,
				fmt.Sprintf("File edit aborted: no progress for %dms (idle timeout)", timeout.Milliseconds()))
		}
		return err
	}
	succeeded = true
	m.Touch(key, DefaultKeepAliveDuration)
	return nil
}

func classifyFileReadError(remotePath string, err error) error {
	if isSFTPNotExist(err) {
		return newToolError(CodeSFTPError, fmt.Sprintf("Remote file does not exist: %s", remotePath), false)
	}
	if errors.Is(err, os.ErrPermission) {
		return newToolError(CodeSFTPError, fmt.Sprintf("Remote permission denied: %s", remotePath), false)
	}
	var statusErr *sftp.StatusError
	if errors.As(err, &statusErr) && statusErr.Code == uint32(sftp.ErrSSHFxPermissionDenied) {
		return newToolError(CodeSFTPError, fmt.Sprintf("Remote permission denied: %s", remotePath), false)
	}
	return newToolError(CodeSFTPError, fmt.Sprintf("Remote file operation failed for %s: %v", remotePath, err), false)
}

func readRemoteEditFile(sftpClient *sftp.Client, remotePath string) ([]byte, os.FileInfo, error) {
	fi, err := sftpClient.Lstat(remotePath)
	if err != nil {
		return nil, nil, classifyFileReadError(remotePath, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return nil, nil, newToolError(CodeSFTPError,
			fmt.Sprintf("Refusing to edit remote symlink %s; resolve the link target explicitly", remotePath), false)
	}
	if fi.IsDir() || !fi.Mode().IsRegular() {
		return nil, nil, newToolError(CodeSFTPError,
			fmt.Sprintf("Remote path is not a regular file: %s", remotePath), false)
	}
	if fi.Size() > maxFileEditTextBytes {
		return nil, nil, withDetails(newToolError(CodeFileTooLarge,
			fmt.Sprintf("Remote file is %d bytes, exceeding the %d-byte file-edit text limit: %s",
				fi.Size(), maxFileEditTextBytes, remotePath), false),
			map[string]any{"size": fi.Size(), "limit": maxFileEditTextBytes, "remotePath": remotePath})
	}
	f, err := sftpClient.Open(remotePath)
	if err != nil {
		return nil, nil, classifyFileReadError(remotePath, err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxFileEditTextBytes+1))
	if err != nil {
		return nil, nil, classifyFileReadError(remotePath, err)
	}
	if len(data) > maxFileEditTextBytes {
		return nil, nil, newToolError(CodeFileTooLarge,
			fmt.Sprintf("Remote file exceeds the %d-byte file-edit text limit: %s", maxFileEditTextBytes, remotePath), false)
	}
	return data, fi, nil
}

// FileRead reads a UTF-8 text file with its raw sha256 and mode. Secrets are
// redacted in Text when the connection enables redactSecrets; the hash always
// describes the raw bytes.
func (m *Manager) FileRead(ctx context.Context, remotePath, name string) (*FileReadResult, error) {
	cfg, key, validated, err := m.resolveFileEditTarget(remotePath, name)
	if err != nil {
		return nil, err
	}
	var data []byte
	var fi os.FileInfo
	err = m.withEditSftp(ctx, cfg, key, name, func(sc *sftp.Client) error {
		var rerr error
		data, fi, rerr = readRemoteEditFile(sc, validated)
		return rerr
	})
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(data) {
		return nil, newToolError(CodeFileNotUTF8,
			fmt.Sprintf("Remote file is not valid UTF-8 text (file-edit only handles UTF-8 text): %s", validated), false)
	}
	text := string(data)
	redacted := false
	if cfg.GetRedactSecrets() {
		red := RedactSensitiveOutput(text)
		redacted = red != text
		text = red
	}
	return &FileReadResult{
		Action:     "read",
		RemotePath: validated,
		Sha256:     hashHex(data),
		Mode:       formatFileMode(fi.Mode()),
		Size:       int64(len(data)),
		Text:       text,
		Redacted:   redacted,
	}, nil
}

// ReadRawFileForPreview returns the current raw UTF-8 content of a remote
// file for approval-preview diff generation. It applies the same connection,
// path-scope and size limits as file-edit read; callers fall back to a
// non-diff preview when the file does not exist or cannot be read.
func (m *Manager) ReadRawFileForPreview(ctx context.Context, remotePath, name string) (string, error) {
	cfg, key, validated, err := m.resolveFileEditTarget(remotePath, name)
	if err != nil {
		return "", err
	}
	var data []byte
	err = m.withEditSftp(ctx, cfg, key, name, func(sc *sftp.Client) error {
		var rerr error
		data, _, rerr = readRemoteEditFile(sc, validated)
		return rerr
	})
	if err != nil {
		return "", err
	}
	if !utf8.Valid(data) {
		return "", newToolError(CodeFileNotUTF8,
			fmt.Sprintf("Remote file is not valid UTF-8 text (file-edit only handles UTF-8 text): %s", validated), false)
	}
	return string(data), nil
}

func fileEditResult(action string, rec *fileEditRecord, backupPath string, reused bool) *FileEditResult {
	return &FileEditResult{
		Action:       action,
		ChangeID:     rec.ChangeID,
		RemotePath:   rec.RemotePath,
		BeforeSha256: rec.BeforeSha256,
		AfterSha256:  rec.AfterSha256,
		Mode:         rec.Mode,
		BackupPath:   backupPath,
		Created:      rec.Created,
		Reused:       reused,
	}
}

// findEditByKeyLocked resolves a previously committed write/replace for an
// idempotency key. Caller must hold m.fileMu.
func (m *Manager) findEditByKeyLocked(key, connKey, remotePath, ifSha, changeHash string) (*FileEditResult, bool, error) {
	for _, rec := range m.fileEdits {
		if rec.IdempotencyKey != key {
			continue
		}
		if rec.Connection != connKey || rec.RemotePath != remotePath || rec.InputSha256 != ifSha || rec.ChangeHash != changeHash {
			return nil, true, idempotencyConflictError(key)
		}
		return fileEditResult(rec.Action, rec, m.backupPath(rec), true), true, nil
	}
	return nil, false, nil
}

func writeRemoteTemp(sc *sftp.Client, tempPath string, data []byte) error {
	f, err := sc.OpenFile(tempPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return classifySftpError("upload", tempPath, tempPath, err)
	}
	if err := sc.Chmod(tempPath, 0o600); err != nil {
		f.Close()
		_ = sc.Remove(tempPath)
		return newToolError(CodeSFTPError, fmt.Sprintf("Cannot restrict permissions on temp file %s: %v", tempPath, err), false)
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		_ = sc.Remove(tempPath)
		return newToolError(CodeSFTPError, fmt.Sprintf("Cannot write temp file %s: %v", tempPath, err), false)
	}
	if err := f.Close(); err != nil {
		_ = sc.Remove(tempPath)
		return newToolError(CodeSFTPError, fmt.Sprintf("Cannot close temp file %s: %v", tempPath, err), false)
	}
	return nil
}

func verifyTargetState(sc *sftp.Client, remotePath, wantHash string, wantMode os.FileMode, stage string) error {
	data, fi, err := readRemoteEditFile(sc, remotePath)
	if err != nil {
		return err
	}
	actualHash := hashHex(data)
	actualMode := fi.Mode().Perm()
	if actualHash != wantHash || actualMode != wantMode {
		return withDetails(newToolError(CodeFileConflict,
			fmt.Sprintf("Target changed %s: expected sha256=%s mode=%s, found sha256=%s mode=%s",
				stage, wantHash, formatFileMode(wantMode), actualHash, formatFileMode(actualMode)), false),
			map[string]any{
				"remotePath":     remotePath,
				"expectedSha256": wantHash,
				"currentSha256":  actualHash,
				"expectedMode":   formatFileMode(wantMode),
				"currentMode":    formatFileMode(actualMode),
			})
	}
	return nil
}

func ensureTargetMissing(sc *sftp.Client, remotePath, stage string) error {
	_, err := sc.Lstat(remotePath)
	if err == nil {
		return withDetails(newToolError(CodeFileConflict,
			fmt.Sprintf("Target appeared %s: %s already exists", stage, remotePath), false),
			map[string]any{"remotePath": remotePath, "nextAction": "read the file and retry write with its ifSha256"})
	}
	if !isSFTPNotExist(err) {
		return classifyFileReadError(remotePath, err)
	}
	return nil
}

func isRenameUnsupported(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not supported") || strings.Contains(msg, "unsupported") || strings.Contains(msg, "posix-rename")
}

// commitRemoteFile writes newData to a same-directory temp file, verifies its
// hash, re-checks the target state (hash+mode, or absence when creating), then
// atomically renames. Any error after the rename request is sent reports
// REMOTE_STATE_UNKNOWN with details.
func (m *Manager) commitRemoteFile(sc *sftp.Client, remotePath, expectedBeforeHash string, expectedMode os.FileMode, newData []byte, changeID string, create bool) (string, error) {
	afterHash := hashHex(newData)
	tempPath := path.Join(path.Dir(remotePath), "."+path.Base(remotePath)+".2native-edit-"+changeID)
	if err := writeRemoteTemp(sc, tempPath, newData); err != nil {
		return "", err
	}
	ok := false
	defer func() {
		if !ok {
			_ = sc.Remove(tempPath)
		}
	}()
	tmpData, _, err := readRemoteEditFile(sc, tempPath)
	if err != nil {
		return "", err
	}
	if hashHex(tmpData) != afterHash {
		return "", newToolError(CodeSFTPError,
			fmt.Sprintf("Temp file verification failed for %s; target was not modified", remotePath), false)
	}
	if create {
		if err := ensureTargetMissing(sc, remotePath, "before create"); err != nil {
			return "", err
		}
	} else if err := verifyTargetState(sc, remotePath, expectedBeforeHash, expectedMode, "before commit"); err != nil {
		return "", err
	}
	if err := sc.Chmod(tempPath, expectedMode); err != nil {
		return "", newToolError(CodeSFTPError,
			fmt.Sprintf("Cannot set mode %s on temp file %s: %v", formatFileMode(expectedMode), tempPath, err), false)
	}
	if err := sc.PosixRename(tempPath, remotePath); err != nil {
		if isRenameUnsupported(err) {
			return "", newToolError(CodeSFTPError,
				fmt.Sprintf("Remote server does not support atomic posix-rename; file was not modified: %v", err), false)
		}
		ok = true // do not remove temp: the rename may or may not have happened
		return "", withDetails(newToolError(CodeRemoteStateUnknown,
			fmt.Sprintf("Rename outcome unknown for %s: %v; verify the file sha256 before retrying", remotePath, err), false),
			map[string]any{
				"remotePath":     remotePath,
				"changeId":       changeID,
				"tempPath":       tempPath,
				"expectedSha256": afterHash,
				"nextAction":     "read the file or use rollback with changeId; do not blindly re-apply the edit",
			})
	}
	ok = true
	if err := verifyTargetState(sc, remotePath, afterHash, expectedMode, "after commit"); err != nil {
		return "", withDetails(newToolError(CodeRemoteStateUnknown,
			fmt.Sprintf("File was renamed but post-commit verification failed: %v", err), false),
			map[string]any{
				"remotePath":     remotePath,
				"changeId":       changeID,
				"expectedSha256": afterHash,
				"nextAction":     "read the file to confirm its state; use rollback with changeId if needed",
			})
	}
	return afterHash, nil
}

func rollbackCreatedOverSftp(sc *sftp.Client, remotePath string, rec *fileEditRecord, mode os.FileMode) (bool, error) {
	_, err := sc.Lstat(remotePath)
	if err != nil {
		if isSFTPNotExist(err) {
			// Missing is the desired restored state: either a previous rollback
			// won, or an uncertain create never landed.
			return rec.RolledBackAt != nil, nil
		}
		return false, classifyFileReadError(remotePath, err)
	}
	data, fi, err := readRemoteEditFile(sc, remotePath)
	if err != nil {
		return false, err
	}
	if hashHex(data) != rec.AfterSha256 || fi.Mode().Perm() != mode {
		return false, withDetails(newToolError(CodeFileConflict,
			fmt.Sprintf("Remote file changed after edit %q: expected sha256=%s mode=%s, found sha256=%s mode=%s; rollback refused",
				rec.ChangeID, rec.AfterSha256, rec.Mode, hashHex(data), formatFileMode(fi.Mode())), false),
			map[string]any{
				"remotePath":     remotePath,
				"changeId":       rec.ChangeID,
				"expectedSha256": rec.AfterSha256,
				"currentSha256":  hashHex(data),
			})
	}
	if err := sc.Remove(remotePath); err != nil {
		return false, newToolError(CodeSFTPError,
			fmt.Sprintf("Cannot remove created file %s during rollback: %v", remotePath, err), false)
	}
	return false, nil
}

func (m *Manager) rollbackExistingOverSftp(sc *sftp.Client, remotePath string, rec *fileEditRecord, mode os.FileMode, backup []byte, already *bool) error {
	data, fi, err := readRemoteEditFile(sc, remotePath)
	if err != nil {
		return err
	}
	currentHash := hashHex(data)
	if rec.RolledBackAt != nil && currentHash == rec.BeforeSha256 && fi.Mode().Perm() == mode {
		*already = true
		return nil
	}
	if currentHash != rec.AfterSha256 || fi.Mode().Perm() != mode {
		return withDetails(newToolError(CodeFileConflict,
			fmt.Sprintf("Remote file changed after edit %q: expected sha256=%s mode=%s, found sha256=%s mode=%s; rollback refused",
				rec.ChangeID, rec.AfterSha256, rec.Mode, currentHash, formatFileMode(fi.Mode())), false),
			map[string]any{
				"remotePath":     remotePath,
				"changeId":       rec.ChangeID,
				"expectedSha256": rec.AfterSha256,
				"currentSha256":  currentHash,
			})
	}
	_, err = m.commitRemoteFile(sc, remotePath, rec.AfterSha256, mode, backup, randomID("rb"), false)
	return err
}

// FileRollback restores the backup recorded for changeID (or removes a file
// created by write), checking that the remote file still has the edit's
// after-hash and mode. Repeating rollback after it already succeeded is
// idempotent when the remote still matches the restored state.
func (m *Manager) FileRollback(ctx context.Context, remotePath, changeID, name string) (*FileEditResult, error) {
	if strings.TrimSpace(changeID) == "" {
		return nil, newToolError(CodeCommandValidationFailed, "changeId is required for rollback", false)
	}
	cfg, key, validated, err := m.resolveFileEditTarget(remotePath, name)
	if err != nil {
		return nil, err
	}
	m.fileMu.Lock()
	defer m.fileMu.Unlock()
	rec, ok := m.fileEdits[changeID]
	if !ok {
		return nil, newToolError(CodeCommandValidationFailed,
			fmt.Sprintf("changeId %q was not found (backups expire after %s or a different --state-dir is in use)", changeID, fileBackupTTL), false)
	}
	if rec.Connection != key || rec.RemotePath != validated {
		return nil, newToolError(CodeCommandValidationFailed,
			fmt.Sprintf("changeId %q belongs to a different connection or remote path", changeID), false)
	}
	mode := os.FileMode(0)
	if _, err := fmt.Sscanf(rec.Mode, "%o", &mode); err != nil {
		mode = 0o600
	}
	var backup []byte
	if !rec.Created {
		backup, err = m.readFileBackupLocked(rec)
		if err != nil {
			return nil, err
		}
		if hashHex(backup) != rec.BeforeSha256 {
			return nil, newToolError(CodeFileConflict,
				fmt.Sprintf("Local backup for change %q failed its sha256 check; refusing to restore it", changeID), false)
		}
	}
	already := false
	err = m.withEditSftp(ctx, cfg, key, name, func(sc *sftp.Client) error {
		if rec.Created {
			var a bool
			var rerr error
			a, rerr = rollbackCreatedOverSftp(sc, validated, rec, mode)
			already = a
			return rerr
		}
		var a bool
		rerr := m.rollbackExistingOverSftp(sc, validated, rec, mode, backup, &a)
		already = a
		return rerr
	})
	if err != nil {
		return nil, err
	}
	if !already {
		now := time.Now()
		rec.RolledBackAt = &now
		if err := m.persistFileEditsLocked(); err != nil {
			logger.Warn("Could not persist file-edit rollback state: %v", err)
		}
	}
	result := fileEditResult("rollback", rec, m.backupPath(rec), already)
	// For rollback the "before" is the edited hash and "after" is the
	// restored state; rename the fields so the result describes the rollback.
	result.BeforeSha256, result.AfterSha256 = rec.AfterSha256, rec.BeforeSha256
	result.RolledBack = true
	if rec.Created {
		result.AfterSha256 = ""
		result.Deleted = true
	}
	return result, nil
}
