package manager

import (
	"net"
	"sync/atomic"
	"time"
)

// trafficConn counts inbound bytes on the raw connection under the SSH
// handshake and mux. Keepalive treats any recent server traffic (channel
// data, window updates) as proof of life, not only a keepalive reply.
type trafficConn struct {
	net.Conn
	lastRead atomic.Int64 // UnixNano; zero means no bytes read yet
}

func newTrafficConn(conn net.Conn) *trafficConn {
	return &trafficConn{Conn: conn}
}

func (c *trafficConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.lastRead.Store(time.Now().UnixNano())
	}
	return n, err
}

// lastReadTime returns when the connection last delivered inbound bytes.
// The zero time means nothing has been read yet.
func (c *trafficConn) lastReadTime() time.Time {
	ns := c.lastRead.Load()
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns)
}
