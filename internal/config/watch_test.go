package config

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWatchFileReloadsOnContentChange(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(`{"a":{"host":"h1","username":"u"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	digest, err := FileDigest(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fired := make(chan struct{}, 4)
	go WatchFile(ctx, path, 10*time.Millisecond, digest, func() { fired <- struct{}{} })
	time.Sleep(30 * time.Millisecond)
	// same size, same second edit must still be detected: content digest
	if err := os.WriteFile(path, []byte(`{"a":{"host":"h2","username":"u"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-fired:
	case <-time.After(2 * time.Second):
		t.Fatal("watcher did not fire after content change")
	}
	select {
	case <-fired:
		t.Fatal("watcher fired without another change")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestParseArgsHotReloadFlag(t *testing.T) {
	opts, err := ParseArgs(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !opts.HotReload {
		t.Fatal("hot reload should default to enabled")
	}
	opts, err = ParseArgs([]string{"--hot-reload=false"})
	if err != nil {
		t.Fatal(err)
	}
	if opts.HotReload {
		t.Fatal("--hot-reload=false must disable hot reload")
	}
}
