package manager

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"2native-ssh-mcp/internal/config"
)

const resumeSampleBytes = 32 * 1024

// uploadPartSuffix marks the in-progress remote side of an upload. It always
// lives in the same directory as the target so the final move is a same-filesystem
// rename, and the target itself is never truncated by a failed transfer.
const uploadPartSuffix = ".part"

// sftpPoolIdleTTL bounds how long an unused pooled SFTP client stays open.
const sftpPoolIdleTTL = 5 * time.Minute

// dedicatedPoolTag marks SFTP pool keys whose client runs over a dedicated
// SSH connection (sftpDedicatedConn) instead of the shared one.
const dedicatedPoolTag = "#ded"

// sftpAliveProbeTimeout bounds the keepalive probe on a pooled dedicated
// connection before reuse.
const sftpAliveProbeTimeout = 5 * time.Second

// maxSftpPacket is the practical SFTP packet ceiling: an SFTP request must
// fit in one SSH session-channel data message, and OpenSSH advertises 32 KiB
// there, so pkg/sftp rejects larger packets outright. Larger configured
// sftpChunkSize values clamp to this.
const maxSftpPacket = 32 * 1024

// TransferResult summarizes a completed file transfer.
type TransferResult struct {
	Action     string        `json:"action"`
	LocalPath  string        `json:"localPath"`
	RemotePath string        `json:"remotePath"`
	Bytes      int64         `json:"bytes"`
	Elapsed    time.Duration `json:"-"`
	SpeedBps   float64       `json:"speedBps"`
	Percent    float64       `json:"percent"`
	// Skipped is true when the destination already matches the source
	// (same size and mtime) and the transfer was skipped.
	Skipped bool `json:"skipped,omitempty"`
	// Resumed is true when the transfer continued from an existing partial
	// destination; ResumedFrom is the byte offset it started at.
	Resumed     bool  `json:"resumed,omitempty"`
	ResumedFrom int64 `json:"resumedFrom,omitempty"`
	// Checksum is the sha256 agreed by both sides after a single-file
	// transfer; ChecksumStatus is "verified" or "unverified" (the remote has
	// no sha256sum). Directory transfers leave both empty.
	Checksum       string `json:"checksum,omitempty"`
	ChecksumStatus string `json:"checksumStatus,omitempty"`
	// ElapsedS is the wall time in seconds (rounded to 3 decimals) — a
	// universal unit that agents read without conversion. The raw duration
	// stays available in-process via Elapsed.
	ElapsedS float64 `json:"elapsedS"`
	// Directory aggregates: how many per-file entries were deduplicated or
	// resumed. Zero (omitted) means every file was freshly transferred.
	SkippedFiles int `json:"skippedFiles,omitempty"`
	ResumedFiles int `json:"resumedFiles,omitempty"`
	// Files is the transferred file count in directory mode; Failed lists
	// per-file errors as "<rel path>: <error>".
	Files  int      `json:"files,omitempty"`
	Failed []string `json:"failed,omitempty"`
	// FallbackShared is true when a channel needed for a separate SFTP
	// session was rejected or unavailable and the transfer continued on the
	// already-open shared SFTP client (with sequential writes for uploads).
	FallbackShared bool `json:"fallbackShared,omitempty"`
	// ConnectionIdentity is populated only when the call omitted
	// connectionName and the default connection served it, so the agent can
	// see which host actually received the files.
	ConnectionIdentity
}

// ProgressFunc reports transfer progress. total is -1 when the size is
// unknown.
type ProgressFunc func(done, total int64)

// TransferFile uploads or downloads a file. Uploads are atomic: data goes to
// <remote>.part in the target directory and is renamed into place only after
// the byte count is verified, so a failed transfer never truncates the
// target. Transfers are deduplicated (skipped when the destination already
// matches) and resumed from an existing .part unless force is set.
// sftpTimeoutMs bounds time *without progress*, not the total duration, so a
// large but healthy transfer is not cut off.
func (m *Manager) TransferFile(ctx context.Context, action, localPath, remotePath, name string, force bool, progress ProgressFunc) (*TransferResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg, err := m.getConfig(name)
	if err != nil {
		return nil, err
	}
	key := m.resolveName(name)
	m.beginOp(key)
	defer m.endOp(key)
	if cfg.TransportMode == "shell" {
		return nil, newToolError(CodeUnsupportedInShellMode,
			"Current bastion shell mode does not support SFTP upload/download.", false)
	}

	var validatedLocal, validatedRemote string
	if action == "upload" {
		validatedLocal, err = m.validateLocalPath(localPath, name, "read")
	} else {
		validatedLocal, err = m.validateLocalPath(localPath, name, "write")
	}
	if err != nil {
		return nil, err
	}
	validatedRemote, err = m.validateRemotePath(remotePath, name)
	if err != nil {
		return nil, err
	}

	client, err := m.EnsureConnected(ctx, name)
	if err != nil {
		return nil, err
	}

	// Idle-on-progress watchdog: the timeout resets on every progress tick,
	// so it aborts stalled transfers instead of capping total duration.
	sftpTimeout := time.Duration(cfg.SftpTimeoutMs) * time.Millisecond
	tctx, cancel := context.WithCancel(ctx)
	defer cancel()
	watchdog := time.AfterFunc(sftpTimeout, cancel)
	defer watchdog.Stop()
	progress = idleProgress(progress, watchdog, sftpTimeout)

	sftpClient, backing, err := m.acquireSftp(tctx, client, key, cfg, false)
	if err != nil {
		return nil, err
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

	var result *TransferResult
	switch {
	case action == "upload" && isLocalDir(validatedLocal):
		result, err = m.uploadDirectory(tctx, sftpClient, backing, key, validatedLocal, validatedRemote, cfg, force, progress)
	case action == "download":
		if fi, statErr := sftpClient.Stat(validatedRemote); statErr == nil && fi.IsDir() {
			result, err = m.downloadDirectory(tctx, sftpClient, backing, key, validatedRemote, validatedLocal, cfg, force, progress)
		} else {
			result, err = m.download(tctx, sftpClient, validatedRemote, validatedLocal, cfg, force, progress)
		}
	default:
		result, err = m.upload(tctx, sftpClient, backing, key, validatedLocal, validatedRemote, cfg, force, progress)
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctxToolError(ctx, CodeOperationTimeout, "File transfer cancelled")
		}
		if tctx.Err() != nil {
			return nil, ctxToolError(tctx, CodeOperationTimeout,
				fmt.Sprintf("File transfer aborted: no progress for %dms (idle timeout)", sftpTimeout.Milliseconds()))
		}
		return nil, err
	}
	succeeded = true

	// Content integrity for single-file transfers: sha256 both sides after
	// the copy. A remote without sha256sum marks the result "unverified"
	// rather than failing it; a mismatch is a hard error. The exec runs over
	// the connection that wrote the file (dedicated when enabled), so the
	// written bytes are what gets verified.
	if result.Files == 0 && !result.Skipped && cfg.GetSftpVerifyChecksum() {
		sum, status, cerr := m.verifyTransferChecksum(tctx, backing, action, validatedLocal, validatedRemote)
		if cerr != nil {
			return nil, cerr
		}
		result.Checksum, result.ChecksumStatus = sum, status
	}

	m.Touch(key, DefaultKeepAliveDuration)
	return result, nil
}

// isSFTPNotExist reports whether an SFTP error means the path is absent.
func isSFTPNotExist(err error) bool {
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	var statusErr *sftp.StatusError
	return errors.As(err, &statusErr) && statusErr.Code == uint32(sftp.ErrSSHFxNoSuchFile)
}

// newFileMode returns the conservative mode for a newly created file:
// executable files keep their execute bit (0755), everything else is 0600.
func newFileMode(executable bool) os.FileMode {
	if executable {
		return 0o755
	}
	return 0o600
}

// lstatRemoteExisting returns the remote path's Lstat info, rejecting a
// symlink so a transfer never replaces or follows a link silently. A missing
// path returns (nil, false, nil).
func lstatRemoteExisting(sftpClient *sftp.Client, path, what string) (os.FileInfo, bool, error) {
	fi, err := sftpClient.Lstat(path)
	if err != nil {
		if isSFTPNotExist(err) {
			return nil, false, nil
		}
		return nil, false, classifySftpError("upload", path, path, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return nil, false, newToolError(CodeSFTPError,
			fmt.Sprintf("Refusing to %s symlink path %s; replace the link with a regular file explicitly or choose another path", what, path), false)
	}
	return fi, true, nil
}

func isLocalDir(path string) bool {
	if fi, err := os.Stat(path); err == nil {
		return fi.IsDir()
	}
	return false
}

// sha256File returns the hex sha256 of a local file.
func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// verifyTransferChecksum hashes the local file and runs sha256sum on the
// remote over a fresh exec channel. A remote without the tool yields
// "unverified"; a mismatch is a hard, retriable error.
func (m *Manager) verifyTransferChecksum(ctx context.Context, client *ssh.Client, action, localPath, remotePath string) (string, string, error) {
	localSum, err := sha256File(localPath)
	if err != nil {
		return "", "", newToolError(CodeLocalFileReadFailed,
			fmt.Sprintf("Checksum verification failed: cannot read %s: %v", localPath, err), false)
	}
	script := fmt.Sprintf("sha256sum -- %s 2>/dev/null | awk '{print $1}'", shellQuote(remotePath))
	out, err := m.runDetachedExec(ctx, client, script, 60*time.Second)
	remoteSum := strings.TrimSpace(out)
	if err != nil || len(remoteSum) != 64 {
		return "", "unverified", nil
	}
	if remoteSum != localSum {
		return "", "", newToolError(CodeSFTPError,
			fmt.Sprintf("Checksum mismatch after %s: local sha256=%s remote sha256=%s — the transfer did not land intact; re-run with force",
				action, localSum, remoteSum), true)
	}
	return localSum, "verified", nil
}

// transferTask is one file inside a directory transfer, with its path
// relative to the transfer root (slash-separated, for both sides).
type transferTask struct {
	local  string
	remote string
	rel    string
	size   int64
}

// directoryTransferOutcome is one file's contribution to a directory
// transfer. A skipped file moves no bytes but still counts as complete.
type directoryTransferOutcome struct {
	bytes   int64
	skipped bool
	resumed bool
}

// directoryTransferSummary aggregates a directory transfer. done is the
// progress denominator: bytes of completed files, including skipped ones.
type directoryTransferSummary struct {
	transferred int64
	done        int64
	files       int
	skipped     int
	resumed     int
	failed      []string
}

// directoryTransferState is the shared accumulator for concurrent files.
// progressMu orders "add bytes + report" so concurrent files cannot deliver a
// smaller progress value after a larger one; mu guards the result counters.
type directoryTransferState struct {
	mu          sync.Mutex
	progressMu  sync.Mutex
	done        atomic.Int64
	transferred int64
	files       int
	skipped     int
	resumed     int
	failed      []string
}

func (s *directoryTransferState) reportProgress(delta, total int64, progress ProgressFunc) {
	if delta == 0 {
		return
	}
	s.progressMu.Lock()
	completed := s.done.Add(delta)
	if progress != nil {
		progress(completed, total)
	}
	s.progressMu.Unlock()
}

// record folds one file's outcome into the summary and reports whether the
// file was skipped (which needs a separate progress tick).
func (s *directoryTransferState) record(t transferTask, out directoryTransferOutcome, err error) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.failed = append(s.failed, fmt.Sprintf("%s: %v", t.rel, err))
		return false
	}
	s.files++
	s.transferred += out.bytes
	if out.resumed {
		s.resumed++
	}
	if out.skipped {
		s.skipped++
		return true
	}
	return false
}

func (s *directoryTransferState) runTask(ctx context.Context, t transferTask, total int64, progress ProgressFunc,
	task func(context.Context, transferTask, ProgressFunc) (directoryTransferOutcome, error)) {

	var last int64
	tracked := func(n, _ int64) {
		delta := n - last
		if delta == 0 {
			return
		}
		last = n
		s.reportProgress(delta, total, progress)
	}
	out, err := task(ctx, t, tracked)
	if s.record(t, out, err) {
		// A skipped file emits no per-file progress ticks.
		s.reportProgress(t.size, total, progress)
	}
}

func (s *directoryTransferState) summary() directoryTransferSummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	failed := append([]string(nil), s.failed...)
	// Worker completion order is not deterministic; a stable failure list
	// keeps the result readable across runs.
	sort.Strings(failed)
	return directoryTransferSummary{
		transferred: s.transferred,
		done:        s.done.Load(),
		files:       s.files,
		skipped:     s.skipped,
		resumed:     s.resumed,
		failed:      failed,
	}
}

// runDirectoryTransfer moves tasks with at most workers files in flight.
// Per-file failures are recorded against the relative path and never abort
// the remaining files. Directory transfers are latency-bound when a tree has
// many small files (each file costs several SFTP round trips), so moving a
// few at once is the difference between minutes and seconds on a slow link.
func runDirectoryTransfer(ctx context.Context, tasks []transferTask, workers int, total int64, progress ProgressFunc,
	task func(context.Context, transferTask, ProgressFunc) (directoryTransferOutcome, error)) directoryTransferSummary {

	if len(tasks) == 0 {
		return directoryTransferSummary{}
	}
	workers = max(1, min(workers, len(tasks)))

	state := &directoryTransferState{}
	jobs := make(chan transferTask)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for t := range jobs {
				if ctx.Err() != nil {
					return
				}
				state.runTask(ctx, t, total, progress, task)
			}
		}()
	}

feed:
	for _, t := range tasks {
		select {
		case jobs <- t:
		case <-ctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()
	return state.summary()
}

// uploadDirectory transfers a local directory tree to remoteRoot, reusing the
// single-file upload path per entry (atomic .part + rename, dedup, resume).
// It returns an aggregate result; per-file failures are collected in Failed
// and do not abort the remaining files. Empty local directories are not
// recreated remotely.
func (m *Manager) uploadDirectory(ctx context.Context, sftpClient *sftp.Client, client *ssh.Client, key string,
	localRoot, remoteRoot string, cfg *config.SSHConfig, force bool, progress ProgressFunc) (*TransferResult, error) {

	start := time.Now()
	tasks, total, walkErr := collectLocalTransferTasks(ctx, localRoot, remoteRoot, maxDirectoryTransferTasks)
	if walkErr != nil {
		if ctx.Err() != nil {
			return nil, ctxToolError(ctx, CodeOperationTimeout, "File transfer cancelled")
		}
		if errors.Is(walkErr, errDirectoryTransferLimit) {
			return nil, directoryLimitError(true, maxDirectoryTransferTasks)
		}
		return nil, newToolError(CodeLocalFileReadFailed,
			fmt.Sprintf("Failed to walk local directory %s: %v", localRoot, walkErr), false)
	}
	if len(tasks) == 0 {
		return nil, newToolError(CodeLocalFileReadFailed,
			fmt.Sprintf("Local directory has no files to upload: %s", localRoot), false)
	}

	if err := sftpClient.MkdirAll(remoteRoot); err != nil {
		return nil, classifySftpError("upload", localRoot, remoteRoot, err)
	}

	poolKey := sftpOpPoolKey(key, cfg)
	var fallback atomic.Bool
	agg := runDirectoryTransfer(ctx, tasks, cfg.GetSftpFileConcurrency(), total, progress,
		func(ctx context.Context, t transferTask, prog ProgressFunc) (directoryTransferOutcome, error) {
			var outcome directoryTransferOutcome
			err := m.withSftpOpOrShared(ctx, sftpClient, client, poolKey, cfg, sftpOpSpec{idempotent: false}, &fallback,
				func(opClient *sftp.Client) error {
					if err := opClient.MkdirAll(posixDir(t.remote)); err != nil {
						return fmt.Errorf("create remote directory: %w", err)
					}
					up, err := m.upload(ctx, opClient, client, key, t.local, t.remote, cfg, force, prog)
					if err != nil {
						return err
					}
					if up.FallbackShared {
						fallback.Store(true)
					}
					outcome = directoryTransferOutcome{bytes: up.Bytes, skipped: up.Skipped, resumed: up.Resumed}
					return nil
				})
			return outcome, err
		})

	elapsed := time.Since(start)
	res := &TransferResult{
		Action:         "upload",
		LocalPath:      localRoot,
		RemotePath:     remoteRoot,
		Bytes:          agg.transferred,
		Elapsed:        elapsed,
		SpeedBps:       speed(agg.transferred, elapsed),
		Percent:        percent(agg.done, total),
		Files:          agg.files,
		SkippedFiles:   agg.skipped,
		ResumedFiles:   agg.resumed,
		FallbackShared: fallback.Load(),
	}
	if len(agg.failed) > 0 {
		res.Failed = agg.failed
	}
	return res, nil
}

// downloadDirectory transfers a remote directory tree to a local directory,
// mirroring uploadDirectory: per-file download path (temp + atomic rename,
// dedup), aggregate result, failures collected without aborting.
func (m *Manager) downloadDirectory(ctx context.Context, sftpClient *sftp.Client, client *ssh.Client, key string,
	remoteRoot, localRoot string, cfg *config.SSHConfig, force bool, progress ProgressFunc) (*TransferResult, error) {

	start := time.Now()
	tasks, total, walkErr := collectRemoteTransferTasks(ctx, sftpClient, remoteRoot, localRoot, maxDirectoryTransferTasks)
	if walkErr != nil {
		if ctx.Err() != nil {
			return nil, ctxToolError(ctx, CodeOperationTimeout, "File transfer cancelled")
		}
		if errors.Is(walkErr, errDirectoryTransferLimit) {
			return nil, directoryLimitError(false, maxDirectoryTransferTasks)
		}
		return nil, newToolError(CodeSFTPError,
			fmt.Sprintf("Failed to walk remote directory %s: %v", remoteRoot, walkErr), true)
	}
	if len(tasks) == 0 {
		return nil, newToolError(CodeSFTPError,
			fmt.Sprintf("Remote directory has no files to download: %s", remoteRoot), false)
	}

	if err := os.MkdirAll(localRoot, 0o755); err != nil {
		return nil, newToolError(CodeLocalFileWriteFailed,
			fmt.Sprintf("Failed to create local directory %s: %v", localRoot, err), false)
	}

	poolKey := sftpOpPoolKey(key, cfg)
	var fallback atomic.Bool
	agg := runDirectoryTransfer(ctx, tasks, cfg.GetSftpFileConcurrency(), total, progress,
		func(ctx context.Context, t transferTask, prog ProgressFunc) (directoryTransferOutcome, error) {
			var outcome directoryTransferOutcome
			err := m.withSftpOpOrShared(ctx, sftpClient, client, poolKey, cfg, sftpOpSpec{idempotent: true}, &fallback,
				func(opClient *sftp.Client) error {
					if err := os.MkdirAll(filepath.Dir(t.local), 0o755); err != nil {
						return fmt.Errorf("create local directory: %w", err)
					}
					down, err := m.download(ctx, opClient, t.remote, t.local, cfg, force, prog)
					if err != nil {
						return err
					}
					outcome = directoryTransferOutcome{bytes: down.Bytes, skipped: down.Skipped, resumed: down.Resumed}
					return nil
				})
			return outcome, err
		})

	elapsed := time.Since(start)
	res := &TransferResult{
		Action:         "download",
		LocalPath:      localRoot,
		RemotePath:     remoteRoot,
		Bytes:          agg.transferred,
		Elapsed:        elapsed,
		SpeedBps:       speed(agg.transferred, elapsed),
		Percent:        percent(agg.done, total),
		Files:          agg.files,
		SkippedFiles:   agg.skipped,
		ResumedFiles:   agg.resumed,
		FallbackShared: fallback.Load(),
	}
	if len(agg.failed) > 0 {
		res.Failed = agg.failed
	}
	return res, nil
}

// ctxDeadlineMs reports how long the context had been given, for error
// messages; 0 when unknown.
func ctxDeadlineMs(ctx context.Context) int64 {
	if deadline, ok := ctx.Deadline(); ok {
		return time.Until(deadline).Milliseconds()
	}
	return 0
}

var _ = ctxDeadlineMs // retained for future timeout messages

// idleProgress wraps progress so every callback also resets the no-progress
// watchdog.
func idleProgress(progress ProgressFunc, watchdog *time.Timer, idle time.Duration) ProgressFunc {
	return func(done, total int64) {
		watchdog.Reset(idle)
		if progress != nil {
			progress(done, total)
		}
	}
}

// sftpPoolEntry is a cached SFTP client for a connection.
type sftpPoolEntry struct {
	client *sftp.Client
	// ssh is the backing dedicated connection; non-nil only for entries
	// whose key contains dedicatedPoolTag. It is closed together with the
	// SFTP client.
	ssh   *ssh.Client
	timer *time.Timer
}

// acquireSftp returns an SFTP client for the connection, reusing a pooled one
// when available, plus the SSH connection backing it: the shared connection
// when sftpDedicatedConn is off, otherwise a dedicated connection fully owned
// by the SFTP pool. cw selects the concurrent-writes client (a separate client
// so pipelined, possibly hole-leaving writes never interleave with the
// resume-safe sequential client). The caller releases the client back into
// the pool via releaseSftp, or Closes it itself when the transfer failed.
func (m *Manager) acquireSftp(ctx context.Context, client *ssh.Client, key string, cfg *config.SSHConfig, cw bool) (*sftp.Client, *ssh.Client, error) {
	if cfg != nil && cfg.GetSftpDedicatedConn() {
		return m.acquireDedicatedSftp(ctx, key, cfg, cw)
	}
	poolKey := key
	if cw {
		poolKey += "#cw"
	}
	m.mu.Lock()
	if e, ok := m.sftpPool[poolKey]; ok {
		delete(m.sftpPool, poolKey)
		if e.timer != nil {
			e.timer.Stop()
		}
		m.mu.Unlock()
		return e.client, client, nil
	}
	m.mu.Unlock()
	sftpClient, err := m.openSftp(ctx, client, cfg, cw)
	if err != nil {
		if ctx.Err() != nil {
			return nil, client, ctxToolError(ctx, CodeOperationTimeout, "SFTP open timed out")
		}
		return nil, client, err
	}
	return sftpClient, client, nil
}

// acquireDedicatedSftp returns an SFTP client over its own SSH connection,
// for gateways that front sshd with a session-scoped overlay (shadow
// container) where files written over the reused shell/exec session are
// discarded when it ends. Dedicated clients are pooled under a key tagged
// with dedicatedPoolTag; both the SFTP client and the backing connection are
// closed on idle TTL or Disconnect.
func (m *Manager) acquireDedicatedSftp(ctx context.Context, key string, cfg *config.SSHConfig, cw bool) (*sftp.Client, *ssh.Client, error) {
	poolKey := key + dedicatedPoolTag
	if cw {
		poolKey += "#cw"
	}
	m.mu.Lock()
	if e, ok := m.sftpPool[poolKey]; ok {
		delete(m.sftpPool, poolKey)
		if e.timer != nil {
			e.timer.Stop()
		}
		m.mu.Unlock()
		// A dedicated connection parked past the idle TTL may have been
		// dropped by the gateway; probe before reuse and redial if dead so
		// the next transfer never inherits a stale connection.
		if e.ssh != nil && !sshAlive(e.ssh) {
			_ = e.client.Close()
			_ = e.ssh.Close()
			return m.acquireDedicatedSftp(ctx, key, cfg, cw)
		}
		return e.client, e.ssh, nil
	}
	m.mu.Unlock()
	sshClient, _, err := m.dial(ctx, key, cfg)
	if err != nil {
		return nil, nil, err
	}
	sftpClient, err := m.openSftp(ctx, sshClient, cfg, cw)
	if err != nil {
		sshClient.Close()
		return nil, nil, err
	}
	return sftpClient, sshClient, nil
}

// sshAlive reports whether the connection still responds to a keepalive
// request within sftpAliveProbeTimeout.
func sshAlive(c *ssh.Client) bool {
	done := make(chan error, 1)
	go func() {
		_, _, err := c.SendRequest("keepalive@openssh.com", true, nil)
		done <- err
	}()
	select {
	case err := <-done:
		return err == nil
	case <-time.After(sftpAliveProbeTimeout):
		return false
	}
}

// releaseSftp returns a healthy client to the connection's pool with an idle
// TTL; a duplicate or expired entry is closed. sshClient must be the backing
// connection returned by acquireSftp.
func (m *Manager) releaseSftp(key string, cfg *config.SSHConfig, cw bool, client *sftp.Client, sshClient *ssh.Client) {
	if client == nil {
		return
	}
	poolKey := key
	if cfg != nil && cfg.GetSftpDedicatedConn() {
		poolKey += dedicatedPoolTag
	}
	if cw {
		poolKey += "#cw"
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.sftpPool[poolKey]; exists {
		_ = client.Close()
		return
	}
	e := &sftpPoolEntry{client: client}
	if strings.Contains(poolKey, dedicatedPoolTag) {
		e.ssh = sshClient
	}
	e.timer = time.AfterFunc(sftpPoolIdleTTL, func() {
		m.mu.Lock()
		delete(m.sftpPool, poolKey)
		m.mu.Unlock()
		_ = client.Close()
		if e.ssh != nil {
			_ = e.ssh.Close()
		}
	})
	m.sftpPool[poolKey] = e
}

// sftpClientOptions builds the pkg/sftp options shared by every SFTP client
// opened over a connection (transfer, #cw, and per-operation channels).
func sftpClientOptions(cfg *config.SSHConfig, cw bool) []sftp.ClientOption {
	var opts []sftp.ClientOption
	if cw {
		opts = append(opts, sftp.UseConcurrentWrites(true))
	}
	if cfg != nil {
		// Bound the client's own read/write pipelining by the same
		// concurrency setting that sizes our copy workers, so a large
		// file has one in-flight budget instead of two.
		if cfg.SftpConcurrency > 0 {
			opts = append(opts, sftp.MaxConcurrentRequestsPerFile(cfg.SftpConcurrency))
		}
		if cfg.SftpChunkSize >= 1024 {
			maxPacket := cfg.SftpChunkSize
			if maxPacket > maxSftpPacket {
				maxPacket = maxSftpPacket
			}
			opts = append(opts, sftp.MaxPacket(maxPacket))
		}
	}
	return opts
}

// openSftp opens the SFTP subsystem, bounded by ctx. Concurrent writes are
// enabled only on the cw client: pkg/sftp may leave holes in a file after a
// failed concurrent write (pkg/sftp#472), which is acceptable for a fresh
// .part that is deleted on failure, but never for a resume-safe partial.
func (m *Manager) openSftp(ctx context.Context, client *ssh.Client, cfg *config.SSHConfig, cw bool) (*sftp.Client, error) {
	type result struct {
		client *sftp.Client
		err    error
	}
	ch := make(chan result, 1)
	var mu sync.Mutex
	aborted, sent := false, false
	go func() {
		c, err := sftp.NewClient(client, sftpClientOptions(cfg, cw)...)
		mu.Lock()
		defer mu.Unlock()
		if aborted {
			if c != nil {
				_ = c.Close()
			}
			return
		}
		ch <- result{c, err}
		sent = true
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			return nil, newToolError(CodeSFTPError,
				fmt.Sprintf("SFTP connection failed: %v", r.err), true)
		}
		if ctx.Err() != nil {
			_ = r.client.Close()
			return nil, ctxToolError(ctx, CodeOperationTimeout, "SFTP open timed out")
		}
		return r.client, nil
	case <-ctx.Done():
		mu.Lock()
		aborted = true
		wasSent := sent
		mu.Unlock()
		if wasSent {
			r := <-ch
			if r.client != nil {
				_ = r.client.Close()
			}
		}
		return nil, ctxToolError(ctx, CodeOperationTimeout, "SFTP open timed out")
	}
}

// classifySftpError maps a remote SFTP operation failure to a precise
// message: missing remote parent directory (upload), missing remote file
// (download), permission denied, or a generic fallback that keeps both
// paths. It never auto-creates directories; the message says so. pkg/sftp
// normalises NO_SUCH_FILE/PERMISSION_DENIED to os.ErrNotExist/os.ErrPermission,
// so both the stdlib forms and raw *sftp.StatusError are handled.
func classifySftpError(op, local, remote string, err error) error {
	var statusErr *sftp.StatusError
	noSuchFile := errors.Is(err, os.ErrNotExist)
	permission := errors.Is(err, os.ErrPermission)
	if errors.As(err, &statusErr) {
		switch statusErr.Code {
		case uint32(sftp.ErrSSHFxNoSuchFile):
			noSuchFile = true
		case uint32(sftp.ErrSSHFxPermissionDenied):
			permission = true
		}
	}
	switch {
	case noSuchFile:
		if op == "upload" {
			return newToolError(CodeSFTPError,
				fmt.Sprintf("Remote parent directory does not exist: %s (local file exists: %s). Create the directory first.", posixDir(remote), local), false)
		}
		return newToolError(CodeSFTPError,
			fmt.Sprintf("Remote file does not exist: %s", remote), false)
	case permission:
		return newToolError(CodeSFTPError,
			fmt.Sprintf("Remote permission denied: %s", remote), false)
	}
	return newToolError(CodeSFTPError,
		fmt.Sprintf("File %s failed: %v (local=%s remote=%s)", op, err, local, remote), true)
}

func (m *Manager) upload(ctx context.Context, sftpClient *sftp.Client, client *ssh.Client, key string,
	localPath, remotePath string, cfg *config.SSHConfig, force bool, progress ProgressFunc) (*TransferResult, error) {

	localFile, err := os.Open(localPath)
	if err != nil {
		return nil, newToolError(CodeLocalFileReadFailed,
			fmt.Sprintf("Failed to read local file: %v", err), false)
	}
	defer localFile.Close()

	localStat, err := localFile.Stat()
	if err != nil {
		return nil, newToolError(CodeLocalFileReadFailed,
			fmt.Sprintf("Failed to read local file: %v", err), false)
	}
	if localStat.IsDir() {
		return nil, newToolError(CodeLocalFileReadFailed,
			fmt.Sprintf("Local path is a directory, not a file: %s", localPath), false)
	}
	total := localStat.Size()
	localMtime := localStat.ModTime()
	partPath := remotePath + uploadPartSuffix

	start := time.Now()
	var done int64
	resumed := false
	var resumedFrom int64
	fallbackShared := false

	// The target is checked with Lstat first: a symlink is rejected instead
	// of being silently replaced by the atomic rename. An existing regular
	// file keeps its permission bits; a new file starts at 0600.
	remoteStat, remoteExisted, statErr := lstatRemoteExisting(sftpClient, remotePath, "overwrite remote")
	if statErr != nil {
		return nil, statErr
	}
	if remoteExisted && remoteStat.IsDir() {
		return nil, newToolError(CodeSFTPError,
			fmt.Sprintf("Remote path is a directory, not a file: %s", remotePath), false)
	}
	if _, _, err := lstatRemoteExisting(sftpClient, partPath, "write partial for"); err != nil {
		return nil, err
	}
	finalMode := os.FileMode(0o600)
	if remoteExisted {
		finalMode = remoteStat.Mode().Perm()
	}
	if remoteExisted && !force {
		remoteSize := remoteStat.Size()
		if remoteSize == total && remoteStat.ModTime().Unix() == localMtime.Unix() {
			_ = sftpClient.Remove(partPath) // best-effort: drop a stale .part
			return &TransferResult{
				Action:     "upload",
				LocalPath:  localPath,
				RemotePath: remotePath,
				Bytes:      0,
				Elapsed:    time.Since(start),
				Percent:    100,
				Skipped:    true,
			}, nil
		}
	}

	// Concurrent copy is used for large transfers; it never taints the
	// resume-safe prefix: writes only happen at/after the resume offset, so
	// a failed concurrent resume is truncated back to the confirmed prefix
	// (a failed concurrent FRESH write can leave holes anywhere, so that
	// .part is removed outright — pkg/sftp#472).
	chunkSize := cfg.SftpChunkSize
	concurrent := cfg.SftpConcurrency > 1 && total >= int64(cfg.SftpConcurrency)*int64(chunkSize)

	// Resume from an existing .part, never from the final target.
	if !force && total > 0 {
		if partStat, err := sftpClient.Stat(partPath); err == nil {
			partSize := partStat.Size()
			if partSize > 0 && partSize < total {
				if partRO, err := sftpClient.Open(partPath); err == nil {
					match := overlapMatches(localFile, partRO, partSize)
					partRO.Close()
					if match {
						copyClient := sftpClient
						copyWorkers := cfg.SftpConcurrency
						if concurrent {
							var release func()
							var cwErr error
							copyClient, release, fallbackShared, cwErr = m.acquireUploadCopyClient(ctx, client, key, cfg, sftpClient)
							if cwErr != nil {
								return nil, cwErr
							}
							if fallbackShared {
								copyWorkers = 1
							}
							defer release()
						}
						_ = copyClient.Chmod(partPath, 0o600)
						partFile, err := copyClient.OpenFile(partPath, os.O_WRONLY)
						if err == nil {
							done, err = copyFile(ctx, localFile, partFile, partSize, total,
								copyWorkers, chunkSize, offsetProgress(progress, partSize, total))
							partFile.Close()
							if err != nil {
								if concurrent {
									// Holes can only exist past the confirmed
									// prefix: cut back to it and keep the .part.
									if terr := copyClient.Truncate(partPath, partSize); terr != nil {
										_ = copyClient.Remove(partPath)
									}
								}
								return nil, newToolError(CodeSFTPError,
									fmt.Sprintf("File upload failed (partial kept at %s): %v", partPath, err), true)
							}
							resumed = true
							resumedFrom = partSize
						}
					}
				}
			}
		}
	}

	if !resumed {
		var partFile *sftp.File
		partFile, err = sftpClient.OpenFile(partPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
		if err != nil {
			return nil, classifySftpError("upload", localPath, partPath, err)
		}
		if err := sftpClient.Chmod(partPath, 0o600); err != nil {
			partFile.Close()
			_ = sftpClient.Remove(partPath)
			return nil, newToolError(CodeSFTPError,
				fmt.Sprintf("Upload failed: cannot restrict permissions on %s: %v", partPath, err), false)
		}
		copyWorkers := cfg.SftpConcurrency
		copyClient := sftpClient
		if concurrent {
			// A dedicated concurrent-writes client; released back to its own pool.
			var release func()
			var cwErr error
			copyClient, release, fallbackShared, cwErr = m.acquireUploadCopyClient(ctx, client, key, cfg, sftpClient)
			if cwErr != nil {
				partFile.Close()
				_ = sftpClient.Remove(partPath)
				return nil, cwErr
			}
			if fallbackShared {
				copyWorkers = 1
			}
			defer release()
		}
		done, err = copyFile(ctx, localFile, partFile, 0, total, copyWorkers, chunkSize, progress)
		partFile.Close()
		if err != nil {
			if concurrent {
				// Concurrent writes may leave holes: the partial is not
				// trustworthy, so drop it instead of resuming into it later.
				_ = copyClient.Remove(partPath)
			}
			return nil, newToolError(CodeSFTPError,
				fmt.Sprintf("File upload failed (partial at %s): %v", partPath, err), true)
		}
	}

	// The local file may have grown during the transfer; append the tail.
	tail, err := m.appendUploadTail(ctx, sftpClient, localFile, partPath, total)
	if err != nil {
		return nil, err
	}
	done += tail

	// Byte-count assertion: a short read must never pass as success and must
	// never be renamed into place.
	localSize := total
	if st, statErr := localFile.Stat(); statErr == nil {
		localSize = st.Size()
	}
	partStat, statErr := sftpClient.Stat(partPath)
	if statErr != nil {
		return nil, newToolError(CodeSFTPError,
			fmt.Sprintf("File upload failed: cannot verify the partial at %s: %v", partPath, statErr), true)
	}
	if partStat.Size() != localSize {
		return nil, newToolError(CodeSFTPError,
			fmt.Sprintf("Upload size mismatch: local=%d uploaded=%d (short transfer); the partial is kept at %s for resume",
				localSize, partStat.Size(), partPath), true)
	}

	if st, statErr := localFile.Stat(); statErr == nil {
		_ = sftpClient.Chtimes(partPath, st.ModTime(), st.ModTime())
	}
	// Apply the preserved target mode (or conservative 0600 for a new
	// file) before the atomic rename so the committed file never appears
	// with the server's default mode.
	if err := sftpClient.Chmod(partPath, finalMode); err != nil {
		return nil, newToolError(CodeSFTPError,
			fmt.Sprintf("Upload failed: cannot set mode %04o on %s: %v", finalMode, partPath, err), true)
	}

	// Atomic move into place. posix-rename@openssh.com replaces the target
	// without a clobber window; the plain rename fallback is used only when
	// the target does not exist (plain rename never overwrites).
	if err := sftpClient.PosixRename(partPath, remotePath); err != nil {
		if _, statErr := sftpClient.Stat(remotePath); statErr == nil {
			return nil, newToolError(CodeSFTPError,
				fmt.Sprintf("Uploaded data is in %s but the server does not support posix-rename over the existing target %s; move it into place manually",
					partPath, remotePath), false)
		}
		if renameErr := sftpClient.Rename(partPath, remotePath); renameErr != nil {
			return nil, newToolError(CodeSFTPError,
				fmt.Sprintf("Upload succeeded but could not move %s into place: %v", partPath, renameErr), true)
		}
	}

	elapsed := time.Since(start)
	return &TransferResult{
		Action:         "upload",
		LocalPath:      localPath,
		RemotePath:     remotePath,
		Bytes:          done,
		Elapsed:        elapsed,
		SpeedBps:       speed(done, elapsed),
		Percent:        percent(done+resumedFrom, total),
		Resumed:        resumed,
		ResumedFrom:    resumedFrom,
		FallbackShared: fallbackShared,
	}, nil
}

func (m *Manager) download(ctx context.Context, sftpClient *sftp.Client, remotePath, localPath string,
	cfg *config.SSHConfig, force bool, progress ProgressFunc) (*TransferResult, error) {

	remoteStat, err := sftpClient.Lstat(remotePath)
	if err != nil {
		return nil, classifySftpError("download", localPath, remotePath, err)
	}
	if remoteStat.Mode()&os.ModeSymlink != 0 {
		return nil, newToolError(CodeSFTPError,
			fmt.Sprintf("Refusing to download remote symlink %s; resolve the link target explicitly and request that regular file", remotePath), false)
	}
	if remoteStat.IsDir() {
		return nil, newToolError(CodeSFTPError,
			fmt.Sprintf("Remote path is a directory, not a file: %s", remotePath), false)
	}
	total := remoteStat.Size()
	remoteMtime := remoteStat.ModTime()

	localStat, localErr := os.Lstat(localPath)
	if localErr == nil && localStat.Mode()&os.ModeSymlink != 0 {
		return nil, newToolError(CodeLocalFileWriteFailed,
			fmt.Sprintf("Refusing to write through local symlink %s; replace the link with a regular file explicitly or choose another path", localPath), false)
	}
	if localErr == nil && localStat.IsDir() {
		return nil, newToolError(CodeLocalFileWriteFailed,
			fmt.Sprintf("Local path is a directory, not a file: %s", localPath), false)
	}
	localExisted := localErr == nil
	localMode := newFileMode(remoteStat.Mode().Perm()&0o111 != 0)
	if localExisted {
		localMode = localStat.Mode().Perm()
	}

	start := time.Now()

	if !force {
		if localExisted &&
			localStat.Size() == total && localStat.ModTime().Unix() == remoteMtime.Unix() {
			return &TransferResult{
				Action:     "download",
				LocalPath:  localPath,
				RemotePath: remotePath,
				Bytes:      0,
				Elapsed:    time.Since(start),
				Percent:    100,
				Skipped:    true,
			}, nil
		}
	}

	if !force {
		if localStat, err := os.Lstat(localPath); err == nil && localStat.Size() > 0 && localStat.Size() < total {
			if localRO, err := os.Open(localPath); err == nil {
				remoteRO, rerr := sftpClient.Open(remotePath)
				match := false
				if rerr == nil {
					match = overlapMatches(remoteRO, localRO, localStat.Size())
					remoteRO.Close()
				}
				localRO.Close()
				if match {
					localFile, err := os.OpenFile(localPath, os.O_WRONLY, 0)
					if err == nil {
						remoteFile, err := sftpClient.Open(remotePath)
						if err == nil {
							done, copyErr := copyFile(ctx, remoteFile, localFile, localStat.Size(), total,
								cfg.SftpConcurrency, cfg.SftpChunkSize, offsetProgress(progress, localStat.Size(), total))
							remoteFile.Close()
							localFile.Close()
							if copyErr != nil {
								return nil, newToolError(CodeSFTPError,
									fmt.Sprintf("File download failed: %v", copyErr), true)
							}
							_ = os.Chtimes(localPath, time.Now(), remoteMtime)
							elapsed := time.Since(start)
							return &TransferResult{
								Action:      "download",
								LocalPath:   localPath,
								RemotePath:  remotePath,
								Bytes:       done,
								Elapsed:     elapsed,
								SpeedBps:    speed(done, elapsed),
								Percent:     percent(done+localStat.Size(), total),
								Resumed:     true,
								ResumedFrom: localStat.Size(),
							}, nil
						}
						localFile.Close()
					}
				}
			}
		}
	}

	tempPath := fmt.Sprintf("%s.tmp-%d-%d", localPath, os.Getpid(), time.Now().UnixNano())
	tempFile, err := os.OpenFile(tempPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, newToolError(CodeLocalFileWriteFailed,
			fmt.Sprintf("Failed to save file: %v", err), false)
	}

	cleanup := func() {
		tempFile.Close()
		os.Remove(tempPath)
	}

	remoteFile, err := sftpClient.Open(remotePath)
	if err != nil {
		cleanup()
		return nil, classifySftpError("download", localPath, remotePath, err)
	}
	defer remoteFile.Close()

	done, err := copyRemoteToLocal(ctx, remoteFile, tempFile, total, cfg.SftpChunkSize, progress)
	if err != nil {
		cleanup()
		return nil, newToolError(CodeSFTPError,
			fmt.Sprintf("File download failed: %v", err), true)
	}

	tail, err := m.appendDownloadTail(ctx, sftpClient, remoteFile, tempFile, done)
	if err != nil {
		cleanup()
		return nil, err
	}
	done += tail

	// Byte-count assertion: the saved file must match the remote size exactly.
	if cur, statErr := sftpClient.Stat(remotePath); statErr == nil && cur.Size() != total {
		cleanup()
		return nil, newToolError(CodeSFTPError,
			fmt.Sprintf("Download size mismatch: remote grew or shrank during transfer (%d → %d bytes); retry", total, cur.Size()), true)
	}
	if fi, statErr := tempFile.Stat(); statErr == nil && fi.Size() != total {
		cleanup()
		return nil, newToolError(CodeSFTPError,
			fmt.Sprintf("Download size mismatch: expected %d bytes, saved %d (short transfer); retry", total, fi.Size()), true)
	}

	if err := tempFile.Close(); err != nil {
		os.Remove(tempPath)
		return nil, newToolError(CodeLocalFileWriteFailed,
			fmt.Sprintf("Failed to save file: %v", err), false)
	}
	if err := os.Chmod(tempPath, localMode); err != nil {
		os.Remove(tempPath)
		return nil, newToolError(CodeLocalFileWriteFailed,
			fmt.Sprintf("Failed to set mode %04o on %s: %v", localMode, localPath, err), false)
	}
	if err := os.Rename(tempPath, localPath); err != nil {
		os.Remove(tempPath)
		return nil, newToolError(CodeLocalFileWriteFailed,
			fmt.Sprintf("Failed to save file: %v", err), false)
	}
	_ = os.Chtimes(localPath, time.Now(), remoteMtime)

	elapsed := time.Since(start)
	return &TransferResult{
		Action:     "download",
		LocalPath:  localPath,
		RemotePath: remotePath,
		Bytes:      done,
		Elapsed:    elapsed,
		SpeedBps:   speed(done, elapsed),
		Percent:    percent(done, total),
	}, nil
}

func offsetProgress(progress ProgressFunc, offset, total int64) ProgressFunc {
	if progress == nil {
		return nil
	}
	return func(done, _ int64) {
		progress(done+offset, total)
	}
}

// copyRemoteToLocal downloads a file from its start. For files larger than
// one chunk it delegates to sftp.File.WriteTo, which keeps several reads in
// flight and writes the payload in order; the generic copy loop leaves just
// one request outstanding when a file is smaller than workers×chunk, which
// is the common size for config files and small artifacts on a high-latency
// link. Small files keep the plain loop: WriteTo stats the file first, and
// that round trip would be pure overhead for a single-packet read.
func copyRemoteToLocal(ctx context.Context, src *sftp.File, dst *os.File, total int64, chunkSize int, progress ProgressFunc) (int64, error) {
	if chunkSize <= 0 {
		chunkSize = 64 * 1024
	}
	if total <= int64(chunkSize) {
		return copySequential(ctx, src, dst, 0, total, chunkSize, progress)
	}
	pw := &progressWriter{ctx: ctx, w: dst, total: total, progress: progress}
	n, err := src.WriteTo(pw)
	if err == nil && total > 0 && n != total {
		return n, io.ErrUnexpectedEOF
	}
	return n, err
}

// progressWriter reports bytes as WriteTo drains the remote file. WriteTo
// feeds it from one goroutine, in order, so no lock is needed.
type progressWriter struct {
	ctx      context.Context
	w        io.Writer
	total    int64
	written  int64
	progress ProgressFunc
}

func (p *progressWriter) Write(b []byte) (int, error) {
	if err := p.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := p.w.Write(b)
	p.written += int64(n)
	if p.progress != nil {
		p.progress(p.written, p.total)
	}
	return n, err
}

func copyFile(ctx context.Context, src io.ReaderAt, dst io.WriterAt, start, total int64, workers, chunkSize int, progress ProgressFunc) (int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if chunkSize <= 0 {
		chunkSize = 64 * 1024
	}
	// Sequential only when there is a single chunk to move. A file with two
	// or more chunks benefits from overlapping round trips even when there
	// are fewer chunks than workers: the idle workers cost nothing, while
	// one round trip per chunk is the whole transfer time on a slow link.
	if total <= 0 || workers <= 1 || chunkSize <= 0 || total <= int64(chunkSize) {
		return copySequential(ctx, src, dst, start, total, chunkSize, progress)
	}
	return copyConcurrent(ctx, src, dst, start, total, workers, chunkSize, progress)
}

func copySequential(ctx context.Context, src io.ReaderAt, dst io.WriterAt, start, total int64, chunkSize int, progress ProgressFunc) (int64, error) {
	buf := make([]byte, chunkSize)
	offset := start
	var done int64
	for {
		if err := ctx.Err(); err != nil {
			return done, err
		}
		n, err := src.ReadAt(buf, offset)
		if n > 0 {
			if _, werr := dst.WriteAt(buf[:n], offset); werr != nil {
				return done, werr
			}
			offset += int64(n)
			done += int64(n)
			if progress != nil {
				progress(done, total)
			}
		}
		if err == io.EOF {
			return done, nil
		}
		if err != nil {
			return done, err
		}
	}
}

func copyConcurrent(ctx context.Context, src io.ReaderAt, dst io.WriterAt, start, total int64, workers, chunkSize int, progress ProgressFunc) (int64, error) {
	var done atomic.Int64
	var firstErr atomic.Value
	var next atomic.Int64
	var wg sync.WaitGroup
	next.Store(start)

	stop := context.AfterFunc(ctx, func() {
		if err := ctx.Err(); err != nil {
			firstErr.CompareAndSwap(nil, err)
		}
	})
	defer stop()

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, chunkSize)
			for {
				if firstErr.Load() != nil {
					return
				}
				offset := next.Add(int64(chunkSize)) - int64(chunkSize)
				if offset >= total {
					return
				}
				want := int64(chunkSize)
				if offset+want > total {
					want = total - offset
				}
				var got int
				for got < int(want) {
					if firstErr.Load() != nil {
						return
					}
					n, err := src.ReadAt(buf[got:want], offset+int64(got))
					if n > 0 {
						got += n
					}
					if err != nil {
						if err == io.EOF {
							break
						}
						firstErr.CompareAndSwap(nil, err)
						return
					}
					if n == 0 {
						firstErr.CompareAndSwap(nil, io.ErrUnexpectedEOF)
						return
					}
				}
				if got > 0 {
					if _, werr := dst.WriteAt(buf[:got], offset); werr != nil {
						firstErr.CompareAndSwap(nil, werr)
						return
					}
					done.Add(int64(got))
					if progress != nil {
						progress(done.Load(), total)
					}
				}
				if got < int(want) {
					return
				}
			}
		}()
	}
	wg.Wait()
	if e := firstErr.Load(); e != nil {
		return done.Load(), e.(error)
	}
	return done.Load(), nil
}

func (m *Manager) appendUploadTail(ctx context.Context, sftpClient *sftp.Client, localFile *os.File,
	remotePath string, sizeBefore int64) (int64, error) {

	currentSize, err := localFile.Stat()
	if err != nil || currentSize.Size() <= sizeBefore {
		return 0, nil
	}
	remoteStat, err := sftpClient.Stat(remotePath)
	if err != nil || remoteStat.Size() >= currentSize.Size() {
		return 0, nil
	}

	remoteFile, err := sftpClient.OpenFile(remotePath, os.O_WRONLY|os.O_APPEND)
	if err != nil {
		return 0, newToolError(CodeSFTPError, fmt.Sprintf("File upload failed: %v", err), true)
	}
	defer remoteFile.Close()

	n, err := copySequential(ctx, localFile, remoteFile, remoteStat.Size(), -1, 64*1024, nil)
	if err != nil {
		return n, newToolError(CodeSFTPError, fmt.Sprintf("File upload failed: %v", err), true)
	}
	return n, nil
}

func (m *Manager) appendDownloadTail(ctx context.Context, sftpClient *sftp.Client, remoteFile *sftp.File,
	tempFile *os.File, downloadedBytes int64) (int64, error) {

	remoteStat, err := sftpClient.Stat(remoteFile.Name())
	if err != nil || remoteStat.Size() <= downloadedBytes {
		return 0, nil
	}
	n, err := copySequential(ctx, remoteFile, tempFile, downloadedBytes, -1, 64*1024, nil)
	if err != nil {
		return n, newToolError(CodeSFTPError, fmt.Sprintf("File download failed: %v", err), true)
	}
	return n, nil
}

// overlapMatches checks that dst[0:size] looks like a prefix of src by
// comparing the first and last sample of the overlap. A mismatch means the
// destination is a different file and must not be resumed into.
func overlapMatches(src, dst io.ReaderAt, size int64) bool {
	if size <= 0 {
		return true
	}
	n := size
	if n > resumeSampleBytes {
		n = resumeSampleBytes
	}
	if !bytesEqualAt(src, dst, 0, int(n)) {
		return false
	}
	if size > n {
		if !bytesEqualAt(src, dst, size-n, int(n)) {
			return false
		}
	}
	return true
}

func bytesEqualAt(src, dst io.ReaderAt, off int64, n int) bool {
	a := make([]byte, n)
	b := make([]byte, n)
	if err := readFullAt(src, a, off); err != nil {
		return false
	}
	if err := readFullAt(dst, b, off); err != nil {
		return false
	}
	return bytes.Equal(a, b)
}

func readFullAt(r io.ReaderAt, buf []byte, off int64) error {
	got := 0
	for got < len(buf) {
		n, err := r.ReadAt(buf[got:], off+int64(got))
		got += n
		if err != nil {
			if err == io.EOF {
				if got == len(buf) {
					return nil
				}
				return io.ErrUnexpectedEOF
			}
			return err
		}
		if n == 0 {
			return io.ErrUnexpectedEOF
		}
	}
	return nil
}

func speed(bytes int64, elapsed time.Duration) float64 {
	if elapsed <= 0 {
		return 0
	}
	return float64(bytes) / elapsed.Seconds()
}

func percent(done, total int64) float64 {
	if total <= 0 {
		return 0
	}
	return float64(done) / float64(total) * 100
}
