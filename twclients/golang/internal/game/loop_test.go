package game

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"twclient/internal/api"
	"twclient/internal/models"
)

// TestReconnectDelayParity: all three reference clients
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

// TestEventTimeoutParity pins the single "waiting for the next observation"
// window of the canonical scheme (twclients/AGENTS §6.1). Before the
// refactoring the three clients used three different windows for the same
// wait — Go polled HTTP for 30 s, C# waited 10 s for an action verdict,
// Python waited 10 s on recv() — and only two of them treated expiry
// the same way.
func TestEventTimeoutParity(t *testing.T) {
	if defaultEventTimeout != 10*time.Second {
		t.Errorf("defaultEventTimeout = %v, want 10s (parity with the Python recv timeout)", defaultEventTimeout)
	}
}

// TestIsFatalJoinError: AGENTS §13.2 lists the server's join rejection
// strings; a match must stop the client gracefully, transient errors may
// be retried. "already registered" is fatal too — it is what an
// unconditional re-join with a live token gets back.
func TestIsFatalJoinError(t *testing.T) {
	fatal := []string{
		`registration is closed`,
		`game stopped — restart to play again`,
		`match is full`,
		`player name "bot" already registered as p1`,
		`game already started — new players can join only before the start`,
		// The operator's console removal reserves the name until
		// the match is restarted — the re-join verdict will not lift.
		`player name "S" was removed by the operator — re-registration is closed until the match is restarted`,
	}
	for _, msg := range fatal {
		if !isFatalJoinError(msg) {
			t.Errorf("expected fatal classification for: %s", msg)
		}
	}
	notFatal := []string{
		`Post "http://localhost:8080/api/v1/join": dial tcp: connection refused`,
		`context deadline exceeded`,
		`join failed with status 500: {"error":"simulated unreachable server"}`,
	}
	for _, msg := range notFatal {
		if isFatalJoinError(msg) {
			t.Errorf("expected non-fatal classification for: %s", msg)
		}
	}
}

// TestPrintFinalStateMalformedLeaderboard: the shutdown path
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

// TestPrintFinalStateLeaderboardWithoutList: a leaderboard request that
// succeeds but carries no list (missing "leaderboard" key, or a value of the
// wrong type) used to leave the client announcing "fetching final
// leaderboard" and then reporting nothing — no error, no warning. The
// payload problem must be visible in the log.
func TestPrintFinalStateLeaderboardWithoutList(t *testing.T) {
	for _, body := range []string{
		`{"status":{"turn":5}}`,         // no leaderboard key at all
		`{"leaderboard":"unavailable"}`, // not a list
		`{"leaderboard":{"p1":30}}`,     // object instead of a list
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/leaderboard" {
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, body)
				return
			}
			http.NotFound(w, r)
		}))

		var logBuf strings.Builder
		logger := slog.New(slog.NewTextHandler(&logBuf, nil))
		l := NewWithLogger(api.New(srv.URL, "tok"), nil, logger, 10)

		l.printFinalState(context.Background(), &models.Observation{Turn: 5, Score: 42, PlayerID: "p1"})
		srv.Close()

		if !strings.Contains(logBuf.String(), "leaderboard response has no list") {
			t.Errorf("body %s: the missing list was reported as nothing at all\nlog: %s", body, logBuf.String())
		}
	}
}

// TestRejoinInheritsHTTPTimeout: the re-join client must use
// the configured http_timeout, not the built-in default. The mock join
// endpoint answers slower than the configured timeout: with the fix the
// re-join times out and the error reports it; the old default-10s
// joinClient succeeded and the error came from the later dial instead.
// The state endpoint answers 401 — re-join is only attempted when the
// token is invalidated (AGENTS §13.2).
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

	conn, err := l.connectOrReconnect(context.Background())
	if err == nil {
		conn.Close()
		t.Fatal("expected connectOrReconnect to fail (no WebSocket on the mock)")
	}
	if !strings.Contains(err.Error(), "re-join also failed") {
		t.Errorf("re-join did not inherit the 50ms timeout: %v", err)
	}
}

// TestRejoinUsesSharedHTTPClient: AGENTS §9 «Не создавать новый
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

// recordingStrategy records every observation the loop hands it, so a test
// can assert which state the decision was made from.
type recordingStrategy struct {
	mu    sync.Mutex
	turns []int
}

func (s *recordingStrategy) Decide(obs *models.Observation) *models.Action {
	s.mu.Lock()
	s.turns = append(s.turns, obs.Turn)
	s.mu.Unlock()
	return &models.Action{Type: "pass"}
}

func (s *recordingStrategy) decided() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int(nil), s.turns...)
}

// observationEvent is the wire form the server puts on the state channel
// (round_manager.Connect and the post-TURN_RESOLVED broadcast).
func observationEvent(turn int, gameOVer bool, score int) string {
	return fmt.Sprintf(`{"type":"OBSERVATION","turn":%d,"observation":{"turn":%d,"game_over":%t,"player_id":"p1","score":%d}}`,
		turn, turn, gameOVer, score)
}

// TestStateChannelIsWebSocketOnly pins the first rule of the canonical
// interaction scheme (twclients/AGENTS §6.1): the WebSocket event stream is
// the state source, HTTP is not polled per turn. The mock answers the state
// endpoint with a turn the event stream never mentions; if the loop read it,
// the submitted turn would differ and the state counter would be non-zero.
func TestStateChannelIsWebSocketOnly(t *testing.T) {
	var stateCalls int32
	var actions int32
	upgrader := websocket.Upgrader{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/state":
			atomic.AddInt32(&stateCalls, 1)
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"turn":99,"game_over":false,"player_id":"p1"}`)
		case "/ws":
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			// The real server's push contract: CONNECTED + OBSERVATION on
			// connect, then the turn's verdicts and the next OBSERVATION
			// after every submitted action.
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"CONNECTED","message":"connected"}`))
			turn := 0
			_ = conn.WriteMessage(websocket.TextMessage, []byte(observationEvent(turn, false, 5)))
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
				atomic.AddInt32(&actions, 1)
				_ = conn.WriteMessage(websocket.TextMessage,
					[]byte(fmt.Sprintf(`{"type":"ACTION_ACCEPTED","turn":%d}`, turn)))
				_ = conn.WriteMessage(websocket.TextMessage,
					[]byte(fmt.Sprintf(`{"type":"TURN_RESOLVED","turn":%d,"results":[]}`, turn)))
				turn++
				_ = conn.WriteMessage(websocket.TextMessage, []byte(observationEvent(turn, false, 5)))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	strat := &recordingStrategy{}
	l := NewWithLogger(api.New(srv.URL, "tok"), strat, discardLog(), 10)
	l.eventTimeout = 100 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = l.Run(ctx)

	if n := atomic.LoadInt32(&actions); n < 3 {
		t.Fatalf("actions submitted = %d, want ≥3", n)
	}
	if n := atomic.LoadInt32(&stateCalls); n != 0 {
		t.Errorf("HTTP state reads = %d, want 0: the state channel is the WebSocket, HTTP is the fallback only (§6.1)", n)
	}
	want := []int{0, 1, 2, 3}
	got := strat.decided()
	if len(got) < len(want) {
		t.Fatalf("decisions from turns %v, want at least %v", got, want)
	}
	for i, w := range want {
		if got[i] != w {
			t.Errorf("decision %d was made from turn %d, want %d (the HTTP turn 99 leaked into the loop)", i, got[i], w)
		}
	}
}

// TestNonObservationEventsDoNotAdvanceTurn pins the second rule of §6.1:
// ACTION_ACCEPTED, TURN_RESOLVED, ERROR and STILL_ALIVE are ordinary events,
// not turn signals. The mock pushes them with a turn ahead of the last
// OBSERVATION; the loop must neither play that turn nor treat the wait as
// over, and it must not submit a second action for the turn it already
// submitted.
func TestNonObservationEventsDoNotAdvanceTurn(t *testing.T) {
	var actions int32
	upgrader := websocket.Upgrader{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/state":
			// Silent-but-alive fallback: the slice confirms turn 0.
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"turn":0,"game_over":false,"player_id":"p1"}`)
		case "/ws":
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			_ = conn.WriteMessage(websocket.TextMessage, []byte(observationEvent(0, false, 5)))
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			atomic.AddInt32(&actions, 1)
			// Everything a resolved turn produces EXCEPT the new OBSERVATION:
			// the turn number moves, the state does not.
			for _, frame := range []string{
				`{"type":"ACTION_ACCEPTED","turn":0}`,
				`{"type":"TURN_RESOLVED","turn":0,"results":[{"turn":0,"player_id":"p1","action":{"type":"pass"},"accepted":true}]}`,
				`{"type":"ERROR","turn":1,"message":"stale turn"}`,
				`{"type":"STILL_ALIVE","turn":1}`,
			} {
				if err := conn.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
					return
				}
			}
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
	l := NewWithLogger(api.New(srv.URL, "tok"), passStrategy{}, slog.New(slog.NewTextHandler(&logBuf, nil)), 10)
	l.eventTimeout = 150 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	err := l.Run(ctx)

	if err != context.DeadlineExceeded {
		t.Errorf("expected the run to end via context timeout, got %v", err)
	}
	if n := atomic.LoadInt32(&actions); n != 1 {
		t.Errorf("actions submitted = %d, want 1: TURN_RESOLVED/ERROR/STILL_ALIVE are not turn signals (§6.1)", n)
	}
	if strings.Contains(logBuf.String(), "connection lost") {
		t.Errorf("ordinary events were treated as a connection problem:\n%s", logBuf.String())
	}
	// The ERROR verdict must stay diagnosable.
	if !strings.Contains(logBuf.String(), "server rejected action") ||
		!strings.Contains(logBuf.String(), "stale turn") {
		t.Errorf("ERROR event was not logged:\n%s", logBuf.String())
	}
}

// TestSilentEventStreamUsesHTTPSlice pins the fallback of §6.1: when the
// event stream says nothing for eventTimeout, exactly one HTTP state slice is
// taken and, when it is newer, the loop plays that turn.
func TestSilentEventStreamUsesHTTPSlice(t *testing.T) {
	var stateCalls, actions int32
	upgrader := websocket.Upgrader{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/state":
			if atomic.AddInt32(&stateCalls, 1) == 1 {
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"turn":7,"game_over":false,"player_id":"p1","score":12}`)
				return
			}
			// Keep confirming turn 7: the slice is one read per wait, not a
			// polling loop.
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"turn":7,"game_over":false,"player_id":"p1","score":12}`)
		case "/ws":
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			// Upgrade, then total silence: no CONNECTED, no OBSERVATION.
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
				atomic.AddInt32(&actions, 1)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	strat := &recordingStrategy{}
	l := NewWithLogger(api.New(srv.URL, "tok"), strat, discardLog(), 10)
	l.eventTimeout = 150 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = l.Run(ctx)

	if n := atomic.LoadInt32(&actions); n == 0 {
		t.Fatal("the loop never played although the HTTP slice reported a newer turn")
	}
	if got := strat.decided(); got[0] != 7 {
		t.Errorf("decided from turn %v, want the slice turn 7 first", got)
	}
	if n := atomic.LoadInt32(&stateCalls); n > 12 {
		t.Errorf("state reads = %d: the slice became a polling loop (§6.1)", n)
	}
}

// TestEventBudgetRestartsOnEveryEvent pins what the 10 s budget measures: the
// silence of the stream, not the length of the wait. The mock keeps the match
// on turn 0 (paused) and heartbeats every 20 ms, so the stream never goes
// silent for eventTimeout and the loop must not read HTTP state at all — an
// HTTP read every eventTimeout while the server heartbeats is the timer
// polling §6.1 forbids. Parity with C# (a fresh CTS per event) and Python (a
// fresh recv() timeout per event).
func TestEventBudgetRestartsOnEveryEvent(t *testing.T) {
	var stateCalls, upgrades int32
	upgrader := websocket.Upgrader{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/state":
			atomic.AddInt32(&stateCalls, 1)
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"turn":0,"game_over":false,"player_id":"p1"}`)
		case "/ws":
			atomic.AddInt32(&upgrades, 1)
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			_ = conn.WriteMessage(websocket.TextMessage, []byte(observationEvent(0, false, 5)))
			stop := make(chan struct{})
			defer close(stop)
			go func() {
				// The server broadcasts STILL_ALIVE every 3 s during the game and
				// while waiting to start (round_manager); 20 ms makes the pause
				// outlast several event budgets inside one test.
				tick := time.NewTicker(20 * time.Millisecond)
				defer tick.Stop()
				for {
					select {
					case <-stop:
						return
					case <-tick.C:
						if err := conn.WriteMessage(websocket.TextMessage,
							[]byte(`{"type":"STILL_ALIVE","message":"server alive"}`)); err != nil {
							return
						}
					}
				}
			}()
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

	l := NewWithLogger(api.New(srv.URL, "tok"), passStrategy{}, discardLog(), 10)
	l.eventTimeout = 100 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
	defer cancel()
	if err := l.Run(ctx); err != context.DeadlineExceeded {
		t.Errorf("expected the run to end via context timeout, got %v", err)
	}

	if n := atomic.LoadInt32(&stateCalls); n != 0 {
		t.Errorf("HTTP state reads = %d, want 0: a heartbeating stream is not silent, so the §6.1 slice must not fire", n)
	}
	if n := atomic.LoadInt32(&upgrades); n != 1 {
		t.Errorf("WebSocket connections = %d, want 1: a heartbeating connection is alive", n)
	}
}

// TestSilentEventStreamWithFailingSliceReconnects is the client-side half of
// Measured against a real server behind a one-way black hole
// (netns + DROP on the server→client direction), the pre-refactoring
// HTTP-polling loop logged "failed to get observation during polling" 17
// times, never reconnected and stayed a zombie forever, because a failing
// poll was only logged. In the canonical scheme a silent event stream plus a
// failing state slice means the peer is gone: the loop must reconnect.
func TestSilentEventStreamWithFailingSliceReconnects(t *testing.T) {
	var upgrades int32
	var stateCalls int32
	upgrader := websocket.Upgrader{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/state":
			atomic.AddInt32(&stateCalls, 1)
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"error":"invalid or missing token"}`)
		case "/api/v1/join":
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"player_id":"p1","token":"t2","websocket_url":"/ws"}`)
		case "/ws":
			atomic.AddInt32(&upgrades, 1)
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			// Half-open: the socket accepts writes but nothing comes back.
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
	l := NewWithLogger(api.New(srv.URL, "tok"), passStrategy{}, slog.New(slog.NewTextHandler(&logBuf, nil)), 10)
	l.eventTimeout = 150 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = l.Run(ctx)

	if n := atomic.LoadInt32(&upgrades); n < 2 {
		t.Errorf("WebSocket connections = %d, want ≥2: a silent stream plus a failing slice must be treated as a lost connection (audit #198)", n)
	}
	if !strings.Contains(logBuf.String(), "event stream silent and state check failed") {
		t.Errorf("the silent-stream diagnosis is missing:\n%s", logBuf.String())
	}
}

// TestRunLogsRejectedAction: the WebSocket read loop used to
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
			if err := conn.WriteMessage(websocket.TextMessage, []byte(observationEvent(0, false, 1))); err != nil {
				return
			}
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
	l := NewWithLogger(api.New(srv.URL, "tok"), passStrategy{}, slog.New(slog.NewTextHandler(&logBuf, nil)), 10)
	l.eventTimeout = 150 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = l.Run(ctx) // ends via context timeout; the assertion is the log

	if !strings.Contains(logBuf.String(), "server rejected action") ||
		!strings.Contains(logBuf.String(), "not enough energy") {
		t.Errorf("rejected action was not logged:\n%s", logBuf.String())
	}
}

// TestRunStopsAtMaxReconnectsWhenSocketKeepsDropping: the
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

	l := NewWithLogger(api.New(srv.URL, "tok"), passStrategy{}, discardLog(), 2)

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	err := l.Run(ctx)

	// (AGENTS §13.1.7): exhausting the reconnect budget is the
	// designed ~20 s stop — Python returns from run() and C# breaks the
	// loop, both exiting with code 0. The Go client must not exit 1 for
	// the same scenario, so Run returns nil here.
	if err != nil {
		t.Fatalf("expected clean stop (nil error), got %v", err)
	}
}

// panickingStrategy simulates a bug in a student-edited strategy: Decide
// panics instead of returning.
type panickingStrategy struct{}

func (panickingStrategy) Decide(obs *models.Observation) *models.Action {
	panic("strategy bug: slice index out of range")
}

// TestRunSurvivesStrategyPanic (#322): a panic inside Strategy.Decide must
// not take the process down — exit 2 is not part of the documented
// contract (§13.1.7), and dying mid-match leaves the server holding the
// registration, so a restart with the same name is a fatal 409 until the
// match is restarted. The panic must route through the dead-connection
// path: the reconnect budget is consumed and Run returns the designed
// clean stop — the same verdict C#'s ThrowingStrategy pins.
func TestRunSurvivesStrategyPanic(t *testing.T) {
	var upgrades int32
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/state":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"turn":1,"game_over":false,"player_id":"p1"}`)
		case "/ws":
			atomic.AddInt32(&upgrades, 1)
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"CONNECTED","message":"connected"}`))
			_ = conn.WriteMessage(websocket.TextMessage, []byte(observationEvent(0, false, 5)))
			// The socket stays healthy: the loop must fail on the strategy,
			// not on the transport.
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

	l := NewWithLogger(api.New(srv.URL, "tok"), panickingStrategy{}, discardLog(), 3)
	l.eventTimeout = 100 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	// Before the fix this line took the whole test process down.
	err := l.Run(ctx)
	if err != nil {
		t.Fatalf("expected clean stop after the reconnect budget, got %v", err)
	}
	if n := atomic.LoadInt32(&upgrades); n < 3 {
		t.Errorf("WS handshakes = %d, want ≥3: the strategy panic must go through the reconnect path (initial + reconnects before the budget stops)", n)
	}
}

// TestBackoffIsInterruptible (AGENTS §13.1.5/§13.1.7): Ctrl+C is
// the documented stop path, but the reconnect loop slept through it with
// time.Sleep, so a stop pressed during the backoff looked like a hang for up
// to 2 s — inconsistent with waitForNextGame in the same file, which already
// waited on a cancellable timer.
func TestBackoffIsInterruptible(t *testing.T) {
	var upgrades int32
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/state":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"turn":1,"game_over":false,"player_id":"p1"}`)
		case "/ws":
			atomic.AddInt32(&upgrades, 1)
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

	// maxRetries is deliberately large: if the backoff ignored the context,
	// Run would stay in the reconnect cycle for maxRetries×2 s after the stop.
	l := NewWithLogger(api.New(srv.URL, "tok"), passStrategy{}, discardLog(), 50)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- l.Run(ctx) }()

	deadline := time.Now().Add(10 * time.Second)
	for atomic.LoadInt32(&upgrades) < 2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if atomic.LoadInt32(&upgrades) < 2 {
		t.Fatal("the loop never entered the reconnect cycle")
	}
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Run error = %v, want context.Canceled", err)
		}
	case <-time.After(reconnectDelay - 500*time.Millisecond):
		t.Fatalf("Run still had not returned %s after cancel: the reconnect backoff is not cancellable",
			reconnectDelay-500*time.Millisecond)
	}
}

// TestEventWindowExpiryDoesNotReconnect: a paused game (or a
// long pre-start wait) does not advance the turn and the server only sends
// STILL_ALIVE. Treating that as fatal dropped a healthy WebSocket and
// reconnected in a churn loop. The client keeps waiting on the same
// connection; only ctx cancellation ends the run.
func TestEventWindowExpiryDoesNotReconnect(t *testing.T) {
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
	l := NewWithLogger(api.New(srv.URL, "tok"), passStrategy{}, slog.New(slog.NewTextHandler(&logBuf, nil)), 10)
	l.eventTimeout = 200 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := l.Run(ctx)

	if got := atomic.LoadInt32(&upgrades); got != 1 {
		t.Errorf("WebSocket churn: %d connections for a paused game, want 1", got)
	}
	if err != context.DeadlineExceeded {
		t.Errorf("expected the run to end via context timeout, got %v", err)
	}
	if strings.Contains(logBuf.String(), "max reconnects") {
		t.Errorf("a paused match consumed the reconnect budget:\n%s", logBuf.String())
	}
}

// TestRunSurvivesWebSocketGameOverAndRejoins (AGENTS §13.4):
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
				// Game 1: OBSERVATION, then the submitted action, then
				// GAME_OVER (round_manager.broadcastGameOver) and the
				// socket drops.
				if err := conn.WriteMessage(websocket.TextMessage, []byte(observationEvent(0, false, 9))); err != nil {
					return
				}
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
			// Game 2: the state channel keeps working, so the loop plays.
			if err := conn.WriteMessage(websocket.TextMessage, []byte(observationEvent(0, false, 0))); err != nil {
				return
			}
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
	l := NewWithLogger(api.New(srv.URL, "tok"), passStrategy{}, slog.New(slog.NewTextHandler(&logBuf, nil)), 10)
	l.eventTimeout = 200 * time.Millisecond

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

// TestFinalSnapshotComesFromHTTP pins why the state slice stays in the
// scheme: broadcastGameOver sends GAME_OVER with only a message
// (twserver/internal/server/round_manager.go), so the result the client
// prints has to be read over HTTP.
func TestFinalSnapshotComesFromHTTP(t *testing.T) {
	var upgrades int32
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/state":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"turn":12,"game_over":true,"player_id":"p1","score":77}`)
		case "/api/v1/leaderboard":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"leaderboard":[{"player_id":"p1","score":77}]}`)
		case "/ws":
			atomic.AddInt32(&upgrades, 1)
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			_ = conn.WriteMessage(websocket.TextMessage, []byte(observationEvent(11, false, 70)))
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"GAME_OVER","message":"game has ended"}`))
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
	l := NewWithLogger(api.New(srv.URL, "tok"), passStrategy{}, slog.New(slog.NewTextHandler(&logBuf, nil)), 10)
	l.eventTimeout = 150 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = l.Run(ctx)

	if !strings.Contains(logBuf.String(), "final_turn=12") || !strings.Contains(logBuf.String(), "final_score=77") {
		t.Errorf("the final snapshot did not reach the report:\n%s", logBuf.String())
	}
	if strings.Contains(logBuf.String(), "final state unavailable") {
		t.Errorf("the final HTTP read failed:\n%s", logBuf.String())
	}
}

// TestRunSurvivesHTTPGameOverAndRejoins (AGENTS §13.4): the
// second game-over trajectory — the HTTP state reports game_over (the WS
// GAME_OVER event raced the wait, or StopGame's cleanupAll dropped the
// socket). The client must print the final state, wait for the reset,
// re-join and keep playing — the old code exited Run with nil.
func TestRunSurvivesHTTPGameOverAndRejoins(t *testing.T) {
	var stateCalls int32
	var joins int32
	var upgrades int32
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/state":
			switch atomic.AddInt32(&stateCalls, 1) {
			case 1:
				// The §13.2 check after the socket drop: the match ended
				// and the token is still alive.
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"turn":1,"game_over":true,"player_id":"p1","score":15}`)
			case 2:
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
			if atomic.AddInt32(&upgrades, 1) == 1 {
				// Game 1: state on the channel, then the socket dies with
				// no GAME_OVER event (cleanupAll).
				_ = conn.WriteMessage(websocket.TextMessage, []byte(observationEvent(0, false, 15)))
			}
			// No GAME_OVER event on the wire.
			conn.ReadMessage()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var logBuf strings.Builder
	l := NewWithLogger(api.New(srv.URL, "tok"), passStrategy{}, slog.New(slog.NewTextHandler(&logBuf, nil)), 10)
	l.eventTimeout = 200 * time.Millisecond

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

// TestRunWaitsWhenGameAlreadyOver (AGENTS §13.4): joining a
// finished match. The canonical client always dials first — the state
// channel is the state source — and the server refuses the WS handshake
// after a natural game over (api-spec §11), so the §13.2 state check is
// what finds game over. The client prints the final state and then waits
// for the server to reset the match; it must NOT return from Run while
// the server is alive, must not re-join and must not spend the reconnect
// budget.
func TestRunWaitsWhenGameAlreadyOver(t *testing.T) {
	var wsAttempts, joins int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/state":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"turn":12,"game_over":true,"player_id":"p1","score":30}`)
		case "/api/v1/join":
			atomic.AddInt32(&joins, 1)
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"error":"game already started — new players can join only before the start"}`)
		case "/api/v1/leaderboard":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"leaderboard":[{"player_id":"p1","score":30}]}`)
		default:
			atomic.AddInt32(&wsAttempts, 1)
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"error":"game over — press Enter to stop the match"}`)
		}
	}))
	defer srv.Close()

	var logBuf strings.Builder
	l := NewWithLogger(api.New(srv.URL, "tok"), passStrategy{}, slog.New(slog.NewTextHandler(&logBuf, nil)), 10)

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
	if n := atomic.LoadInt32(&joins); n != 0 {
		t.Errorf("join calls = %d, want 0: the token is still valid, §13.2 must not re-join", n)
	}
	// The canonical client always dials once — the state channel is the state
	// source — but the refused handshake must not turn into dial churn.
	if n := atomic.LoadInt32(&wsAttempts); n != 1 {
		t.Errorf("WebSocket handshakes = %d, want 1: one dial, then the game-over wait state (§13.4)", n)
	}
	if strings.Contains(logBuf.String(), "max reconnects") {
		t.Errorf("the refused handshake was charged to the reconnect budget:\n%s", logBuf.String())
	}
}

// TestRunStopsAtMaxReconnectsWhileWaitingForNextGame (
// AGENTS §13.4/§13.1.5): the wait state must not turn the client immortal.
// When the server process disappears (state 401 + join connection errors,
// non-fatal), the failure budget applies: max_retries polls with the 2 s
// backoff, then the client stops cleanly — exit code 0, nil error, parity
// with the reconnect-budget stop.
func TestRunStopsAtMaxReconnectsWhileWaitingForNextGame(t *testing.T) {
	var stateCalls int32
	var joins int32
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/state":
			switch atomic.AddInt32(&stateCalls, 1) {
			case 1:
				// The match ends; the client sees game_over via the §13.2
				// check after the socket drop.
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
	l := NewWithLogger(api.New(srv.URL, "tok"), passStrategy{}, slog.New(slog.NewTextHandler(&logBuf, nil)), 2)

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

// TestRunStopsImmediatelyOnFatalJoinRejection: a fatal re-join
// rejection ("game stopped — restart to play again") is classified by
// connectOrReconnect, but Run treated every connect error as reconnectable —
// the client retried a condition the server will never lift, max_retries
// times with the 2 s backoff, instead of exiting at once as the Python and
// C# clients do (AGENTS §13.2).
func TestRunStopsImmediatelyOnFatalJoinRejection(t *testing.T) {
	var joins int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/state":
			// Token invalidated — the only condition under which the
			// client re-joins (§13.2).
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"error":"invalid or missing token"}`)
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
	l := NewWithLogger(api.New(srv.URL, "tok"), passStrategy{}, slog.New(slog.NewTextHandler(&logBuf, nil)), 10)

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
	if strings.Contains(logBuf.String(), "max reconnects") {
		t.Errorf("the fatal rejection was charged to the reconnect budget:\n%s", logBuf.String())
	}
}

// TestReconnectKeepsValidToken: a transient WebSocket failure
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

	l := NewWithLogger(api.New(srv.URL, "tok"), passStrategy{}, discardLog(), 10)

	conn, err := l.connectOrReconnect(context.Background())
	if err != nil {
		t.Fatalf("reconnect with a valid token must succeed, got %v", err)
	}
	conn.Close()
	if n := atomic.LoadInt32(&joins); n != 0 {
		t.Errorf("join calls = %d, want 0: a valid token must be reused, not re-joined", n)
	}
}

// TestRunGameOverDuringReconnectWaitsForNextGame (AGENTS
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
			atomic.AddInt32(&stateCalls, 1)
			// Natural game over: token still valid, the operator has not
			// stopped the match yet.
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"turn":5,"game_over":true,"player_id":"p1","score":42}`)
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
			// (api-spec §11).
			atomic.AddInt32(&wsAttempts, 1)
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"error":"game over — press Enter to stop the match"}`)
		}
	}))
	defer srv.Close()

	var logBuf strings.Builder
	l := NewWithLogger(api.New(srv.URL, "tok"), passStrategy{}, slog.New(slog.NewTextHandler(&logBuf, nil)), 3)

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

// discardLog keeps test output readable when the assertions are on the wire,
// not on the log.
func discardLog() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}
