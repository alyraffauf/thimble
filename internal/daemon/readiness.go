package daemon

import (
	"io"
	"net/http"
	"sync"
	"time"
)

// jetstreamHTTPTimeout bounds unary Jetstream XRPC requests (negotiation and
// dictionary fetches). coder/websocket applies http.Client.Timeout only to
// the upgrade handshake, never to the long-lived connection.
const jetstreamHTTPTimeout = 30 * time.Second

// jetstreamConnTracker follows the lifecycle of live Jetstream websocket
// connections so readiness reflects an actual upgraded connection rather
// than the start of the subscription loop.
type jetstreamConnTracker struct {
	mu     sync.Mutex
	live   int
	active bool
	notify func(connected bool)
}

// setActive enables (or disables) readiness updates from connection events.
// While inactive (before the events loop starts and during shutdown), late
// connection callbacks never flip readiness.
func (t *jetstreamConnTracker) setActive(active bool) {
	t.mu.Lock()
	t.active = active
	t.mu.Unlock()
}

func (t *jetstreamConnTracker) connected() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.live > 0
}

// opened records one upgraded connection and returns its idempotent release.
func (t *jetstreamConnTracker) opened() func() {
	t.mu.Lock()
	t.live++
	if t.active && t.notify != nil {
		t.notify(true)
	}
	t.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			t.mu.Lock()
			t.live--
			if t.live == 0 && t.active && t.notify != nil {
				t.notify(false)
			}
			t.mu.Unlock()
		})
	}
}

// trackingTransport marks a connection live when a websocket upgrade returns
// 101 Switching Protocols and released when the upgraded stream fails a read
// or write or is closed. Requests to failover hosts flow through the same
// transport, so each host's connection is tracked independently.
type trackingTransport struct {
	base    http.RoundTripper
	tracker *jetstreamConnTracker
}

func (t *trackingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil || resp.StatusCode != http.StatusSwitchingProtocols {
		return resp, err
	}
	rwc, ok := resp.Body.(io.ReadWriteCloser)
	if !ok {
		return resp, nil
	}
	resp.Body = &trackedConn{rwc: rwc, release: t.tracker.opened()}
	return resp, nil
}

type trackedConn struct {
	rwc     io.ReadWriteCloser
	release func()
}

func (c *trackedConn) Read(p []byte) (int, error) {
	n, err := c.rwc.Read(p)
	if err != nil {
		c.release()
	}
	return n, err
}

func (c *trackedConn) Write(p []byte) (int, error) {
	n, err := c.rwc.Write(p)
	if err != nil {
		c.release()
	}
	return n, err
}

func (c *trackedConn) Close() error {
	c.release()
	return c.rwc.Close()
}

// jetstreamHTTPClient returns the HTTP client used for Jetstream XRPC requests
// and websocket upgrades, instrumented for connection-based readiness.
func (d *Daemon) jetstreamHTTPClient() *http.Client {
	base := http.DefaultTransport
	if tr, ok := http.DefaultTransport.(*http.Transport); ok {
		base = tr.Clone()
	}
	return &http.Client{
		Transport: &trackingTransport{base: base, tracker: d.jsConns},
		Timeout:   jetstreamHTTPTimeout,
	}
}
