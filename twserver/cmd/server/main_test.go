package main

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestNewHTTPServerTimeouts(t *testing.T) {
	s := newHTTPServer("127.0.0.1:0", http.NewServeMux(), 5*time.Second)
	if s.ReadHeaderTimeout <= 0 {
		t.Errorf("ReadHeaderTimeout not set: %v", s.ReadHeaderTimeout)
	}
	if s.ReadTimeout <= 0 {
		t.Errorf("ReadTimeout not set: %v", s.ReadTimeout)
	}
	if s.WriteTimeout <= 0 {
		t.Errorf("WriteTimeout not set: %v", s.WriteTimeout)
	}
	if s.IdleTimeout <= 0 {
		t.Errorf("IdleTimeout not set: %v", s.IdleTimeout)
	}

	// The write window must stay above the SSE broadcast gap: the default
	// 5 s interval keeps the 60 s floor, a 90 s interval widens it.
	if got := httpWriteTimeout(5 * time.Second); got != 60*time.Second {
		t.Errorf("httpWriteTimeout(5s) = %v, want 60s", got)
	}
	if got := httpWriteTimeout(90 * time.Second); got != 120*time.Second {
		t.Errorf("httpWriteTimeout(90s) = %v, want 120s", got)
	}
}

// TestResolveTurnDelay pins the operator-facing name of the turn-period
// variable (audit #200 renamed TURN_TIMEOUT_SECONDS to TURN_DELAY_SECONDS,
// because turn_delay is now the turn period rather than a wait ceiling):
// TURN_DELAY_SECONDS overrides turn_delay from config.json, an unset variable
// keeps the configured value, a non-positive or unparsable one falls back to
// the 15 s default, and the renamed-away variable is not read at all.
func TestResolveTurnDelay(t *testing.T) {
	t.Setenv("TURN_DELAY_SECONDS", "2")
	if got := resolveTurnDelay("7s"); got != 2*time.Second {
		t.Errorf("TURN_DELAY_SECONDS=2 with turn_delay=7s: got %v, want 2s", got)
	}

	t.Setenv("TURN_DELAY_SECONDS", "")
	if got := resolveTurnDelay("7s"); got != 7*time.Second {
		t.Errorf("unset TURN_DELAY_SECONDS: got %v, want the configured 7s", got)
	}

	for _, bad := range []string{"0", "-3", "abc"} {
		t.Setenv("TURN_DELAY_SECONDS", bad)
		if got := resolveTurnDelay("7s"); got != defaultTurnDelaySeconds*time.Second {
			t.Errorf("TURN_DELAY_SECONDS=%s: got %v, want the %ds default",
				bad, got, defaultTurnDelaySeconds)
		}
	}

	// The old name must not be honoured any more — silently keeping it alive
	// would leave two spellings of one parameter in the wild.
	t.Setenv("TURN_DELAY_SECONDS", "")
	t.Setenv("TURN_TIMEOUT_SECONDS", "3")
	if got := resolveTurnDelay("7s"); got != 7*time.Second {
		t.Errorf("TURN_TIMEOUT_SECONDS is still read: got %v, want the configured 7s", got)
	}
}

// TestResolvePort pins the single PORT reading (audit #221): PORT overrides
// the configured port, and an unset, unparsable or non-positive PORT keeps it.
// The config-less startup used to read PORT as a string, so PORT=abc produced
// the listen address ":abc" and PORT=0 bound a random port, while the
// config-file path fell back to the configured port for the same values.
func TestResolvePort(t *testing.T) {
	t.Setenv("PORT", "9090")
	if got := resolvePort(8080); got != 9090 {
		t.Errorf("PORT=9090: got %d, want 9090", got)
	}

	t.Setenv("PORT", "")
	if got := resolvePort(8080); got != 8080 {
		t.Errorf("unset PORT: got %d, want the configured 8080", got)
	}

	for _, bad := range []string{"0", "-1", "abc", "8080x"} {
		t.Setenv("PORT", bad)
		if got := resolvePort(8080); got != 8080 {
			t.Errorf("PORT=%s: got %d, want the configured 8080", bad, got)
		}
	}
}
func startTestServer(t *testing.T, handler http.Handler) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := newHTTPServer(ln.Addr().String(), handler, 5*time.Second)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { ln.Close() })
	return ln.Addr().String()
}

// TestSlowHeadersDropped: a client that sends request headers byte by
// byte and stalls must be dropped by ReadHeaderTimeout. Without it the
// connection (and its goroutine) would live forever (Slowloris).
func TestSlowHeadersDropped(t *testing.T) {
	httpReadHeaderTimeout = 300 * time.Millisecond
	t.Cleanup(func() { httpReadHeaderTimeout = 10 * time.Second })

	addr := startTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("handler must not run for a stalled-header request")
	}))

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("GET /health HTTP/1.1\r\nHost: x\r\n")); err != nil {
		t.Fatal(err)
	}

	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 128)
	if _, err := conn.Read(buf); err == nil || isTimeout(err) {
		t.Fatal("stalled client was not dropped")
	}
}

// TestSlowBodyDropped: a client that announces a large body and trickles
// it must be dropped by ReadTimeout before the handler completes.
func TestSlowBodyDropped(t *testing.T) {
	httpReadTimeout = 500 * time.Millisecond
	t.Cleanup(func() { httpReadTimeout = 30 * time.Second })

	full := make(chan struct{})
	addr := startTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if len(body) == 4096 {
			close(full)
			_, _ = w.Write([]byte("ok"))
		}
	}))

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("POST /join HTTP/1.1\r\nHost: x\r\nContent-Length: 4096\r\n\r\nx")); err != nil {
		t.Fatal(err)
	}

	// The server must close the socket shortly after ReadTimeout; without
	// it the handler would block on the body forever and only the
	// client-side deadline would fire.
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 128)
	for {
		if _, err := conn.Read(buf); err != nil {
			if isTimeout(err) {
				t.Fatal("slow-body client was not dropped")
			}
			break
		}
	}

	select {
	case <-full:
		t.Fatal("handler read the full body despite ReadTimeout")
	default:
	}
}

// isTimeout reports whether err is a network deadline error, i.e. only
// the client-side deadline fired and the server never closed the socket.
func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// TestWithCORS_PreflightIsAnsweredBeforeRouting (audit #158): the spec §1
// now declares that OPTIONS on any path gets 204 from the CORS wrapper
// before routing. The wrapper answers preflight without consulting the
// router, so token and localhost checks never see it; every response keeps
// the three Access-Control headers.
func TestWithCORS_PreflightIsAnsweredBeforeRouting(t *testing.T) {
	reached := false
	handler := withCORS(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
		w.WriteHeader(http.StatusTeapot)
	}))

	// Preflight on a path the router would reject anyway — the wrapper
	// must answer before routing.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodOptions, "/api/v1/join", nil))
	if rec.Code != http.StatusNoContent {
		t.Errorf("OPTIONS status = %d, want 204", rec.Code)
	}
	if reached {
		t.Error("OPTIONS must not reach the router")
	}
	if body, _ := io.ReadAll(rec.Body); len(body) != 0 {
		t.Errorf("preflight body = %q, want empty", body)
	}
	for _, h := range []string{
		"Access-Control-Allow-Origin",
		"Access-Control-Allow-Headers",
		"Access-Control-Allow-Methods",
	} {
		if rec.Header().Get(h) == "" {
			t.Errorf("preflight missing %s", h)
		}
	}

	// A normal request still flows through with the headers set.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/join", nil))
	if !reached || rec.Code != http.StatusTeapot {
		t.Errorf("POST did not reach the router: reached=%v status=%d", reached, rec.Code)
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Error("normal response missing Access-Control-Allow-Origin")
	}
}
