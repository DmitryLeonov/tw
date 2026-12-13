package server

import (
	"context"
	"testing"
	"time"

	"twserver/internal/game"
)

// The bot loop records an "error" history entry when its Observation call
// fails — the player has left the engine, which happens in the StopGame
// teardown window (ClearPlayers runs before the bot goroutines are joined).
// The entry used to be stamped with turn 0. Turn 0 is a real game turn and
// the viewer history renders the entry as "Turn N", so the record blamed a
// phantom first turn for a failure at the end of the match. The entry now
// carries the engine's actual turn.
func TestBotPlayer_ErrorEntryUsesEngineTurn(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   20,
		TurnDelay:  20 * time.Millisecond,
		Width:      10,
		Height:     10,
	})
	rm := NewRoundManager(engine, func() chan struct{} { c := make(chan struct{}); close(c); return c }())
	rm.SetResultsDir(t.TempDir())
	defer rm.Shutdown()

	p, err := engine.Join("Bot-1")
	if err != nil {
		t.Fatal(err)
	}

	// Move the match off turn 0 so the recorded turn is unambiguous.
	deadline := time.Now().Add(3 * time.Second)
	for engine.Status().Turn < 2 && time.Now().Before(deadline) {
		engine.ResolveExpiredTurn()
		time.Sleep(10 * time.Millisecond)
	}
	if engine.Status().Turn == 0 {
		t.Fatal("could not advance the engine turn")
	}
	wantTurn := engine.Status().Turn

	// The teardown shape: the player is gone while the bot loop is alive.
	if !engine.RemovePlayer(p.ID) {
		t.Fatal("RemovePlayer reported no such player")
	}

	logger := &botLogger{}
	agent, err := CreateBot("Bot-1", StrategySimple, 7)
	if err != nil {
		t.Fatal(err)
	}
	bp := newBotPlayer(agent, p.ID, rm, engine, 0, logger)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go bp.Run(ctx)

	var entry BotLogEntry
	found := false
	poll := time.Now().Add(3 * time.Second)
	for !found && time.Now().Before(poll) {
		if entries := logger.Entries(); len(entries) > 0 {
			entry = entries[len(entries)-1]
			found = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !found {
		t.Fatal("the bot loop recorded no error entry for a player removed from the engine")
	}
	if entry.ActionType != "error" {
		t.Errorf("history entry type = %q, want error", entry.ActionType)
	}
	if entry.Turn != wantTurn {
		t.Errorf("error entry stamped with turn %d, want the engine turn %d", entry.Turn, wantTurn)
	}
	if entry.Reason == "" {
		t.Error("error entry carries no reason")
	}
}
