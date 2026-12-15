package manager

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/pkg/sftp"
)

// loadTargetForWrite reports whether the remote regular file exists and reads
// it, rejecting symlinks and non-regular paths. A missing target is not an
// error: write creates it.
func loadTargetForWrite(sc *sftp.Client, remotePath string) (bool, []byte, os.FileInfo, error) {
	fi, err := sc.Lstat(remotePath)
	if err != nil {
		if isSFTPNotExist(err) {
			return false, nil, nil, nil
		}
		return false, nil, nil, classifyFileReadError(remotePath, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return false, nil, nil, newToolError(CodeSFTPError,
			fmt.Sprintf("Refusing to edit remote symlink %s; resolve the link target explicitly", remotePath), false)
	}
	if fi.IsDir() || !fi.Mode().IsRegular() {
		return false, nil, nil, newToolError(CodeSFTPError,
			fmt.Sprintf("Remote path is not a regular file: %s", remotePath), false)
	}
	data, fi, err := readRemoteEditFile(sc, remotePath)
	if err != nil {
		return false, nil, nil, err
	}
	return true, data, fi, nil
}

func shaConflict(remotePath, message string, details map[string]any) error {
	if details == nil {
		details = map[string]any{}
	}
	details["remotePath"] = remotePath
	return withDetails(newToolError(CodeFileConflict, message, false), details)
}

func validateEditContent(content []byte) error {
	if !utf8.Valid(content) {
		return newToolError(CodeFileNotUTF8, "file-edit only handles valid UTF-8 text", false)
	}
	if len(content) > maxFileEditTextBytes {
		return withDetails(newToolError(CodeFileTooLarge,
			fmt.Sprintf("Content is %d bytes, exceeding the %d-byte file-edit text limit", len(content), maxFileEditTextBytes), false),
			map[string]any{"size": len(content), "limit": maxFileEditTextBytes})
	}
	return nil
}

// FileWrite creates or atomically replaces a UTF-8 text file. Overwriting an
// existing file requires ifSha256; creating a new file requires it to be
// omitted. Existing modes are preserved and new files start at 0600.
func (m *Manager) FileWrite(ctx context.Context, remotePath, ifSha, content, idempotencyKey, name string) (*FileEditResult, error) {
	if idempotencyKey != "" {
		if err := validateIdempotencyKey(idempotencyKey); err != nil {
			return nil, err
		}
	}
	data := []byte(content)
	if err := validateEditContent(data); err != nil {
		return nil, err
	}
	cfg, key, validated, err := m.resolveFileEditTarget(remotePath, name)
	if err != nil {
		return nil, err
	}
	ifSha, err = optionalSha256(ifSha, "ifSha256")
	if err != nil {
		return nil, err
	}
	changeHash := hashHex([]byte("write\x00" + content))

	m.fileMu.Lock()
	defer m.fileMu.Unlock()
	if idempotencyKey != "" {
		result, handled, err := m.findEditByKeyLocked(idempotencyKey, key, validated, ifSha, changeHash)
		if handled {
			return result, err
		}
	}
	changeID := randomID("edit")
	var rec *fileEditRecord
	err = m.withEditSftp(ctx, cfg, key, name, func(sc *sftp.Client) error {
		return m.applyWriteOverSftp(sc, key, validated, ifSha, data, changeHash, idempotencyKey, changeID, &rec)
	})
	if err != nil {
		return nil, err
	}
	return fileEditResult("write", rec, m.backupPath(rec), false), nil
}

func (m *Manager) applyWriteOverSftp(sc *sftp.Client, connKey, remotePath, ifSha string, data []byte, changeHash, idempotencyKey, changeID string, out **fileEditRecord) error {
	exists, before, fi, err := loadTargetForWrite(sc, remotePath)
	if err != nil {
		return err
	}
	if exists && !utf8.Valid(before) {
		return newToolError(CodeFileNotUTF8,
			fmt.Sprintf("Remote file is not valid UTF-8 text (file-edit only handles UTF-8 text): %s", remotePath), false)
	}
	beforeHash := ""
	mode := os.FileMode(0o600)
	if exists {
		beforeHash = hashHex(before)
		mode = fi.Mode().Perm()
		if ifSha == "" {
			return shaConflict(remotePath,
				fmt.Sprintf("Target already exists: %s; pass ifSha256 from read to overwrite it", remotePath),
				map[string]any{"currentSha256": beforeHash, "nextAction": "read the file, then retry write with ifSha256"})
		}
		if beforeHash != ifSha {
			return shaConflict(remotePath,
				fmt.Sprintf("Target changed since it was read: ifSha256=%s but current sha256=%s; re-read the file before writing", ifSha, beforeHash),
				map[string]any{"expectedSha256": ifSha, "currentSha256": beforeHash})
		}
	} else if ifSha != "" {
		return shaConflict(remotePath,
			fmt.Sprintf("Target does not exist but ifSha256=%s was provided; omit ifSha256 to create it", ifSha),
			map[string]any{"expectedSha256": ifSha, "nextAction": "omit ifSha256 to create a new file"})
	}
	rec := &fileEditRecord{
		Action:         "write",
		ChangeID:       changeID,
		Connection:     connKey,
		RemotePath:     remotePath,
		Mode:           formatFileMode(mode),
		Created:        !exists,
		BeforeSha256:   beforeHash,
		AfterSha256:    hashHex(data),
		BeforeSize:     int64(len(before)),
		IdempotencyKey: idempotencyKey,
		InputSha256:    ifSha,
		ChangeHash:     changeHash,
		CreatedAt:      time.Now(),
	}
	if err := m.saveFileEditLocked(rec, before); err != nil {
		return err
	}
	if _, err := m.commitRemoteFile(sc, remotePath, beforeHash, mode, data, changeID, !exists); err != nil {
		if AsToolError(err).Code != CodeRemoteStateUnknown {
			m.removeFileEditLocked(changeID)
		}
		return err
	}
	*out = rec
	return nil
}

// replaceExactText replaces oldText with newText only when oldText occurs
// exactly once in src. Zero or multiple matches return FILE_CONFLICT with the
// occurrence count so the caller can widen the context.
func replaceExactText(src []byte, oldText, newText string) ([]byte, error) {
	if oldText == "" {
		return nil, newToolError(CodeCommandValidationFailed, "oldText must not be empty", false)
	}
	text := string(src)
	count := strings.Count(text, oldText)
	if count != 1 {
		return nil, withDetails(newToolError(CodeFileConflict,
			fmt.Sprintf("oldText matched %d times; it must match exactly once", count), false),
			map[string]any{"occurrences": count})
	}
	return []byte(strings.Replace(text, oldText, newText, 1)), nil
}

// FileReplace atomically replaces a unique oldText occurrence in an existing
// UTF-8 file. ifSha256 is required so the edit is bound to the version read.
func (m *Manager) FileReplace(ctx context.Context, remotePath, ifSha, oldText, newText, idempotencyKey, name string) (*FileEditResult, error) {
	if oldText == "" {
		return nil, newToolError(CodeCommandValidationFailed, "oldText must not be empty for replace", false)
	}
	if !utf8.ValidString(oldText) || !utf8.ValidString(newText) {
		return nil, newToolError(CodeFileNotUTF8, "oldText and newText must be valid UTF-8 text", false)
	}
	if idempotencyKey != "" {
		if err := validateIdempotencyKey(idempotencyKey); err != nil {
			return nil, err
		}
	}
	cfg, key, validated, err := m.resolveFileEditTarget(remotePath, name)
	if err != nil {
		return nil, err
	}
	ifSha, err = requireSha256(ifSha, "ifSha256")
	if err != nil {
		return nil, err
	}
	changeHash := hashHex(fmt.Appendf(nil, "replace:%d:%s:%d:%s", len(oldText), oldText, len(newText), newText))

	m.fileMu.Lock()
	defer m.fileMu.Unlock()
	if idempotencyKey != "" {
		result, handled, err := m.findEditByKeyLocked(idempotencyKey, key, validated, ifSha, changeHash)
		if handled {
			return result, err
		}
	}
	changeID := randomID("edit")
	var rec *fileEditRecord
	err = m.withEditSftp(ctx, cfg, key, name, func(sc *sftp.Client) error {
		return m.applyReplaceOverSftp(sc, key, validated, ifSha, oldText, newText, changeHash, idempotencyKey, changeID, &rec)
	})
	if err != nil {
		return nil, err
	}
	return fileEditResult("replace", rec, m.backupPath(rec), false), nil
}

func (m *Manager) applyReplaceOverSftp(sc *sftp.Client, connKey, remotePath, ifSha, oldText, newText, changeHash, idempotencyKey, changeID string, out **fileEditRecord) error {
	before, fi, err := readRemoteEditFile(sc, remotePath)
	if err != nil {
		return err
	}
	beforeHash := hashHex(before)
	if beforeHash != ifSha {
		return shaConflict(remotePath,
			fmt.Sprintf("Target changed since it was read: ifSha256=%s but current sha256=%s; re-read the file and retry", ifSha, beforeHash),
			map[string]any{"expectedSha256": ifSha, "currentSha256": beforeHash})
	}
	if !utf8.Valid(before) {
		return newToolError(CodeFileNotUTF8,
			fmt.Sprintf("Remote file is not valid UTF-8 text (file-edit only handles UTF-8 text): %s", remotePath), false)
	}
	after, err := replaceExactText(before, oldText, newText)
	if err != nil {
		return err
	}
	if err := validateEditContent(after); err != nil {
		return err
	}
	mode := fi.Mode().Perm()
	rec := &fileEditRecord{
		Action:         "replace",
		ChangeID:       changeID,
		Connection:     connKey,
		RemotePath:     remotePath,
		Mode:           formatFileMode(mode),
		BeforeSha256:   beforeHash,
		AfterSha256:    hashHex(after),
		BeforeSize:     int64(len(before)),
		IdempotencyKey: idempotencyKey,
		InputSha256:    ifSha,
		ChangeHash:     changeHash,
		CreatedAt:      time.Now(),
	}
	if err := m.saveFileEditLocked(rec, before); err != nil {
		return err
	}
	if _, err := m.commitRemoteFile(sc, remotePath, beforeHash, mode, after, changeID, false); err != nil {
		if AsToolError(err).Code != CodeRemoteStateUnknown {
			m.removeFileEditLocked(changeID)
		}
		return err
	}
	*out = rec
	return nil
}
