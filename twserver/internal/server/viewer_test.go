package server

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"twserver/internal/game"
)

func newTestViewerServer(t *testing.T) (*Viewer, *httptest.Server, func()) {
	t.Helper()
	engine := game.NewEngine(game.Config{
		MaxPlayers: 4,
		MaxTurns:   10,
		TurnDelay:  500 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
	rm := NewRoundManager(engine, func() chan struct{} { c := make(chan struct{}); close(c); return c }())
	rm.SetResultsDir(t.TempDir())
	bm := NewBotManager(engine, rm, nil)
	v := NewViewer(engine, bm, rm)

	mux := http.NewServeMux()
	mux.HandleFunc("/", v.ServeViewerHandler)
	mux.HandleFunc("/viewer", v.ServeViewerHandler)
	mux.HandleFunc("/api/v1/viewer/", v.ServeViewerHandler)

	ts := httptest.NewServer(mux)
	cleanup := func() {
		ts.Close()
	}
	return v, ts, cleanup
}

// --- ServeViewer / ServeIndex ---

func TestServeViewer(t *testing.T) {
	_, ts, cleanup := newTestViewerServer(t)
	defer cleanup()

	resp, err := http.Get(ts.URL + "/viewer")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected 200, got %d", resp.StatusCode)
	}
	if resp.Header.Get("Content-Type") != "text/html; charset=utf-8" {
		t.Errorf("expected text/html, got %s", resp.Header.Get("Content-Type"))
	}
}

func TestServeRoot(t *testing.T) {
	_, ts, cleanup := newTestViewerServer(t)
	defer cleanup()

	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected 200, got %d", resp.StatusCode)
	}
}

// --- ServeState ---

func TestServeState(t *testing.T) {
	_, ts, cleanup := newTestViewerServer(t)
	defer cleanup()

	resp, err := http.Get(ts.URL + "/api/v1/viewer/state")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected 200, got %d", resp.StatusCode)
	}

	var state map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&state); err != nil {
		t.Fatalf("decode state: %v", err)
	}

	if _, ok := state["turn"]; !ok {
		t.Error("expected 'turn' in state")
	}
	if _, ok := state["players"]; !ok {
		t.Error("expected 'players' in state")
	}
	if _, ok := state["cells"]; !ok {
		t.Error("expected 'cells' in state")
	}
	if _, ok := state["width"]; !ok {
		t.Error("expected 'width' in state")
	}
	if _, ok := state["height"]; !ok {
		t.Error("expected 'height' in state")
	}
}

func TestServeState_MethodNotAllowed(t *testing.T) {
	_, ts, cleanup := newTestViewerServer(t)
	defer cleanup()

	resp, err := http.Post(ts.URL+"/api/v1/viewer/state", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("expected 405, got %d", resp.StatusCode)
	}
}

// --- ServeHistory ---

func TestServeHistory(t *testing.T) {
	_, ts, cleanup := newTestViewerServer(t)
	defer cleanup()

	resp, err := http.Get(ts.URL + "/api/v1/viewer/history")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected 200, got %d", resp.StatusCode)
	}

	var entries []BotLogEntry
	if err := json.NewDecoder(resp.Body).Decode(&entries); err != nil {
		t.Fatalf("decode history: %v", err)
	}
	// Initially empty since no bots are running.
	if len(entries) != 0 {
		t.Errorf("expected 0 history entries, got %d", len(entries))
	}
}

func TestServeHistory_MethodNotAllowed(t *testing.T) {
	_, ts, cleanup := newTestViewerServer(t)
	defer cleanup()

	resp, err := http.Post(ts.URL+"/api/v1/viewer/history", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("expected 405, got %d", resp.StatusCode)
	}
}

// --- ServeEvents (SSE) ---

func TestServeEvents(t *testing.T) {
	_, ts, cleanup := newTestViewerServer(t)
	defer cleanup()

	resp, err := http.Get(ts.URL + "/api/v1/viewer/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected 200, got %d", resp.StatusCode)
	}

	// Check SSE headers.
	if resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Errorf("expected text/event-stream, got %s", resp.Header.Get("Content-Type"))
	}
	if resp.Header.Get("Cache-Control") != "no-cache" {
		t.Errorf("expected no-cache, got %s", resp.Header.Get("Cache-Control"))
	}

	// Read initial state event.
	var buf [1024]byte
	n, err := resp.Body.Read(buf[:])
	if err != nil {
		t.Fatalf("read SSE: %v", err)
	}
	data := string(buf[:n])
	if len(data) == 0 {
		t.Fatal("expected SSE data")
	}
	// Should start with "event: state"
	if len(data) < 12 || data[:12] != "event: state" {
		t.Errorf("expected SSE event: state, got: %s", data[:min(50, len(data))])
	}
}

func TestServeEvents_MethodNotAllowed(t *testing.T) {
	_, ts, cleanup := newTestViewerServer(t)
	defer cleanup()

	resp, err := http.Post(ts.URL+"/api/v1/viewer/events", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("expected 405, got %d", resp.StatusCode)
	}
}

// --- ServeViewerHandler routing ---

func TestServeViewerHandler_Routes(t *testing.T) {
	_, ts, cleanup := newTestViewerServer(t)
	defer cleanup()

	tests := []struct {
		path string
		code int
	}{
		{"/", http.StatusOK},
		{"/viewer", http.StatusOK},
		{"/api/v1/viewer/state", http.StatusOK},
		{"/api/v1/viewer/events", http.StatusOK},
		{"/api/v1/viewer/history", http.StatusOK},
		{"/nonexistent", http.StatusOK}, // SPA: unknown paths serve the viewer HTML
	}

	for _, tt := range tests {
		resp, err := http.Get(ts.URL + tt.path)
		if err != nil {
			t.Fatalf("GET %s: %v", tt.path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != tt.code {
			t.Errorf("GET %s: expected %d, got %d", tt.path, tt.code, resp.StatusCode)
		}
	}
}

// --- buildViewerState ---

func TestBuildViewerState(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 4,
		MaxTurns:   10,
		TurnDelay:  500 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
	rm := NewRoundManager(engine, func() chan struct{} { c := make(chan struct{}); close(c); return c }())
	rm.SetResultsDir(t.TempDir())
	bm := NewBotManager(engine, rm, nil)
	v := NewViewer(engine, bm, rm)

	// Join a player so leaderboard is non-empty.
	_, err := engine.Join("TestPlayer")
	if err != nil {
		t.Fatalf("Join: %v", err)
	}

	state := v.viewerState()

	if state["width"] != 20 {
		t.Errorf("expected width 20, got %v", state["width"])
	}
	if state["height"] != 20 {
		t.Errorf("expected height 20, got %v", state["height"])
	}
	if state["turn"] != 0 {
		t.Errorf("expected turn 0, got %v", state["turn"])
	}
	players, ok := state["players"].([]map[string]interface{})
	if !ok {
		t.Fatal("expected players to be a slice")
	}
	if len(players) != 1 {
		t.Errorf("expected 1 player, got %d", len(players))
	}
}

func TestBuildViewerState_NoPlayersUsesEngineDimensions(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   5,
		TurnDelay:  100 * time.Millisecond,
		Width:      12,
		Height:     11,
	})
	rm := NewRoundManager(engine, func() chan struct{} { c := make(chan struct{}); close(c); return c }())
	rm.SetResultsDir(t.TempDir())
	bm := NewBotManager(engine, rm, nil)
	v := NewViewer(engine, bm, rm)

	// No players registered (before first join / after stop): the snapshot
	// must still report the real engine dimensions, not hardcoded defaults.
	state := v.viewerState()
	if state["width"] != 12 {
		t.Errorf("expected width 12, got %v", state["width"])
	}
	if state["height"] != 11 {
		t.Errorf("expected height 11, got %v", state["height"])
	}
	if cells, ok := state["cells"].([]map[string]interface{}); !ok || len(cells) != 0 {
		t.Errorf("expected empty cells slice, got %v", state["cells"])
	}
}

func TestBuildViewerState_GameOver(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   2,
		TurnDelay:  100 * time.Millisecond,
		Width:      10,
		Height:     10,
	})
	rm := NewRoundManager(engine, func() chan struct{} { c := make(chan struct{}); close(c); return c }())
	rm.SetResultsDir(t.TempDir())
	bm := NewBotManager(engine, rm, nil)
	v := NewViewer(engine, bm, rm)

	p1, _ := engine.Join("P1")
	p2, _ := engine.Join("P2")

	// Connect both players; actions are submitted through SubmitAction.
	rm.Connect(p1.ID)
	rm.Connect(p2.ID)

	// Submit pass actions to resolve turns.
	rm.SubmitAction(p1.ID, game.ActionMessage{Type: "ACTION", Turn: 0, Actions: []game.Action{{Type: "pass"}}})
	rm.SubmitAction(p2.ID, game.ActionMessage{Type: "ACTION", Turn: 0, Actions: []game.Action{{Type: "pass"}}})
	time.Sleep(200 * time.Millisecond)

	rm.SubmitAction(p1.ID, game.ActionMessage{Type: "ACTION", Turn: 1, Actions: []game.Action{{Type: "pass"}}})
	rm.SubmitAction(p2.ID, game.ActionMessage{Type: "ACTION", Turn: 1, Actions: []game.Action{{Type: "pass"}}})
	time.Sleep(200 * time.Millisecond)

	state := v.viewerState()
	if state["game_over"] != true {
		t.Errorf("expected game_over true, got %v", state["game_over"])
	}
	// A match that finished on its own but has not been stopped by the
	// operator yet is the "stopped" window.
	if state["phase"] != "stopped" {
		t.Errorf("expected phase stopped after game over, got %v", state["phase"])
	}
}

// --- Viewer with bots ---

func TestViewerWithBots(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 6,
		MaxTurns:   10,
		TurnDelay:  500 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
	rm := NewRoundManager(engine, func() chan struct{} { c := make(chan struct{}); close(c); return c }())
	rm.SetResultsDir(t.TempDir())

	// Pre-build bot agents.
	agents, err := BuildBotList(&GameConfig{BotsEnabled: true, MaxPlayers: 6})
	if err != nil {
		t.Fatalf("BuildBotList: %v", err)
	}
	bm := NewBotManager(engine, rm, agents)
	v := NewViewer(engine, bm, rm)

	// Start bots.
	err = bm.StartBotsOnDemand(2)
	if err != nil {
		t.Fatalf("StartBots: %v", err)
	}

	// Give bots time to make at least one decision.
	time.Sleep(1 * time.Second)

	// Check history has entries.
	entries := bm.LogEntries()
	if len(entries) == 0 {
		t.Error("expected bot log entries after running bots")
	}

	// Check viewer state includes bot players.
	state := v.viewerState()
	players, ok := state["players"].([]map[string]interface{})
	if !ok {
		t.Fatal("expected players to be a slice")
	}
	if len(players) != 2 {
		t.Errorf("expected 2 players (bots), got %d", len(players))
	}

	bm.Shutdown()
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// --- SSE initial data contains valid JSON ---

func TestServeEvents_InitialDataValidJSON(t *testing.T) {
	_, ts, cleanup := newTestViewerServer(t)
	defer cleanup()

	resp, err := http.Get(ts.URL + "/api/v1/viewer/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	// Read only the initial burst of data (state + history events).
	// SSE is a long-lived connection, so we close the body after a short delay
	// to unblock io.ReadAll.
	var fullData []byte
	type readResult struct {
		data []byte
		err  error
	}
	ch := make(chan readResult, 1)
	go func() {
		data, err := io.ReadAll(resp.Body)
		ch <- readResult{data, err}
	}()
	// Close the body after a brief delay so io.ReadAll returns.
	go func() {
		time.Sleep(200 * time.Millisecond)
		resp.Body.Close()
	}()
	select {
	case result := <-ch:
		fullData = result.data
		if result.err != nil {
			errStr := result.err.Error()
			if !strings.Contains(errStr, "timeout") && !strings.Contains(errStr, "closed") {
				t.Fatalf("read SSE body: %v", result.err)
			}
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout reading SSE initial data")
	}

	// Find the state event's JSON data.
	// SSE format: "event: state\ndata: {...}\n\n"
	stateIdx := bytesIndex(fullData, []byte("event: state"))
	if stateIdx < 0 {
		t.Fatalf("could not find state event in SSE data: %s", string(fullData))
	}
	// Find the JSON object after "data: "
	dataPrefix := []byte("data: ")
	dataStart := bytesIndex(fullData[stateIdx:], dataPrefix)
	if dataStart < 0 {
		t.Fatalf("could not find data: prefix in state event: %s", string(fullData))
	}
	dataStart += stateIdx + len(dataPrefix)

	// Find the closing brace of the JSON object.
	jsonEnd := bytesIndex(fullData[dataStart:], []byte("}\n"))
	if jsonEnd < 0 {
		t.Fatalf("could not find end of JSON in state event: %s", string(fullData))
	}
	jsonStr := string(fullData[dataStart : dataStart+jsonEnd+1])

	var state map[string]interface{}
	if err := json.Unmarshal([]byte(jsonStr), &state); err != nil {
		t.Fatalf("invalid JSON in SSE state event: %v, data: %s", err, jsonStr)
	}
}

func bytesIndex(data, sep []byte) int {
	for i := 0; i <= len(data)-len(sep); i++ {
		match := true
		for j := 0; j < len(sep); j++ {
			if data[i+j] != sep[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

func findEventEnd(data []byte) int {
	for i := 0; i < len(data)-3; i++ {
		if data[i] == '\n' && data[i+1] == '\n' {
			return i + 2
		}
	}
	return -1
}

func findJSONStart(data []byte) int {
	for i := 0; i < len(data); i++ {
		if data[i] == '{' {
			return i
		}
	}
	return -1
}

// --- Viewer cleanup ---

func TestViewer_ClientRemoval(t *testing.T) {
	_, ts, cleanup := newTestViewerServer(t)
	defer cleanup()

	// Connect and immediately close.
	resp, err := http.Get(ts.URL + "/api/v1/viewer/events")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	// Give the viewer time to process the disconnect.
	time.Sleep(100 * time.Millisecond)

	// The viewer should still be functional.
	resp2, err := http.Get(ts.URL + "/api/v1/viewer/state")
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()

	if resp2.StatusCode != http.StatusOK {
		t.Errorf("expected 200 after client disconnect, got %d", resp2.StatusCode)
	}
}

func TestMinimalState_Shape(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   7,
		TurnDelay:  100 * time.Millisecond,
		Width:      14,
		Height:     13,
	})

	// The fallback snapshot must carry real engine dimensions and empty
	// players/cells — the shape the SSE frontend can always render.
	state := minimalState(engine, engine.Status(), PhaseWaiting)
	if state["width"] != 14 || state["height"] != 13 {
		t.Errorf("expected engine dimensions 14x13, got %vx%v", state["width"], state["height"])
	}
	if state["max_turns"] != 7 {
		t.Errorf("expected max_turns 7, got %v", state["max_turns"])
	}
	// The phase survives the fallback: this is the frame the viewer shows
	// before the first player joins, so the Status label must not go blank.
	if state["phase"] != "waiting" {
		t.Errorf("expected phase waiting, got %v", state["phase"])
	}
	if cells, ok := state["cells"].([]map[string]interface{}); !ok || len(cells) != 0 {
		t.Errorf("expected empty cells slice, got %v", state["cells"])
	}
	if players, ok := state["players"].([]map[string]interface{}); !ok || len(players) != 0 {
		t.Errorf("expected empty players slice, got %v", state["players"])
	}
}

// TestBuildViewerState_ConcurrentWithClearPlayers: production can clear
// players (StopGame) between Leaderboard() and Observation() inside
// buildViewerState. A nil Observation must fall back to the minimal
// snapshot instead of panicking in the monitoring goroutine.
func TestBuildViewerState_ConcurrentWithClearPlayers(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   200,
		TurnDelay:  50 * time.Millisecond,
		Width:      10,
		Height:     10,
	})
	rm := NewRoundManager(engine, func() chan struct{} { c := make(chan struct{}); close(c); return c }())
	defer rm.Shutdown()
	rm.SetResultsDir(t.TempDir())
	bm := NewBotManager(engine, rm, nil)
	v := NewViewer(engine, bm, rm)

	// Churn goroutine: continuously clear players while the main loop
	// re-registers one and takes snapshots — maximizes the window where
	// the leaderboard is non-empty but Observation fails.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			engine.ClearPlayers()
		}
	}()

	for i := 0; i < 500; i++ {
		// The churn goroutine may or may not have cleared P1 yet; a
		// duplicate-name error just means the player still exists — both
		// states are valid inputs for the snapshot.
		engine.Join("P1") //nolint:errcheck // duplicate name is expected here
		state := v.viewerState()
		if state == nil {
			t.Fatalf("buildViewerState returned nil at iteration %d", i)
		}
	}
	close(stop)
	wg.Wait()
}

// TestViewerSPAFallbackCarriesNoCacheHeaders: api-spec §12.1
// declares the no-cache header set for the viewer page, and the SPA
// fallback serves the same page on unknown non-API paths. The fallback
// used its own write path without those headers, so a browser could cache
// the fallback copy of the page while /viewer stayed fresh.
func TestViewerSPAFallbackCarriesNoCacheHeaders(t *testing.T) {
	_, ts, cleanup := newTestViewerServer(t)
	defer cleanup()

	for _, path := range []string{"/viewer", "/some/unknown/spa/path"} {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: status %d, want 200", path, resp.StatusCode)
		}
		if !strings.Contains(string(body), "<html") {
			t.Errorf("GET %s: body is not the viewer page", path)
		}
		for h, want := range map[string]string{
			"Cache-Control": "no-cache, no-store, must-revalidate",
			"Pragma":        "no-cache",
			"Expires":       "0",
		} {
			if got := resp.Header.Get(h); got != want {
				t.Errorf("GET %s: %s = %q, want %q (audit #160)", path, h, got, want)
			}
		}
	}
}

// --- Match phase ---

// TestViewerMatchPhaseLifecycle walks the phases the way an operator drives
// them: registration window → running match → pause → resume → the match
// reaches max_turns → operator stops it. The Status field of the page comes
// from state["phase"], so the server has to classify every one of those
// windows correctly.
func TestViewerMatchPhaseLifecycle(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   3,
		TurnDelay:  20 * time.Millisecond,
		Width:      8,
		Height:     8,
	})
	s := New(engine)
	s.rounds.SetResultsDir(t.TempDir())
	defer s.Shutdown()

	v := s.GetViewer()
	phase := func() string {
		p, _ := v.viewerState()["phase"].(string)
		return p
	}

	// Registration window: the match never entered the turn loop.
	if got := phase(); got != "waiting" {
		t.Fatalf("before start: phase = %q, want waiting", got)
	}

	if _, err := engine.Join("Alice"); err != nil {
		t.Fatalf("join: %v", err)
	}
	if started, err := s.StartGame(); !started || err != nil {
		t.Fatalf("start: started=%v err=%v", started, err)
	}
	// StartGame waits for the loop to enter the match, so the phase flip is
	// not a race here.
	if got := phase(); got != "playing" {
		t.Fatalf("after start: phase = %q, want playing", got)
	}

	s.Pause()
	if got := phase(); got != "paused" {
		t.Fatalf("after pause: phase = %q, want paused", got)
	}
	s.Resume()
	if got := phase(); got != "playing" {
		t.Fatalf("after resume: phase = %q, want playing", got)
	}

	// max_turns reached, operator has not stopped the match yet.
	deadline := time.Now().Add(3 * time.Second)
	for !engine.IsGameOver() {
		if time.Now().After(deadline) {
			t.Fatal("match did not reach max_turns")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := phase(); got != "stopped" {
		t.Fatalf("after game over: phase = %q, want stopped", got)
	}

	// StopGame tears the match down and reopens registration.
	s.StopGame()
	if got := phase(); got != "waiting" {
		t.Fatalf("after stop: phase = %q, want waiting", got)
	}
}

// TestResolveMatchPhase_NilLifecycle: a viewer built without a coordinator
// (hand-built in tests) has no running/paused flags to ask, so only the
// engine-side verdict survives.
func TestResolveMatchPhase_NilLifecycle(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 1,
		MaxTurns:   1,
		TurnDelay:  time.Millisecond,
		Width:      5,
		Height:     5,
	})
	if got := resolveMatchPhase(engine, nil); got != PhaseWaiting {
		t.Errorf("no coordinator, match not finished: phase = %q, want waiting", got)
	}

	if _, err := engine.Join("Solo"); err != nil {
		t.Fatalf("join: %v", err)
	}
	engine.BeginRound()
	time.Sleep(5 * time.Millisecond)
	if !engine.ResolveExpiredTurn() {
		t.Fatal("expected the turn to resolve")
	}
	if got := resolveMatchPhase(engine, nil); got != PhaseStopped {
		t.Errorf("no coordinator, match finished: phase = %q, want stopped", got)
	}
}

// TestServeState_CarriesPhase: phase is part of the §12.2 payload contract —
// the page renders the label straight from it.
func TestServeState_CarriesPhase(t *testing.T) {
	_, ts, cleanup := newTestViewerServer(t)
	defer cleanup()

	resp, err := http.Get(ts.URL + "/api/v1/viewer/state")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	var state map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&state); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	raw, ok := state["phase"].(string)
	if !ok || raw == "" {
		t.Fatalf("phase missing from the state payload: %v", state["phase"])
	}
	switch raw {
	case "waiting", "playing", "paused", "stopped":
	default:
		t.Errorf("phase %q is not one of the documented values", raw)
	}
}

// TestNotifyChange_BroadcastsWithoutTick: pause, resume, start and stop
// resolve no turn, so without an explicit nudge the new phase sits on the
// page until the next viewer_update_interval tick. The tick is set to an hour
// here — only NotifyChange can produce the frame.
func TestNotifyChange_BroadcastsWithoutTick(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   100,
		TurnDelay:  20 * time.Millisecond,
		Width:      8,
		Height:     8,
	})
	// Registration window: gameStarted stays open, so the loop never starts
	// a match and the phase is stable.
	rm := NewRoundManager(engine, make(chan struct{}))
	defer rm.Shutdown()
	rm.SetResultsDir(t.TempDir())
	bm := NewBotManager(engine, rm, nil)
	v := NewViewer(engine, bm, rm)
	v.SetUpdateInterval(time.Hour)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	v.StartMonitoring(ctx)

	client := &viewerClient{events: make(chan viewerEvent, 32), done: make(chan struct{})}
	v.mu.Lock()
	v.clients[client] = true
	v.mu.Unlock()

	v.NotifyChange()
	select {
	case ev := <-client.events:
		if ev.Type != "state" {
			t.Fatalf("event type = %q, want state", ev.Type)
		}
		payload, ok := ev.Payload.(string)
		if !ok {
			t.Fatalf("state payload is %T, want a JSON string", ev.Payload)
		}
		if !strings.Contains(payload, `"phase":"waiting"`) {
			t.Errorf("broadcast payload carries no waiting phase: %s", payload)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("NotifyChange did not broadcast a state frame")
	}
}

// TestPausePushesPhaseToSSE: the operator-facing bug — pressing pause had to
// reach an open viewer page at once. The turn signal cannot carry it (a
// pause resolves no turn) and the periodic tick is set to an hour here, so
// only the Server.Pause → NotifyChange wiring can deliver the frame.
func TestPausePushesPhaseToSSE(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   5,
		// Long enough that no turn resolves during the test: every frame
		// after the initial one must come from the lifecycle nudge.
		TurnDelay: 30 * time.Second,
		Width:     8,
		Height:    8,
	})
	s := New(engine)
	s.rounds.SetResultsDir(t.TempDir())
	v := s.GetViewer()
	v.SetUpdateInterval(time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	v.StartMonitoring(ctx)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/viewer/", v.ServeViewerHandler)
	ts := httptest.NewServer(mux)
	defer ts.Close()
	defer s.Shutdown()

	if _, err := engine.Join("Alice"); err != nil {
		t.Fatalf("join: %v", err)
	}
	if started, err := s.StartGame(); !started || err != nil {
		t.Fatalf("start: started=%v err=%v", started, err)
	}

	resp, err := http.Get(ts.URL + "/api/v1/viewer/events")
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer resp.Body.Close()

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	// The handler sends the current state on connect; consume it first so
	// the frame waited for below can only come from Pause.
	if !scanner.Scan() || !strings.HasPrefix(scanner.Text(), "event: state") {
		t.Fatalf("expected the initial state frame, got %q", scanner.Text())
	}
	if !scanner.Scan() || !strings.Contains(scanner.Text(), `"phase":"playing"`) {
		t.Fatalf("expected a playing state frame, got %q", scanner.Text())
	}

	s.Pause()

	deadline := time.After(3 * time.Second)
	done := make(chan string, 1)
	go func() {
		for scanner.Scan() {
			if line := scanner.Text(); strings.Contains(line, `"phase":"paused"`) {
				done <- line
				return
			}
		}
		done <- ""
	}()
	select {
	case line := <-done:
		if line == "" {
			t.Fatal("SSE stream ended without a paused frame")
		}
	case <-deadline:
		t.Fatal("pause did not reach the SSE stream — the page would keep the old phase until the next tick")
	}
}

// TestViewerMapCentering pins the board placement rule (user request
// 14.12.2026): the canvas fills the whole map area, so when the area is
// bigger than the drawn board the leftover space must be split evenly —
// checked per dimension independently, offset only where it is positive
// (a board bigger than the canvas keeps offset 0 and is moved by panning).
// The hover hit-test must use the same offset as the drawing transform:
// with a raw panX/panY there the highlighted cell would not be the cell
// under the cursor once the board is centered.
func TestViewerMapCentering(t *testing.T) {
	page := viewerPage(t)

	for _, want := range []string{
		"function viewOffset()",
		"Math.max(0, (canvas.width - mapW) / 2)",
		"Math.max(0, (canvas.height - mapH) / 2)",
		"ctx.translate(off.x, off.y)",
		"e.clientX - rect.left - off.x",
		"e.clientY - rect.top - off.y",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("viewer.html is missing the centering rule %q", want)
		}
	}

	for _, gone := range []string{
		"e.clientX - rect.left - panX",
		"e.clientY - rect.top - panY",
	} {
		if strings.Contains(page, gone) {
			t.Errorf("viewer.html still positions the hover hit-test with %q — it bypasses the centering offset", gone)
		}
	}
}
