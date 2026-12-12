package game

import (
	"encoding/json"
	"sort"
	"strings"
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

func TestSubmit_GameOver(t *testing.T) {
	e := NewEngine(Config{
		MaxPlayers: 2,
		MaxTurns:   1,
		TurnDelay:  500 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
	e.Join("Alice")
	e.Join("Bob")

	// Submit both actions to resolve turn 0 → turn 1, which triggers game over.
	e.Submit("p01", ActionMessage{Type: "ACTION", Turn: 0, Actions: []Action{{Type: "pass"}}})
	e.Submit("p02", ActionMessage{Type: "ACTION", Turn: 0, Actions: []Action{{Type: "pass"}}})

	// Now game should be over.
	result := e.Submit("p01", ActionMessage{Type: "ACTION", Turn: 1, Actions: []Action{{Type: "pass"}}})
	if result.RejectError == nil {
		t.Fatal("expected game over error")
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

func TestSubmit_EarlyResolutionIgnoresEliminated(t *testing.T) {
	// With one of two players eliminated, the remaining player's
	// submission must resolve the turn immediately — the old condition
	// len(pending) == len(players) counted the eliminated player, so the
	// turn sat until the full TurnDelay expired (audit #41).
	e := newTestEngine(t)
	e.Join("Alice") // p01
	e.Join("Bob")   // p02
	e.players["p02"].Eliminated = true

	res := e.Submit("p01", ActionMessage{Type: "ACTION", Turn: 0,
		Actions: []Action{{Type: "pass"}}})
	if res.RejectError != nil {
		t.Fatalf("submit: %v", res.RejectError)
	}
	if turn := e.Turn(); turn != 1 {
		t.Fatalf("turn = %d after the only active player submitted, want 1 (early resolution must ignore eliminated players)", turn)
	}
}

func TestSubmit_EliminatedPlayerRejected(t *testing.T) {
	e := newTestEngine(t)
	e.Join("Alice") // p01
	e.Join("Bob")   // p02
	e.players["p02"].Eliminated = true

	res := e.Submit("p02", ActionMessage{Type: "ACTION", Turn: 0,
		Actions: []Action{{Type: "pass"}}})
	if res.RejectError == nil {
		t.Fatal("eliminated player's submission must be rejected")
	}

	// The rejected action must not linger in pending: the active
	// player's submission alone resolves the turn.
	e.Submit("p01", ActionMessage{Type: "ACTION", Turn: 0,
		Actions: []Action{{Type: "pass"}}})
	if turn := e.Turn(); turn != 1 {
		t.Fatalf("turn = %d, want 1 — rejected action polluted the pending count", turn)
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
// the whole match (audit #33).
func TestReset_RestoresTerrainEnergyAndBases(t *testing.T) {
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

	// Play one turn so energy income changes the starting values.
	e.BeginRound()
	for _, id := range []string{alice.ID, bob.ID} {
		if res := e.Submit(id, ActionMessage{Type: "ACTION", Turn: 0, Actions: []Action{{Type: "pass"}}}); res.RejectError != nil {
			t.Fatalf("submit for %s: %v", id, res.RejectError)
		}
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
