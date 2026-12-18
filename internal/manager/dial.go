package manager

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/net/proxy"

	"2native-ssh-mcp/internal/config"
	"2native-ssh-mcp/internal/logger"
)

// dial establishes the SSH connection, optionally through a proxy. The
// context carries the per-request Elicitor (keyboard-interactive OTP
// prompts); it is read here and captured by the auth closures, never under
// the Manager lock: the handshake — and any human prompt inside it — runs
// without holding the connection table.
func (m *Manager) dial(ctx context.Context, key string, cfg *config.SSHConfig) (*ssh.Client, *trafficConn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return nil, nil, ctxDialError(ctx, key)
	}
	if cfg.Via != "" {
		return m.dialVia(ctx, key, cfg)
	}
	clientConfig, err := prepareClientConfig(cfg, ctx)
	if err != nil {
		return nil, nil, err
	}

	addr := net.JoinHostPort(cfg.Host, fmt.Sprintf("%d", cfg.Port))
	timeout := time.Duration(cfg.ConnectionTimeoutMs) * time.Millisecond

	conn, err := m.dialTCP(ctx, addr, cfg, timeout)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctxDialError(ctx, key)
		}
		return nil, nil, newToolError(CodeSSHConnectionFailed,
			fmt.Sprintf("SSH connection [%s] failed: %v", key, err), true)
	}
	// OS-level keepalive detects dead links so the heartbeat can react
	// instead of hanging on a half-open connection.
	if tcpConn, ok := conn.(*net.TCPConn); ok {
		_ = tcpConn.SetKeepAlive(true)
		_ = tcpConn.SetKeepAlivePeriod(time.Duration(cfg.KeepaliveIntervalMs) * time.Millisecond)
	}

	client, tracker, err := handshakeSSH(ctx, key, conn, addr, clientConfig, timeout)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctxDialError(ctx, key)
		}
		var te *ToolError
		if errors.As(err, &te) {
			return nil, nil, te
		}
		return nil, nil, newToolError(CodeSSHConnectionFailed,
			fmt.Sprintf("SSH connection [%s] failed: %v", key, err), true)
	}
	return client, tracker, nil
}

func ctxDialError(ctx context.Context, key string) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return newToolError(CodeSSHConnectionFailed,
			fmt.Sprintf("SSH connection [%s] failed: %v", key, ctx.Err()), true)
	}
	return newToolError(CodeCancelled, fmt.Sprintf("SSH connection [%s] cancelled", key), true)
}

// handshakeSSH completes the SSH handshake over conn. ssh.NewClientConn does
// not honor ClientConfig.Timeout during the handshake (golang/go#21941), so
// the conn gets a deadline and is closed if ctx cancels (for example when a
// hot reload or Disconnect supersedes an in-flight dial). The returned
// trafficConn lets the keepalive count any inbound server bytes as liveness.
func handshakeSSH(ctx context.Context, key string, conn net.Conn, addr string, clientConfig *ssh.ClientConfig, timeout time.Duration) (*ssh.Client, *trafficConn, error) {
	tracked := newTrafficConn(conn)
	_ = tracked.SetDeadline(time.Now().Add(timeout))
	stop := context.AfterFunc(ctx, func() { _ = tracked.Close() })
	sshConn, chans, reqs, err := ssh.NewClientConn(tracked, addr, clientConfig)
	stop()
	if ctx.Err() != nil {
		_ = tracked.Close()
		return nil, nil, ctxDialError(ctx, key)
	}
	if err != nil {
		_ = tracked.Close()
		return nil, nil, err
	}
	_ = tracked.SetDeadline(time.Time{})
	return ssh.NewClient(sshConn, chans, reqs), tracked, nil
}

// dialVia reaches the target through a jump host's direct-tcpip channel
// (OpenSSH ProxyJump semantics). The jump host is a normal managed
// connection — its own proxy, credentials, and 2FA apply to the outer
// handshake; the inner handshake over the tunnel uses only the target's
// config (user, auth, host key check, algorithms, timeout). Only the TCP
// layer changes: the returned client behaves like any direct connection.
func (m *Manager) dialVia(ctx context.Context, key string, cfg *config.SSHConfig) (*ssh.Client, *trafficConn, error) {
	viaKey := m.resolveName(cfg.Via)
	viaCfg := m.configSnapshot(viaKey)

	bastion, err := m.EnsureConnected(ctx, viaKey)
	if err != nil {
		te := AsToolError(err)
		return nil, nil, newToolError(CodeSSHConnectionFailed,
			fmt.Sprintf("SSH connection [%s] failed: jump host [%s] is unreachable: %s", key, viaKey, te.Message), te.Retriable)
	}

	clientConfig, err := prepareClientConfig(cfg, ctx)
	if err != nil {
		return nil, nil, err
	}

	addr := net.JoinHostPort(cfg.Host, fmt.Sprintf("%d", cfg.Port))
	logger.Info("Using ProxyJump for [%s] via [%s]", key, viaKey)

	conn, err := dialViaConn(ctx, bastion, addr)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctxDialError(ctx, key)
		}
		return nil, nil, newToolError(CodeSSHConnectionFailed,
			fmt.Sprintf("SSH connection [%s] failed: jump host [%s] could not open a channel to %s: %v", key, viaKey, addr, err), true)
	}

	timeout := time.Duration(cfg.ConnectionTimeoutMs) * time.Millisecond
	client, tracker, err := handshakeSSH(ctx, key, conn, addr, clientConfig, timeout)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctxDialError(ctx, key)
		}
		var te *ToolError
		if errors.As(err, &te) {
			return nil, nil, te
		}
		if strings.Contains(err.Error(), "unable to authenticate") {
			return nil, nil, newToolError(CodeSSHConnectionFailed,
				fmt.Sprintf("SSH connection [%s] failed: target authentication through jump host [%s] rejected: %v", key, viaKey, err), false)
		}
		return nil, nil, newToolError(CodeSSHConnectionFailed,
			fmt.Sprintf("SSH connection [%s] failed: handshake with %s through jump host [%s]: %v", key, addr, viaKey, err), true)
	}

	// A via target is itself a user of the jump host: keep the jump host's
	// idle timer from reaping the tunnel while this connection is open.
	if viaCfg != nil {
		m.Touch(viaKey, DefaultKeepAliveDuration)
	}
	return client, tracker, nil
}

// dialViaConn opens the direct-tcpip channel through the jump host, aborting
// the wait on ctx without closing the shared jump host.
func dialViaConn(ctx context.Context, bastion *ssh.Client, addr string) (net.Conn, error) {
	type result struct {
		conn net.Conn
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		conn, err := bastion.Dial("tcp", addr)
		if err == nil && ctx.Err() != nil {
			_ = conn.Close()
			conn, err = nil, ctx.Err()
		}
		ch <- result{conn: conn, err: err}
	}()
	select {
	case r := <-ch:
		return r.conn, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// prepareClientConfig assembles the ssh.ClientConfig for a target connection
// from its own credentials, host key policy, algorithms, and timeout (the
// elicitor/context feed the keyboard-interactive path).
func prepareClientConfig(cfg *config.SSHConfig, ctx context.Context) (*ssh.ClientConfig, error) {
	authMethods, err := buildAuthMethods(cfg, elicitorFromContext(ctx), ctx)
	if err != nil {
		return nil, err
	}
	if len(authMethods) == 0 {
		return nil, newToolError(CodeSSHAuthMissing,
			fmt.Sprintf("No valid authentication method provided for [%s] (agent, password, private key, or tryKeyboard)", cfg.Name), false)
	}

	hkcb, err := buildHostKeyCallback(cfg)
	if err != nil {
		return nil, newToolError(CodeSSHConnectionFailed,
			fmt.Sprintf("SSH connection [%s] failed: %v", cfg.Name, err), false)
	}
	clientConfig := &ssh.ClientConfig{
		User:            cfg.Username,
		Auth:            authMethods,
		HostKeyCallback: hkcb,
		Timeout:         time.Duration(cfg.ConnectionTimeoutMs) * time.Millisecond,
	}
	if cfg.Algorithms != nil {
		clientConfig.Config = ssh.Config{
			KeyExchanges: cfg.Algorithms.Kex,
			Ciphers:      cfg.Algorithms.Cipher,
			MACs:         cfg.Algorithms.Hmac,
		}
		clientConfig.HostKeyAlgorithms = cfg.Algorithms.ServerHostKey
	}
	return clientConfig, nil
}

// dialTCP opens the TCP connection, going through the configured proxy when
// present. Returns nil when no proxy is configured (direct dial).
func (m *Manager) dialTCP(ctx context.Context, addr string, cfg *config.SSHConfig, timeout time.Duration) (net.Conn, error) {
	proxyValue := cfg.Proxy
	if proxyValue == "" {
		proxyValue = cfg.SocksProxy
	}
	if proxyValue == "" {
		return (&net.Dialer{Timeout: timeout}).DialContext(ctx, "tcp", addr)
	}

	u, err := url.Parse(proxyValue)
	if err != nil {
		return nil, fmt.Errorf("invalid proxy URL: %v", err)
	}
	logger.Info("Using proxy for [%s]: %s", cfg.Name, redactProxyURL(u))

	switch u.Scheme {
	case "socks", "socks5":
		return socksProxyDial(ctx, u, addr)
	case "http", "https":
		return httpProxyDial(ctx, u, addr, timeout)
	default:
		return nil, fmt.Errorf("unsupported proxy protocol '%s'. Use socks://, socks5://, http://, or https://", u.Scheme)
	}
}

func socksProxyDial(ctx context.Context, u *url.URL, addr string) (net.Conn, error) {
	var auth *proxy.Auth
	if u.User != nil {
		auth = &proxy.Auth{User: u.User.Username()}
		if pass, ok := u.User.Password(); ok {
			auth.Password = pass
		}
	}
	dialer, err := proxy.SOCKS5("tcp", u.Host, auth, proxy.Direct)
	if err != nil {
		return nil, err
	}
	if cd, ok := dialer.(proxy.ContextDialer); ok {
		return cd.DialContext(ctx, "tcp", addr)
	}
	type result struct {
		conn net.Conn
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		conn, err := dialer.Dial("tcp", addr)
		if err == nil && ctx.Err() != nil {
			_ = conn.Close()
			conn, err = nil, ctx.Err()
		}
		ch <- result{conn: conn, err: err}
	}()
	select {
	case r := <-ch:
		return r.conn, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// bufferedConn preserves bytes buffered by the CONNECT response reader.
type bufferedConn struct {
	reader *bufio.Reader
	net.Conn
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

func httpProxyDial(ctx context.Context, u *url.URL, target string, timeout time.Duration) (net.Conn, error) {
	proxyAddr := u.Host
	if u.Port() == "" {
		if u.Scheme == "https" {
			proxyAddr += ":443"
		} else {
			proxyAddr += ":80"
		}
	}

	conn, err := (&net.Dialer{Timeout: timeout}).DialContext(ctx, "tcp", proxyAddr)
	if err != nil {
		return nil, err
	}
	cleanup := func() { _ = conn.Close() }
	stop := context.AfterFunc(ctx, cleanup)
	fail := func(err error) (net.Conn, error) {
		stop()
		cleanup()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(timeout))

	if u.Scheme == "https" {
		tlsConn := tls.Client(conn, &tls.Config{ServerName: u.Hostname()})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return fail(err)
		}
		conn = tlsConn
	}

	req := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\n", target, target)
	if u.User != nil {
		cred := base64.StdEncoding.EncodeToString([]byte(u.User.String()))
		req += "Proxy-Authorization: Basic " + cred + "\r\n"
	}
	req += "\r\n"

	if _, err := conn.Write([]byte(req)); err != nil {
		return fail(err)
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: "CONNECT"})
	if err != nil {
		return fail(err)
	}
	if resp.StatusCode != http.StatusOK {
		return fail(fmt.Errorf("HTTP proxy CONNECT failed with status %d", resp.StatusCode))
	}
	if ctx.Err() != nil || !stop() {
		cleanup()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, context.Canceled
	}
	_ = conn.SetDeadline(time.Time{})
	return &bufferedConn{reader: br, Conn: conn}, nil
}

// buildAuthMethods assembles the SSH auth methods in preference order. The
// elicitor (may be nil) and context feed the keyboard-interactive OTP path.
func buildAuthMethods(cfg *config.SSHConfig, elicitor Elicitor, ctx context.Context) ([]ssh.AuthMethod, error) {
	var methods []ssh.AuthMethod

	if cfg.PrivateKey != "" {
		signer, err := loadPrivateKey(cfg.PrivateKey, cfg.Passphrase)
		if err != nil {
			return nil, newToolError(CodeLocalFileReadFailed,
				fmt.Sprintf("Failed to read private key file for [%s]: %v", cfg.Name, err), false)
		}
		methods = append(methods, ssh.PublicKeys(signer))
		logger.Info("Using SSH private key authentication for [%s]", cfg.Name)
	}

	if cfg.Agent != "" {
		signers, err := agentSigners(cfg.Agent)
		if err != nil {
			return nil, newToolError(CodeSSHConnectionFailed,
				fmt.Sprintf("Failed to connect to SSH agent for [%s]: %v", cfg.Name, err), true)
		}
		methods = append(methods, ssh.PublicKeysCallback(func() ([]ssh.Signer, error) {
			return signers, nil
		}))
		logger.Info("Using SSH agent authentication for [%s]: %s", cfg.Name, cfg.Agent)
	}

	if cfg.Password != "" {
		methods = append(methods, ssh.Password(cfg.Password))
		logger.Info("Using password authentication for [%s]", cfg.Name)
	}

	if cfg.TryKeyboard {
		methods = append(methods, ssh.KeyboardInteractive(keyboardInteractive(cfg, elicitor, ctx)))
		logger.Info("Using keyboard-interactive authentication for [%s]", cfg.Name)
	}

	return methods, nil
}

// loadPrivateKey parses a PEM private key, optionally encrypted.
func loadPrivateKey(path, passphrase string) (ssh.Signer, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if passphrase != "" {
		return ssh.ParsePrivateKeyWithPassphrase(data, []byte(passphrase))
	}
	return ssh.ParsePrivateKey(data)
}

// agentSigners returns the signers from an SSH agent socket or Windows
// Pageant.
func agentSigners(agentPath string) ([]ssh.Signer, error) {
	var conn net.Conn
	var err error
	if agentPath == "pageant" {
		conn, err = pageantConn()
	} else {
		conn, err = net.Dial("unix", agentPath)
	}
	if err != nil {
		return nil, err
	}
	agentClient := agent.NewClient(conn)
	return agentClient.Signers()
}

func redactProxyURL(u *url.URL) string {
	redacted := *u
	if redacted.User != nil {
		redacted.User = url.UserPassword("***", "***")
	}
	return redacted.String()
}
