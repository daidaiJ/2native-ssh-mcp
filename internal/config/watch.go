package config

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"time"
)

// DefaultWatchInterval is how often WatchFile re-reads the config file to
// detect changes. Polling works on every platform and needs no extra
// dependency; config files are small, so reading one per interval is cheap.
const DefaultWatchInterval = time.Second

// FileDigest returns a content digest of the config file. Content rather
// than mtime is compared so same-second edits with the same size still
// trigger a reload.
func FileDigest(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// WatchFile calls onChange whenever the content digest of path changes from
// initialDigest and stays unchanged on the next tick. Requiring a stable
// second read avoids reloading from a truncated or half-written file. A read
// error (for example an editor's rename-based save or a temporarily deleted
// file) is retried on the next tick and does not call onChange; the next
// readable content triggers the reload. onChange runs synchronously on the
// watcher goroutine. Watching stops when ctx is done.
func WatchFile(ctx context.Context, path string, interval time.Duration, initialDigest string, onChange func()) {
	if interval <= 0 {
		interval = DefaultWatchInterval
	}
	last := initialDigest
	pending := ""
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			digest, err := FileDigest(path)
			if err != nil {
				pending = ""
				continue
			}
			if digest == last {
				pending = ""
				continue
			}
			if digest != pending {
				pending = digest
				continue
			}
			// Update before calling back so an invalid edit is
			// reported once and retried only after the file changes
			// again.
			pending = ""
			last = digest
			onChange()
		}
	}
}
