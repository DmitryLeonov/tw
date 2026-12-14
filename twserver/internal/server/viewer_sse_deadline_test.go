package server

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"twserver/internal/game"
)

// newLocalListener binds an ephemeral port for the timeout-bound server.
func newLocalListener(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	return ln
}

// SSE write deadlines: net/http arms the server-wide WriteTimeout once per
// request and never re-arms it on flush, so without any handling in ServeEvents
// every SSE stream was cut on a schedule (60 s by default) and the page flashed
// "Disconnected" once a minute. Clearing the deadline outright fixed that but
// removed the only bound on a write, so a peer that stops reading blocked the
// handler forever. The handler must instead re-arm a bounded deadline before
// every individual write.

// deadlineRecorder exposes Unwrap so http.NewResponseController reaches the
// recorded SetWriteDeadline call.
type deadlineRecorder struct {
	*httptest.ResponseRecorder
	mu        sync.Mutex
	deadlines []time.Time
}

func (d *deadlineRecorder) Unwrap() http.ResponseWriter { return d.ResponseRecorder }

func (d *deadlineRecorder) SetWriteDeadline(t time.Time) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.deadlines = append(d.deadlines, t)
	return nil
}

func (d *deadlineRecorder) snapshot() []time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]time.Time(nil), d.deadlines...)
}

// TestServeEvents_ArmsBoundedWriteDeadline: every SSE write must carry its own
// bounded deadline — no zero ("no deadline") entry, none in the past.
func TestServeEvents_ArmsBoundedWriteDeadline(t *testing.T) {
	engine := game.NewEngine(game.Config{MaxPlayers: 2, MaxTurns: 5, TurnDelay: 50 * time.Millisecond, Width: 10, Height: 10})
	rm := NewRoundManager(engine, func() chan struct{} { c := make(chan struct{}); close(c); return c }())
	rm.SetResultsDir(t.TempDir())
	v := NewViewer(engine, NewBotManager(engine, rm, nil), rm)

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/api/v1/viewer/events", nil).WithContext(ctx)
	rec := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}

	done := make(chan struct{})
	go func() {
		v.ServeEvents(rec, req)
		close(done)
	}()

	// The handler registers the client and writes the initial state and
	// history events before it parks in the select loop; wait until both
	// writes have armed their deadline.
	deadline := time.Now().Add(2 * time.Second)
	for len(rec.snapshot()) < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	got := rec.snapshot()
	if len(got) < 2 {
		t.Errorf("ServeEvents armed %d write deadlines, want one per write (state + history at least)", len(got))
	}
	for i, d := range got {
		if d.IsZero() {
			t.Errorf("deadline %d is the zero time: the SSE stream must keep a bounded write deadline, not clear it", i)
			continue
		}
		if wait := time.Until(d); wait <= 0 || wait > viewerWriteWait {
			t.Errorf("deadline %d is %s away, want within the (0, %s] write window", i, wait, viewerWriteWait)
		}
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ServeEvents did not return after the request context was cancelled")
	}
}

// TestServeEvents_StreamSurvivesWriteTimeout is the behavioural end of the
// fix: with a server whose WriteTimeout is far shorter than the observation
// window, the SSE stream must keep delivering events instead of being cut
// when the deadline expires.
func TestServeEvents_StreamSurvivesWriteTimeout(t *testing.T) {
	engine := game.NewEngine(game.Config{MaxPlayers: 2, MaxTurns: 5, TurnDelay: 50 * time.Millisecond, Width: 10, Height: 10})
	rm := NewRoundManager(engine, func() chan struct{} { c := make(chan struct{}); close(c); return c }())
	rm.SetResultsDir(t.TempDir())
	v := NewViewer(engine, NewBotManager(engine, rm, nil), rm)
	v.SetUpdateInterval(200 * time.Millisecond)

	ctx, cancelMonitor := context.WithCancel(context.Background())
	defer cancelMonitor()
	v.StartMonitoring(ctx)

	srv := &http.Server{
		Handler:      http.HandlerFunc(v.ServeViewerHandler),
		WriteTimeout: 400 * time.Millisecond,
	}
	ln := newLocalListener(t)
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer shutdownCancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	resp, err := http.Get("http://" + ln.Addr().String() + "/api/v1/viewer/events")
	if err != nil {
		t.Fatalf("SSE get: %v", err)
	}
	defer resp.Body.Close()

	scanner := bufio.NewScanner(resp.Body)
	// With a 200 ms broadcast interval, 6 state events take ~1 s — past
	// the 400 ms WriteTimeout window. A deadline-bound stream is cut at
	// 400 ms: the initial event plus one, then the read ends (or errors)
	// long before the sixth arrives.
	deadline := time.Now().Add(5 * time.Second)
	events := 0
	for time.Now().Before(deadline) && events < 6 {
		if !scanner.Scan() {
			break
		}
		if strings.HasPrefix(scanner.Text(), "event: state") {
			events++
		}
	}
	if events < 6 {
		t.Errorf("SSE stream must survive the server WriteTimeout: got %d state events in 5 s with a 400 ms timeout", events)
	}
	if err := scanner.Err(); err != nil {
		t.Errorf("SSE read error: %v", err)
	}
}

// TestServeEvents_StalledPeerIsReaped: a peer that reads the handshake and the
// first frame and then stops reading (full receive window, no FIN) used to
// block a write forever once the stream carried no deadline. The handler
// goroutine, the socket and the v.clients entry leaked, and the endpoint has
// no authentication, so repeated connections accumulate. The per-write deadline
// must end the stream and unregister the client while the socket stays open.
func TestServeEvents_StalledPeerIsReaped(t *testing.T) {
	restore := viewerWriteWait
	viewerWriteWait = 200 * time.Millisecond
	defer func() { viewerWriteWait = restore }()

	// A large board with registered players makes every state frame hundreds
	// of kilobytes, so the socket buffers of a peer that stopped reading
	// fill up after a couple of writes.
	engine := game.NewEngine(game.Config{MaxPlayers: 2, MaxTurns: 100, TurnDelay: 200 * time.Millisecond, Width: 100, Height: 100})
	rm := NewRoundManager(engine, func() chan struct{} { c := make(chan struct{}); close(c); return c }())
	rm.SetResultsDir(t.TempDir())
	v := NewViewer(engine, NewBotManager(engine, rm, nil), rm)
	v.SetUpdateInterval(20 * time.Millisecond)
	for _, name := range []string{"Alice", "Bob"} {
		if _, err := engine.Join(name); err != nil {
			t.Fatalf("join %s: %v", name, err)
		}
	}

	ctx, cancelMonitor := context.WithCancel(context.Background())
	defer cancelMonitor()
	v.StartMonitoring(ctx)

	// No server-wide WriteTimeout: the per-write deadline is the only thing
	// that can end the stalled stream.
	srv := &http.Server{Handler: http.HandlerFunc(v.ServeViewerHandler)}
	ln := newLocalListener(t)
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer shutdownCancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if _, err := fmt.Fprintf(conn, "GET /api/v1/viewer/events HTTP/1.1\r\nHost: %s\r\nAccept: text/event-stream\r\n\r\n", ln.Addr().String()); err != nil {
		t.Fatalf("write request: %v", err)
	}

	// Read just the beginning of the response: the peer is alive and has
	// started consuming, then it stalls for the rest of the test.
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	buf := make([]byte, 4096)
	if n, err := conn.Read(buf); err != nil || n == 0 {
		t.Fatalf("the SSE response never started: n=%d err=%v", n, err)
	}

	clientCount := func() int {
		v.mu.RLock()
		defer v.mu.RUnlock()
		return len(v.clients)
	}
	if clientCount() == 0 {
		t.Fatal("the stalled peer was never registered")
	}

	reapDeadline := time.Now().Add(10 * time.Second)
	for clientCount() != 0 {
		if time.Now().After(reapDeadline) {
			t.Fatal("a peer that stopped reading kept the SSE stream and its client entry alive forever")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
