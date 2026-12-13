package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"twserver/internal/game"
)

// newTestServer creates a Server backed by a test engine and an HTTP
// test server, returning the server, its URL, and a cleanup function.
func newTestServer(t *testing.T) (*Server, *httptest.Server, func()) {
	t.Helper()
	engine := game.NewEngine(game.Config{
		MaxPlayers: 4,
		MaxTurns:   10,
		TurnDelay:  500 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
	srv := New(engine)
	// Game over writes a results file; keep test artifacts out of the repo.
	srv.rounds.SetResultsDir(t.TempDir())
	// The match is NOT started here: registration closes when StartGame
	// runs (audit #79), so tests join first and call mustStart() when they
	// need the round loop running.
	ts := httptest.NewServer(testMux(srv))
	cleanup := func() {
		srv.Shutdown()
		ts.Close()
	}
	return srv, ts, cleanup
}

// testMux wires the API routes of srv onto a fresh ServeMux.
func testMux(srv *Server) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", srv.WebSocket)
	mux.HandleFunc("/join", srv.Join)
	mux.HandleFunc("/health", srv.Health)
	mux.HandleFunc("/state", srv.State)
	mux.HandleFunc("/leaderboard", srv.Leaderboard)
	mux.HandleFunc("/results", srv.Results)
	mux.HandleFunc("/start", srv.Start)
	mux.HandleFunc("/stop", srv.Stop)
	mux.HandleFunc("/pause", srv.PauseHTTP)
	mux.HandleFunc("/resume", srv.ResumeHTTP)
	return mux
}

// startGame starts the match through the local HTTP API. Registration is
// closed once this succeeds (audit #79), so tests join before calling it.
func startGame(t *testing.T, ts *httptest.Server) {
	t.Helper()
	resp, err := http.Post(ts.URL+"/start", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("start: expected 200, got %d", resp.StatusCode)
	}
}

// dialWS connects to the WebSocket endpoint with the given token.
func dialWS(t *testing.T, ts *httptest.Server, token string) *websocket.Conn {
	t.Helper()
	url := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws?token=" + token
	conn, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	return conn
}

// readLoop starts a goroutine that reads JSON events from the connection
// and sends them on the returned channel. It closes the channel when the
// connection is closed or a read error occurs.
func readLoop(conn *websocket.Conn) <-chan game.Event {
	ch := make(chan game.Event, 32)
	go func() {
		defer close(ch)
		for {
			var ev game.Event
			if err := conn.ReadJSON(&ev); err != nil {
				return
			}
			select {
			case ch <- ev:
			default:
				// Channel full, drop event.
			}
		}
	}()
	return ch
}

// readNext reads the next event from the channel, blocking with a timeout.
func readNext(t *testing.T, ch <-chan game.Event, timeout time.Duration) game.Event {
	t.Helper()
	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatal("channel closed")
		}
		return ev
	case <-time.After(timeout):
		t.Fatalf("timeout waiting for event")
	}
	return game.Event{}
}

// drainEvents reads all available events from the channel until no more
// arrive within the given idle timeout.
func drainEvents(ch <-chan game.Event, idle time.Duration) []game.Event {
	var events []game.Event
	start := time.Now()
	for time.Since(start) < idle {
		select {
		case ev, ok := <-ch:
			if !ok {
				return events
			}
			events = append(events, ev)
		case <-time.After(10 * time.Millisecond):
			// No data for 10ms, keep trying up to idle total.
		}
	}
	return events
}

// --- Integration: Connect ---

func TestIntegration_Connect(t *testing.T) {
	_, ts, cleanup := newTestServer(t)
	defer cleanup()

	// Join as Alice.
	resp, err := http.Post(ts.URL+"/join", "application/json",
		strings.NewReader(`{"name":"Alice"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var joinResp struct {
		PlayerID string `json:"player_id"`
		Token    string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&joinResp); err != nil {
		t.Fatal(err)
	}
	if joinResp.PlayerID == "" || joinResp.Token == "" {
		t.Fatal("missing player_id or token")
	}

	// Dial WebSocket and start read loop.
	conn := dialWS(t, ts, joinResp.Token)
	defer conn.Close()
	ch := readLoop(conn)

	// Should receive CONNECTED + OBSERVATION.
	events := drainEvents(ch, 100*time.Millisecond)
	if len(events) < 2 {
		t.Fatalf("expected at least 2 events, got %d", len(events))
	}
	if events[0].Type != "CONNECTED" {
		t.Errorf("expected CONNECTED, got %s", events[0].Type)
	}
	if events[1].Type != "OBSERVATION" {
		t.Errorf("expected OBSERVATION, got %s", events[1].Type)
	}
}

// --- Integration: Action submission and resolution ---

func TestIntegration_ActionFlow(t *testing.T) {
	_, ts, cleanup := newTestServer(t)
	defer cleanup()

	// Join two players.
	resp1, _ := http.Post(ts.URL+"/join", "application/json",
		strings.NewReader(`{"name":"Alice"}`))
	var p1 struct {
		PlayerID string `json:"player_id"`
		Token    string `json:"token"`
	}
	json.NewDecoder(resp1.Body).Decode(&p1)
	resp1.Body.Close()

	resp2, _ := http.Post(ts.URL+"/join", "application/json",
		strings.NewReader(`{"name":"Bob"}`))
	var p2 struct {
		PlayerID string `json:"player_id"`
		Token    string `json:"token"`
	}
	json.NewDecoder(resp2.Body).Decode(&p2)
	resp2.Body.Close()

	// Dial both players and start read loops.
	conn1 := dialWS(t, ts, p1.Token)
	defer conn1.Close()
	ch1 := readLoop(conn1)
	conn2 := dialWS(t, ts, p2.Token)
	defer conn2.Close()
	ch2 := readLoop(conn2)

	// Start the match: actions are processed only while it runs.
	startGame(t, ts)

	// Drain initial events.
	drainEvents(ch1, 100*time.Millisecond)
	drainEvents(ch2, 100*time.Millisecond)

	// Player 1 submits a pass action.
	action1 := `{"type":"ACTION","turn":0,"actions":[{"type":"pass"}]}`
	conn1.WriteMessage(websocket.TextMessage, []byte(action1))

	// Wait for ACTION_ACCEPTED on player 1.
	ev := readNext(t, ch1, 2*time.Second)
	if ev.Type != "ACTION_ACCEPTED" {
		t.Errorf("expected ACTION_ACCEPTED, got %s", ev.Type)
	}

	// Player 2 submits a pass action — this resolves the turn.
	action2 := `{"type":"ACTION","turn":0,"actions":[{"type":"pass"}]}`
	conn2.WriteMessage(websocket.TextMessage, []byte(action2))

	// Player 2 receives ACTION_ACCEPTED (their own submission).
	ev = readNext(t, ch2, 2*time.Second)
	if ev.Type != "ACTION_ACCEPTED" {
		t.Errorf("player 2: expected ACTION_ACCEPTED, got %s", ev.Type)
	}

	// Player 1 should receive TURN_RESOLVED + OBSERVATION.
	ev = readNext(t, ch1, 2*time.Second)
	if ev.Type != "TURN_RESOLVED" {
		t.Errorf("expected TURN_RESOLVED, got %s", ev.Type)
	}
	ev = readNext(t, ch1, 2*time.Second)
	if ev.Type != "OBSERVATION" {
		t.Errorf("expected OBSERVATION, got %s", ev.Type)
	}

	// Player 2 should also receive TURN_RESOLVED + OBSERVATION.
	ev = readNext(t, ch2, 2*time.Second)
	if ev.Type != "TURN_RESOLVED" {
		t.Errorf("player 2: expected TURN_RESOLVED, got %s", ev.Type)
	}
	ev = readNext(t, ch2, 2*time.Second)
	if ev.Type != "OBSERVATION" {
		t.Errorf("player 2: expected OBSERVATION, got %s", ev.Type)
	}
}

// --- Integration: Timeout resolution ---

func TestIntegration_TimeoutResolution(t *testing.T) {
	_, ts, cleanup := newTestServer(t)
	defer cleanup()

	// Join one player.
	resp, _ := http.Post(ts.URL+"/join", "application/json",
		strings.NewReader(`{"name":"Alice"}`))
	var p struct {
		PlayerID string `json:"player_id"`
		Token    string `json:"token"`
	}
	json.NewDecoder(resp.Body).Decode(&p)
	resp.Body.Close()

	conn := dialWS(t, ts, p.Token)
	defer conn.Close()
	ch := readLoop(conn)

	// Drain initial events.
	drainEvents(ch, 100*time.Millisecond)

	// Start the match (registration closed behind us, audit #79).
	startGame(t, ts)

	// Submit one action to start the turn.
	action := `{"type":"ACTION","turn":0,"actions":[{"type":"pass"}]}`
	conn.WriteMessage(websocket.TextMessage, []byte(action))

	// Wait for ACTION_ACCEPTED.
	ev := readNext(t, ch, 2*time.Second)
	if ev.Type != "ACTION_ACCEPTED" {
		t.Errorf("expected ACTION_ACCEPTED, got %s", ev.Type)
	}

	// Wait for timeout resolution (500ms timeout).
	ev = readNext(t, ch, 2*time.Second)
	if ev.Type != "TURN_RESOLVED" {
		t.Errorf("expected TURN_RESOLVED after timeout, got %s", ev.Type)
	}
}

// --- Integration: Reconnect ---

func TestIntegration_Reconnect(t *testing.T) {
	_, ts, cleanup := newTestServer(t)
	defer cleanup()

	// Join Alice.
	resp, _ := http.Post(ts.URL+"/join", "application/json",
		strings.NewReader(`{"name":"Alice"}`))
	var p struct {
		PlayerID string `json:"player_id"`
		Token    string `json:"token"`
	}
	json.NewDecoder(resp.Body).Decode(&p)
	resp.Body.Close()

	// Start the match first: a disconnect BEFORE the start removes the
	// registration (audit #80), and this test needs the token to survive.
	startGame(t, ts)

	// First connection.
	conn1 := dialWS(t, ts, p.Token)
	ch1 := readLoop(conn1)
	drainEvents(ch1, 100*time.Millisecond)
	conn1.Close()

	// Small delay to let disconnect process.
	time.Sleep(50 * time.Millisecond)

	// Second connection (reconnect).
	conn2 := dialWS(t, ts, p.Token)
	defer conn2.Close()
	ch2 := readLoop(conn2)

	// Should receive CONNECTED + OBSERVATION again.
	events := drainEvents(ch2, 100*time.Millisecond)
	if len(events) < 2 {
		t.Fatalf("expected at least 2 events on reconnect, got %d", len(events))
	}
	if events[0].Type != "CONNECTED" {
		t.Errorf("expected CONNECTED on reconnect, got %s", events[0].Type)
	}
}

// --- Integration: Health endpoint ---

func TestIntegration_Health(t *testing.T) {
	_, ts, cleanup := newTestServer(t)
	defer cleanup()

	resp, err := http.Get(ts.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	var result struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}
	if result.Status != "ok" {
		t.Errorf("expected status ok, got %s", result.Status)
	}
}

// --- Integration: Event ordering ---

func TestIntegration_EventOrdering(t *testing.T) {
	_, ts, cleanup := newTestServer(t)
	defer cleanup()

	// Join two players.
	resp1, _ := http.Post(ts.URL+"/join", "application/json",
		strings.NewReader(`{"name":"Alice"}`))
	var p1 struct {
		PlayerID string `json:"player_id"`
		Token    string `json:"token"`
	}
	json.NewDecoder(resp1.Body).Decode(&p1)
	resp1.Body.Close()

	resp2, _ := http.Post(ts.URL+"/join", "application/json",
		strings.NewReader(`{"name":"Bob"}`))
	var p2 struct {
		PlayerID string `json:"player_id"`
		Token    string `json:"token"`
	}
	json.NewDecoder(resp2.Body).Decode(&p2)
	resp2.Body.Close()

	conn1 := dialWS(t, ts, p1.Token)
	defer conn1.Close()
	ch1 := readLoop(conn1)
	conn2 := dialWS(t, ts, p2.Token)
	defer conn2.Close()
	ch2 := readLoop(conn2)

	drainEvents(ch1, 100*time.Millisecond)
	drainEvents(ch2, 100*time.Millisecond)

	// Start the match before submitting.
	startGame(t, ts)

	// Both submit actions.
	action1 := `{"type":"ACTION","turn":0,"actions":[{"type":"pass"}]}`
	action2 := `{"type":"ACTION","turn":0,"actions":[{"type":"pass"}]}`
	conn1.WriteMessage(websocket.TextMessage, []byte(action1))
	conn2.WriteMessage(websocket.TextMessage, []byte(action2))

	// Player 1 should receive: ACTION_ACCEPTED, TURN_RESOLVED, OBSERVATION.
	ev1 := readNext(t, ch1, 2*time.Second)
	if ev1.Type != "ACTION_ACCEPTED" {
		t.Errorf("expected ACTION_ACCEPTED, got %s", ev1.Type)
	}
	ev2 := readNext(t, ch1, 2*time.Second)
	if ev2.Type != "TURN_RESOLVED" {
		t.Errorf("expected TURN_RESOLVED, got %s", ev2.Type)
	}
	ev3 := readNext(t, ch1, 2*time.Second)
	if ev3.Type != "OBSERVATION" {
		t.Errorf("expected OBSERVATION, got %s", ev3.Type)
	}
}

// --- Integration: Results with zero players must not panic ---

func TestIntegration_ResultsNoPlayers(t *testing.T) {
	_, ts, cleanup := newTestServer(t)
	defer cleanup()

	resp, err := http.Get(ts.URL + "/results")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	var body struct {
		Turn        int             `json:"turn"`
		Leaderboard json.RawMessage `json:"leaderboard"`
		Results     json.RawMessage `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Turn != 0 {
		t.Errorf("expected turn 0 with no players, got %d", body.Turn)
	}
}

// TestIntegration_ResultsTurnNumber guards the old bug where GET /results
// reported the leader's SCORE as "turn". A joined player that never acts
// scores 0 while idle turns advance — "turn" must grow and must match the
// engine status, proving it is the turn number, not the score.
func TestIntegration_ResultsTurnNumber(t *testing.T) {
	_, ts, cleanup := newTestServer(t) // TurnDelay 500ms, started below
	defer cleanup()

	resp, err := http.Post(ts.URL+"/join", "application/json",
		strings.NewReader(`{"name":"Silent"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	startGame(t, ts)

	deadline := time.Now().Add(5 * time.Second)
	for {
		rresp, err := http.Get(ts.URL + "/results")
		if err != nil {
			t.Fatal(err)
		}
		var body struct {
			Turn        int `json:"turn"`
			Leaderboard []struct {
				Score int `json:"score"`
			} `json:"leaderboard"`
		}
		if err := json.NewDecoder(rresp.Body).Decode(&body); err != nil {
			rresp.Body.Close()
			t.Fatalf("decode: %v", err)
		}
		rresp.Body.Close()

		if body.Turn > 0 {
			// The only player scored nothing — a nonzero turn can only
			// come from the turn counter, not from the leaderboard.
			if len(body.Leaderboard) != 1 || body.Leaderboard[0].Score != 0 {
				t.Fatalf("expected one scoreless player, got %+v", body.Leaderboard)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("results turn stayed 0 while idle turns should advance (score-as-turn bug?)")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// --- Integration: start guard with zero players ---

func TestIntegration_StartGuardNoPlayers(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 4,
		MaxTurns:   10,
		TurnDelay:  500 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
	srv := New(engine) // not started, no config — bots will not be spawned
	mux := http.NewServeMux()
	mux.HandleFunc("/join", srv.Join)
	mux.HandleFunc("/start", srv.Start)
	ts := httptest.NewServer(mux)
	defer func() {
		srv.Shutdown()
		ts.Close()
	}()

	// Nobody has registered — starting must be rejected with 409.
	resp, err := http.Post(ts.URL+"/start", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusConflict {
		resp.Body.Close()
		t.Fatalf("expected 409 with no players, got %d", resp.StatusCode)
	}
	var body map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	resp.Body.Close()
	if !strings.Contains(body["error"], "no players registered") {
		t.Errorf("expected 'no players registered' error, got %q", body["error"])
	}

	// A player registers — start must now succeed.
	jresp, err := http.Post(ts.URL+"/join", "application/json",
		strings.NewReader(`{"name":"Alice"}`))
	if err != nil {
		t.Fatal(err)
	}
	jresp.Body.Close()

	sresp, err := http.Post(ts.URL+"/start", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sresp.Body.Close()
	if sresp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 after a player joined, got %d", sresp.StatusCode)
	}
}

// --- Integration: idle turns keep advancing without client actions ---

func TestIntegration_IdleTurnsAdvance(t *testing.T) {
	_, ts, cleanup := newTestServer(t) // TurnDelay 500ms, started below
	defer cleanup()

	// Join one player but never connect or act — turns must still advance.
	resp, err := http.Post(ts.URL+"/join", "application/json",
		strings.NewReader(`{"name":"Idle"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	startGame(t, ts)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rresp, err := http.Get(ts.URL + "/leaderboard")
		if err != nil {
			t.Fatal(err)
		}
		var body struct {
			Status struct {
				Turn int `json:"turn"`
			} `json:"status"`
		}
		if err := json.NewDecoder(rresp.Body).Decode(&body); err != nil {
			rresp.Body.Close()
			t.Fatalf("decode: %v", err)
		}
		rresp.Body.Close()
		if body.Status.Turn > 0 {
			return // turns advance on their own — no deadlock
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("turn did not advance within 5s while game was idle")
}

// --- Integration: global POST body size limit (api-spec "Общие положения") ---

func TestIntegration_PostBodySizeLimit(t *testing.T) {
	_, ts, cleanup := newTestServer(t)
	defer cleanup()

	// Declared oversized bodies must be rejected with 413 before the
	// handler touches them (console endpoints ignore bodies entirely,
	// so without the check the limit would be unenforced there).
	// Fresh reader per request: a shared one is exhausted after the first POST.
	for _, path := range []string{"/start", "/stop", "/pause", "/resume"} {
		oversized := strings.NewReader(strings.Repeat("x", maxRequestBodyBytes+1))
		resp, err := http.Post(ts.URL+path, "application/json", oversized)
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusRequestEntityTooLarge {
			t.Errorf("POST %s with oversized body: expected 413, got %d", path, resp.StatusCode)
		}
	}

	// JSON-parsing endpoint: oversized body fails the bounded decode → 400.
	resp, err := http.Post(ts.URL+"/join", "application/json",
		strings.NewReader(`{"name":"`+strings.Repeat("x", maxRequestBodyBytes)+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("POST /join with oversized body: expected 400, got %d", resp.StatusCode)
	}

	// Normal (empty-body) console commands keep working.
	for _, path := range []string{"/pause", "/resume"} {
		resp, err := http.Post(ts.URL+path, "application/json", http.NoBody)
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("POST %s with empty body: expected 200, got %d", path, resp.StatusCode)
		}
	}
}

// --- Integration: registration window (audit #79) ---

// TestIntegration_JoinClosedAfterStart: new participants are admitted only
// before the match starts. While the match runs, /join must answer 409; the
// window reopens after the match is stopped (a finished match must be
// stopped first — audit #32), which recreates the registration state.
func TestIntegration_JoinClosedAfterStart(t *testing.T) {
	_, ts, cleanup := newTestServer(t)
	defer cleanup()

	// Before the start, joining works.
	resp, err := http.Post(ts.URL+"/join", "application/json",
		strings.NewReader(`{"name":"Alice"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("join before start: expected 201, got %d", resp.StatusCode)
	}

	startGame(t, ts)

	// While the match runs, a new client is refused.
	resp, err = http.Post(ts.URL+"/join", "application/json",
		strings.NewReader(`{"name":"Late"}`))
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]string
	json.NewDecoder(resp.Body).Decode(&body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("join during match: expected 409, got %d: %v", resp.StatusCode, body)
	}
	if !strings.Contains(body["error"], "already started") {
		t.Errorf("join during match: expected 'already started' error, got %q", body["error"])
	}

	// Stopping the match reopens the registration window.
	sresp, err := http.Post(ts.URL+"/stop", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	sresp.Body.Close()
	if sresp.StatusCode != http.StatusOK {
		t.Fatalf("stop: expected 200, got %d", sresp.StatusCode)
	}

	resp, err = http.Post(ts.URL+"/join", "application/json",
		strings.NewReader(`{"name":"Late"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("join after stop: expected 201, got %d", resp.StatusCode)
	}
}

// --- Integration: disconnect policy (audit #80) ---

// joinPlayer registers a participant through the HTTP API and returns its
// id and token.
func joinPlayer(t *testing.T, ts *httptest.Server, name string) (string, string) {
	t.Helper()
	resp, err := http.Post(ts.URL+"/join", "application/json",
		strings.NewReader(`{"name":"`+name+`"}`))
	if err != nil {
		t.Fatalf("join %s: %v", name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("join %s: expected 201, got %d", name, resp.StatusCode)
	}
	var jr struct {
		PlayerID string `json:"player_id"`
		Token    string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&jr); err != nil {
		t.Fatalf("join %s decode: %v", name, err)
	}
	return jr.PlayerID, jr.Token
}

// leaderboardNames fetches /leaderboard and returns the participant names.
func leaderboardNames(t *testing.T, ts *httptest.Server) []string {
	t.Helper()
	resp, err := http.Get(ts.URL + "/leaderboard")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct {
		Leaderboard []struct {
			Name      string `json:"name"`
			Territory int    `json:"territory"`
		} `json:"leaderboard"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("leaderboard decode: %v", err)
	}
	names := make([]string, 0, len(body.Leaderboard))
	for _, p := range body.Leaderboard {
		names = append(names, p.Name)
	}
	return names
}

// TestWS_DisconnectBeforeStartRemovesPlayer: a client that connects during
// the registration phase and leaves without ever playing must not squat a
// slot — the registration (name, token, spawn cell) is undone.
func TestWS_DisconnectBeforeStartRemovesPlayer(t *testing.T) {
	_, ts, cleanup := newTestServer(t)
	defer cleanup()

	_, token := joinPlayer(t, ts, "Ghost")

	conn := dialWS(t, ts, token)
	conn.Close()

	// The leaderboard must drop the player.
	deadline := time.Now().Add(3 * time.Second)
	for {
		names := leaderboardNames(t, ts)
		if len(names) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("player still registered after pre-start disconnect: %v", names)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// The token is invalidated: /state must answer 401.
	sreq, err := http.NewRequest(http.MethodGet, ts.URL+"/state", nil)
	if err != nil {
		t.Fatal(err)
	}
	sreq.Header.Set("Authorization", "Bearer "+token)
	sresp, err := http.DefaultClient.Do(sreq)
	if err != nil {
		t.Fatal(err)
	}
	sresp.Body.Close()
	if sresp.StatusCode != http.StatusUnauthorized {
		t.Errorf("old token after pre-start disconnect: expected 401, got %d", sresp.StatusCode)
	}

	// The name and slot are free again.
	resp, err := http.Post(ts.URL+"/join", "application/json",
		strings.NewReader(`{"name":"Ghost"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Errorf("rejoin with the same name: expected 201, got %d", resp.StatusCode)
	}
}

// TestWS_DisconnectDuringMatchKeepsPlayer: a participant that drops while
// the match runs stays in the statistics — leaderboard entry, territory and
// a valid token for reconnecting.
func TestWS_DisconnectDuringMatchKeepsPlayer(t *testing.T) {
	_, ts, cleanup := newTestServer(t)
	defer cleanup()

	_, token := joinPlayer(t, ts, "Tank")
	startGame(t, ts)

	conn := dialWS(t, ts, token)
	time.Sleep(100 * time.Millisecond) // let CONNECTED/OBSERVATION flow
	conn.Close()
	time.Sleep(300 * time.Millisecond) // let the server process the disconnect

	names := leaderboardNames(t, ts)
	if len(names) != 1 || names[0] != "Tank" {
		t.Fatalf("mid-match disconnect must keep the player, leaderboard=%v", names)
	}

	// The token still works — the player may reconnect.
	sreq, err := http.NewRequest(http.MethodGet, ts.URL+"/state", nil)
	if err != nil {
		t.Fatal(err)
	}
	sreq.Header.Set("Authorization", "Bearer "+token)
	sresp, err := http.DefaultClient.Do(sreq)
	if err != nil {
		t.Fatal(err)
	}
	sresp.Body.Close()
	if sresp.StatusCode != http.StatusOK {
		t.Errorf("token after mid-match disconnect: expected 200, got %d", sresp.StatusCode)
	}

	// Reconnect works and the territory (base cell) is intact.
	conn2 := dialWS(t, ts, token)
	defer conn2.Close()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		var body struct {
			Leaderboard []struct {
				Name      string `json:"name"`
				Territory int    `json:"territory"`
			} `json:"leaderboard"`
		}
		rresp, err := http.Get(ts.URL + "/leaderboard")
		if err == nil {
			json.NewDecoder(rresp.Body).Decode(&body)
			rresp.Body.Close()
			if len(body.Leaderboard) == 1 && body.Leaderboard[0].Territory >= 1 {
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("territory not preserved after mid-match disconnect")
}

// TestIntegration_MixedMatchBotsAndClient: StartGame must top the match up
// to max_players with built-in bots (twserver/AGENTS §15.2) while an
// external WS client plays through the same engine, round loop and
// validation as the bots (root AGENTS §3.3).
func TestIntegration_MixedMatchBotsAndClient(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 4,
		MaxTurns:   50, // long enough that the match cannot end mid-test
		TurnDelay:  200 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
	cfg := &GameConfig{
		MaxPlayers:  4,
		MaxTurns:    50,
		BotsEnabled: true,
		ResultsDir:  t.TempDir(),
	}
	srv := NewWithConfig(engine, cfg)
	ts := httptest.NewServer(testMux(srv))
	defer func() {
		srv.Shutdown()
		ts.Close()
	}()

	_, token := joinPlayer(t, ts, "Human")
	conn := dialWS(t, ts, token)
	defer conn.Close()

	startGame(t, ts)

	bm := srv.GetBotManager()
	waitForCond(t, 5*time.Second, func() bool { return len(bm.BotIDs()) == 3 }, "three bots to register")

	// The leaderboard shows all four participants: one human, three bots
	// from the rotation front (BuildBotList names).
	names := leaderboardNames(t, ts)
	if len(names) != 4 {
		t.Fatalf("leaderboard has %d players (%v), want 4", len(names), names)
	}
	want := map[string]bool{"Human": true, "Bot-aggressive-1": true, "Bot-defensive-2": true, "Bot-expansion-3": true}
	for _, n := range names {
		if !want[n] {
			t.Errorf("unexpected leaderboard name %q, want %v", n, want)
		}
	}

	// Turns advance, and the bots' actions flow through the engine — the
	// bot history records the engine verdicts, proving the bots played
	// through the shared resolution path.
	waitForCond(t, 5*time.Second, func() bool { return engine.Turn() >= 2 }, "turns to advance")
	waitForCond(t, 5*time.Second, func() bool { return len(bm.LogEntries()) > 0 }, "bot actions to be recorded")
}

// TestIntegration_HumanTookBotNameStartsRestOfRoster: a human who
// registered a bot-rotation name through /join before the start must
// displace only that one agent — /start still succeeds and the remaining
// bots play (audit #247; before the fix the collision rolled the whole
// roster back and the match ran with no bots at all).
func TestIntegration_HumanTookBotNameStartsRestOfRoster(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 4,
		MaxTurns:   50, // long enough that the match cannot end mid-test
		TurnDelay:  200 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
	cfg := &GameConfig{
		MaxPlayers:  4,
		MaxTurns:    50,
		BotsEnabled: true,
		ResultsDir:  t.TempDir(),
	}
	srv := NewWithConfig(engine, cfg)
	ts := httptest.NewServer(testMux(srv))
	defer func() {
		srv.Shutdown()
		ts.Close()
	}()

	// The name is from the BuildBotList rotation front.
	joinPlayer(t, ts, "Bot-aggressive-1")

	startGame(t, ts) // must be 200 despite the collision

	bm := srv.GetBotManager()
	waitForCond(t, 5*time.Second, func() bool { return len(bm.BotIDs()) == 2 }, "two remaining bots to register")

	names := leaderboardNames(t, ts)
	if len(names) != 3 {
		t.Fatalf("leaderboard has %d players (%v), want 3", len(names), names)
	}
	want := map[string]bool{"Bot-aggressive-1": true, "Bot-defensive-2": true, "Bot-expansion-3": true}
	for _, n := range names {
		if !want[n] {
			t.Errorf("unexpected leaderboard name %q, want %v", n, want)
		}
	}

	// The surviving bots actually play through the shared round loop.
	waitForCond(t, 5*time.Second, func() bool { return len(bm.LogEntries()) > 0 }, "bot actions to be recorded")
}

// TestIntegration_StopStartCycle: StopGame invalidates tokens and resets
// the match; the same player name can rejoin with a fresh token and the
// next StartGame runs a working round loop from turn 0 (audit #78;
// guards the #27/#32 lifecycle fixes).
func TestIntegration_StopStartCycle(t *testing.T) {
	srv, ts, cleanup := newTestServer(t)
	defer cleanup()

	_, token := joinPlayer(t, ts, "Alice")
	conn := dialWS(t, ts, token)
	startGame(t, ts)
	waitForCond(t, 5*time.Second, func() bool { return srv.engine.Turn() >= 1 }, "first turn to resolve")
	conn.Close()

	// Stop through the console endpoint.
	resp, err := http.Post(ts.URL+"/stop", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stop: expected 200, got %d", resp.StatusCode)
	}

	// The old token is dead: StopGame cleared all tokens.
	req, err := http.NewRequest(http.MethodGet, ts.URL+"/state", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("state with stale token: expected 401, got %d", resp.StatusCode)
	}

	// Registration is open again and the freed name can be reused.
	_, token2 := joinPlayer(t, ts, "Alice")
	if token2 == token {
		t.Error("rejoin must produce a fresh token")
	}

	// Start again: the round loop was restarted and turns advance from 0.
	if turn := srv.engine.Turn(); turn != 0 {
		t.Errorf("turn after stop = %d, want 0 (engine reset)", turn)
	}
	startGame(t, ts)
	waitForCond(t, 5*time.Second, func() bool { return srv.engine.Turn() >= 1 }, "turns to advance after restart")
}

// TestIntegration_GameOverDeliveredOverWebSocket (audit #148): when the
// match ends naturally the server must deliver GAME_OVER over the
// WebSocket and end the connection with a close frame. cleanupAll used to
// close the socket right after closing the outbound queue — the writer
// goroutine never got to drain the queue, so GAME_OVER was lost (live
// probe: 0/3 delivered) and clients saw an abrupt 1006 close instead of
// the close frame.
func TestIntegration_GameOverDeliveredOverWebSocket(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   1,
		TurnDelay:  50 * time.Millisecond,
		Width:      10,
		Height:     10,
	})
	srv := New(engine)
	srv.rounds.SetResultsDir(t.TempDir())
	defer srv.Shutdown()
	ts := httptest.NewServer(testMux(srv))
	defer ts.Close()

	_, token := joinPlayer(t, ts, "Watcher")
	conn := dialWS(t, ts, token)
	defer conn.Close()

	startGame(t, ts)

	// Read until the server ends the connection.
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	sawGameOver := false
	var readErr error
	for {
		var ev game.Event
		if err := conn.ReadJSON(&ev); err != nil {
			readErr = err
			break
		}
		if ev.Type == "GAME_OVER" {
			sawGameOver = true
		}
	}
	if !sawGameOver {
		t.Error("GAME_OVER was never delivered over the WebSocket")
	}
	// The connection must end with a WebSocket close frame (the writer
	// drains the queue and sends it), not an abrupt TCP reset.
	var ce *websocket.CloseError
	if !errors.As(readErr, &ce) {
		t.Errorf("connection ended without a close frame: %v", readErr)
	}
}

// TestWS_RejectedAfterNaturalGameOver (audit #177): a match that ends
// naturally keeps its players and tokens alive until the operator stops it
// (StopGame is what invalidates them), but its event loop has already
// returned. A reconnect in that window used to be accepted: the client got
// CONNECTED + OBSERVATION, submitted an action and waited forever for a
// verdict — the inbound queue had no reader. Worse, the per-player pending
// counter never dropped, so a persistent client was eventually answered
// "too many pending actions" for a game that is simply over. The handshake
// is now refused with 409, the same way /join is refused after the start;
// the client's state check (twclients/AGENTS §13.2) reads game_over from
// /state and stops cleanly.
func TestWS_RejectedAfterNaturalGameOver(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   1,
		TurnDelay:  50 * time.Millisecond,
		Width:      10,
		Height:     10,
	})
	srv := New(engine)
	srv.rounds.SetResultsDir(t.TempDir())
	defer srv.Shutdown()
	ts := httptest.NewServer(testMux(srv))
	defer ts.Close()

	_, token := joinPlayer(t, ts, "Survivor")
	startGame(t, ts)

	// The match ends on its own: max_turns=1, nobody acts.
	deadline := time.Now().Add(5 * time.Second)
	for !engine.IsGameOver() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if !engine.IsGameOver() {
		t.Fatal("match never ended naturally")
	}

	// The token is still valid — only StopGame invalidates tokens and the
	// operator has not stopped the match — so the game-over guard is the
	// only thing that can refuse this dial.
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws?token=" + token
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err == nil {
		_ = conn.Close()
		t.Fatal("WebSocket accepted after the match ended — its actions would be swallowed without a verdict")
	}
	if resp == nil {
		t.Fatalf("reconnect after game over: no HTTP response: %v", err)
	}
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("reconnect after game over: expected 409, got %d", resp.StatusCode)
	}

	// The HTTP state check the client runs on a failed handshake still
	// answers and reports the finished match.
	req, err := http.NewRequest(http.MethodGet, ts.URL+"/state", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	sresp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer sresp.Body.Close()
	if sresp.StatusCode != http.StatusOK {
		t.Fatalf("state after game over: expected 200, got %d", sresp.StatusCode)
	}
	var st struct {
		GameOver bool `json:"game_over"`
	}
	if err := json.NewDecoder(sresp.Body).Decode(&st); err != nil {
		t.Fatal(err)
	}
	if !st.GameOver {
		t.Error("state must report game_over=true in the window before the stop")
	}
}
