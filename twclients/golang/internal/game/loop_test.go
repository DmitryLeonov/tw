package game

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"twclient/internal/api"
	"twclient/internal/models"
)

// TestReconnectDelayParity (audit #102): all three reference clients
// must space failed reconnect attempts by the same 2 s — the C#
// DefaultReconnectDelay and Python RECONNECT_DELAY_SECONDS tests pin
// the same value. With max_retries=10 every client then exits ~20 s
// after the server disappears; the old spread (Python ~0 s, Go 2 s,
// C# 5 s) let the C# clients re-register into the NEXT server run
// while the others were already dead.
func TestReconnectDelayParity(t *testing.T) {
	if reconnectDelay != 2*time.Second {
		t.Errorf("reconnectDelay = %v, want 2s (parity with C#/Python, audit #102)", reconnectDelay)
	}
}

// TestIsFatalJoinError: AGENTS §13.2 lists the server's join rejection
// strings; a match must stop the client gracefully, transient errors may
// be retried. "already registered" was missing from the Go client (audit
// #49) — the client kept retrying until max_reconnects and exited with
// code 1 instead of exiting gracefully.
func TestIsFatalJoinError(t *testing.T) {
	fatal := []string{
		`join failed with status 409: {"error":"game stopped — restart to play again"}`,
		`join failed with status 409: {"error":"match is full"}`,
		`join failed with status 409: {"error":"player name \"Alice\" already registered as p01"}`,
		// Reachable on re-join when the HTTP state check also failed
		// (audit #94 — no client matched this string before).
		`join failed with status 409: {"error":"game already started — new players can join only before the start"}`,
		// Legacy string kept for older servers.
		`join failed with status 409: {"error":"registration is closed"}`,
	}
	for _, msg := range fatal {
		if !isFatalJoinError(msg) {
			t.Errorf("expected fatal classification for: %s", msg)
		}
	}

	notFatal := []string{
		"join failed with status 500: internal error",
		"dial tcp 127.0.0.1:8080: connect: connection refused",
		"join failed with status 409: {\"error\":\"some future rejection\"}",
	}
	for _, msg := range notFatal {
		if isFatalJoinError(msg) {
			t.Errorf("expected non-fatal classification for: %s", msg)
		}
	}
}

// TestPrintFinalStateMalformedLeaderboard (audit #56): the shutdown path
// must not panic on a malformed leaderboard entry and its output must
// go through the logger so it reaches the log file. The old code did an
// unchecked m["score"].(float64) — a missing score panicked — and wrote
// the table with fmt.Println, bypassing the dual writer.
func TestPrintFinalStateMalformedLeaderboard(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/leaderboard" {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"leaderboard":[`+
				`{"player_id":"p1"},`+ // missing score
				`{"player_id":"p2","score":"oops"},`+ // wrong type
				`{"player_id":"p3","score":30}]}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	var logBuf strings.Builder
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	l := NewWithLogger(api.New(srv.URL, "tok"), nil, logger, 10)

	l.printFinalState(context.Background(), &models.Observation{
		Turn: 5, Score: 42, PlayerID: "p1",
	})

	if !strings.Contains(logBuf.String(), "Final Leaderboard") {
		t.Error("leaderboard table never reached the logger/log file")
	}
	if !strings.Contains(logBuf.String(), `player_id=p3 points=30`) {
		t.Error("valid leaderboard entry missing from the log")
	}
}

// TestRejoinInheritsHTTPTimeout (audit #56): the re-join client must use
// the configured http_timeout, not the built-in default. The mock join
// endpoint answers slower than the configured timeout: with the fix the
// re-join times out and the error reports it; the old default-10s
// joinClient succeeded and the error came from the later dial instead.
// The state endpoint answers 401 — re-join is only attempted when the
// token is invalidated (AGENTS §13.2, audit #145).
func TestRejoinInheritsHTTPTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/state":
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"error":"invalid or missing token"}`)
		case "/api/v1/join":
			time.Sleep(300 * time.Millisecond)
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"player_id":"p1","token":"t2","websocket_url":"/ws"}`)
		default:
			http.NotFound(w, r) // /ws upgrade fails
		}
	}))
	defer srv.Close()

	client := api.New(srv.URL, "tok")
	client.SetTimeout(50 * time.Millisecond)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	l := NewWithLogger(client, nil, logger, 10)

	_, err := l.connectOrReconnect(context.Background())
	if err == nil {
		t.Fatal("expected connectOrReconnect to fail (no WebSocket on the mock)")
	}
	if !strings.Contains(err.Error(), "re-join also failed") {
		t.Errorf("re-join did not inherit the 50ms timeout: %v", err)
	}
}

// TestRejoinUsesSharedHTTPClient (audit #144): AGENTS §9 «Не создавать новый
// HTTP-клиент для каждого запроса» / §10.3 «Переиспользовать http.Client».
// The old connectOrReconnect called api.New(...) per re-join attempt — a new
// http.Client per attempt, up to max_retries per reconnect (the Python and
// C# clients re-join through their shared client). The waste is invisible
// on the wire — every api.New client rides the package-level
// http.DefaultTransport, so connection pools and counts are identical —
// therefore the rule is pinned at the source level, like the C#
// ProjectHygieneTests pin the csproj: the re-join path must call Join on
// the shared client and must not construct another api.Client.
func TestRejoinUsesSharedHTTPClient(t *testing.T) {
	src, err := os.ReadFile("loop.go")
	if err != nil {
		t.Fatalf("reading loop.go: %v", err)
	}
	const fn = "func (l *Loop) connectOrReconnect"
	text := string(src)
	start := strings.Index(text, fn)
	if start < 0 {
		t.Fatal("connectOrReconnect not found in loop.go")
	}
	end := strings.Index(text[start+len(fn):], "\nfunc ")
	if end < 0 {
		t.Fatal("unterminated connectOrReconnect body in loop.go")
	}
	body := text[start : start+len(fn)+end]

	if strings.Contains(body, "api.New(") {
		t.Error("connectOrReconnect constructs a new api.Client per re-join attempt — re-join must reuse the shared client (audit #144)")
	}
	if !strings.Contains(body, "l.api.Join(") {
		t.Error("connectOrReconnect does not re-join through the shared client (l.api.Join) (audit #144)")
	}
}

// passStrategy is a stub Strategy for game-loop tests.
type passStrategy struct{}

func (passStrategy) Decide(obs *models.Observation) *models.Action {
	return &models.Action{Type: "pass"}
}

// TestRunLogsRejectedAction (audit #89): the WebSocket read loop used to
// look only at GAME_OVER — a rejected action (ERROR event: stale turn,
// duplicate, not enough energy) vanished without a trace while the main
// loop still logged "action submitted". Lost turns were undiagnosable.
func TestRunLogsRejectedAction(t *testing.T) {
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/state":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"turn":0,"game_over":false,"player_id":"p1"}`)
		case "/ws":
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			// Wait for the submitted action, then reject it.
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			if err := conn.WriteMessage(websocket.TextMessage,
				[]byte(`{"type":"ERROR","turn":0,"message":"not enough energy"}`)); err != nil {
				return
			}
			// Keep the connection alive until the test is done.
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var logBuf strings.Builder
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	l := NewWithLogger(api.New(srv.URL, "tok"), passStrategy{}, logger, 10)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = l.Run(ctx) // ends via context timeout; the assertion is the log

	if !strings.Contains(logBuf.String(), "server rejected action") ||
		!strings.Contains(logBuf.String(), "not enough energy") {
		t.Errorf("rejected action was not logged:\n%s", logBuf.String())
	}
}

// TestRunStopsAtMaxReconnectsWhenSocketKeepsDropping (audit #90): the
// reconnect counter was reset to 0 after every successful dial, so a
// server that accepts the upgrade and immediately drops the socket made
// max_reconnects unreachable — the loop ran forever. The counter now
// resets only on turn progress.
func TestRunStopsAtMaxReconnectsWhenSocketKeepsDropping(t *testing.T) {
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/state":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"turn":1,"game_over":false,"player_id":"p1"}`)
		case "/ws":
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			conn.Close() // accept, then drop immediately
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	l := NewWithLogger(api.New(srv.URL, "tok"), passStrategy{}, logger, 2)

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	err := l.Run(ctx)

	// Audit #138 (AGENTS §13.1.7): exhausting the reconnect budget is the
	// designed ~20 s stop — Python returns from run() and C# breaks the
	// loop, both exiting with code 0. The Go client must not exit 1 for
	// the same scenario, so Run returns nil here.
	if err != nil {
		t.Fatalf("expected clean stop (nil error), got %v", err)
	}
}

// TestPollWindowExpiryDoesNotReconnect (audit #90): a paused game (or a
// long pre-start wait) does not advance the turn. The old 30s poll
// deadline treated that as fatal: it dropped a healthy WebSocket and
// reconnected in a churn loop. With the fix the client keeps waiting on
// the same connection; only ctx cancellation ends the run.
func TestPollWindowExpiryDoesNotReconnect(t *testing.T) {
	var upgrades int32
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/state":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"turn":0,"game_over":false,"player_id":"p1"}`)
		case "/ws":
			atomic.AddInt32(&upgrades, 1)
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			// Healthy but silent connection — turn never advances.
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var logBuf strings.Builder
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	l := NewWithLogger(api.New(srv.URL, "tok"), passStrategy{}, logger, 10)
	l.pollTimeout = 200 * time.Millisecond // the old code hardcoded 30s and treated expiry as fatal

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := l.Run(ctx)

	if got := atomic.LoadInt32(&upgrades); got != 1 {
		t.Errorf("WebSocket churn: %d connections for a paused game, want 1", got)
	}
	if err != context.DeadlineExceeded {
		t.Errorf("expected the run to end via context timeout, got %v", err)
	}
}

// TestRunSurvivesWebSocketGameOverAndRejoins (audit #166, AGENTS §13.4):
// the primary game-over trajectory — a GAME_OVER event on the WebSocket
// must print the final state but must NOT end the client. The client
// waits for the server to reset the match (token invalidated → 401),
// re-joins per §13.2 and plays the next game. The old code returned from
// Run right after the final leaderboard, so the Go clients died at every
// natural game over in the run.sh full run while the C# clients survived
// (user report 12.12.2026).
func TestRunSurvivesWebSocketGameOverAndRejoins(t *testing.T) {
	upgrader := websocket.Upgrader{}
	var over int32     // set once the mock broadcasts GAME_OVER
	var rejoined int32 // set once the mock serves the re-join
	var joins int32
	var frames int32 // actions submitted over WebSocket, across games
	var upgrades int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/state":
			switch {
			case atomic.LoadInt32(&over) == 0:
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"turn":0,"game_over":false,"player_id":"p1","score":9}`)
			case atomic.LoadInt32(&rejoined) == 0:
				// StopGame invalidated all tokens (twserver/AGENTS §15).
				w.WriteHeader(http.StatusUnauthorized)
				io.WriteString(w, `{"error":"invalid or missing token"}`)
			default:
				// Engine reset, next game waiting to start.
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"turn":0,"game_over":false,"player_id":"p2","score":0}`)
			}
		case "/api/v1/join":
			atomic.AddInt32(&joins, 1)
			atomic.StoreInt32(&rejoined, 1)
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"player_id":"p2","token":"t2","websocket_url":"/ws"}`)
		case "/api/v1/leaderboard":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"leaderboard":[{"player_id":"p1","score":9}]}`)
		case "/ws":
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			if atomic.AddInt32(&upgrades, 1) == 1 {
				// Game 1: wait for the submitted action, then broadcast
				// GAME_OVER (round_manager.broadcastGameOver) and drop
				// the socket.
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
				atomic.AddInt32(&frames, 1)
				if err := conn.WriteMessage(websocket.TextMessage,
					[]byte(`{"type":"GAME_OVER","message":"game has ended"}`)); err != nil {
					return
				}
				atomic.StoreInt32(&over, 1)
				return
			}
			// Game 2: the connection survives until the test cancels.
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
				atomic.AddInt32(&frames, 1)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var logBuf strings.Builder
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	l := NewWithLogger(api.New(srv.URL, "tok"), passStrategy{}, logger, 10)

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	err := l.Run(ctx)

	// The client must still be alive when the test cancels it: game over
	// leads to the wait-for-next-game state, not to Run returning.
	if err != context.DeadlineExceeded {
		t.Fatalf("Run must stay alive after game over (waiting for the next game), got %v", err)
	}
	if !strings.Contains(logBuf.String(), "GAME_OVER received via WebSocket") {
		t.Errorf("GAME_OVER detection path not taken:\n%s", logBuf.String())
	}
	if !strings.Contains(logBuf.String(), "GAME OVER") {
		t.Errorf("final GAME OVER banner missing:\n%s", logBuf.String())
	}
	if n := atomic.LoadInt32(&joins); n != 1 {
		t.Errorf("re-joins = %d, want 1 (the client must re-join after the server reset)", n)
	}
	if n := atomic.LoadInt32(&frames); n < 2 {
		t.Errorf("actions submitted = %d, want ≥2 (one per game): the client never played the second game", n)
	}
	if strings.Contains(logBuf.String(), "max reconnects") {
		t.Errorf("the game-over wait consumed the reconnect budget:\n%s", logBuf.String())
	}
}

// TestRunSurvivesHTTPGameOverAndRejoins (audit #166, AGENTS §13.4): the
// second game-over trajectory — the HTTP state reports game_over (the WS
// GAME_OVER event raced the poll, or StopGame's cleanupAll dropped the
// socket). The client must print the final state, wait for the reset,
// re-join and keep playing — the old code exited Run with nil.
func TestRunSurvivesHTTPGameOverAndRejoins(t *testing.T) {
	var stateCalls int32
	var joins int32
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/state":
			switch atomic.AddInt32(&stateCalls, 1) {
			case 1, 2:
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"turn":0,"game_over":false,"player_id":"p1"}`)
			case 3:
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"turn":1,"game_over":true,"player_id":"p1","score":15}`)
			case 4:
				// The wait-for-next-game poll: token invalidated by StopGame.
				w.WriteHeader(http.StatusUnauthorized)
				io.WriteString(w, `{"error":"invalid or missing token"}`)
			default:
				// Re-joined, engine reset.
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"turn":0,"game_over":false,"player_id":"p2"}`)
			}
		case "/api/v1/join":
			atomic.AddInt32(&joins, 1)
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"player_id":"p2","token":"t2","websocket_url":"/ws"}`)
		case "/api/v1/leaderboard":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"leaderboard":[{"player_id":"p1","score":15}]}`)
		case "/ws":
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			// No GAME_OVER event on the wire: the game ends and the
			// server drops the socket (cleanupAll).
			conn.ReadMessage()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var logBuf strings.Builder
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	l := NewWithLogger(api.New(srv.URL, "tok"), passStrategy{}, logger, 10)

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	err := l.Run(ctx)

	if err != context.DeadlineExceeded {
		t.Fatalf("Run must stay alive after game over (waiting for the next game), got %v", err)
	}
	if !strings.Contains(logBuf.String(), "GAME OVER") {
		t.Errorf("final GAME OVER banner missing:\n%s", logBuf.String())
	}
	if n := atomic.LoadInt32(&joins); n != 1 {
		t.Errorf("re-joins = %d, want 1", n)
	}
	if strings.Contains(logBuf.String(), "max reconnects") {
		t.Errorf("game over was treated as a reconnect failure:\n%s", logBuf.String())
	}
}

// TestRunWaitsWhenGameAlreadyOver (audit #166, AGENTS §13.4): joining a
// finished match — the very first observation carries game_over. The
// client prints the final state and then waits for the server to reset
// the match; it must NOT return from Run while the server is alive.
// The old code exited immediately, so a client started between games
// died before the next match.
func TestRunWaitsWhenGameAlreadyOver(t *testing.T) {
	var wsAttempts int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/state":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"turn":12,"game_over":true,"player_id":"p1","score":30}`)
		case "/api/v1/leaderboard":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"leaderboard":[{"player_id":"p1","score":30}]}`)
		default:
			atomic.AddInt32(&wsAttempts, 1)
			http.NotFound(w, r) // any WebSocket attempt must not happen
		}
	}))
	defer srv.Close()

	var logBuf strings.Builder
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	l := NewWithLogger(api.New(srv.URL, "tok"), passStrategy{}, logger, 10)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := l.Run(ctx)

	if err != context.DeadlineExceeded {
		t.Fatalf("Run must keep waiting for the next game while the server is alive, got %v", err)
	}
	if !strings.Contains(logBuf.String(), "GAME OVER") {
		t.Errorf("final GAME OVER banner missing:\n%s", logBuf.String())
	}
	if !strings.Contains(logBuf.String(), "waiting for the server to start the next game") {
		t.Errorf("the wait-for-next-game state was not entered:\n%s", logBuf.String())
	}
	if n := atomic.LoadInt32(&wsAttempts); n != 0 {
		t.Errorf("WebSocket attempts = %d, want 0 for an already finished match", n)
	}
}

// TestRunStopsAtMaxReconnectsWhileWaitingForNextGame (audit #166,
// AGENTS §13.4/§13.1.5): the wait state must not turn the client immortal.
// When the server process disappears (state 401 + join connection errors,
// non-fatal), the failure budget applies: max_retries polls with the 2 s
// backoff, then the client stops cleanly — exit code 0, nil error, parity
// with the reconnect-budget stop (audit #102/#138).
func TestRunStopsAtMaxReconnectsWhileWaitingForNextGame(t *testing.T) {
	var stateCalls int32
	var joins int32
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/state":
			switch atomic.AddInt32(&stateCalls, 1) {
			case 1:
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"turn":0,"game_over":false,"player_id":"p1"}`)
			case 2:
				// The match ends; the client sees game_over via HTTP.
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"turn":1,"game_over":true,"player_id":"p1"}`)
			default:
				// The wait polls: the server process is gone (401 here
				// stands in for the unreachable-server error chain).
				w.WriteHeader(http.StatusUnauthorized)
				io.WriteString(w, `{"error":"invalid or missing token"}`)
			}
		case "/api/v1/join":
			atomic.AddInt32(&joins, 1)
			w.WriteHeader(http.StatusInternalServerError)
			io.WriteString(w, `{"error":"simulated unreachable server"}`)
		case "/api/v1/leaderboard":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"leaderboard":[]}`)
		case "/ws":
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			conn.Close() // the match ends — cleanupAll drops the socket
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var logBuf strings.Builder
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	l := NewWithLogger(api.New(srv.URL, "tok"), passStrategy{}, logger, 2)

	start := time.Now()
	err := l.Run(context.Background())
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("budget exhaustion in the wait state must be a clean stop, got %v", err)
	}
	if !strings.Contains(logBuf.String(), "max reconnects reached while waiting for the next game") {
		t.Errorf("the wait state did not stop at max reconnects:\n%s", logBuf.String())
	}
	if n := atomic.LoadInt32(&joins); n < 2 {
		t.Errorf("re-join attempts = %d, want ≥2 (the budget is spent on the wait polls)", n)
	}
	// Two polls with the 2 s backoff before the cap (maxRetries=2).
	if elapsed < 3*time.Second {
		t.Errorf("wait polls ran without the 2 s backoff: %v", elapsed)
	}
}

// TestRunStopsImmediatelyOnFatalJoinRejection (audit #127): a fatal re-join
// rejection ("game stopped — restart to play again") is classified by
// connectOrReconnect, but Run treated every connect error as reconnectable —
// the client retried a condition the server will never lift, max_retries
// times with the 2 s backoff, instead of exiting at once as the Python and
// C# clients do (AGENTS §13.2).
func TestRunStopsImmediatelyOnFatalJoinRejection(t *testing.T) {
	var joins int32
	var states int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/state":
			// First call is the initial observation (token alive);
			// afterwards the token is invalidated — that is the only
			// condition under which the client re-joins (§13.2, #145).
			if atomic.AddInt32(&states, 1) == 1 {
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"turn":0,"game_over":false,"player_id":"p1"}`)
			} else {
				w.WriteHeader(http.StatusUnauthorized)
				io.WriteString(w, `{"error":"invalid or missing token"}`)
			}
		case "/api/v1/join":
			atomic.AddInt32(&joins, 1)
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"error":"game stopped — restart to play again"}`)
		default:
			http.NotFound(w, r) // the /ws dial fails, which triggers the re-join
		}
	}))
	defer srv.Close()

	var logBuf strings.Builder
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	l := NewWithLogger(api.New(srv.URL, "tok"), passStrategy{}, logger, 10)

	start := time.Now()
	err := l.Run(context.Background())
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("Run must fail when the server rejects the re-join fatally")
	}
	if !strings.Contains(err.Error(), "join rejected") {
		t.Errorf("Run returned %v, want the fatal join rejection", err)
	}
	if n := atomic.LoadInt32(&joins); n != 1 {
		t.Errorf("re-join attempts = %d, want 1: a fatal rejection must not be retried", n)
	}
	if elapsed >= 5*time.Second {
		t.Errorf("Run took %v — the fatal rejection was retried with the 2s backoff", elapsed)
	}
}

// TestReconnectKeepsValidToken (audit #145): a transient WebSocket failure
// during a match must not trigger a re-join. The server keeps a
// disconnected player registered with its token alive (twserver/AGENTS
// §15), so a fresh join answers 409 "player name ... already registered"
// — a fatal rejection (§13.2). The old unconditional re-join therefore
// killed the client after a single recoverable disconnect. The reference
// flow (Python _reconnect, C# recovery): dial fails → state check with
// the existing token → token alive → retry the dial with the SAME token.
func TestReconnectKeepsValidToken(t *testing.T) {
	var wsDials int32
	var joins int32
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/state":
			// Token alive — the disconnect was transient.
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"turn":3,"game_over":false,"player_id":"p1"}`)
		case "/api/v1/join":
			// What the real server answers while the player is still
			// registered (engine.go): fatal per §13.2.
			atomic.AddInt32(&joins, 1)
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"error":"player name \"bot\" already registered as p1"}`)
		case "/ws":
			if atomic.AddInt32(&wsDials, 1) == 1 {
				http.NotFound(w, r) // first dial fails (transient outage)
				return
			}
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	l := NewWithLogger(api.New(srv.URL, "tok"), passStrategy{}, logger, 10)

	conn, err := l.connectOrReconnect(context.Background())
	if err != nil {
		t.Fatalf("reconnect with a valid token must succeed, got %v", err)
	}
	conn.Close()
	if n := atomic.LoadInt32(&joins); n != 0 {
		t.Errorf("join calls = %d, want 0: a valid token must be reused, not re-joined", n)
	}
}

// TestRunGameOverDuringReconnectWaitsForNextGame (audit #183, AGENTS
// §13.2/§13.4): the socket drops at the end of a naturally finished match.
// The server keeps the token valid but refuses the /ws handshake (api-spec
// §11) and answers join with the fatal "game already started" until the
// operator stops the match (twserver/AGENTS §15.6). The §13.2 state check
// inside connectOrReconnect sees game_over — the old code returned it as a
// plain dial error, so playGame charged the reconnect budget against a
// handshake that will never succeed and exited with "max reconnects
// reached", while the explicit game-over branch of the same client waits
// for the next match. §13.4: both paths must land in the same state.
func TestRunGameOverDuringReconnectWaitsForNextGame(t *testing.T) {
	var stateCalls, joins, wsAttempts int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/state":
			switch atomic.AddInt32(&stateCalls, 1) {
			case 1:
				// The match was live when the loop started; the socket
				// drops and the match ends right after this poll.
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"turn":1,"game_over":false,"player_id":"p1"}`)
			default:
				// Natural game over: token still valid, the operator has
				// not stopped the match yet.
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"turn":5,"game_over":true,"player_id":"p1","score":42}`)
			}
		case "/api/v1/join":
			// Registration stays closed until the match is stopped —
			// fatal per §13.2; the client must never get here.
			atomic.AddInt32(&joins, 1)
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"error":"game already started — new players can join only before the start"}`)
		case "/api/v1/leaderboard":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"leaderboard":[{"player_id":"p1","score":42}]}`)
		default:
			// /ws: after a natural game over the handshake is refused
			// (api-spec §11, audit #177).
			atomic.AddInt32(&wsAttempts, 1)
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"error":"game over — press Enter to stop the match"}`)
		}
	}))
	defer srv.Close()

	var logBuf strings.Builder
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	l := NewWithLogger(api.New(srv.URL, "tok"), passStrategy{}, logger, 3)

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	err := l.Run(ctx)

	if err != context.DeadlineExceeded {
		t.Fatalf("Run must wait for the next game after this game over (§13.4), got %v", err)
	}
	if !strings.Contains(logBuf.String(), "GAME OVER") {
		t.Errorf("final GAME OVER banner missing — the recovery path did not enter the game-over state:\n%s", logBuf.String())
	}
	if strings.Contains(logBuf.String(), "max reconnects") {
		t.Errorf("game over was treated as a reconnect failure:\n%s", logBuf.String())
	}
	if n := atomic.LoadInt32(&joins); n != 0 {
		t.Errorf("join calls = %d, want 0: the token is still valid, §13.2 must not re-join", n)
	}
	if n := atomic.LoadInt32(&stateCalls); n < 3 {
		t.Errorf("state polls = %d, want >=3: the wait-for-next-game phase never ran", n)
	}
}
