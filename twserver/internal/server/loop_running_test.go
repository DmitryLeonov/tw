package server

import (
	"testing"
	"time"

	"twserver/internal/game"
)

// TestRun_ClearsLivenessFlagBeforeSignallingExit: the loopRunning clear
// must run BEFORE wg.Done releases wg.Wait. Stop()/Shutdown() return from
// wg.Wait, and Server.StopGame calls Restart() right after — Restart
// re-opens registration for the next match by setting loopRunning = true.
// If the exiting loop still had its flag clear pending at wg.Done, that
// write could land after Restart's and close registration for the whole
// next match: register refuses every WS handshake, ConnectBot returns no
// clientState and SubmitAction drops all bot actions. The window between
// wg.Done and the deferred clear is a few instructions wide (every normal
// exit path already clears the flag in exitLoop, the defer only covers
// panics), so no timing stress catches it — the pin is the defer order
// itself, recorded through the recordExitDefers instrumentation.
func TestRun_ClearsLivenessFlagBeforeSignallingExit(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 1,
		MaxTurns:   10,
		TurnDelay:  50 * time.Millisecond,
		Width:      10,
		Height:     10,
	})
	gameStarted := make(chan struct{})
	rm := NewRoundManager(engine, gameStarted)
	rm.SetResultsDir(t.TempDir())
	t.Cleanup(rm.Shutdown)
	// Set before gameStarted is closed: the loop reaches the exit defers
	// only after receiving from gameStarted, so the write happens-before
	// every loop read of the flag.
	rm.mu.Lock()
	rm.recordExitDefers = true
	rm.mu.Unlock()

	close(gameStarted)
	<-rm.Ready()

	rm.Stop()

	rm.mu.Lock()
	events := append([]string(nil), rm.exitDefers...)
	cleared := !rm.loopRunning
	rm.mu.Unlock()

	if len(events) < 2 || events[len(events)-2] != "flag" || events[len(events)-1] != "done" {
		t.Fatalf("exit defers ran as %v: the loopRunning clear must complete before wg.Done, otherwise Stop() can return while the exiting loop still has to clear the flag and Restart() can have its loopRunning=true for the next match clobbered", events)
	}
	if !cleared {
		t.Fatal("loopRunning still set after Stop returned")
	}

	// The consequence the order protects: after Stop+Restart the next
	// match accepts registrations.
	rm.Restart()
	if ch, _, ok := rm.register("p01", false); !ok || ch == nil {
		t.Fatal("registration refused after Stop+Restart")
	}
}
