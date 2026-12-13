package server

import (
	"errors"
	"sync"
	"testing"
	"time"

	"twserver/internal/game"
)

// fakeWSConn stands in for *websocket.Conn so the outbound pump can be driven
// through its failure paths without a live socket: every write returns the
// configured error, and Close is recorded.
type fakeWSConn struct {
	mu       sync.Mutex
	closed   bool
	writeErr error
	writes   []string
}

func (c *fakeWSConn) SetWriteDeadline(time.Time) error { return nil }

func (c *fakeWSConn) WriteMessage(messageType int, data []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writes = append(c.writes, "message")
	return c.writeErr
}

func (c *fakeWSConn) WriteJSON(v any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writes = append(c.writes, "json")
	return c.writeErr
}

func (c *fakeWSConn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	return nil
}

func (c *fakeWSConn) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *fakeWSConn) writeCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.writes)
}

// runWSWriter runs wsWriter and reports when it returns, so a pump that
// never exits fails the test instead of hanging the package.
func runWSWriter(t *testing.T, conn wsWriterConn, outbound <-chan game.Event) <-chan struct{} {
	t.Helper()
	done := make(chan struct{})
	go func() {
		wsWriter(conn, outbound)
		close(done)
	}()
	return done
}

func waitDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("wsWriter did not return")
	}
}

// TestWSWriter_ClosesSocketOnEventWriteError: the queue-closed branch already
// released the socket, but the two write-error branches only returned. The
// reader then kept the handler alive until its pong deadline (wsPongWait,
// 120 s), and during that window the player was still registered with
// connected: true in the viewer, /api/v1/status and the leaderboard while
// nothing reached them.
func TestWSWriter_ClosesSocketOnEventWriteError(t *testing.T) {
	conn := &fakeWSConn{writeErr: errors.New("write failed")}
	outbound := make(chan game.Event, 1)
	outbound <- game.Event{Type: "OBSERVATION"}

	waitDone(t, runWSWriter(t, conn, outbound))

	if !conn.isClosed() {
		t.Error("socket must be closed when an event write fails")
	}
}

// TestWSWriter_ClosesSocketOnPingError: same requirement for the keepalive
// write — a stalled client is dropped now, not at the pong deadline.
func TestWSWriter_ClosesSocketOnPingError(t *testing.T) {
	old := wsPingPeriod
	wsPingPeriod = 10 * time.Millisecond
	defer func() { wsPingPeriod = old }()

	conn := &fakeWSConn{writeErr: errors.New("ping failed")}
	outbound := make(chan game.Event)

	waitDone(t, runWSWriter(t, conn, outbound))

	if !conn.isClosed() {
		t.Error("socket must be closed when the keepalive ping fails")
	}
}

// TestWSWriter_ClosesSocketWhenQueueClosed: the drained-queue path sends the
// close frame and releases the socket (the behaviour predates the write-error
// fix; pinned here because both paths now share one defer).
func TestWSWriter_ClosesSocketWhenQueueClosed(t *testing.T) {
	conn := &fakeWSConn{}
	outbound := make(chan game.Event)
	close(outbound)

	waitDone(t, runWSWriter(t, conn, outbound))

	if conn.writeCount() == 0 {
		t.Error("expected the close frame to be written before the socket is released")
	}
	if !conn.isClosed() {
		t.Error("socket must be closed when the outbound queue is closed")
	}
}
