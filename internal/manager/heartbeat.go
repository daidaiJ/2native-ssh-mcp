package manager

import (
	"time"

	"golang.org/x/crypto/ssh"

	"2native-ssh-mcp/internal/config"
	"2native-ssh-mcp/internal/logger"
)

// keepaliveGrace is how long a keepalive may go unanswered before it counts
// as a failure, on top of the configured interval.
const keepaliveGrace = 5 * time.Second

// keepaliveOK reports whether a keepalive reply means the peer is alive.
// OpenSSH treats any reply as success; SSH_MSG_REQUEST_FAILURE (ok=false)
// is a normal reply, not a failure. Port of OpenSSH clientloop.c
// server_alive_check and Scylla sshtools serverAliveCheck (Apache-2.0,
// https://github.com/scylladb/go-sshtools/blob/master/keepalive.go).
func keepaliveOK(ok bool, err error) bool { return err == nil }

// keepaliveResult is the outcome of a single keepalive probe.
type keepaliveResult int

const (
	keepaliveAlive keepaliveResult = iota
	keepaliveUnanswered
	keepaliveDead
)

// keepaliveProbe is one in-flight keepalive request.
type keepaliveProbe struct {
	result      chan error
	started     time.Time
	windowStart time.Time
}

// launchKeepaliveProbe sends one keepalive request. SendRequest runs in a
// goroutine so a half-dead peer cannot block the whole SSH mux (Fuchsia
// fxbug.dev/47698). The buffered channel lets an abandoned probe exit when
// its reply finally arrives.
func launchKeepaliveProbe(client *ssh.Client) *keepaliveProbe {
	started := time.Now()
	p := &keepaliveProbe{result: make(chan error, 1), started: started, windowStart: started}
	go func() {
		_, _, err := client.SendRequest("keepalive@openssh.com", true, nil)
		p.result <- err
	}()
	return p
}

func probeResult(err error) keepaliveResult {
	if keepaliveOK(err == nil, err) {
		return keepaliveAlive
	}
	return keepaliveDead
}

// awaitKeepaliveProbe waits for a reply or the probe's grace deadline. On
// timeout, inbound traffic observed since the probe started (or within the
// trailing grace window for a probe left pending from an earlier round)
// counts as alive. gotReply reports whether the request itself finished; a
// traffic-only alive verdict leaves the probe in flight so the heartbeat
// never piles probes on the SSH mux.
func awaitKeepaliveProbe(p *keepaliveProbe, grace time.Duration, tracker *trafficConn) (keepaliveResult, bool) {
	wait := time.Until(p.started.Add(grace))
	if wait < 0 {
		wait = 0
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case err := <-p.result:
		return probeResult(err), true
	case <-timer.C:
		windowStart := p.windowStart
		if windowStart.IsZero() {
			windowStart = p.started
		}
		p.windowStart = time.Now()
		if tracker != nil {
			last := tracker.lastReadTime()
			if !last.IsZero() && !last.Before(windowStart) {
				return keepaliveAlive, false
			}
		}
		return keepaliveUnanswered, false
	}
}

// applyKeepaliveResult folds a probe outcome into the unanswered counter.
func applyKeepaliveResult(unanswered int, res keepaliveResult) int {
	if res == keepaliveAlive {
		return 0
	}
	return unanswered + 1
}

// startHeartbeat sends keepalive requests to detect dead connections. One
// probe is awaited before the next round starts, so a half-dead peer cannot
// pile requests on the SSH mux. A round counts as alive on any reply or, when
// the reply is late, on any inbound traffic in the same grace window: a busy
// or slow link that is still delivering data is not declared dead.
func (m *Manager) startHeartbeat(key string, client *ssh.Client, cfg *config.SSHConfig, tracker *trafficConn) {
	interval := time.Duration(cfg.KeepaliveIntervalMs) * time.Millisecond
	maxCount := cfg.KeepaliveCountMax
	grace := interval + keepaliveGrace
	go func() {
		timer := time.NewTimer(interval)
		defer timer.Stop()
		unanswered := 0
		var probe *keepaliveProbe
		for {
			<-timer.C
			m.mu.Lock()
			current := m.clients[key]
			m.mu.Unlock()
			if current != client {
				return
			}
			if probe == nil {
				probe = launchKeepaliveProbe(client)
			}
			res, gotReply := awaitKeepaliveProbe(probe, grace, tracker)
			if gotReply {
				probe = nil
			}
			unanswered = applyKeepaliveResult(unanswered, res)
			if unanswered >= maxCount {
				m.keepaliveFailed(key, client)
				return
			}
			timer.Reset(interval)
		}
	}()
}

// keepaliveFailed handles a connection whose keepalives have gone unanswered
// past the threshold. When a command is in flight the connection is only
// marked unhealthy so the running Wait() can fail with partial output;
// otherwise it is disconnected immediately.
func (m *Manager) keepaliveFailed(key string, client *ssh.Client) {
	m.mu.Lock()
	inFlight := m.inFlight[key]
	m.mu.Unlock()
	if inFlight > 0 {
		logger.Warn("Keepalive failed for [%s] while a command is in flight; marking unhealthy, will disconnect when it finishes", key)
		m.mu.Lock()
		m.unhealthy[key] = true
		m.mu.Unlock()
		return
	}
	logger.Info("Keepalive failed for [%s], invalidating connection", key)
	m.Disconnect(key)
}
