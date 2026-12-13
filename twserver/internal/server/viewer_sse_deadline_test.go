package server

import (
	"bufio"
	"context"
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

// SSE write deadline (audit #239): net/http arms the server-wide WriteTimeout
// once per request and never re-arms it on flush, so without an explicit
// release in ServeEvents every SSE stream was cut on a schedule (60 s by
// default) and the page flashed "Disconnected" once a minute. The handler
// must clear the deadline for its own response only.

// deadlineRecorder exposes Unwrap so http.NewResponseController reaches the
// recorded SetWriteDeadline call (audit #239).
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

func (d *deadlineRecorder) cleared() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, t := range d.deadlines {
		if t.IsZero() {
			return true
		}
	}
	return false
}

func TestServeEvents_ClearsWriteDeadline(t *testing.T) {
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

	// The handler registers the client and writes the initial events before
	// it parks in the select loop; give it a moment, then end the request
	// the way a client disconnect does.
	deadline := time.Now().Add(2 * time.Second)
	for !rec.cleared() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !rec.cleared() {
		t.Error("ServeEvents must clear the write deadline for the SSE response (audit #239)")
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
		t.Errorf("SSE stream must survive the server WriteTimeout (audit #239): got %d state events in 5 s with a 400 ms timeout", events)
	}
	if err := scanner.Err(); err != nil {
		t.Errorf("SSE read error: %v", err)
	}
}
