package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"twserver/internal/game"
)

// StartGame used to close gameStarted without looking at the roster it had
// actually produced: canStartGame is answered outside s.mu, so the last
// participant could drop (or every bot spawn could be skipped — operator
// removals reserve names, and BuildBotList agents carry exactly those names)
// between that answer and the start. An empty match is a trap: ResolveExpiredTurn
// refuses to resolve with no players, game over never fires, and the turn
// timer is re-armed forever — the event loop spins until StopGame.
//
// The deterministic shape of the hole: humans occupy the bot rotation names,
// the operator removes them all, and the start finds an empty roster while
// canStartGame still waves the match through because bots are enabled.
func TestStartGame_EmptyRosterRefused(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   5,
		TurnDelay:  50 * time.Millisecond,
		Width:      10,
		Height:     10,
	})
	cfg := &GameConfig{
		MaxPlayers:  2,
		MaxTurns:    5,
		Width:       10,
		Height:      10,
		TurnDelay:   "50ms",
		ResultsDir:  t.TempDir(),
		BotsEnabled: true,
	}
	srv := NewWithConfig(engine, cfg)
	defer srv.Shutdown()
	ts := httptest.NewServer(testMux(srv))
	defer ts.Close()

	// Exactly the names BuildBotList would spawn (aggressive-1, defensive-2
	// for a two-slot match), so every agent spawn is skipped as NameTaken.
	first, _ := joinPlayer(t, ts, "Bot-aggressive-1")
	second, _ := joinPlayer(t, ts, "Bot-defensive-2")
	for _, id := range []string{first, second} {
		rec := postRemove(t, srv, `{"player_id":"`+id+`"}`, "127.0.0.1:52000")
		if rec.Code != http.StatusOK {
			t.Fatalf("remove %s: expected 200, got %d: %s", id, rec.Code, rec.Body.String())
		}
	}
	if n := len(engine.Players()); n != 0 {
		t.Fatalf("roster after removals: %d participants, want 0", n)
	}

	// canStartGame still says yes (bots are enabled), so the refusal has to
	// come from the roster check inside StartGame.
	resp, err := http.Post(ts.URL+"/start", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		dump, _ := io.ReadAll(resp.Body)
		t.Fatalf("start with an empty roster: expected 409, got %d: %s", resp.StatusCode, dump)
	}
	var body map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("start response is not JSON: %v", err)
	}
	if !strings.Contains(body["error"], "no players registered") {
		t.Errorf("start error = %q, want the no-players message", body["error"])
	}

	// The refusal must not consume the registration window: a refused start
	// leaves the server exactly as it was, able to take a player and start.
	if srv.gameHasStarted() {
		t.Error("a refused start must not close the gameStarted channel")
	}
	joinPlayer(t, ts, "Human")

	resp2, err := http.Post(ts.URL+"/start", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		dump, _ := io.ReadAll(resp2.Body)
		t.Fatalf("start with one participant: expected 200, got %d: %s", resp2.StatusCode, dump)
	}
	if !srv.gameHasStarted() {
		t.Error("the match must have started")
	}
}

// The turn timer must not be re-armed with a zero window: with an empty
// roster RemainingTurnWindow is always 0, and a zero-length timer fires
// immediately — the loop would burn a core. The re-arm falls back to the
// normal turn cadence, which keeps the loop idle instead of spinning.
func TestRearmTurnDelay_IdlesWithEmptyRoster(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 4,
		MaxTurns:   10,
		TurnDelay:  500 * time.Millisecond,
		Width:      10,
		Height:     10,
	})
	rm := NewRoundManager(engine, make(chan struct{})) // gameStarted open: no turns run
	rm.SetResultsDir(t.TempDir())
	defer rm.Shutdown()

	if d := rm.rearmTurnDelay(); d != engine.Config().TurnDelay {
		t.Errorf("empty roster: re-arm delay %v, want the turn cadence %v", d, engine.Config().TurnDelay)
	}

	// With a participant the remainder of the engine round clock is used —
	// a full TurnDelay would stretch the turn, so the cadence fallback must
	// not leak into normal play.
	if _, err := engine.Join("Alice"); err != nil {
		t.Fatal(err)
	}
	d := rm.rearmTurnDelay()
	if d <= 0 || d > engine.Config().TurnDelay {
		t.Errorf("roster of one: re-arm delay %v, want the remaining window in (0, %v]", d, engine.Config().TurnDelay)
	}
}
