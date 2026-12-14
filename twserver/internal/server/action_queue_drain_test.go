package server

// cleanupAll must drain actionCh along with the per-participant counters:
// the inbound queue is bounded and sized for exactly one match's counted
// sends (actionQueueCapacity = defaultMaxPendingActions × max_players), so
// actions left over from a stopped match would occupy the capacity the
// next match reserves and park its senders inside SubmitAction's send
// until the new loop happened to drain them.

import (
	"fmt"
	"testing"
	"time"

	"twserver/internal/game"
)

func TestCleanupAll_DrainsActionQueue(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 30,
		MaxTurns:   10,
		TurnDelay:  100 * time.Millisecond,
		Width:      40,
		Height:     40,
	})
	// gameStarted stays open: run() waits and never drains, so the whole
	// backlog survives — the same state a pause-then-stop leaves behind.
	rm := NewRoundManager(engine, make(chan struct{}))
	rm.SetResultsDir(t.TempDir())

	flood := func(n int) error {
		for i := 0; i < n; i++ {
			p, err := engine.Join(fmt.Sprintf("F%02d", i))
			if err != nil {
				return fmt.Errorf("join: %w", err)
			}
			rm.Connect(p.ID)
			for j := 0; j < defaultMaxPendingActions; j++ {
				rm.SubmitAction(p.ID, game.ActionMessage{Type: "ACTION", Turn: 0, Actions: []game.Action{{Type: "pass"}}})
			}
		}
		return nil
	}

	if err := flood(30); err != nil { // 30×8 = 240 counted actions in the 256-slot queue
		t.Fatalf("first flood: %v", err)
	}
	if n := len(rm.actionCh); n == 0 {
		t.Fatalf("the flood left the queue empty — nothing to drain")
	}

	rm.Stop() // the loop exits through exitLoop → cleanupAll
	if n := len(rm.actionCh); n != 0 {
		t.Fatalf("cleanupAll must drain actionCh, %d actions survived teardown", n)
	}

	// The real StopGame path resets the engine between matches.
	engine.ClearPlayers()
	rm.SetGameStarted(make(chan struct{}))
	rm.Restart()

	// Next match: fresh participants, fresh per-player counters and a
	// free queue, so the same flood that filled the first match must
	// complete without parking on the channel.
	done := make(chan error, 1)
	go func() { done <- flood(30) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("second flood: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("second flood parked inside SubmitAction: %d/%d queue slots still taken over from the previous match",
			len(rm.actionCh), cap(rm.actionCh))
	}
	rm.Shutdown()
}
