package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"twserver/internal/game"
)

func mustCreateBot(name string, strategy BotStrategy, seed int64) PlayerAgent {
	agent, err := CreateBot(name, strategy, seed)
	if err != nil {
		panic(err)
	}
	return agent
}

func TestNewBotManager(t *testing.T) {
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

	if bm == nil {
		t.Fatal("expected non-nil BotManager")
	}
	if bm.Count() != 0 {
		t.Errorf("expected 0 bots, got %d", bm.Count())
	}
}

func TestBotManager_StartBotsOnDemand(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 4,
		MaxTurns:   10,
		TurnDelay:  500 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
	rm := NewRoundManager(engine, func() chan struct{} { c := make(chan struct{}); close(c); return c }())
	rm.SetResultsDir(t.TempDir())

	agents := []PlayerAgent{
		mustCreateBot("Bot-1", StrategyRandom, 1),
		mustCreateBot("Bot-2", StrategyRandom, 2),
	}
	bm := NewBotManager(engine, rm, agents)

	err := bm.StartBotsOnDemand(2)
	if err != nil {
		t.Fatalf("StartBotsOnDemand: %v", err)
	}

	if bm.Count() != 2 {
		t.Errorf("expected 2 bots, got %d", bm.Count())
	}

	// Verify bots are registered in the engine.
	leaderboard := engine.Leaderboard()
	if len(leaderboard) != 2 {
		t.Errorf("expected 2 players in engine, got %d", len(leaderboard))
	}

	bm.Shutdown()
}

func TestBotManager_StartBotsOnDemand_ExceedsMaxPlayers(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   10,
		TurnDelay:  500 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
	rm := NewRoundManager(engine, func() chan struct{} { c := make(chan struct{}); close(c); return c }())
	rm.SetResultsDir(t.TempDir())

	agents := []PlayerAgent{
		mustCreateBot("Bot-1", StrategyRandom, 1),
		mustCreateBot("Bot-2", StrategyRandom, 2),
		mustCreateBot("Bot-3", StrategyRandom, 3),
	}
	bm := NewBotManager(engine, rm, agents)

	err := bm.StartBotsOnDemand(3)
	if err == nil {
		t.Fatal("expected error when bot count exceeds max players")
	}
}

func TestBotManager_Shutdown(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 4,
		MaxTurns:   10,
		TurnDelay:  500 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
	rm := NewRoundManager(engine, func() chan struct{} { c := make(chan struct{}); close(c); return c }())
	rm.SetResultsDir(t.TempDir())

	agents := []PlayerAgent{
		mustCreateBot("Bot-1", StrategyRandom, 1),
		mustCreateBot("Bot-2", StrategyRandom, 2),
	}
	bm := NewBotManager(engine, rm, agents)

	err := bm.StartBotsOnDemand(2)
	if err != nil {
		t.Fatalf("StartBotsOnDemand: %v", err)
	}

	// Shutdown should complete without hanging.
	done := make(chan struct{})
	go func() {
		bm.Shutdown()
		close(done)
	}()

	select {
	case <-done:
		// OK
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown hung")
	}
}

func TestBotManager_LogEntries(t *testing.T) {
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

	// Log entries should be empty initially.
	entries := bm.LogEntries()
	if len(entries) != 0 {
		t.Errorf("expected 0 log entries, got %d", len(entries))
	}
}

// TestBotLogger_LogBoundedWindow: the history is copied whole into every
// viewer SSE snapshot and previously grew without a bound across match
// restarts. Log must keep a sliding window of recent entries.
func TestBotLogger_LogBoundedWindow(t *testing.T) {
	bl := &botLogger{}
	total := 2 * maxBotLogEntries
	for i := 0; i < total; i++ {
		bl.Log(BotLogEntry{Turn: i, PlayerID: "p01", ActionType: "pass", Accepted: true})
	}
	entries := bl.Entries()
	if len(entries) > maxBotLogEntries {
		t.Fatalf("history grew to %d entries, cap is %d", len(entries), maxBotLogEntries)
	}
	if len(entries) == 0 {
		t.Fatal("history is empty after logging")
	}
	// The window must hold the most recent entries.
	if last := entries[len(entries)-1].Turn; last != total-1 {
		t.Errorf("newest entry turn = %d, want %d", last, total-1)
	}
	if first := entries[0].Turn; first == 0 {
		t.Error("oldest entries were not trimmed")
	}
}

// TestBotManager_ResetContextClearsHistory: the bot action history
// belongs to a match; a new match (ResetContext after StopGame) must not
// inherit the previous match's entries.
func TestBotManager_ResetContextClearsHistory(t *testing.T) {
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

	bm.logger.Log(BotLogEntry{Turn: 0, PlayerID: "p01", ActionType: "pass", Accepted: true})
	if n := len(bm.LogEntries()); n != 1 {
		t.Fatalf("expected 1 entry, got %d", n)
	}

	bm.ResetContext()
	if n := len(bm.LogEntries()); n != 0 {
		t.Fatalf("history must start empty for a new match, got %d entries", n)
	}
}

func TestBotManager_ConcurrentStartAndShutdown(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 4,
		MaxTurns:   10,
		TurnDelay:  500 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
	rm := NewRoundManager(engine, func() chan struct{} { c := make(chan struct{}); close(c); return c }())
	rm.SetResultsDir(t.TempDir())

	agents := []PlayerAgent{
		mustCreateBot("Bot-1", StrategyRandom, 1),
		mustCreateBot("Bot-2", StrategyRandom, 2),
	}
	bm := NewBotManager(engine, rm, agents)

	// Start bots and immediately shutdown — should not panic.
	err := bm.StartBotsOnDemand(2)
	if err != nil {
		t.Fatalf("StartBotsOnDemand: %v", err)
	}

	bm.Shutdown()
}

// fixedActionAgent always returns the given action — used to produce
// deterministic engine verdicts in history tests.
type fixedActionAgent struct {
	name string
	act  game.Action
}

func (a *fixedActionAgent) Decide(ctx context.Context, obs *game.Observation) (*game.Action, error) {
	return &a.act, nil
}
func (a *fixedActionAgent) Name() string     { return a.name }
func (a *fixedActionAgent) Strategy() string { return "fixed" }

// waitForBotEntry polls the bot history for an entry matching pred.
func waitForBotEntry(t *testing.T, bm *BotManager, pred func(BotLogEntry) bool) BotLogEntry {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, e := range bm.LogEntries() {
			if pred(e) {
				return e
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("expected bot history entry never appeared")
	return BotLogEntry{}
}

// TestBotHistory_ReflectsEngineVerdicts: the viewer history must record the
// FACTUAL engine outcome (twserver/AGENTS §9) — an accepted action as
// accepted, and a rejected action as rejected with the engine's reason,
// never a fabricated "accepted" at submission time.
func TestBotHistory_ReflectsEngineVerdicts(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   50,
		// Wide turn window so the stub's action is processed while its
		// observed turn is still current — the rejection reason is then
		// deterministically the engine's validation error, not "stale turn".
		TurnDelay: 1 * time.Second,
		Width:     10,
		Height:    10,
	})
	rm := NewRoundManager(engine, func() chan struct{} { c := make(chan struct{}); close(c); return c }())
	defer rm.Shutdown()
	rm.SetResultsDir(t.TempDir())

	// "attack" without a target is rejected by the engine ("target is
	// required"); "pass" is always accepted.
	agents := []PlayerAgent{
		&fixedActionAgent{name: "Bot-bad", act: game.Action{Type: "attack"}},
		&fixedActionAgent{name: "Bot-good", act: game.Action{Type: "pass"}},
	}
	bm := NewBotManager(engine, rm, agents)
	if err := bm.StartBotsOnDemand(2); err != nil {
		t.Fatalf("start bots: %v", err)
	}
	defer bm.Shutdown()

	rejected := waitForBotEntry(t, bm, func(e BotLogEntry) bool {
		return e.PlayerName == "Bot-bad" && e.ActionType == "attack"
	})
	if rejected.Accepted {
		t.Errorf("rejected attack logged as accepted: %+v", rejected)
	}
	if !strings.Contains(rejected.Reason, "target is required") {
		t.Errorf("expected engine reason in history entry, got %q", rejected.Reason)
	}

	accepted := waitForBotEntry(t, bm, func(e BotLogEntry) bool {
		return e.PlayerName == "Bot-good" && e.ActionType == "pass"
	})
	if !accepted.Accepted {
		t.Errorf("pass logged as rejected: %+v", accepted)
	}
}

// TestBotManager_StartBotsOnDemand_CountExceedsAgents: asking for more bots
// than there are pre-built agents must clamp, not panic (a).
func TestBotManager_StartBotsOnDemand_CountExceedsAgents(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 10,
		MaxTurns:   10,
		TurnDelay:  100 * time.Millisecond,
		Width:      10,
		Height:     10,
	})
	rm := NewRoundManager(engine, func() chan struct{} { c := make(chan struct{}); close(c); return c }())
	defer rm.Shutdown()
	rm.SetResultsDir(t.TempDir())

	agents := []PlayerAgent{
		mustCreateBot("Bot-1", StrategyRandom, 1),
		mustCreateBot("Bot-2", StrategyRandom, 2),
	}
	bm := NewBotManager(engine, rm, agents)
	defer bm.Shutdown()

	if err := bm.StartBotsOnDemand(5); err != nil {
		t.Fatalf("StartBotsOnDemand: %v", err)
	}
	if bm.Count() != 2 {
		t.Errorf("expected 2 bots (agents available), got %d", bm.Count())
	}
	if got := len(engine.Leaderboard()); got != 2 {
		t.Errorf("expected 2 engine players, got %d", got)
	}
}

// TestBotManager_StartBotsOnDemand_Rollback: when a bot cannot be registered
// for a reason other than a taken name (here: the engine rejects the name
// outright), the whole call must be undone — no engine orphan, no
// RoundManager bookkeeping, no live decision loop, no bookkeeping entry
// (b-g). A taken name alone no longer reaches this path: it only
// skips that agent, see TestBotManager_StartBotsOnDemand_NameCollisionSkips.
func TestBotManager_StartBotsOnDemand_Rollback(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 4,
		MaxTurns:   10,
		TurnDelay:  100 * time.Millisecond,
		Width:      10,
		Height:     10,
	})
	rm := NewRoundManager(engine, func() chan struct{} { c := make(chan struct{}); close(c); return c }())
	defer rm.Shutdown()
	rm.SetResultsDir(t.TempDir())

	human, err := engine.Join("Human")
	if err != nil {
		t.Fatalf("join human: %v", err)
	}

	agents := []PlayerAgent{
		mustCreateBot("Bot-1", StrategyRandom, 1),
		// Engine.Join rejects control characters in names, so this agent
		// fails registration after the first one already started.
		mustCreateBot("Bot\x01-2", StrategyRandom, 2),
	}
	bm := NewBotManager(engine, rm, agents)
	defer bm.Shutdown()

	if err := bm.StartBotsOnDemand(2); err == nil {
		t.Fatal("expected registration error for the invalid bot name")
	}

	// Engine: only the human remains, the successful first bot is removed.
	lb := engine.Leaderboard()
	if len(lb) != 1 {
		ids := make([]string, 0, len(lb))
		for _, p := range lb {
			ids = append(ids, p.ID+":"+p.Name)
		}
		t.Fatalf("expected exactly 1 engine player after rollback, got %d (%v)", len(lb), ids)
	}
	if lb[0].ID != human.ID {
		t.Errorf("expected the human %s to survive, got %s", human.ID, lb[0].ID)
	}

	// BotManager bookkeeping is empty.
	if bm.Count() != 0 {
		t.Errorf("expected 0 bots after rollback, got %d", bm.Count())
	}
	for id := range bm.BotIDs() {
		t.Errorf("stale bot id after rollback: %s", id)
	}
	bm.mu.Lock()
	names := len(bm.botNames)
	bm.mu.Unlock()
	if names != 0 {
		t.Errorf("stale bot names after rollback: %d", names)
	}

	// RoundManager bookkeeping is empty: the rolled-back bot's entry must be
	// deleted, not merely marked closed, so late actions are dropped.
	rm.mu.Lock()
	clients := len(rm.clients)
	rm.mu.Unlock()
	if clients != 0 {
		t.Errorf("expected no RoundManager client entries after rollback, got %d", clients)
	}

	// The removed bot's cells must not stay owned by a nonexistent player.
	obs, err := engine.Observation(human.ID)
	if err != nil {
		t.Fatalf("observation: %v", err)
	}
	known := map[string]bool{human.ID: true}
	for _, c := range obs.Cells {
		if c.Owner != "" && !known[c.Owner] {
			t.Errorf("cell (%d,%d) still owned by removed player %s", c.X, c.Y, c.Owner)
		}
	}
}

// TestBotManager_StartBotsOnDemand_NameCollisionSkips: a human who
// registered a name from the bot rotation before the match started must
// only displace that one agent — the remaining bots still start and the
// call reports no error. Before the fix the collision failed
// the whole call all-or-nothing and the match started with no bots at all.
func TestBotManager_StartBotsOnDemand_NameCollisionSkips(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 4,
		MaxTurns:   10,
		TurnDelay:  100 * time.Millisecond,
		Width:      10,
		Height:     10,
	})
	rm := NewRoundManager(engine, func() chan struct{} { c := make(chan struct{}); close(c); return c }())
	defer rm.Shutdown()
	rm.SetResultsDir(t.TempDir())

	if _, err := engine.Join("Bot-2"); err != nil { // legitimately occupies the second agent's name
		t.Fatalf("join human: %v", err)
	}

	agents := []PlayerAgent{
		mustCreateBot("Bot-1", StrategyRandom, 1),
		mustCreateBot("Bot-2", StrategyRandom, 2),
	}
	bm := NewBotManager(engine, rm, agents)
	defer bm.Shutdown()

	if err := bm.StartBotsOnDemand(2); err != nil {
		t.Fatalf("StartBotsOnDemand: %v", err)
	}

	// The free agent started; the colliding one was skipped, not rolled back.
	if bm.Count() != 1 {
		t.Fatalf("expected 1 bot after skipping the colliding agent, got %d", bm.Count())
	}

	// Engine holds exactly the human plus the started bot.
	lb := engine.Leaderboard()
	if len(lb) != 2 {
		t.Fatalf("expected 2 engine players, got %d", len(lb))
	}
	byName := map[string]bool{}
	for _, p := range lb {
		byName[p.Name] = true
	}
	if !byName["Bot-2"] || !byName["Bot-1"] {
		t.Errorf("expected the human (Bot-2) and the started bot (Bot-1), got %v", byName)
	}

	// The started bot is registered in the RoundManager; the skipped one
	// left no bookkeeping behind.
	rm.mu.Lock()
	clients := len(rm.clients)
	rm.mu.Unlock()
	if clients != 1 {
		t.Errorf("expected 1 RoundManager client entry (started bot), got %d", clients)
	}
	if len(bm.BotIDs()) != 1 {
		t.Errorf("expected 1 bot id, got %d", len(bm.BotIDs()))
	}
}

// gatedDecideAgent reports entry into Decide on entered, then stays inside
// until resume closes and only then returns an action. It lets a test place
// the bot's action send at a chosen moment.
type gatedDecideAgent struct {
	name    string
	entered chan struct{}
	resume  chan struct{}
}

func (a *gatedDecideAgent) Name() string     { return a.name }
func (a *gatedDecideAgent) Strategy() string { return "gated" }

func (a *gatedDecideAgent) Decide(ctx context.Context, obs *game.Observation) (*game.Action, error) {
	close(a.entered)
	<-a.resume
	return &game.Action{Type: "pass"}, nil
}

// gatedBadAgent blocks in Name() until start closes and then reports a name
// the engine rejects. It makes the rollback deterministic: the start loop
// reaches this agent only when the test says so, so the rollback is
// guaranteed to find the first bot's loop already parked. The engine rejects
// the name before allocating a base, so this agent is never registered and
// never runs Decide.
type gatedBadAgent struct {
	name  string
	start chan struct{}
}

func (a *gatedBadAgent) Name() string     { <-a.start; return a.name }
func (a *gatedBadAgent) Strategy() string { return "random" }

func (a *gatedBadAgent) Decide(ctx context.Context, obs *game.Observation) (*game.Action, error) {
	return &game.Action{Type: "pass"}, nil
}

// TestBotManager_StartBotsOnDemand_RollbackReleasesMutex: the rollback used
// to hold bm.mu across wg.Wait. That wait is short only while the bot loops
// exit promptly — a bot parked in RoundManager.SubmitAction is not stopped by
// the bot's own context (SubmitAction is bounded by the RoundManager
// context), so the wait keeps the lock. And bm.mu is not private to
// BotManager: the event loop reaches it through the action-outcome handler
// (NewBotManager -> SetActionOutcome -> recordOutcome), so a half-finished
// bot start could stall the match. The rollback now follows the order
// Shutdown already uses: cancel, unlock, wait, relock.
func TestBotManager_StartBotsOnDemand_RollbackReleasesMutex(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 4,
		MaxTurns:   50,
		TurnDelay:  100 * time.Millisecond,
		Width:      10,
		Height:     10,
	})
	// gameStarted stays open: the event loop is running (so SubmitAction is
	// not cancelled) but it has not reached the main loop, so nothing drains
	// the inbound queue.
	rm := NewRoundManager(engine, make(chan struct{}))
	defer rm.Shutdown()
	rm.SetResultsDir(t.TempDir())
	// Above the queue capacity: the bot must block on the full queue, not on
	// the per-player fairness cap.
	rm.maxPending = 1000

	gated := &gatedDecideAgent{name: "Bot-1", entered: make(chan struct{}), resume: make(chan struct{})}
	bad := &gatedBadAgent{name: "Bot\x01-2", start: make(chan struct{})}
	agents := []PlayerAgent{gated, bad}
	bm := NewBotManager(engine, rm, agents)
	defer bm.Shutdown()
	// Registered after Shutdown so it runs first: a bot parked in
	// SubmitAction must be released before anything waits for the loops.
	defer func() {
		for len(rm.actionCh) > 0 {
			<-rm.actionCh
		}
	}()
	bm.SetDecisionTimeout(10 * time.Second)

	started := make(chan error, 1)
	go func() { started <- bm.StartBotsOnDemand(2) }()

	select {
	case <-gated.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the gated agent never reached Decide")
	}

	// Fill the inbound queue with another participant's actions so the
	// gated bot's send is the one that blocks.
	filler, err := engine.Join("Filler")
	if err != nil {
		t.Fatalf("join filler: %v", err)
	}
	rm.ConnectBot(filler.ID)
	for i := 0; i < cap(rm.actionCh); i++ {
		rm.SubmitAction(filler.ID, game.ActionMessage{Type: "ACTION", Turn: 0, Actions: []game.Action{{Type: "pass"}}})
	}

	// Let the bot produce its action: the send parks on the full queue.
	close(gated.resume)
	// Wait until the bot is really inside SubmitAction. pending is stamped
	// there before the blocking send, the queue is at capacity, and the
	// pre-start event loop never drains it — so a stamped pending means the
	// send is parked.
	botID := ""
	for _, p := range engine.Leaderboard() {
		if p.Name == "Bot-1" {
			botID = p.ID
		}
	}
	if botID == "" {
		t.Fatal("the gated bot did not register")
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		rm.mu.Lock()
		cs := rm.clients[botID]
		parked := cs != nil && cs.pending > 0
		rm.mu.Unlock()
		if parked && len(rm.actionCh) == cap(rm.actionCh) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the bot action never parked on the full inbound queue")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Now fail the second registration: the call rolls back and waits for
	// the parked bot loop.
	close(bad.start)
	select {
	case err := <-started:
		t.Fatalf("StartBotsOnDemand returned before the rollback could be observed: %v", err)
	case <-time.After(300 * time.Millisecond):
	}

	outcome := make(chan struct{})
	go func() {
		bm.recordOutcome(filler.ID, 0, "pass", true, "")
		close(outcome)
	}()
	blocked := false
	select {
	case <-outcome:
	case <-time.After(3 * time.Second):
		blocked = true
	}

	// Drain the queue so the parked send lands and the bot loop can exit —
	// also when the probe failed, otherwise the rollback's wait keeps the
	// package until the test timeout.
	for len(rm.actionCh) > 0 {
		<-rm.actionCh
	}
	select {
	case err := <-started:
		if err == nil {
			t.Fatal("expected the registration error for the invalid bot name")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("StartBotsOnDemand did not return after the bot loop was released")
	}

	if blocked {
		t.Fatal("rollback held bm.mu while waiting for bot goroutines — the outcome handler is blocked")
	}

	bm.Shutdown()
	if bm.Count() != 0 {
		t.Errorf("expected 0 bots after the rollback, got %d", bm.Count())
	}
}
