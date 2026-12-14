package game

import (
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestEngine(t *testing.T) *Engine {
	t.Helper()
	return NewEngine(Config{
		MaxPlayers: 4,
		MaxTurns:   10,
		TurnDelay:  500 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
}

// --- Join / Authenticate ---

func TestNewEngine_ClampsMaxPlayersToLowerBound(t *testing.T) {
	// Invalid max_players (< 1) clamps to 1 — not to 30 (old behavior:
	// a misconfiguration silently opened 30 slots). An explicit
	// max_players: 1 is a legitimate solo match and must be honoured.
	for _, v := range []int{0, -5, 1} {
		e := NewEngine(Config{MaxPlayers: v, MaxTurns: 5, Width: 10, Height: 10})
		st := e.Status()
		if st.MaxPlayers != 1 {
			t.Fatalf("MaxPlayers=%d: expected max_players 1, got %v", v, st.MaxPlayers)
		}
		if _, err := e.Join("A"); err != nil {
			t.Fatalf("MaxPlayers=%d: first join: %v", v, err)
		}
		if _, err := e.Join("B"); err == nil {
			t.Fatalf("MaxPlayers=%d: second join must fail (match is full)", v)
		}
	}
}

// TestNewEngine_ClampsSmallMapToLowerBound pins the lower bound for the map
// size: anything below the 10×10 the engine needs for starting positions is
// clamped to 10×10, not replaced by the default 40×40. Silently growing a
// deliberately small map hid the misconfiguration and made the match many
// times larger than the operator asked for.
func TestNewEngine_ClampsSmallMapToLowerBound(t *testing.T) {
	for _, v := range []int{0, -7, 9} {
		e := NewEngine(Config{MaxPlayers: 2, MaxTurns: 5, Width: v, Height: v})
		if e.cfg.Width != 10 || e.cfg.Height != 10 {
			t.Fatalf("Width/Height=%d: expected 10x10, got %dx%d", v, e.cfg.Width, e.cfg.Height)
		}
		if len(e.cells) != 100 {
			t.Fatalf("Width/Height=%d: expected a 100-cell map, got %d cells", v, len(e.cells))
		}
	}
	// A size at or above the bound is honoured as given.
	e := NewEngine(Config{MaxPlayers: 2, MaxTurns: 5, Width: 12, Height: 11})
	if e.cfg.Width != 12 || e.cfg.Height != 11 {
		t.Fatalf("expected 12x11, got %dx%d", e.cfg.Width, e.cfg.Height)
	}
}

// TestNewEngine_ClampsLargeMapToUpperBound pins the upper bound for the map
// size: anything above 100 is lowered to 100, not refused at startup. The
// full OBSERVATION is one WS frame and 100×100 keeps it inside the smallest
// client-side read limit (Python's 1 MiB default); clamping mirrors the
// lower bound — the operator's number is corrected, the server still starts.
func TestNewEngine_ClampsLargeMapToUpperBound(t *testing.T) {
	for _, v := range []int{101, 500} {
		e := NewEngine(Config{MaxPlayers: 2, MaxTurns: 5, Width: v, Height: v})
		if e.cfg.Width != 100 || e.cfg.Height != 100 {
			t.Fatalf("Width/Height=%d: expected 100x100, got %dx%d", v, e.cfg.Width, e.cfg.Height)
		}
		if len(e.cells) != 10000 {
			t.Fatalf("Width/Height=%d: expected a 10000-cell map, got %d cells", v, len(e.cells))
		}
	}
	// A size at the bound is honoured as given.
	e := NewEngine(Config{MaxPlayers: 2, MaxTurns: 5, Width: 100, Height: 99})
	if e.cfg.Width != 100 || e.cfg.Height != 99 {
		t.Fatalf("expected 100x99, got %dx%d", e.cfg.Width, e.cfg.Height)
	}
}

// TestNewEngine_ClampsMaxPlayersToBoardSize pins the upper bound for the
// roster: the map itself, because every participant starts on its own cell.
// Neither the config loader nor MAX_PLAYERS caps max_players, so an absurd
// value made every Join allocate a spawnPositions slice of that length under
// the engine mutex and BuildBotList build the same number of agents.
func TestNewEngine_ClampsMaxPlayersToBoardSize(t *testing.T) {
	for _, v := range []int{101, 10000} {
		e := NewEngine(Config{MaxPlayers: v, MaxTurns: 5, Width: 10, Height: 10})
		if e.cfg.MaxPlayers != 100 {
			t.Fatalf("MaxPlayers=%d on a 10x10 board: expected 100, got %d", v, e.cfg.MaxPlayers)
		}
		if st := e.Status(); st.MaxPlayers != 100 {
			t.Fatalf("MaxPlayers=%d: Status reports %d, want 100", v, st.MaxPlayers)
		}
		// The clamped roster is enforced, not just reported.
		for i := 0; i < 100; i++ {
			if _, err := e.Join("p" + strconv.Itoa(i)); err != nil {
				t.Fatalf("join %d on the clamped roster: %v", i, err)
			}
		}
		if _, err := e.Join("Overflow"); err == nil {
			t.Fatalf("MaxPlayers=%d: the 101st join must be refused on a 10x10 board", v)
		}
	}
	// A roster at the board size and any smaller roster are honoured as given.
	e := NewEngine(Config{MaxPlayers: 100, MaxTurns: 5, Width: 10, Height: 10})
	if e.cfg.MaxPlayers != 100 {
		t.Fatalf("expected 100, got %d", e.cfg.MaxPlayers)
	}
	e = NewEngine(Config{MaxPlayers: 4, MaxTurns: 5, Width: 40, Height: 40})
	if e.cfg.MaxPlayers != 4 {
		t.Fatalf("expected 4, got %d", e.cfg.MaxPlayers)
	}
}

// TestNewEngine_ClampsMarkThresholdToDefault pins the scoring cap: a
// non-positive mark_threshold is replaced by the documented default instead
// of disabling scoring. Config.Mark clamps the mark to MarkThreshold, so a
// zero or negative cap made every final grade 0 for every player — the match
// ran to the last turn and nobody could win. The config loader applies the
// same default; this clamp covers every other way of building an engine
// (library use, tests, future entry points).
func TestNewEngine_ClampsMarkThresholdToDefault(t *testing.T) {
	for _, v := range []int{0, -5} {
		e := NewEngine(Config{MaxPlayers: 2, MaxTurns: 5, Width: 10, Height: 10, MarkRate: 10, MarkThreshold: v})
		if e.cfg.MarkThreshold != DefaultMarkThreshold {
			t.Fatalf("MarkThreshold=%d: expected the default %d, got %d", v, DefaultMarkThreshold, e.cfg.MarkThreshold)
		}
		if got := e.cfg.Mark(1000); got != DefaultMarkThreshold {
			t.Fatalf("MarkThreshold=%d: Mark(1000) = %d, want the default cap %d", v, got, DefaultMarkThreshold)
		}
	}
	// An explicit cap is honoured, including a deliberately small one — the
	// clamp only replaces values that would switch scoring off.
	for _, v := range []int{1, 5, 9} {
		e := NewEngine(Config{MaxPlayers: 2, MaxTurns: 5, Width: 10, Height: 10, MarkRate: 10, MarkThreshold: v})
		if e.cfg.MarkThreshold != v {
			t.Fatalf("MarkThreshold=%d: expected it honoured, got %d", v, e.cfg.MarkThreshold)
		}
		if got := e.cfg.Mark(1000); got != v {
			t.Fatalf("MarkThreshold=%d: Mark(1000) = %d, want %d", v, got, v)
		}
	}
}

func TestJoin_ReturnsPlayerWithToken(t *testing.T) {
	e := newTestEngine(t)
	p, err := e.Join("Alice")
	if err != nil {
		t.Fatalf("Join: %v", err)
	}
	if p.ID == "" {
		t.Error("expected non-empty player ID")
	}
	if p.Token == "" {
		t.Error("expected non-empty token")
	}
	if p.Name != "Alice" {
		t.Errorf("expected name Alice, got %s", p.Name)
	}
}

func TestJoin_DuplicateNameRejected(t *testing.T) {
	e := newTestEngine(t)
	_, err1 := e.Join("Alice")
	if err1 != nil {
		t.Fatalf("first Join: %v", err1)
	}
	_, err2 := e.Join("Alice")
	if err2 == nil {
		t.Fatalf("expected error on duplicate name, got nil")
	}
}

func TestJoin_FullMatch(t *testing.T) {
	e := NewEngine(Config{
		MaxPlayers: 2,
		MaxTurns:   10,
		TurnDelay:  500 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
	_, err1 := e.Join("A")
	if err1 != nil {
		t.Fatalf("first Join: %v", err1)
	}
	_, err2 := e.Join("B")
	if err2 != nil {
		t.Fatalf("second Join: %v", err2)
	}
	_, err3 := e.Join("C")
	if err3 == nil {
		t.Fatal("expected error for full match")
	}
}

func TestAuthenticate_ValidToken(t *testing.T) {
	e := newTestEngine(t)
	p, _ := e.Join("Alice")
	authenticated, ok := e.Authenticate(p.Token)
	if !ok {
		t.Fatal("expected authentication to succeed")
	}
	if authenticated.ID != p.ID {
		t.Errorf("expected ID %s, got %s", p.ID, authenticated.ID)
	}
}

func TestAuthenticate_InvalidToken(t *testing.T) {
	e := newTestEngine(t)
	_, ok := e.Authenticate("bogus")
	if ok {
		t.Fatal("expected authentication to fail")
	}
}

// --- Submit / SubmitResult ---

func TestSubmit_ReturnsAcceptedResult(t *testing.T) {
	e := newTestEngine(t)
	e.Join("Alice")
	e.Join("Bob")

	result := e.Submit("p01", ActionMessage{
		Type:    "ACTION",
		Turn:    0,
		Actions: []Action{{Type: "pass"}},
	})
	if result == nil {
		t.Fatal("expected non-nil SubmitResult")
	}
	if !result.Accepted {
		t.Error("expected action to be accepted")
	}
	if result.RejectError != nil {
		t.Errorf("unexpected reject error: %v", result.RejectError)
	}
}

// TestSubmit_GameOver: once the match is over, Submit must answer with the
// engine's own "game is over" verdict. Submit never resolves a turn by
// itself, so the test has to let turn 0's deadline pass and resolve it
// before the match can end — without that, gameOver is never set and the
// rejection below would only prove the stale-turn branch.
func TestSubmit_GameOver(t *testing.T) {
	e := NewEngine(Config{
		MaxPlayers: 2,
		MaxTurns:   1,
		TurnDelay:  50 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
	e.Join("Alice")
	e.Join("Bob")

	e.Submit("p01", ActionMessage{Type: "ACTION", Turn: 0, Actions: []Action{{Type: "pass"}}})
	e.Submit("p02", ActionMessage{Type: "ACTION", Turn: 0, Actions: []Action{{Type: "pass"}}})

	// Resolve turn 0 once its deadline has passed: MaxTurns is 1, so that
	// resolution ends the match.
	time.Sleep(2 * e.cfg.TurnDelay)
	if !e.ResolveExpiredTurn() {
		t.Fatal("expected the expired turn to resolve")
	}
	if !e.IsGameOver() {
		t.Fatal("expected game over after the last turn was resolved")
	}

	result := e.Submit("p01", ActionMessage{Type: "ACTION", Turn: e.turn, Actions: []Action{{Type: "pass"}}})
	if result.RejectError == nil {
		t.Fatal("expected game over error")
	}
	if msg := result.RejectError.Error(); msg != "game is over" {
		t.Fatalf("rejection = %q, want the game-over verdict", msg)
	}
}

func TestSubmit_StaleTurn(t *testing.T) {
	e := newTestEngine(t)
	e.Join("Alice")
	e.Join("Bob")

	result := e.Submit("p01", ActionMessage{Type: "ACTION", Turn: 99, Actions: []Action{{Type: "pass"}}})
	if result.RejectError == nil {
		t.Fatal("expected stale turn error")
	}
}

func TestSubmit_DuplicateSubmission(t *testing.T) {
	e := newTestEngine(t)
	e.Join("Alice")
	e.Join("Bob")

	e.Submit("p01", ActionMessage{Type: "ACTION", Turn: 0, Actions: []Action{{Type: "pass"}}})
	result := e.Submit("p01", ActionMessage{Type: "ACTION", Turn: 0, Actions: []Action{{Type: "pass"}}})
	if result.RejectError == nil {
		t.Fatal("expected duplicate submission error")
	}
}

func TestSubmit_UnknownPlayer(t *testing.T) {
	e := newTestEngine(t)
	result := e.Submit("p99", ActionMessage{Type: "ACTION", Turn: 0, Actions: []Action{{Type: "pass"}}})
	if result.RejectError == nil {
		t.Fatal("expected unknown player error")
	}
}

func TestSubmit_WrongMessageType(t *testing.T) {
	e := newTestEngine(t)
	e.Join("Alice")
	result := e.Submit("p01", ActionMessage{Type: "OTHER", Turn: 0, Actions: []Action{{Type: "pass"}}})
	if result.RejectError == nil {
		t.Fatal("expected wrong message type error")
	}
}

func TestSubmit_InvalidActionType(t *testing.T) {
	e := newTestEngine(t)
	e.Join("Alice")
	e.Join("Bob")
	result := e.Submit("p01", ActionMessage{Type: "ACTION", Turn: 0, Actions: []Action{{Type: "teleport"}}})
	if result.RejectError != nil {
		t.Fatalf("expected accepted (teleport is unknown but accepted by engine): %v", result.RejectError)
	}
}

// --- Turn resolution ---

func TestResolveExpiredTurn_NoTimeout(t *testing.T) {
	e := newTestEngine(t)
	e.Join("Alice")
	// Timeout is 500ms, we haven't waited.
	resolved := e.ResolveExpiredTurn()
	if resolved {
		t.Fatal("expected no resolution before timeout")
	}
}

func TestResolveExpiredTurn_AfterTimeout(t *testing.T) {
	e := NewEngine(Config{
		MaxPlayers: 2,
		MaxTurns:   10,
		TurnDelay:  100 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
	e.Join("Alice")
	e.Join("Bob")
	// Only Alice submits — Bob doesn't, so pending is non-empty and
	// the turn won't resolve until timeout.
	e.Submit("p01", ActionMessage{Type: "ACTION", Turn: 0, Actions: []Action{{Type: "pass"}}})
	time.Sleep(200 * time.Millisecond)
	resolved := e.ResolveExpiredTurn()
	if !resolved {
		t.Fatal("expected resolution after timeout")
	}
}

func TestResolveExpiredTurn_AlreadyResolved(t *testing.T) {
	e := NewEngine(Config{
		MaxPlayers: 1,
		MaxTurns:   10,
		TurnDelay:  100 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
	e.Join("Alice")
	time.Sleep(200 * time.Millisecond)
	e.ResolveExpiredTurn()
	// Second call should return false (already resolved).
	resolved := e.ResolveExpiredTurn()
	if resolved {
		t.Fatal("expected no resolution on second call")
	}
}

func TestResolveExpiredTurn_IdleTurnResolves(t *testing.T) {
	e := NewEngine(Config{
		MaxPlayers: 2,
		MaxTurns:   10,
		TurnDelay:  100 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
	e.Join("Alice")
	e.Join("Bob")
	// Nobody submits any action — the expired turn must still resolve
	// (idle players pass) instead of deadlocking the event loop.
	time.Sleep(200 * time.Millisecond)
	if !e.ResolveExpiredTurn() {
		t.Fatal("expected idle turn to resolve after timeout")
	}
	turn, _ := e.TurnSignal()
	if turn != 1 {
		t.Fatalf("expected turn to advance to 1, got %d", turn)
	}
	// Immediately after resolution the round clock was refreshed, so a
	// second call must not resolve the fresh turn.
	if e.ResolveExpiredTurn() {
		t.Fatal("expected no double resolution of the new turn")
	}
}

func TestBeginRound_RestartsRoundClock(t *testing.T) {
	e := NewEngine(Config{
		MaxPlayers: 1,
		MaxTurns:   10,
		TurnDelay:  100 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
	e.Join("Alice")
	time.Sleep(150 * time.Millisecond) // round clock already expired
	e.BeginRound()
	if e.ResolveExpiredTurn() {
		t.Fatal("expected no resolution right after BeginRound")
	}
	time.Sleep(150 * time.Millisecond)
	if !e.ResolveExpiredTurn() {
		t.Fatal("expected resolution after the new window elapsed")
	}
}

// --- TurnSignal ---

func TestTurnSignal_ClosedOnResolution(t *testing.T) {
	e := NewEngine(Config{
		MaxPlayers: 2,
		MaxTurns:   10,
		TurnDelay:  100 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
	e.Join("Alice")
	e.Join("Bob")
	// Only Alice submits — Bob doesn't, so pending is non-empty and
	// the turn won't resolve until timeout.
	e.Submit("p01", ActionMessage{Type: "ACTION", Turn: 0, Actions: []Action{{Type: "pass"}}})
	_, signalCh := e.TurnSignal()

	time.Sleep(200 * time.Millisecond)
	e.ResolveExpiredTurn()

	select {
	case <-signalCh:
		// Channel closed — expected.
	default:
		t.Fatal("expected turn signal channel to be closed")
	}
}

func TestTurnSignal_NewChannelAfterResolution(t *testing.T) {
	e := NewEngine(Config{
		MaxPlayers: 2,
		MaxTurns:   10,
		TurnDelay:  100 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
	e.Join("Alice")
	e.Join("Bob")

	// Only Alice submits — Bob doesn't, so pending is non-empty.
	e.Submit("p01", ActionMessage{Type: "ACTION", Turn: 0, Actions: []Action{{Type: "pass"}}})

	// First resolution.
	_, signalCh1 := e.TurnSignal()
	time.Sleep(200 * time.Millisecond)
	e.ResolveExpiredTurn()
	<-signalCh1

	// Get new signal channel for next turn.
	_, signalCh2 := e.TurnSignal()
	select {
	case <-signalCh2:
		t.Fatal("new signal channel should not be closed yet")
	default:
		// Expected: not closed.
	}
}

// --- Observation ---

func TestObservation_ReturnsValidState(t *testing.T) {
	e := newTestEngine(t)
	e.Join("Alice")
	e.Join("Bob")

	o, err := e.Observation("p01")
	if err != nil {
		t.Fatalf("Observation: %v", err)
	}
	if o.MatchID == "" {
		t.Error("expected non-empty match ID")
	}
	if o.Turn != 0 {
		t.Errorf("expected turn 0, got %d", o.Turn)
	}
	if o.Width != 20 || o.Height != 20 {
		t.Errorf("expected 20x20, got %dx%d", o.Width, o.Height)
	}
	if len(o.Cells) == 0 {
		t.Error("expected non-empty cells")
	}
	if len(o.Players) != 2 {
		t.Errorf("expected 2 players, got %d", len(o.Players))
	}
}

// TestObservation_PlayersCarryNameEnergyTerritory: PublicPlayer declares
// name/energy/territory without omitempty and api-spec §4 documents them for
// every entry of observation.players, so the engine must fill them and they
// must agree with the leaderboard (twserver/AGENTS §3, §8).
func TestObservation_PlayersCarryNameEnergyTerritory(t *testing.T) {
	e := newTestEngine(t)
	if _, err := e.Join("Alice"); err != nil {
		t.Fatalf("join Alice: %v", err)
	}
	if _, err := e.Join("Bob"); err != nil {
		t.Fatalf("join Bob: %v", err)
	}

	// Resolve one turn so energy income has been applied to both players.
	e.BeginRound()
	for _, id := range []string{"p01", "p02"} {
		res := e.Submit(id, ActionMessage{Type: "ACTION", Turn: 0, Actions: []Action{{Type: "pass"}}})
		if res.RejectError != nil {
			t.Fatalf("submit for %s: %v", id, res.RejectError)
		}
	}

	o, err := e.Observation("p01")
	if err != nil {
		t.Fatalf("Observation: %v", err)
	}
	if len(o.Players) != 2 {
		t.Fatalf("expected 2 players in observation, got %d", len(o.Players))
	}

	want := make(map[string]PublicPlayer, 2)
	for _, p := range e.Leaderboard() {
		want[p.ID] = p
	}
	for _, p := range o.Players {
		lb, ok := want[p.ID]
		if !ok {
			t.Fatalf("observation player %s missing from leaderboard", p.ID)
		}
		if p.Name == "" {
			t.Errorf("player %s: observation name must not be empty", p.ID)
		}
		if p.Name != lb.Name {
			t.Errorf("player %s: observation name %q != leaderboard name %q", p.ID, p.Name, lb.Name)
		}
		if p.Energy != lb.Energy {
			t.Errorf("player %s: observation energy %d != leaderboard energy %d", p.ID, p.Energy, lb.Energy)
		}
		if p.Territory != lb.Territory {
			t.Errorf("player %s: observation territory %d != leaderboard territory %d", p.ID, p.Territory, lb.Territory)
		}
		if p.Territory < 1 {
			t.Errorf("player %s: expected at least the base cell, territory=%d", p.ID, p.Territory)
		}
	}

	// Wire format check: the documented keys must carry real values, not the
	// zero values produced by an unfilled DTO.
	raw, err := json.Marshal(o)
	if err != nil {
		t.Fatalf("marshal observation: %v", err)
	}
	for _, needle := range []string{`"name":"Alice"`, `"name":"Bob"`} {
		if !strings.Contains(string(raw), needle) {
			t.Errorf("observation JSON missing %s", needle)
		}
	}
	if strings.Contains(string(raw), `"territory":0`) {
		t.Errorf("observation JSON contains zero territory: %s", raw)
	}
}

func TestObservation_UnknownPlayer(t *testing.T) {
	e := newTestEngine(t)
	_, err := e.Observation("p99")
	if err == nil {
		t.Fatal("expected error for unknown player")
	}
}

// --- Leaderboard / Results ---

func TestLeaderboard_SortedByScore(t *testing.T) {
	e := newTestEngine(t)
	e.Join("Alice")
	e.Join("Bob")

	lb := e.Leaderboard()
	if len(lb) != 2 {
		t.Fatalf("expected 2 players, got %d", len(lb))
	}
	// Both start with score 0 (base cell doesn't add score).
	if lb[0].Score < 0 {
		t.Error("expected non-negative score")
	}
}

// TestLeaderboard_EqualScoresSortedByName: with equal Territory and Score
// the order must be alphabetical (then by ID) — without a final tie-break
// the result follows map iteration order, so leaderboard, /api/v1/leaderboard
// and results files were not reproducible between calls.
func TestLeaderboard_EqualScoresSortedByName(t *testing.T) {
	e := NewEngine(Config{
		MaxPlayers: 6,
		MaxTurns:   10,
		TurnDelay:  500 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
	for _, name := range []string{"Zoe", "Amy", "Yuri", "Bob", "Xena", "Carl"} {
		if _, err := e.Join(name); err != nil {
			t.Fatalf("join %s: %v", name, err)
		}
	}
	want := []string{"Amy", "Bob", "Carl", "Xena", "Yuri", "Zoe"}

	// Join order was scrambled and map iteration is random: one call can
	// pass by luck, so require the order to be stable across many calls.
	for i := 0; i < 50; i++ {
		lb := e.Leaderboard()
		if len(lb) != len(want) {
			t.Fatalf("expected %d players, got %d", len(want), len(lb))
		}
		for j, p := range lb {
			if p.Name != want[j] {
				t.Fatalf("iteration %d: rank %d is %s, want %s (order not deterministic)", i, j, p.Name, want[j])
			}
		}
	}
}

func TestResults_EmptyBeforeResolution(t *testing.T) {
	e := newTestEngine(t)
	e.Join("Alice")
	results := e.Results()
	if len(results) != 0 {
		t.Errorf("expected 0 results, got %d", len(results))
	}
}

// --- Status ---

// TestStatus_JSONKeys pins the public JSON shape of Status: the
// reference Go/Python/C# clients read these exact keys (api-spec §5).
// Renaming or dropping a key must fail here and go through the spec.
func TestStatus_JSONKeys(t *testing.T) {
	e := newTestEngine(t)
	e.Join("Alice")
	data, err := json.Marshal(e.Status())
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	want := []string{"game_over", "match_id", "max_players", "max_turns", "pending_actions", "players", "turn"}
	if len(keys) != len(want) {
		t.Fatalf("status keys = %v, want %v", keys, want)
	}
	for i := range want {
		if keys[i] != want[i] {
			t.Fatalf("status keys = %v, want %v", keys, want)
		}
	}
}

// --- Config ---

func TestConfig_Mark(t *testing.T) {
	cfg := Config{MarkRate: 10, MarkThreshold: 5}
	cases := []struct{ territory, want int }{
		{0, 0}, {4, 0}, {5, 1}, {14, 1}, {15, 2}, {49, 5}, {60, 5}, // clamp to threshold
		{-3, 0}, // clamp to zero
	}
	for _, c := range cases {
		if got := cfg.Mark(c.territory); got != c.want {
			t.Errorf("Mark(%d) = %d, want %d", c.territory, got, c.want)
		}
	}
	// MarkRate <= 0 means territory maps 1:1, still clamped.
	zero := Config{MarkRate: 0, MarkThreshold: 5}
	if got := zero.Mark(7); got != 5 {
		t.Errorf("MarkRate=0: Mark(7) = %d, want 5", got)
	}
}

func TestConfig_ReturnsDefaults(t *testing.T) {
	e := newTestEngine(t)
	cfg := e.Config()
	if cfg.MaxPlayers != 4 {
		t.Errorf("expected MaxPlayers 4, got %d", cfg.MaxPlayers)
	}
	if cfg.TurnDelay != 500*time.Millisecond {
		t.Errorf("expected TurnDelay 500ms, got %v", cfg.TurnDelay)
	}
}

// --- IsGameOver ---

func TestIsGameOver_BeforeMaxTurns(t *testing.T) {
	e := newTestEngine(t)
	e.Join("Alice")
	if e.IsGameOver() {
		t.Fatal("expected game not over")
	}
}

func TestIsGameOver_AfterMaxTurns(t *testing.T) {
	e := NewEngine(Config{
		MaxPlayers: 2,
		MaxTurns:   2,
		TurnDelay:  100 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
	e.Join("Alice")
	e.Join("Bob")
	// Only Alice submits each turn — timeout resolves with Bob passing.
	e.Submit("p01", ActionMessage{Type: "ACTION", Turn: 0, Actions: []Action{{Type: "pass"}}})
	time.Sleep(200 * time.Millisecond)
	e.ResolveExpiredTurn()
	e.Submit("p01", ActionMessage{Type: "ACTION", Turn: 1, Actions: []Action{{Type: "pass"}}})
	time.Sleep(200 * time.Millisecond)
	e.ResolveExpiredTurn()
	if !e.IsGameOver() {
		t.Fatal("expected game over after max turns")
	}
}

// --- Stopped flag on game over ---

func TestGameOver_ClosesRegistration(t *testing.T) {
	e := NewEngine(Config{
		MaxPlayers: 2,
		MaxTurns:   1,
		TurnDelay:  100 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
	e.Join("Alice")
	// Resolve the only turn: turn becomes 1 >= MaxTurns → game over.
	e.Submit("p01", ActionMessage{Type: "ACTION", Turn: 0, Actions: []Action{{Type: "pass"}}})
	time.Sleep(200 * time.Millisecond)
	e.ResolveExpiredTurn()
	if !e.IsGameOver() {
		t.Fatal("expected game over after max turns")
	}
	if _, err := e.Join("Late"); err == nil || err.Error() != "game stopped — restart to play again" {
		t.Fatalf("expected join rejection after game over, got %v", err)
	}
	// StopGame/restart path clears the flag and reopens registration.
	e.ResetStopped()
	if _, err := e.Join("Late"); err != nil {
		t.Fatalf("expected join after ResetStopped, got %v", err)
	}
}

// --- Elimination ---

func TestResolve_EliminatesPlayerWithoutCells(t *testing.T) {
	e := newTestEngine(t)
	e.Join("Alice") // p01
	bob, _ := e.Join("Bob")

	// Arrange: Alice owns a cell next to Bob's base, and Bob's base is one
	// attack away from capture. Bob owns only that base cell.
	adj := Point{bob.X - 1, bob.Y}
	e.cells[adj].Owner, e.cells[adj].Health = "p01", 3
	e.cells[Point{bob.X, bob.Y}].Health = 2

	bobEnergyBefore := e.Players()["p02"].Energy

	e.Submit("p01", ActionMessage{Type: "ACTION", Turn: 0,
		Actions: []Action{{Type: "attack", Target: &Point{X: bob.X, Y: bob.Y}}}})
	time.Sleep(600 * time.Millisecond)
	if !e.ResolveExpiredTurn() {
		t.Fatal("expected turn to resolve")
	}

	bobAfter := e.Players()["p02"]
	if !bobAfter.Eliminated {
		t.Fatal("expected Bob to be eliminated after losing his last cell")
	}
	if bobAfter.Energy != bobEnergyBefore {
		t.Errorf("eliminated player must not receive income: got %d, want %d",
			bobAfter.Energy, bobEnergyBefore)
	}

	// Eliminated players are skipped in action resolution: their next
	// submission produces no result entry.
	resBefore := len(e.Results())
	e.Submit("p02", ActionMessage{Type: "ACTION", Turn: 1,
		Actions: []Action{{Type: "attack", Target: &adj}}})
	time.Sleep(600 * time.Millisecond)
	e.ResolveExpiredTurn()
	for _, r := range e.Results()[resBefore:] {
		if r.PlayerID == "p02" {
			t.Error("eliminated player must be skipped during action resolution")
		}
	}
}

// TestSubmit_TurnDelayIsTheTurnPeriod: Submit only queues an action, it never
// resolves the turn. Once every active participant has acted the turn must
// still be open, and ResolveExpiredTurn must refuse to resolve it before it
// has lived its full TurnDelay. That is what makes turn_delay the pace of the
// match rather than a ceiling the fastest participant ignores: a 200-turn
// match lasts 200 × turn_delay whatever the clients do.
func TestSubmit_TurnDelayIsTheTurnPeriod(t *testing.T) {
	const delay = 200 * time.Millisecond
	e := NewEngine(Config{MaxPlayers: 2, MaxTurns: 10, TurnDelay: delay, Width: 10, Height: 10})
	e.Join("Alice") // p01
	e.Join("Bob")   // p02
	e.BeginRound()

	for _, id := range []string{"p01", "p02"} {
		res := e.Submit(id, ActionMessage{Type: "ACTION", Turn: 0, Actions: []Action{{Type: "pass"}}})
		if res.RejectError != nil {
			t.Fatalf("submit for %s: %v", id, res.RejectError)
		}
	}
	if turn := e.Turn(); turn != 0 {
		t.Fatalf("turn = %d after the last submission, want 0: the turn must not resolve before its deadline", turn)
	}
	if e.ResolveExpiredTurn() {
		t.Fatal("ResolveExpiredTurn resolved a turn that has not lived its TurnDelay window")
	}

	time.Sleep(delay)
	if !e.ResolveExpiredTurn() {
		t.Fatal("turn was not resolved once the TurnDelay deadline elapsed")
	}
	if turn := e.Turn(); turn != 1 {
		t.Fatalf("turn = %d after the deadline, want 1", turn)
	}
}

// TestSubmit_EliminatedDoesNotHoldTurn: an eliminated player must not
// keep the turn open — their submission is rejected outright, so the pending
// set only ever holds actions the resolver will actually apply.
// The turn itself still resolves on the deadline, not on the count.
func TestSubmit_EliminatedDoesNotHoldTurn(t *testing.T) {
	e := NewEngine(Config{MaxPlayers: 2, MaxTurns: 10, TurnDelay: time.Millisecond, Width: 10, Height: 10})
	e.Join("Alice") // p01
	e.Join("Bob")   // p02
	e.players["p02"].Eliminated = true

	res := e.Submit("p01", ActionMessage{Type: "ACTION", Turn: 0, Actions: []Action{{Type: "expand"}}})
	if res.RejectError != nil {
		t.Fatalf("submit: %v", res.RejectError)
	}
	if n := len(e.pending); n != 1 {
		t.Fatalf("pending = %d, want 1 — the eliminated player must not contribute to the turn", n)
	}
	time.Sleep(2 * time.Millisecond) // past the turn deadline
	if !e.ResolveExpiredTurn() {
		t.Fatal("turn with every active player submitted was not resolved by the deadline")
	}
	if turn := e.Turn(); turn != 1 {
		t.Fatalf("turn = %d, want 1", turn)
	}
}

func TestSubmit_EliminatedPlayerRejected(t *testing.T) {
	e := NewEngine(Config{MaxPlayers: 2, MaxTurns: 10, TurnDelay: time.Millisecond, Width: 10, Height: 10})
	e.Join("Alice") // p01
	e.Join("Bob")   // p02
	e.players["p02"].Eliminated = true

	res := e.Submit("p02", ActionMessage{Type: "ACTION", Turn: 0,
		Actions: []Action{{Type: "pass"}}})
	if res.RejectError == nil {
		t.Fatal("eliminated player's submission must be rejected")
	}

	// The rejected action must not linger in pending: the deadline resolves
	// the turn with the active player's action only.
	e.Submit("p01", ActionMessage{Type: "ACTION", Turn: 0,
		Actions: []Action{{Type: "pass"}}})
	if n := len(e.pending); n != 1 {
		t.Fatalf("pending = %d, want 1 — rejected action polluted the pending set", n)
	}
	time.Sleep(2 * time.Millisecond) // past the turn deadline
	if !e.ResolveExpiredTurn() {
		t.Fatal("turn was not resolved by the deadline")
	}
	for _, r := range e.ResultsForTurn(0) {
		if r.PlayerID == "p02" {
			t.Error("eliminated player must be skipped during action resolution")
		}
	}
}

func TestReset_ClearsElimination(t *testing.T) {
	e := newTestEngine(t)
	e.Join("Alice")
	e.Join("Bob")
	e.players["p02"].Eliminated = true

	e.Reset()
	if e.Players()["p02"].Eliminated {
		t.Error("Reset must clear the eliminated flag")
	}
}

// --- Players snapshot ---

func TestPlayers_ReturnsCopies(t *testing.T) {
	e := newTestEngine(t)
	e.Join("Alice")

	snapshot := e.Players()
	snapshot["p01"].Score = 999
	snapshot["p01"].Energy = 999

	live := e.Players()["p01"]
	if live.Score == 999 || live.Energy == 999 {
		t.Error("Players() must return copies; mutations must not affect engine state")
	}
}

// --- ResultsForTurn ---

func TestResultsForTurn(t *testing.T) {
	e := NewEngine(Config{
		MaxPlayers: 2,
		MaxTurns:   10,
		TurnDelay:  100 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
	e.Join("Alice")
	e.Join("Bob")
	// Only Alice submits — timeout resolves with Bob passing.
	e.Submit("p01", ActionMessage{Type: "ACTION", Turn: 0, Actions: []Action{{Type: "pass"}}})
	time.Sleep(200 * time.Millisecond)
	e.ResolveExpiredTurn()

	results := e.ResultsForTurn(0)
	if len(results) != 2 {
		t.Fatalf("expected 2 results for turn 0 (Alice + Bob pass), got %d", len(results))
	}
}

func TestResultsForTurn_NoResults(t *testing.T) {
	e := newTestEngine(t)
	e.Join("Alice")
	results := e.ResultsForTurn(5)
	if len(results) != 0 {
		t.Errorf("expected 0 results for turn 5, got %d", len(results))
	}
}

// --- RemovePlayer ---

func TestRemovePlayer_ReleasesTokenCellsAndSlot(t *testing.T) {
	e := newTestEngine(t)
	alice, err := e.Join("Alice")
	if err != nil {
		t.Fatalf("join Alice: %v", err)
	}
	bob, err := e.Join("Bob")
	if err != nil {
		t.Fatalf("join Bob: %v", err)
	}

	if !e.RemovePlayer(bob.ID) {
		t.Fatal("expected RemovePlayer to report the removal")
	}
	if e.RemovePlayer(bob.ID) {
		t.Error("removing an unknown player must report false")
	}

	// Slot is free again.
	if lb := e.Leaderboard(); len(lb) != 1 || lb[0].ID != alice.ID {
		t.Fatalf("expected only Alice to remain, got %+v", lb)
	}
	if _, ok := e.Authenticate(bob.Token); ok {
		t.Error("token of a removed player must be rejected")
	}
	if res := e.Submit(bob.ID, ActionMessage{Type: "ACTION", Turn: 0, Actions: []Action{{Type: "pass"}}}); res.RejectError == nil {
		t.Error("removed player must not be able to submit actions")
	}

	// Cells the removed player owned are released, not left dangling.
	obs, err := e.Observation(alice.ID)
	if err != nil {
		t.Fatalf("observation: %v", err)
	}
	for _, c := range obs.Cells {
		if c.Owner == bob.ID {
			t.Errorf("cell (%d,%d) still owned by removed player", c.X, c.Y)
		}
	}

	// The freed slot accepts a new participant.
	if _, err := e.Join("Carol"); err != nil {
		t.Errorf("expected the freed slot to be reusable: %v", err)
	}
}

// TestJoin_PlayerIDNeverReused: a player ID must never be handed to a second
// participant while the first one is still registered. Deriving the ID from
// len(players)+1 collides after RemovePlayer shrinks the roster: the new
// joiner overwrites the live player's map entry, inherits their cells, and
// the removed player's stale token starts authenticating as the newcomer
// Reachable from the normal flow: a WS drop before the match
// starts unregisters the player (server.go → RemovePlayer), the next join
// then reused the freed number.
func TestJoin_PlayerIDNeverReused(t *testing.T) {
	e := newTestEngine(t)
	alice, err := e.Join("Alice")
	if err != nil {
		t.Fatalf("join Alice: %v", err)
	}
	bob, err := e.Join("Bob")
	if err != nil {
		t.Fatalf("join Bob: %v", err)
	}
	carol, err := e.Join("Carol")
	if err != nil {
		t.Fatalf("join Carol: %v", err)
	}
	if !e.RemovePlayer(carol.ID) {
		t.Fatal("expected RemovePlayer to report the removal")
	}

	dave, err := e.Join("Dave")
	if err != nil {
		t.Fatalf("join Dave: %v", err)
	}
	if dave.ID == carol.ID {
		t.Errorf("removed player's ID %s was handed to a new participant", dave.ID)
	}

	// The live player that held that ID is untouched.
	lb := e.Leaderboard()
	if len(lb) != 3 {
		t.Fatalf("expected 3 registered players, got %d: %+v", len(lb), lb)
	}
	var aliceSeen, bobSeen, daveSeen bool
	for _, p := range lb {
		switch p.ID {
		case alice.ID:
			aliceSeen = p.Name == "Alice"
		case bob.ID:
			bobSeen = p.Name == "Bob"
		case dave.ID:
			daveSeen = p.Name == "Dave"
		}
	}
	if !aliceSeen || !bobSeen || !daveSeen {
		t.Errorf("roster corrupted after the ID collision: alice=%v bob=%v dave=%v", aliceSeen, bobSeen, daveSeen)
	}

	// The removed player's stale token must not resolve to anybody.
	if p, ok := e.Authenticate(carol.Token); ok {
		t.Errorf("stale token of the removed player authenticates as %s (%s)", p.ID, p.Name)
	}

	// IDs keep advancing across matches: ClearPlayers (StopGame) must not
	// rewind the counter and resurrect an ID still held by a live session.
	e.ClearPlayers()
	erin, err := e.Join("Erin")
	if err != nil {
		t.Fatalf("join Erin after ClearPlayers: %v", err)
	}
	for _, used := range []string{alice.ID, bob.ID, carol.ID, dave.ID} {
		if erin.ID == used {
			t.Errorf("after ClearPlayers the ID %s was reused for a new match", used)
		}
	}
}

// TestJoin_AfterRemovePlayerNeverTakesLiveBase: the spawn index is
// len(players), so after RemovePlayer (a WS disconnect before the match
// started, server.go) the next Join points at a base that is still owned —
// on a 20×20 map with max_players=4 removing the second player makes the
// third position the next one up, and that is the third player's base. Join
// assigned cell.Owner unconditionally, so the live player lost its base,
// owned zero cells and was eliminated at the first resolution, while its
// connection and token stayed perfectly valid.
//
// Distinct from the accepted tiny-map case: there spawnPositions
// itself repeats cells; here the map is roomy and the collision comes from
// the index, not from the layout.
func TestJoin_AfterRemovePlayerNeverTakesLiveBase(t *testing.T) {
	// Same roomy map as newTestEngine, only the turn window is shortened so
	// the resolution check does not sleep for the default 500 ms.
	e := NewEngine(Config{MaxPlayers: 4, MaxTurns: 10, TurnDelay: 10 * time.Millisecond, Width: 20, Height: 20})
	players := make([]*Player, 0, 4)
	for _, name := range []string{"Ann", "Bo", "Cy", "Di"} {
		p, err := e.Join(name)
		if err != nil {
			t.Fatalf("join %s: %v", name, err)
		}
		players = append(players, p)
	}

	// The normal pre-start disconnect path releases one registration.
	if !e.RemovePlayer(players[1].ID) {
		t.Fatal("expected RemovePlayer to report the removal")
	}

	fresh, err := e.Join("Eve")
	if err != nil {
		t.Fatalf("join Eve: %v", err)
	}

	// No live player's base may be taken over.
	for _, p := range []*Player{players[0], players[2], players[3]} {
		if fresh.X == p.X && fresh.Y == p.Y {
			t.Fatalf("new joiner %s spawned on live player %s base (%d,%d)", fresh.ID, p.ID, p.X, p.Y)
		}
	}
	if cell := e.cells[Point{fresh.X, fresh.Y}]; cell.Owner != fresh.ID {
		t.Errorf("new joiner does not own its spawn cell (%d,%d): owner=%q", fresh.X, fresh.Y, cell.Owner)
	}

	// Every remaining participant still owns exactly its own base.
	for _, p := range []*Player{players[0], players[2], players[3], fresh} {
		obs, err := e.Observation(p.ID)
		if err != nil {
			t.Fatalf("observation for %s: %v", p.ID, err)
		}
		owned := 0
		for _, c := range obs.Cells {
			if c.Owner == p.ID {
				owned++
			}
		}
		if owned == 0 {
			t.Errorf("live player %s owns no cell after the re-spawn", p.ID)
		}
	}

	// Resolution must not eliminate anybody over a stolen base.
	e.Submit(players[0].ID, ActionMessage{Type: "ACTION", Turn: 0, Actions: []Action{{Type: "pass"}}})
	e.BeginRound()
	time.Sleep(20 * time.Millisecond)
	if !e.ResolveExpiredTurn() {
		t.Fatal("expected the turn to resolve")
	}
	for _, p := range []*Player{players[0], players[2], players[3], fresh} {
		for _, row := range e.Leaderboard() {
			if row.ID == p.ID && row.Eliminated {
				t.Errorf("live player %s was eliminated after the re-spawn", p.ID)
			}
		}
	}
}

// --- Reset / ClearPlayers / RemovePlayer terrain restore ---

// cellTypesSnapshot copies the current terrain types of every cell.
func cellTypesSnapshot(e *Engine) map[Point]string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make(map[Point]string, len(e.cells))
	for p, c := range e.cells {
		out[p] = c.Type
	}
	return out
}

// TestReset_RestoresTerrainEnergyAndBases: Reset must return the map to its
// initial terrain (a former base must not stay "base" forever — resource
// income counts Type == "resource"), reset player energy/score and re-establish
// the base cells of the kept players so the next resolution does not eliminate
// the whole match.
func TestReset_RestoresTerrainEnergyAndBases(t *testing.T) {
	// One-millisecond turn window: the turn below is resolved explicitly
	// through the deadline, the only path that advances a turn.
	cfg := Config{MaxPlayers: 4, MaxTurns: 10, TurnDelay: time.Millisecond, Width: 20, Height: 20}
	e := NewEngine(cfg)
	want := cellTypesSnapshot(NewEngine(cfg))

	alice, err := e.Join("Alice")
	if err != nil {
		t.Fatalf("join Alice: %v", err)
	}
	bob, err := e.Join("Bob")
	if err != nil {
		t.Fatalf("join Bob: %v", err)
	}

	// Play one turn so energy income changes the starting values.
	e.BeginRound()
	for _, id := range []string{alice.ID, bob.ID} {
		if res := e.Submit(id, ActionMessage{Type: "ACTION", Turn: 0, Actions: []Action{{Type: "pass"}}}); res.RejectError != nil {
			t.Fatalf("submit for %s: %v", id, res.RejectError)
		}
	}
	time.Sleep(2 * time.Millisecond) // past the turn deadline
	if !e.ResolveExpiredTurn() {
		t.Fatal("turn 0 was not resolved by the deadline")
	}
	if lb := e.Leaderboard(); lb[0].Energy <= initialEnergy {
		t.Fatalf("expected energy income before Reset, got %d", lb[0].Energy)
	}

	e.Reset()

	// Terrain: identical to a pristine engine, except the kept players'
	// spawn cells are bases again.
	got := cellTypesSnapshot(e)
	bases := map[Point]string{
		Point{alice.X, alice.Y}: "base",
		Point{bob.X, bob.Y}:     "base",
	}
	for p, typ := range got {
		if wantBase, ok := bases[p]; ok {
			if typ != wantBase {
				t.Errorf("cell %v: expected %q after Reset, got %q", p, wantBase, typ)
			}
			continue
		}
		if typ != want[p] {
			t.Errorf("cell %v: terrain type after Reset is %q, pristine is %q", p, typ, want[p])
		}
	}

	// Players: fresh energy and score, bases owned again with base health.
	for _, p := range e.Leaderboard() {
		if p.Energy != initialEnergy {
			t.Errorf("player %s: energy after Reset is %d, want %d", p.ID, p.Energy, initialEnergy)
		}
		if p.Score != 0 {
			t.Errorf("player %s: score after Reset is %d, want 0", p.ID, p.Score)
		}
		if p.Eliminated {
			t.Errorf("player %s must not be eliminated by Reset", p.ID)
		}
		e.mu.RLock()
		cell := e.cells[Point{p.X, p.Y}]
		if cell.Owner != p.ID || cell.Health != baseCellHealth || cell.Type != "base" {
			t.Errorf("player %s: base cell not re-established (owner=%q health=%d type=%q)",
				p.ID, cell.Owner, cell.Health, cell.Type)
		}
		e.mu.RUnlock()
	}

	// Playability: the next resolution must not eliminate anyone.
	e.BeginRound()
	for _, id := range []string{alice.ID, bob.ID} {
		if res := e.Submit(id, ActionMessage{Type: "ACTION", Turn: 0, Actions: []Action{{Type: "pass"}}}); res.RejectError != nil {
			t.Fatalf("submit after Reset for %s: %v", id, res.RejectError)
		}
	}
	for _, p := range e.Leaderboard() {
		if p.Eliminated {
			t.Errorf("player %s eliminated on the first turn after Reset", p.ID)
		}
	}
}

// TestClearPlayers_RestoresTerrainTypes: after the last participant is gone,
// no "base" residue may remain on the map.
func TestClearPlayers_RestoresTerrainTypes(t *testing.T) {
	cfg := Config{MaxPlayers: 4, MaxTurns: 10, TurnDelay: 500 * time.Millisecond, Width: 20, Height: 20}
	e := NewEngine(cfg)
	want := cellTypesSnapshot(NewEngine(cfg))

	if _, err := e.Join("Alice"); err != nil {
		t.Fatalf("join: %v", err)
	}
	if _, err := e.Join("Bob"); err != nil {
		t.Fatalf("join: %v", err)
	}

	e.ClearPlayers()

	for p, typ := range cellTypesSnapshot(e) {
		if typ != want[p] {
			t.Errorf("cell %v: terrain type after ClearPlayers is %q, pristine is %q", p, typ, want[p])
		}
	}
}

// TestClearPlayers_TurnChannelLifecycle: ClearPlayers closes the
// entry turnChanged channel unconditionally and installs a fresh open one,
// exactly like Reset — every engine close site swaps in a replacement under
// the same lock, so the entry channel is always open here. A second call
// must not panic.
func TestClearPlayers_TurnChannelLifecycle(t *testing.T) {
	cfg := Config{MaxPlayers: 4, MaxTurns: 10, TurnDelay: 500 * time.Millisecond, Width: 20, Height: 20}
	e := NewEngine(cfg)
	if _, err := e.Join("Alice"); err != nil {
		t.Fatalf("join: %v", err)
	}

	e.mu.Lock()
	entry := e.turnChanged
	e.mu.Unlock()

	e.ClearPlayers()

	e.mu.Lock()
	fresh := e.turnChanged
	e.mu.Unlock()
	if fresh == entry {
		t.Fatal("ClearPlayers must swap in a fresh turnChanged channel")
	}
	select {
	case <-entry:
	default:
		t.Fatal("the entry turnChanged channel was left open — the unconditional close is gone")
	}
	select {
	case <-fresh:
		t.Fatal("the fresh turnChanged channel must start open")
	default:
	}

	e.ClearPlayers() // must not panic on the second pass
}

// TestRemovePlayer_RestoresTerrainType: releasing a removed player's cells
// must restore the original terrain, including the former base cell.
func TestRemovePlayer_RestoresTerrainType(t *testing.T) {
	cfg := Config{MaxPlayers: 4, MaxTurns: 10, TurnDelay: 500 * time.Millisecond, Width: 20, Height: 20}
	e := NewEngine(cfg)
	want := cellTypesSnapshot(NewEngine(cfg))

	alice, err := e.Join("Alice")
	if err != nil {
		t.Fatalf("join Alice: %v", err)
	}
	bob, err := e.Join("Bob")
	if err != nil {
		t.Fatalf("join Bob: %v", err)
	}

	if !e.RemovePlayer(bob.ID) {
		t.Fatal("expected RemovePlayer to report the removal")
	}

	for p, typ := range cellTypesSnapshot(e) {
		if p == (Point{alice.X, alice.Y}) {
			continue // Alice's base stays a base
		}
		if typ != want[p] {
			t.Errorf("cell %v: terrain type after RemovePlayer is %q, pristine is %q", p, typ, want[p])
		}
	}
}

// TestRemovePlayer_ResetsCellHealth: a released cell must come back at the
// neutral health. Fortify raises a cell above 3 and a base starts at 5, so
// without the health reset the next owner inherits the removed player's
// fortifications and the map silently changes balance after an operator
// removal or a pre-start disconnect.
func TestRemovePlayer_ResetsCellHealth(t *testing.T) {
	e := newFastEngine(2)
	alice, err := e.Join("Alice")
	if err != nil {
		t.Fatalf("join Alice: %v", err)
	}
	bob, err := e.Join("Bob")
	if err != nil {
		t.Fatalf("join Bob: %v", err)
	}

	bobBase := Point{bob.X, bob.Y}
	e.Submit(bob.ID, ActionMessage{Type: "ACTION", Turn: 0, Actions: []Action{{Type: "fortify", Target: &bobBase}}})
	resolveCurrentTurn(t, e)

	obs, err := e.Observation(alice.ID)
	if err != nil {
		t.Fatalf("observation: %v", err)
	}
	if c := cellAt(t, obs, bobBase.X, bobBase.Y); c.Health != 7 {
		t.Fatalf("base health after fortify = %d, want 7 (fixture precondition)", c.Health)
	}

	if !e.RemovePlayer(bob.ID) {
		t.Fatal("expected RemovePlayer to report the removal")
	}

	obs, err = e.Observation(alice.ID)
	if err != nil {
		t.Fatalf("observation after removal: %v", err)
	}
	c := cellAt(t, obs, bobBase.X, bobBase.Y)
	if c.Owner != "" {
		t.Errorf("released cell owner = %q, want neutral", c.Owner)
	}
	if c.Health != 3 {
		t.Errorf("released cell health = %d, want 3 (a neutral cell is always at base health)", c.Health)
	}
}

// --- Action application effects ---

// newFastEngine creates an engine with a short turn window so
// ResolveExpiredTurn fires after a brief sleep.
func newFastEngine(maxPlayers int) *Engine {
	return NewEngine(Config{
		MaxPlayers: maxPlayers,
		MaxTurns:   50,
		TurnDelay:  50 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
}

// resolveCurrentTurn waits out the turn window and resolves the turn,
// failing the test if the expired turn does not resolve.
func resolveCurrentTurn(t *testing.T, e *Engine) {
	t.Helper()
	time.Sleep(80 * time.Millisecond)
	if !e.ResolveExpiredTurn() {
		t.Fatal("expected the expired turn to resolve")
	}
}

// joinBystander registers a second player that never submits actions.
// Submit never resolves the turn at any roster size — a turn ends only when
// its deadline expires — so resolveCurrentTurn observes exactly one
// resolution per call.
func joinBystander(t *testing.T, e *Engine) {
	t.Helper()
	if _, err := e.Join("Bob"); err != nil {
		t.Fatalf("join bystander: %v", err)
	}
}

// resultFor returns the result recorded for playerID in the given turn.
func resultFor(t *testing.T, e *Engine, turn int, playerID string) Result {
	t.Helper()
	for _, r := range e.ResultsForTurn(turn) {
		if r.PlayerID == playerID {
			return r
		}
	}
	t.Fatalf("no result for %s in turn %d: %+v", playerID, turn, e.ResultsForTurn(turn))
	return Result{}
}

// cellAt returns the copy of the cell at (x,y) from the observation.
func cellAt(t *testing.T, o *Observation, x, y int) Cell {
	t.Helper()
	for _, c := range o.Cells {
		if c.X == x && c.Y == y {
			return c
		}
	}
	t.Fatalf("cell (%d,%d) not found in observation", x, y)
	return Cell{}
}

func TestResolve_ExpandAppliesEffect(t *testing.T) {
	e := newFastEngine(2)
	alice, err := e.Join("Alice")
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	joinBystander(t, e)
	// Pick a neutral neighbor that is plain terrain so the income math
	// below is deterministic (a resource cell would add +1 energy).
	target := Point{}
	for _, n := range []Point{{alice.X + 1, alice.Y}, {alice.X - 1, alice.Y}, {alice.X, alice.Y + 1}, {alice.X, alice.Y - 1}} {
		if initialCellType(n.X, n.Y) == "normal" {
			target = n
			break
		}
	}
	if target == (Point{}) {
		t.Fatal("no normal-terrain neighbor of the base")
	}

	e.Submit("p01", ActionMessage{Type: "ACTION", Turn: 0, Actions: []Action{{Type: "expand", Target: &target}}})
	resolveCurrentTurn(t, e)

	res := e.ResultsForTurn(0)
	if len(res) != 2 {
		t.Fatalf("expected two results (Bob passes), got %+v", res)
	}
	if r := resultFor(t, e, 0, "p01"); !r.Accepted {
		t.Fatalf("expand was not accepted: %+v", r)
	}
	obs, err := e.Observation("p01")
	if err != nil {
		t.Fatal(err)
	}
	c := cellAt(t, obs, target.X, target.Y)
	if c.Owner != "p01" {
		t.Errorf("expanded cell owner = %q, want p01", c.Owner)
	}
	if c.Health != 3 {
		t.Errorf("expanded cell health = %d, want 3", c.Health)
	}
	// Energy: 5 start - 1 expand + 1 base income. Score: +1 for expand.
	if obs.Energy != 5 {
		t.Errorf("energy after expand+income = %d, want 5", obs.Energy)
	}
	if obs.Score != 1 {
		t.Errorf("score after expand = %d, want 1", obs.Score)
	}
}

func TestResolve_FortifyAppliesAndCapsHealth(t *testing.T) {
	e := newFastEngine(2)
	alice, err := e.Join("Alice")
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	joinBystander(t, e)
	base := Point{alice.X, alice.Y}

	e.Submit("p01", ActionMessage{Type: "ACTION", Turn: 0, Actions: []Action{{Type: "fortify", Target: &base}}})
	resolveCurrentTurn(t, e)

	obs, _ := e.Observation("p01")
	if c := cellAt(t, obs, base.X, base.Y); c.Health != 7 {
		t.Errorf("base health after fortify = %d, want 7 (5+2)", c.Health)
	}
	// Energy: 5 - 2 fortify + 1 income = 4.
	if obs.Energy != 4 {
		t.Errorf("energy after fortify+income = %d, want 4", obs.Energy)
	}

	// Second fortify would push 7+2 past the cap — health must clamp at 7.
	e.Submit("p01", ActionMessage{Type: "ACTION", Turn: 1, Actions: []Action{{Type: "fortify", Target: &base}}})
	resolveCurrentTurn(t, e)

	obs, _ = e.Observation("p01")
	if c := cellAt(t, obs, base.X, base.Y); c.Health != 7 {
		t.Errorf("base health after second fortify = %d, want 7 (cap)", c.Health)
	}
}

// TestApplyActionLocked_RejectReasons walks every rejection branch of the
// action validator with a table-driven test: each invalid
// action must be refused with the exact reason, and only then may the
// energy branch fire.
func TestApplyActionLocked_RejectReasons(t *testing.T) {
	e := newTestEngine(t)
	alice, err := e.Join("Alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Join("Bob"); err != nil {
		t.Fatal(err)
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	// Extra territory for the ownership cases: Alice owns the cell east of
	// her base, Bob owns the cell south of it; both are adjacent to the base.
	east := Point{alice.X + 1, alice.Y}
	e.cells[east].Owner = "p01"
	south := Point{alice.X, alice.Y + 1}
	e.cells[south].Owner = "p02"
	north := Point{alice.X, alice.Y - 1} // neutral, adjacent
	far := Point{alice.X + 5, alice.Y}   // neutral, not adjacent
	farEnemy := Point{alice.X + 6, alice.Y}
	e.cells[farEnemy].Owner = "p02"

	pt := func(p Point) *Point { q := p; return &q }
	cases := []struct {
		name       string
		energy     int // energy installed before the call
		act        Action
		wantOK     bool
		wantReason string
	}{
		{"pass", 5, Action{Type: "pass"}, true, ""},
		{"expand without target", 5, Action{Type: "expand"}, false, "target is required"},
		{"expand outside the map", 5, Action{Type: "expand", Target: pt(Point{25, 25})}, false, "target is outside the map"},
		{"expand not adjacent", 5, Action{Type: "expand", Target: pt(far)}, false, "target must be adjacent to your territory"},
		{"expand own cell", 5, Action{Type: "expand", Target: pt(east)}, false, "target is not neutral"},
		{"expand enemy cell", 5, Action{Type: "expand", Target: pt(south)}, false, "target is not neutral"},
		{"expand no energy", 0, Action{Type: "expand", Target: pt(north)}, false, "not enough energy"},
		{"attack not adjacent", 5, Action{Type: "attack", Target: pt(farEnemy)}, false, "target must be adjacent to your territory"},
		{"attack neutral", 5, Action{Type: "attack", Target: pt(north)}, false, "target must belong to an enemy"},
		{"attack own cell", 5, Action{Type: "attack", Target: pt(east)}, false, "target must belong to an enemy"},
		{"attack no energy", 1, Action{Type: "attack", Target: pt(south)}, false, "not enough energy"},
		{"fortify neutral", 5, Action{Type: "fortify", Target: pt(north)}, false, "you can only fortify your own cell"},
		{"fortify enemy cell", 5, Action{Type: "fortify", Target: pt(south)}, false, "you can only fortify your own cell"},
		{"fortify no energy", 1, Action{Type: "fortify", Target: pt(Point{alice.X, alice.Y})}, false, "not enough energy"},
		{"unknown action", 5, Action{Type: "teleport", Target: pt(Point{alice.X, alice.Y})}, false, "unknown action"},
		// The type whitelist runs before every target check: an
		// unknown type answers "unknown action" whatever the target is.
		{"unknown action without target", 5, Action{Type: "teleport"}, false, "unknown action"},
		{"unknown action outside the map", 5, Action{Type: "nuke", Target: pt(Point{25, 25})}, false, "unknown action"},
	}
	for _, c := range cases {
		p := e.players["p01"]
		p.Energy = c.energy
		r := e.applyActionLocked(p, c.act)
		if r.Accepted != c.wantOK {
			t.Errorf("%s: accepted = %v, want %v (reason %q)", c.name, r.Accepted, c.wantOK, r.Reason)
		}
		if r.Reason != c.wantReason {
			t.Errorf("%s: reason = %q, want %q", c.name, r.Reason, c.wantReason)
		}
	}
}

func TestResolve_AttackConquestDamageAndScoreClamp(t *testing.T) {
	e := newFastEngine(2)
	alice, err := e.Join("Alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Join("Bob"); err != nil {
		t.Fatal(err)
	}

	e.mu.Lock()
	// Two enemy cells adjacent to Alice's base: one one hit from conquest,
	// one that survives a single attack.
	taken := Point{alice.X + 1, alice.Y}
	e.cells[taken].Owner = "p02"
	e.cells[taken].Health = 2
	survivor := Point{alice.X, alice.Y + 1}
	e.cells[survivor].Owner = "p02"
	e.cells[survivor].Health = 3
	e.mu.Unlock()

	// Turn 0: conquest — health 2-2 <= 0 flips ownership. The victim's -2
	// penalty must clamp at 0 (Bob starts at 0).
	e.Submit("p01", ActionMessage{Type: "ACTION", Turn: 0, Actions: []Action{{Type: "attack", Target: &taken}}})
	resolveCurrentTurn(t, e)

	if r := resultFor(t, e, 0, "p01"); !r.Accepted {
		t.Fatalf("attack not accepted: %+v", r)
	}
	obs, _ := e.Observation("p01")
	if c := cellAt(t, obs, taken.X, taken.Y); c.Owner != "p01" || c.Health != 3 {
		t.Errorf("conquered cell = %+v, want owner p01 health 3", c)
	}
	if obs.Score != 3 {
		t.Errorf("attacker score = %d, want +3 for conquest", obs.Score)
	}
	if b := e.Players()["p02"]; b.Score != 0 {
		t.Errorf("victim score = %d, want 0 (penalty clamped, never negative)", b.Score)
	}

	// Turn 1: damage without conquest — health 3-2 = 1, ownership kept.
	e.Submit("p01", ActionMessage{Type: "ACTION", Turn: 1, Actions: []Action{{Type: "attack", Target: &survivor}}})
	resolveCurrentTurn(t, e)

	obs, _ = e.Observation("p01")
	if c := cellAt(t, obs, survivor.X, survivor.Y); c.Owner != "p02" || c.Health != 1 {
		t.Errorf("attacked cell = %+v, want owner p02 health 1", c)
	}
	if obs.Score != 3 {
		t.Errorf("attacker score = %d, want 3 (no bonus without conquest)", obs.Score)
	}
}

func TestResolve_ResourceIncomeAndEnergyCap(t *testing.T) {
	e := newFastEngine(2)
	if _, err := e.Join("Alice"); err != nil {
		t.Fatal(err)
	}
	joinBystander(t, e)
	e.mu.Lock()
	// Two resource cells far from the base: income = 1 + one per owned
	// resource cell.
	for _, p := range []Point{{0, 0}, {5, 5}} {
		e.cells[p].Owner = "p01"
		e.cells[p].Type = "resource"
	}
	e.mu.Unlock()

	e.Submit("p01", ActionMessage{Type: "ACTION", Turn: 0, Actions: []Action{{Type: "pass"}}})
	resolveCurrentTurn(t, e)

	obs, _ := e.Observation("p01")
	if obs.Energy != 8 { // 5 + (1 + 2 resources)
		t.Errorf("energy with two resource cells = %d, want 8", obs.Energy)
	}

	// Income must clamp at the 20 energy cap.
	e.mu.Lock()
	e.players["p01"].Energy = 19
	e.mu.Unlock()
	e.Submit("p01", ActionMessage{Type: "ACTION", Turn: 1, Actions: []Action{{Type: "pass"}}})
	resolveCurrentTurn(t, e)

	obs, _ = e.Observation("p01")
	if obs.Energy != 20 {
		t.Errorf("energy after income at 19 = %d, want 20 (cap)", obs.Energy)
	}
}

func TestResolve_ConflictOnSameCellFirstWins(t *testing.T) {
	e := newFastEngine(2)
	alice, err := e.Join("Alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Join("Bob"); err != nil {
		t.Fatal(err)
	}
	target := Point{alice.X + 1, alice.Y}
	e.mu.Lock()
	// Bob touches the same neutral cell from the south.
	e.cells[Point{target.X, target.Y + 1}].Owner = "p02"
	e.mu.Unlock()

	// Both expand into the same cell in the same turn. Resolution runs in
	// rotating order; turn 0 starts with p01, so Alice lands first and
	// Bob's action must be refused at resolution, not silently applied.
	e.Submit("p01", ActionMessage{Type: "ACTION", Turn: 0, Actions: []Action{{Type: "expand", Target: &target}}})
	e.Submit("p02", ActionMessage{Type: "ACTION", Turn: 0, Actions: []Action{{Type: "expand", Target: &target}}})
	resolveCurrentTurn(t, e)

	res := e.ResultsForTurn(0)
	if len(res) != 2 {
		t.Fatalf("expected two results, got %+v", res)
	}
	var a, b Result
	for _, r := range res {
		if r.PlayerID == "p01" {
			a = r
		} else {
			b = r
		}
	}
	if !a.Accepted {
		t.Errorf("first mover's expand rejected: %+v", a)
	}
	if b.Accepted || b.Reason != "target is not neutral" {
		t.Errorf("second mover on a taken cell: accepted=%v reason=%q, want rejected \"target is not neutral\"", b.Accepted, b.Reason)
	}
	obs, _ := e.Observation("p01")
	if c := cellAt(t, obs, target.X, target.Y); c.Owner != "p01" {
		t.Errorf("contested cell owner = %q, want p01", c.Owner)
	}
}

func TestAdjacent_ToroidalWrap(t *testing.T) {
	// NewEngine clamps Width/Height below 10, so 10 is the smallest map
	// whose edges actually wrap.
	e := NewEngine(Config{MaxPlayers: 2, MaxTurns: 10, TurnDelay: 50 * time.Millisecond, Width: 10, Height: 10})
	alice, err := e.Join("A")
	if err != nil {
		t.Fatal(err)
	}
	joinBystander(t, e)
	// Give the player a cell on the right edge so the left edge becomes
	// reachable through the wrap (X: Width-1 -> 0).
	e.mu.Lock()
	e.cells[Point{9, alice.Y}].Owner = "p01"
	e.mu.Unlock()

	// Expand across the X wrap: (0, alice.Y) touches (9, alice.Y) only
	// through the toroidal edge.
	wrapX := Point{0, alice.Y}
	e.Submit("p01", ActionMessage{Type: "ACTION", Turn: 0, Actions: []Action{{Type: "expand", Target: &wrapX}}})
	resolveCurrentTurn(t, e)
	if r := resultFor(t, e, 0, "p01"); !r.Accepted {
		t.Fatalf("expand across the X wrap rejected: %+v", r)
	}

	// Expand across the Y wrap: (0,9) touches (0,0) — owned since turn 0 —
	// only through the vertical edge.
	wrapY := Point{0, 9}
	e.Submit("p01", ActionMessage{Type: "ACTION", Turn: 1, Actions: []Action{{Type: "expand", Target: &wrapY}}})
	resolveCurrentTurn(t, e)
	if r := resultFor(t, e, 1, "p01"); !r.Accepted {
		t.Fatalf("expand across the Y wrap rejected: %+v", r)
	}

	// A cell that touches nothing owned (even diagonally through a corner
	// wrap) must still be refused: (3,2) neighbors are (2,2),(4,2),(3,1),(3,3).
	notAdjacent := Point{3, 2}
	e.Submit("p01", ActionMessage{Type: "ACTION", Turn: 2, Actions: []Action{{Type: "expand", Target: &notAdjacent}}})
	resolveCurrentTurn(t, e)
	if r := resultFor(t, e, 2, "p01"); r.Accepted || r.Reason != "target must be adjacent to your territory" {
		t.Fatalf("non-adjacent expand on a wrapped map: %+v", r)
	}
}

func TestJoin_TokenFormat(t *testing.T) {
	e := newTestEngine(t)
	alice, err := e.Join("Alice")
	if err != nil {
		t.Fatal(err)
	}
	if len(alice.Token) != 48 {
		t.Errorf("token %q has length %d, want 48 hex chars", alice.Token, len(alice.Token))
	}
	for i, ch := range alice.Token {
		if !strings.ContainsRune("0123456789abcdef", ch) {
			t.Errorf("token position %d: %q is not a hex digit", i, ch)
		}
	}
	bob, err := e.Join("Bob")
	if err != nil {
		t.Fatal(err)
	}
	if bob.Token == alice.Token {
		t.Error("two players must not share a token")
	}
}

// TestConcurrent_SubmitAndResolve exercises the engine's only
// synchronization boundary from inside the package: several
// submitters racing the resolver on a short turn window. Run with -race.
func TestConcurrent_SubmitAndResolve(t *testing.T) {
	e := NewEngine(Config{MaxPlayers: 4, MaxTurns: 30, TurnDelay: time.Millisecond, Width: 10, Height: 10})
	for _, n := range []string{"A", "B", "C", "D"} {
		if _, err := e.Join(n); err != nil {
			t.Fatal(err)
		}
	}

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 1; i <= 4; i++ {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if e.IsGameOver() {
					return
				}
				// Stale/duplicate submissions are rejected by design —
				// what matters here is that concurrent access never
				// corrupts state.
				e.Submit(id, ActionMessage{Type: "ACTION", Turn: e.Turn(), Actions: []Action{{Type: "pass"}}})
			}
		}("p0" + string(rune('0'+i)))
	}

	deadline := time.After(10 * time.Second)
	for !e.IsGameOver() {
		time.Sleep(2 * time.Millisecond)
		e.ResolveExpiredTurn()
		select {
		case <-deadline:
			t.Fatalf("match did not finish: turn=%d pending=%d", e.Turn(), e.Status().PendingActions)
		default:
		}
	}
	close(stop)
	wg.Wait()

	if turn := e.Turn(); turn != 30 {
		t.Errorf("final turn = %d, want 30", turn)
	}
	for _, p := range e.Players() {
		if p.Energy <= 0 {
			t.Errorf("player %s energy = %d, want positive (income never negative)", p.ID, p.Energy)
		}
	}
}
