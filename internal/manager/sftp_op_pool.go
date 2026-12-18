package manager

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"2native-ssh-mcp/internal/config"
	"2native-ssh-mcp/internal/logger"
)

const (
	// maxPendingSftpOperations bounds simultaneous channel opens per SSH
	// connection. Canceled opens still count until the SSH layer returns, so
	// a canceled dial cannot pile unbounded goroutines; once the cap is hit
	// callers fall back to the shared SFTP client.
	maxPendingSftpOperations = 4
	sftpOpIdleLimit          = 2
	sftpOpIdleTTL            = 60 * time.Second
)

// errSftpChannelUnavailable marks a failure to borrow or open a fresh
// operation channel (pool busy, session limit, channel rejection). Callers
// may safely rerun the same operation on the shared SFTP client because fn
// has not run yet.
var errSftpChannelUnavailable = errors.New("sftp operation channel unavailable")

type sftpOpChannel struct {
	client *sftp.Client
	timer  *time.Timer
}

// sftpOpPool is a bounded pool of short-lived SFTP channels over one SSH
// connection. Directory transfers borrow a channel per file so concurrent
// files no longer serialize on a single SFTP session; idle channels are
// capped and expire on a TTL.
type sftpOpPool struct {
	mu      sync.Mutex
	client  *ssh.Client
	idle    []*sftpOpChannel
	pending int
	closed  bool
	idleTTL time.Duration
}

func newSftpOpPool(client *ssh.Client) *sftpOpPool {
	return &sftpOpPool{client: client, idleTTL: sftpOpIdleTTL}
}

func (m *Manager) sftpOpPoolFor(poolKey string, sshClient *ssh.Client) *sftpOpPool {
	var stale *sftpOpPool
	m.mu.Lock()
	p := m.sftpOpPools[poolKey]
	if p != nil && p.client == sshClient {
		m.mu.Unlock()
		return p
	}
	stale = p
	p = newSftpOpPool(sshClient)
	m.sftpOpPools[poolKey] = p
	m.mu.Unlock()
	if stale != nil {
		stale.closeAll()
	}
	return p
}

func (p *sftpOpPool) takeIdle() *sftp.Client {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || len(p.idle) == 0 {
		return nil
	}
	last := len(p.idle) - 1
	entry := p.idle[last]
	p.idle[last] = nil
	p.idle = p.idle[:last]
	if entry.timer != nil {
		entry.timer.Stop()
	}
	return entry.client
}

// acquire borrows an idle channel when one is available (unless fresh is
// set), otherwise opens a new SFTP channel within the pending-open cap. The
// bool result reports whether an existing idle channel was reused, so the
// caller knows a broken channel can be retried once for idempotent work.
func (p *sftpOpPool) acquire(ctx context.Context, cfg *config.SSHConfig, cw, fresh bool) (*sftp.Client, bool, error) {
	if !fresh {
		if c := p.takeIdle(); c != nil {
			return c, true, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	p.mu.Lock()
	if p.closed || p.pending >= maxPendingSftpOperations {
		p.mu.Unlock()
		return nil, false, errSftpChannelUnavailable
	}
	p.pending++
	p.mu.Unlock()

	type opened struct {
		client *sftp.Client
		err    error
	}
	ch := make(chan opened, 1)
	var stateMu sync.Mutex
	aborted := false
	sent := false
	go func() {
		c, err := sftp.NewClient(p.client, sftpClientOptions(cfg, cw)...)
		p.mu.Lock()
		p.pending--
		p.mu.Unlock()
		stateMu.Lock()
		defer stateMu.Unlock()
		if aborted {
			if c != nil {
				_ = c.Close()
			}
			return
		}
		ch <- opened{client: c, err: err}
		sent = true
	}()

	select {
	case r := <-ch:
		if r.err != nil {
			return nil, false, r.err
		}
		if ctx.Err() != nil {
			_ = r.client.Close()
			return nil, false, ctx.Err()
		}
		return r.client, false, nil
	case <-ctx.Done():
		stateMu.Lock()
		aborted = true
		wasSent := sent
		stateMu.Unlock()
		if wasSent {
			r := <-ch
			if r.client != nil {
				_ = r.client.Close()
			}
		}
		return nil, false, ctx.Err()
	}
}

// put returns a channel to the idle pool or closes it when it is unhealthy,
// the pool is closed, or the idle cap/TTL is reached.
func (p *sftpOpPool) put(client *sftp.Client, healthy bool) {
	if client == nil {
		return
	}
	if !healthy {
		_ = client.Close()
		return
	}
	ttl := p.idleTTL
	if ttl <= 0 {
		ttl = sftpOpIdleTTL
	}
	p.mu.Lock()
	if p.closed || len(p.idle) >= sftpOpIdleLimit {
		p.mu.Unlock()
		_ = client.Close()
		return
	}
	entry := &sftpOpChannel{client: client}
	entry.timer = time.AfterFunc(ttl, func() {
		p.mu.Lock()
		idx := -1
		for i, e := range p.idle {
			if e == entry {
				idx = i
				break
			}
		}
		if idx >= 0 {
			p.idle = append(p.idle[:idx], p.idle[idx+1:]...)
		}
		p.mu.Unlock()
		if idx >= 0 {
			_ = client.Close()
		}
	})
	p.idle = append(p.idle, entry)
	p.mu.Unlock()
}

func (p *sftpOpPool) closeAll() {
	p.mu.Lock()
	p.closed = true
	idle := p.idle
	p.idle = nil
	for _, entry := range idle {
		if entry.timer != nil {
			entry.timer.Stop()
		}
	}
	p.mu.Unlock()
	for _, entry := range idle {
		_ = entry.client.Close()
	}
}

// sftpOpSpec selects the channel mode and retry policy for one operation.
// Only idempotent work (reads, listings, downloads) may retry once on a fresh
// channel when a reused idle channel turns out to be broken.
type sftpOpSpec struct {
	cw         bool
	idempotent bool
}

func (m *Manager) withSftpOp(ctx context.Context, sshClient *ssh.Client, poolKey string, cfg *config.SSHConfig, spec sftpOpSpec, fn func(*sftp.Client) error) error {
	if sshClient == nil {
		return errSftpChannelUnavailable
	}
	pool := m.sftpOpPoolFor(poolKey, sshClient)
	client, reused, err := pool.acquire(ctx, cfg, spec.cw, false)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: %v", errSftpChannelUnavailable, err)
	}

	finish := func(c *sftp.Client, opErr error) error {
		if ctx.Err() != nil {
			pool.put(c, false)
			if opErr != nil {
				return opErr
			}
			return ctx.Err()
		}
		if opErr == nil || !isSftpChannelBroken(opErr) {
			pool.put(c, true)
			return opErr
		}
		pool.put(c, false)
		return opErr
	}

	err = finish(client, fn(client))
	if err == nil || !reused || !spec.idempotent || ctx.Err() != nil || !isSftpChannelBroken(err) {
		return err
	}
	// A reused idle channel may have been dropped by the server; idempotent
	// operations get one attempt on a brand-new channel.
	fresh, _, freshErr := pool.acquire(ctx, cfg, spec.cw, true)
	if freshErr != nil {
		return err
	}
	return finish(fresh, fn(fresh))
}

// withSftpOpOrShared runs fn on a per-operation channel and, when no channel
// can be opened (server session limit or pool busy), reruns fn on the
// already-open shared SFTP client. fn must not have run when the acquire
// fails, which is guaranteed by withSftpOp returning errSftpChannelUnavailable
// only before invoking fn.
func (m *Manager) withSftpOpOrShared(ctx context.Context, shared *sftp.Client, sshClient *ssh.Client, poolKey string, cfg *config.SSHConfig, spec sftpOpSpec, fallback *atomic.Bool, fn func(*sftp.Client) error) error {
	err := m.withSftpOp(ctx, sshClient, poolKey, cfg, spec, fn)
	if err == nil || ctx.Err() != nil || !errors.Is(err, errSftpChannelUnavailable) {
		return err
	}
	if fallback != nil && fallback.CompareAndSwap(false, true) {
		logger.Info("SFTP operation channel unavailable for [%s]; using the shared SFTP client", poolKey)
	}
	return fn(shared)
}

// sftpOpPoolKey derives the operation-pool key for the backing connection:
// dedicated connections (sftpDedicatedConn) keep their own pool and never
// share channels with the shared connection.
func sftpOpPoolKey(key string, cfg *config.SSHConfig) string {
	if cfg != nil && cfg.GetSftpDedicatedConn() {
		return key + dedicatedPoolTag
	}
	return key
}

func isSftpChannelBroken(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	var statusErr *sftp.StatusError
	if errors.As(err, &statusErr) {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, marker := range []string{
		"eof", "connection lost", "session closed", "channel closed",
		"broken pipe", "use of closed network connection", "file already closed",
		"ssh: disconnect", "connection reset",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}
