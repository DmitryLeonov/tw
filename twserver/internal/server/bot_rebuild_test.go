package server

import (
	"testing"
	"time"

	"twserver/internal/game"
)

// TestBotManager_AgentFactoryRebuildsEachStart pins the per-match agent
// rebuild: with a factory installed, every StartBotsOnDemand call works on
// freshly built agents — identical names/rotation, distinct objects, so
// each agent's RNG stream starts from the configured seed again. The
// pre-built pool survived from the era when the bot roster was an explicit
// config list (bots.players); with fill-to-MaxPlayers semantics agents are
// chosen per match, so they must also be created per match.
func TestBotManager_AgentFactoryRebuildsEachStart(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   200,
		TurnDelay:  50 * time.Millisecond,
		Width:      10,
		Height:     10,
	})
	gameStarted := make(chan struct{})
	close(gameStarted)
	rm := NewRoundManager(engine, gameStarted)
	rm.SetResultsDir(t.TempDir())
	defer rm.Shutdown()

	cfg := &GameConfig{BotsEnabled: true, MaxPlayers: 2}
	calls := 0
	bm := NewBotManager(engine, rm, nil)
	bm.SetAgentFactory(func() ([]PlayerAgent, error) {
		calls++
		return BuildBotList(cfg)
	})

	roster := func() []PlayerAgent {
		bm.mu.Lock()
		defer bm.mu.Unlock()
		return append([]PlayerAgent(nil), bm.agents...)
	}

	if err := bm.StartBotsOnDemand(2); err != nil {
		t.Fatalf("first start: %v", err)
	}
	first := roster()
	if bm.Count() != 2 {
		t.Fatalf("active bots after first start = %d, want 2", bm.Count())
	}

	// Mimic the server's StopGame: bots down, engine players removed.
	bm.Shutdown()
	bm.ResetContext()
	engine.ClearPlayers()

	if err := bm.StartBotsOnDemand(2); err != nil {
		t.Fatalf("second start: %v", err)
	}
	second := roster()
	if bm.Count() != 2 {
		t.Fatalf("active bots after second start = %d, want 2", bm.Count())
	}
	bm.Shutdown()

	if calls != 2 {
		t.Errorf("agent factory calls = %d, want 2 (one per match start)", calls)
	}
	if len(first) != 2 || len(second) != 2 {
		t.Fatalf("roster sizes: first=%d second=%d, want 2 each", len(first), len(second))
	}
	for i := range first {
		if first[i].Name() != second[i].Name() {
			t.Errorf("agent %d: name changed across matches: %q -> %q", i, first[i].Name(), second[i].Name())
		}
		if first[i] == second[i] {
			t.Errorf("agent %d (%s): same object reused across matches — RNG state would carry over",
				i, first[i].Name())
		}
	}
}

// TestStartGame_RebuildsBotAgentsEachMatch pins the production wiring:
// NewWithConfig installs the factory, so two matches in one server process
// run on distinct agent objects — fresh strategy state per match.
func TestStartGame_RebuildsBotAgentsEachMatch(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   5,
		TurnDelay:  20 * time.Millisecond,
		Width:      10,
		Height:     10,
	})
	cfg := DefaultConfig()
	cfg.BotsEnabled = true
	cfg.MaxPlayers = 2
	cfg.MaxTurns = 5
	cfg.TurnDelay = "20ms"
	cfg.Width = 10
	cfg.Height = 10
	srv := NewWithConfig(engine, cfg)
	srv.rounds.SetResultsDir(t.TempDir())
	t.Cleanup(srv.Shutdown)

	snapshot := func() []PlayerAgent {
		bm := srv.botManager
		bm.mu.Lock()
		defer bm.mu.Unlock()
		return append([]PlayerAgent(nil), bm.agents...)
	}

	if started, err := srv.StartGame(); !started || err != nil {
		t.Fatalf("first start: started=%v err=%v", started, err)
	}
	first := snapshot()
	if len(first) != 2 {
		t.Fatalf("agents after first start = %d, want 2", len(first))
	}

	srv.StopGame()

	if started, err := srv.StartGame(); !started || err != nil {
		t.Fatalf("second start: started=%v err=%v", started, err)
	}
	second := snapshot()

	for i := range first {
		if first[i].Name() != second[i].Name() {
			t.Errorf("agent %d: name changed across matches: %q -> %q", i, first[i].Name(), second[i].Name())
		}
		if first[i] == second[i] {
			t.Errorf("agent %d (%s): reused across matches — NewWithConfig must install the agent factory",
				i, first[i].Name())
		}
	}
}
