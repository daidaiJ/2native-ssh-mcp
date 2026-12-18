package manager

import (
	"context"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"2native-ssh-mcp/internal/config"
	"2native-ssh-mcp/internal/logger"
)

// acquireUploadCopyClient returns the SFTP client used for the bulk-copy
// phase of an upload. Large uploads prefer a dedicated concurrent-writes
// client; when the server rejects that extra channel (for example MaxSessions
// 1) or the channel pool is busy, the already-open base client is used with
// sequential writes instead of failing the whole upload.
func (m *Manager) acquireUploadCopyClient(ctx context.Context, client *ssh.Client, key string, cfg *config.SSHConfig, base *sftp.Client) (copyClient *sftp.Client, release func(), fallback bool, err error) {
	if cfg.SftpConcurrency <= 1 {
		return base, func() {}, false, nil
	}
	cwClient, cwBacking, cwErr := m.acquireSftp(ctx, client, key, cfg, true)
	if cwErr == nil {
		release = func() {
			if ctx.Err() == nil {
				m.releaseSftp(key, cfg, true, cwClient, cwBacking)
			} else {
				_ = cwClient.Close()
			}
		}
		return cwClient, release, false, nil
	}
	if ctx.Err() != nil {
		return nil, nil, false, ctxToolError(ctx, CodeOperationTimeout, "File transfer cancelled")
	}
	logger.Info("SFTP concurrent-writes channel for [%s] unavailable (%v); falling back to the shared SFTP client with sequential writes", key, cwErr)
	return base, func() {}, true, nil
}
