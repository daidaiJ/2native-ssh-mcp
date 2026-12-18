package manager

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"2native-ssh-mcp/internal/config"
)

type fakeSftpOpts struct {
	maxSessions int
	closeFirst  int
}

func startFakeSftpServer(t *testing.T, opts fakeSftpOpts) string {
	t.Helper()
	srv := newFakeSSHServerConfig(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var closeFirst atomic.Int32
	closeFirst.Store(int32(opts.closeFirst))
	go acceptFakeSSH(ln, srv, opts, &closeFirst)
	return ln.Addr().String()
}

func newFakeSSHServerConfig(t *testing.T) *ssh.ServerConfig {
	t.Helper()
	signer, err := ssh.ParsePrivateKey([]byte(testHostKeyPEM))
	if err != nil {
		t.Fatalf("parse test host key: %v", err)
	}
	srv := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if c.User() == "tester" && string(pass) == "secret" {
				return nil, nil
			}
			return nil, errors.New("invalid credentials")
		},
	}
	srv.AddHostKey(signer)
	return srv
}

func acceptFakeSSH(ln net.Listener, srv *ssh.ServerConfig, opts fakeSftpOpts, closeFirst *atomic.Int32) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go handleFakeSSHConn(conn, srv, opts, closeFirst)
	}
}

func handleFakeSSHConn(conn net.Conn, srv *ssh.ServerConfig, opts fakeSftpOpts, closeFirst *atomic.Int32) {
	sconn, chans, reqs, err := ssh.NewServerConn(conn, srv)
	if err != nil {
		_ = conn.Close()
		return
	}
	defer sconn.Close()
	go ssh.DiscardRequests(reqs)
	var active atomic.Int32
	for newCh := range chans {
		if newCh.ChannelType() != "session" {
			_ = newCh.Reject(ssh.UnknownChannelType, "unsupported")
			continue
		}
		if opts.maxSessions > 0 && int(active.Add(1)) > opts.maxSessions {
			active.Add(-1)
			_ = newCh.Reject(ssh.ResourceShortage, "open failed")
			continue
		}
		ch, chReqs, err := newCh.Accept()
		if err != nil {
			active.Add(-1)
			continue
		}
		go serveFakeSftpSession(ch, chReqs, &active, closeFirst)
	}
}

func serveFakeSftpSession(ch ssh.Channel, reqs <-chan *ssh.Request, active, closeFirst *atomic.Int32) {
	defer active.Add(-1)
	defer ch.Close()
	for req := range reqs {
		if req.Type != "subsystem" || !isSftpSubsystem(req.Payload) {
			_ = req.Reply(false, nil)
			continue
		}
		if closeFirst.Add(-1) >= 0 {
			_ = req.Reply(true, nil)
			_ = ch.Close()
			return
		}
		_ = req.Reply(true, nil)
		srv, err := sftp.NewServer(ch)
		if err != nil {
			return
		}
		_ = srv.Serve()
		_ = srv.Close()
		return
	}
}

func isSftpSubsystem(payload []byte) bool {
	if len(payload) < 4 {
		return false
	}
	n := binary.BigEndian.Uint32(payload[:4])
	return int(n)+4 <= len(payload) && string(payload[4:4+n]) == "sftp"
}

func dialFakeSftpSSH(t *testing.T, addr string) *ssh.Client {
	t.Helper()
	client, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
		User:            "tester",
		Auth:            []ssh.AuthMethod{ssh.Password("secret")},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		t.Fatalf("dial fake ssh: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func newFakeSftpConfig(t *testing.T, addr, name string) *config.SSHConfig {
	t.Helper()
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := parsePort(portStr)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.SSHConfig{
		Name:         name,
		Host:         host,
		Port:         port,
		Username:     "tester",
		Password:     "secret",
		HostKeyCheck: "none",
	}
	if err := cfg.Normalize(); err != nil {
		t.Fatalf("normalize config: %v", err)
	}
	return cfg
}

func parsePort(s string) (int, error) {
	var n int
	_, err := fmt.Sscanf(s, "%d", &n)
	return n, err
}

// startSilentTCPServer accepts TCP connections and sends nothing, holding an
// SSH client in its handshake until the client cancels or its deadline fires.
func startSilentTCPServer(t *testing.T) (string, <-chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	accepted := make(chan struct{}, 4)
	var mu sync.Mutex
	var conns []net.Conn
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
	})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()
			select {
			case accepted <- struct{}{}:
			default:
			}
			go func(c net.Conn) {
				_, _ = io.Copy(io.Discard, c)
			}(conn)
		}
	}()
	return ln.Addr().String(), accepted
}

func fakeOpConfig() *config.SSHConfig {
	return &config.SSHConfig{SftpConcurrency: 4, SftpChunkSize: 32 * 1024}
}

func TestSftpOpPoolReusesIdleCapsIdleAndCloses(t *testing.T) {
	addr := startFakeSftpServer(t, fakeSftpOpts{})
	sshClient := dialFakeSftpSSH(t, addr)
	pool := newSftpOpPool(sshClient)
	ctx := context.Background()
	cfg := fakeOpConfig()

	c1, reused, err := pool.acquire(ctx, cfg, false, false)
	if err != nil || reused {
		t.Fatalf("first acquire: reused=%v err=%v", reused, err)
	}
	if _, err := c1.Stat("."); err != nil {
		t.Fatalf("sftp channel not usable: %v", err)
	}
	pool.put(c1, true)
	pool.mu.Lock()
	idle := len(pool.idle)
	pool.mu.Unlock()
	if idle != 1 {
		t.Fatalf("idle after put = %d, want 1", idle)
	}
	c2, reused, err := pool.acquire(ctx, cfg, false, false)
	if err != nil || !reused || c2 != c1 {
		t.Fatalf("expected reused c1: reused=%v same=%v err=%v", reused, c2 == c1, err)
	}
	pool.put(c2, true)

	// Idle cap: two more fresh channels, only two entries may remain idle and
	// the extra put is closed.
	extra := make([]*sftp.Client, 0, 2)
	for range 2 {
		c, _, err := pool.acquire(ctx, cfg, false, true)
		if err != nil {
			t.Fatalf("fresh acquire: %v", err)
		}
		extra = append(extra, c)
	}
	pool.put(extra[0], true)
	pool.put(extra[1], true)
	pool.mu.Lock()
	idle = len(pool.idle)
	pool.mu.Unlock()
	if idle != sftpOpIdleLimit {
		t.Fatalf("idle cap not enforced: got %d", idle)
	}
	// A third healthy put must be closed immediately.
	c5, _, err := pool.acquire(ctx, cfg, false, true)
	if err != nil {
		t.Fatalf("third fresh acquire: %v", err)
	}
	pool.put(c5, true)
	if _, err := c5.Stat("."); err == nil {
		t.Fatal("channel over the idle cap must be closed")
	}

	pool.closeAll()
	pool.mu.Lock()
	closed := pool.closed
	idle = len(pool.idle)
	pool.mu.Unlock()
	if !closed || idle != 0 {
		t.Fatalf("closeAll left closed=%v idle=%d", closed, idle)
	}
}

func TestSftpOpPoolIdleTTLClosesChannel(t *testing.T) {
	addr := startFakeSftpServer(t, fakeSftpOpts{})
	sshClient := dialFakeSftpSSH(t, addr)
	pool := newSftpOpPool(sshClient)
	pool.idleTTL = 40 * time.Millisecond
	cfg := fakeOpConfig()
	c, _, err := pool.acquire(context.Background(), cfg, false, true)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	pool.put(c, true)
	deadline := time.Now().Add(2 * time.Second)
	for {
		pool.mu.Lock()
		n := len(pool.idle)
		pool.mu.Unlock()
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("idle channel did not expire, idle=%d", n)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := c.Stat("."); err == nil {
		t.Fatal("expired idle channel must be closed")
	}
}

func TestSftpOpPoolPendingCapAndSharedFallback(t *testing.T) {
	addr := startFakeSftpServer(t, fakeSftpOpts{})
	sshClient := dialFakeSftpSSH(t, addr)
	cfg := newFakeSftpConfig(t, addr, "fake")
	m, err := New(map[string]*config.SSHConfig{"fake": cfg}, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.DisconnectAll)

	poolKey := sftpOpPoolKey("fake", cfg)
	pool := m.sftpOpPoolFor(poolKey, sshClient)
	pool.mu.Lock()
	pool.pending = maxPendingSftpOperations
	pool.mu.Unlock()

	ctx := context.Background()
	if _, _, err := pool.acquire(ctx, cfg, false, true); !errors.Is(err, errSftpChannelUnavailable) {
		t.Fatalf("acquire at pending cap error = %v, want errSftpChannelUnavailable", err)
	}
	pool.mu.Lock()
	pending := pool.pending
	pool.mu.Unlock()
	if pending != maxPendingSftpOperations {
		t.Fatalf("pending changed at cap: %d", pending)
	}

	shared, err := sftp.NewClient(sshClient, sftpClientOptions(cfg, false)...)
	if err != nil {
		t.Fatalf("shared client: %v", err)
	}
	defer shared.Close()
	var fallback atomic.Bool
	var got *sftp.Client
	err = m.withSftpOpOrShared(ctx, shared, sshClient, poolKey, cfg, sftpOpSpec{idempotent: true}, &fallback,
		func(c *sftp.Client) error {
			got = c
			return nil
		})
	if err != nil {
		t.Fatalf("fallback operation failed: %v", err)
	}
	if !fallback.Load() || got != shared {
		t.Fatalf("expected shared-client fallback: fallback=%v gotShared=%v", fallback.Load(), got == shared)
	}
}

func TestSftpOpCancellationIsolation(t *testing.T) {
	addr := startFakeSftpServer(t, fakeSftpOpts{})
	sshClient := dialFakeSftpSSH(t, addr)
	cfg := newFakeSftpConfig(t, addr, "fake")
	m, err := New(map[string]*config.SSHConfig{"fake": cfg}, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.DisconnectAll)
	poolKey := sftpOpPoolKey("fake", cfg)

	ctxA, cancelA := context.WithCancel(context.Background())
	started := make(chan struct{})
	var canceledClient *sftp.Client
	doneA := make(chan error, 1)
	go func() {
		doneA <- m.withSftpOp(ctxA, sshClient, poolKey, cfg, sftpOpSpec{idempotent: true}, func(c *sftp.Client) error {
			canceledClient = c
			close(started)
			<-ctxA.Done()
			return ctxA.Err()
		})
	}()
	<-started

	// A concurrent operation must complete while A is cancelled.
	ctxB := context.Background()
	doneB := make(chan error, 1)
	go func() {
		doneB <- m.withSftpOp(ctxB, sshClient, poolKey, cfg, sftpOpSpec{idempotent: true}, func(c *sftp.Client) error {
			_, err := c.Stat(".")
			return err
		})
	}()
	cancelA()
	if err := <-doneA; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled operation returned %v, want context.Canceled", err)
	}
	if err := <-doneB; err != nil {
		t.Fatalf("concurrent operation must survive cancellation: %v", err)
	}
	if canceledClient == nil {
		t.Fatal("canceled operation did not receive a channel")
	}
	if _, err := canceledClient.Stat("."); err == nil {
		t.Fatal("cancelled borrowed channel must be closed")
	}
	// The underlying SSH connection stays usable for later operations.
	if err := m.withSftpOp(context.Background(), sshClient, poolKey, cfg, sftpOpSpec{}, func(c *sftp.Client) error {
		_, err := c.Stat(".")
		return err
	}); err != nil {
		t.Fatalf("ssh connection unusable after cancellation: %v", err)
	}
	pool := m.sftpOpPoolFor(poolKey, sshClient)
	pool.mu.Lock()
	pending := pool.pending
	pool.mu.Unlock()
	if pending != 0 {
		t.Fatalf("pending opens leaked after cancellation: %d", pending)
	}
}

func TestSftpOpRetriesBrokenIdleOnceForIdempotent(t *testing.T) {
	addr := startFakeSftpServer(t, fakeSftpOpts{})
	sshClient := dialFakeSftpSSH(t, addr)
	cfg := newFakeSftpConfig(t, addr, "fake")
	m, err := New(map[string]*config.SSHConfig{"fake": cfg}, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.DisconnectAll)
	poolKey := sftpOpPoolKey("fake", cfg)
	pool := m.sftpOpPoolFor(poolKey, sshClient)

	dead, _, err := pool.acquire(context.Background(), cfg, false, true)
	if err != nil {
		t.Fatalf("open idle channel: %v", err)
	}
	_ = dead.Close()
	pool.put(dead, true)

	attempts := 0
	err = m.withSftpOp(context.Background(), sshClient, poolKey, cfg, sftpOpSpec{idempotent: true}, func(c *sftp.Client) error {
		attempts++
		if c == dead {
			_, err := c.Stat(".")
			return err
		}
		_, err := c.Stat(".")
		return err
	})
	if err != nil {
		t.Fatalf("idempotent retry on fresh channel failed: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2 (broken idle + fresh retry)", attempts)
	}
}

func TestSftpOpBrokenIdleNotRetriedForNonIdempotent(t *testing.T) {
	addr := startFakeSftpServer(t, fakeSftpOpts{})
	sshClient := dialFakeSftpSSH(t, addr)
	cfg := newFakeSftpConfig(t, addr, "fake")
	m, err := New(map[string]*config.SSHConfig{"fake": cfg}, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.DisconnectAll)
	poolKey := sftpOpPoolKey("fake", cfg)
	pool := m.sftpOpPoolFor(poolKey, sshClient)

	dead, _, err := pool.acquire(context.Background(), cfg, false, true)
	if err != nil {
		t.Fatalf("open idle channel: %v", err)
	}
	_ = dead.Close()
	pool.put(dead, true)

	attempts := 0
	err = m.withSftpOp(context.Background(), sshClient, poolKey, cfg, sftpOpSpec{idempotent: false}, func(c *sftp.Client) error {
		attempts++
		_, err := c.Stat(".")
		return err
	})
	if err == nil {
		t.Fatal("non-idempotent operation must not retry a broken idle channel")
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1", attempts)
	}
}

func TestAcquireUploadCopyClientFallsBackOnSessionLimit(t *testing.T) {
	addr := startFakeSftpServer(t, fakeSftpOpts{maxSessions: 1})
	cfg := newFakeSftpConfig(t, addr, "fake")
	cfg.SftpConcurrency = 4
	m, err := New(map[string]*config.SSHConfig{"fake": cfg}, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.DisconnectAll)

	ctx := context.Background()
	sshClient, tracker, err := m.dial(ctx, "fake", cfg)
	if err != nil {
		t.Fatalf("dial fake server: %v", err)
	}
	t.Cleanup(func() { _ = sshClient.Close() })
	if tracker == nil || tracker.lastReadTime().IsZero() {
		t.Fatal("dial must wrap the connection with traffic tracking")
	}
	base, err := m.openSftp(ctx, sshClient, cfg, false)
	if err != nil {
		t.Fatalf("open base sftp client: %v", err)
	}
	defer base.Close()

	copyClient, release, fallback, cwErr := m.acquireUploadCopyClient(ctx, sshClient, "fake", cfg, base)
	if cwErr != nil {
		t.Fatalf("channel rejection must fall back instead of failing: %v", cwErr)
	}
	if !fallback || copyClient != base {
		t.Fatalf("expected shared client fallback: fallback=%v sameBase=%v", fallback, copyClient == base)
	}
	release()
	if _, err := base.Stat("."); err != nil {
		t.Fatalf("shared client must remain usable after fallback: %v", err)
	}
}

func TestCollectLocalTransferTasksLimit(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a.bin", "b.bin", "c.bin"} {
		writeTestFile(t, dir+"/"+name, "x")
	}
	ctx := context.Background()
	if _, _, err := collectLocalTransferTasks(ctx, dir, "/remote", 2); !errors.Is(err, errDirectoryTransferLimit) {
		t.Fatalf("limit=2 error = %v, want errDirectoryTransferLimit", err)
	}
	tasks, total, err := collectLocalTransferTasks(ctx, dir, "/remote", 3)
	if err != nil {
		t.Fatalf("limit=3 unexpectedly failed: %v", err)
	}
	if len(tasks) != 3 || total != 3 {
		t.Fatalf("tasks=%d total=%d, want 3/3", len(tasks), total)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := collectLocalTransferTasks(canceled, dir, "/remote", 10); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled walk error = %v, want context.Canceled", err)
	}
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestConnectCanceledByReloadAndDisconnect(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cancel func(*Manager)
	}{
		{name: "reload-remove", cancel: func(m *Manager) { _, _ = m.ReloadConfigs(map[string]*config.SSHConfig{}, "") }},
		{name: "disconnect", cancel: func(m *Manager) { m.Disconnect("x") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr, accepted := startSilentTCPServer(t)
			cfg := newFakeSftpConfig(t, addr, "x")
			cfg.ConnectionTimeoutMs = 30000
			m, err := New(map[string]*config.SSHConfig{"x": cfg}, "")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(m.DisconnectAll)

			done := make(chan error, 1)
			go func() {
				done <- m.Connect(context.Background(), "x")
			}()
			select {
			case <-accepted:
			case <-time.After(3 * time.Second):
				t.Fatal("dial never reached the silent server")
			}
			tc.cancel(m)
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("canceled dial must return an error")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("canceled dial did not return promptly")
			}
			if m.IsConnected("x") {
				t.Fatal("canceled dial must not publish a connection")
			}
			m.mu.Lock()
			_, stillPending := m.pending["x"]
			_, hasClient := m.clients["x"]
			m.mu.Unlock()
			if stillPending || hasClient {
				t.Fatalf("canceled dial leaked state: pending=%v client=%v", stillPending, hasClient)
			}
		})
	}
}
