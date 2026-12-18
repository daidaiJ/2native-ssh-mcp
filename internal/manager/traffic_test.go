package manager

import (
	"errors"
	"net"
	"testing"
	"time"
)

func TestTrafficConnRecordsInboundReads(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	tracker := newTrafficConn(client)
	if !tracker.lastReadTime().IsZero() {
		t.Fatal("fresh tracker must have zero lastReadTime")
	}
	go func() {
		_, _ = server.Write([]byte("hello"))
	}()
	buf := make([]byte, 5)
	n, err := tracker.Read(buf)
	if err != nil || n != 5 {
		t.Fatalf("Read = %d, %v; want 5, nil", n, err)
	}
	if tracker.lastReadTime().IsZero() {
		t.Fatal("inbound bytes must update lastReadTime")
	}
}

func TestAwaitKeepaliveProbeReplyAndTrafficOutcomes(t *testing.T) {
	// A normal reply keeps the ready/idle path unchanged.
	p := &keepaliveProbe{result: make(chan error, 1), started: time.Now()}
	p.result <- nil
	if res, reply := awaitKeepaliveProbe(p, time.Second, nil); res != keepaliveAlive || !reply {
		t.Fatalf("reply nil = (%v, %v), want alive/reply", res, reply)
	}
	p = &keepaliveProbe{result: make(chan error, 1), started: time.Now()}
	p.result <- errors.New("keepalive rejected")
	if res, reply := awaitKeepaliveProbe(p, time.Second, nil); res != keepaliveDead || !reply {
		t.Fatalf("reply error = (%v, %v), want dead/reply", res, reply)
	}

	// No reply, but recent inbound server traffic: alive without completing
	// the probe request.
	tracker := &trafficConn{}
	p = &keepaliveProbe{result: make(chan error, 1), started: time.Now()}
	tracker.lastRead.Store(p.started.UnixNano())
	if res, reply := awaitKeepaliveProbe(p, 15*time.Millisecond, tracker); res != keepaliveAlive || reply {
		t.Fatalf("traffic timeout = (%v, %v), want alive/no-reply", res, reply)
	}

	// No reply and only stale traffic: unanswered.
	p = &keepaliveProbe{result: make(chan error, 1), started: time.Now()}
	tracker.lastRead.Store(p.started.Add(-time.Minute).UnixNano())
	if res, reply := awaitKeepaliveProbe(p, 15*time.Millisecond, tracker); res != keepaliveUnanswered || reply {
		t.Fatalf("stale traffic timeout = (%v, %v), want unanswered/no-reply", res, reply)
	}
}
