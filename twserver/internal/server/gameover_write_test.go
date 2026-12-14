package server

import (
	"sync"
	"testing"
	"time"

	"twserver/internal/game"
)

// TestBroadcastGameOver_EventPrecedesResultsFileIO: the event loop must put
// GAME_OVER into the clients' queues before it enters the results
// filesystem. The loop is the only sender and StopGame waits for it while
// holding s.mu, so a slow or hung results directory used to delay the
// end-of-match event for every client and freeze every handler that needs
// s.mu behind StopGame. The hook blocks the first file call of the results
// save; GAME_OVER must already be readable in the client's queue while that
// block is held.
func TestBroadcastGameOver_EventPrecedesResultsFileIO(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   1,
		TurnDelay:  250 * time.Millisecond,
		Width:      10,
		Height:     10,
	})
	rm := NewRoundManager(engine, func() chan struct{} { c := make(chan struct{}); close(c); return c }())
	rm.SetResultsDir(t.TempDir())
	defer rm.Shutdown()

	p1, err := engine.Join("Alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Join("Bob"); err != nil {
		t.Fatal(err)
	}
	ch1, _ := rm.Connect(p1.ID)

	entered := make(chan struct{})
	release := make(chan struct{})
	var letPass sync.Once
	pass := func() { letPass.Do(func() { close(release) }) }
	// Whatever the assertions below decide, the hook must not stay blocked:
	// Shutdown waits for the event loop, and the loop is parked in the hook.
	defer pass()
	rm.mu.Lock()
	rm.resultsWriteHook = func() {
		close(entered)
		<-release
	}
	rm.mu.Unlock()
	defer func() {
		rm.mu.Lock()
		rm.resultsWriteHook = nil
		rm.mu.Unlock()
	}()

	// The single turn expires with nobody acting: the loop resolves it and
	// reaches the results save, where the hook holds it.
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the results write was never reached")
	}

	// The end-of-match event must not wait for the filesystem: drain the
	// queue (CONNECTED/OBSERVATION/TURN_RESOLVED come first) until
	// GAME_OVER arrives, while the write is still blocked.
	deadline := time.After(5 * time.Second)
	for {
		var ev game.Event
		select {
		case ev = <-ch1:
		case <-deadline:
			t.Fatal("GAME_OVER did not arrive while the results write was blocked")
		}
		if ev.Type == "GAME_OVER" {
			break
		}
	}

	pass()

	// The match is still recorded exactly once.
	if rec, _ := rm.recordResults(); rec {
		t.Error("recordResults recorded the match a second time after the blocked save")
	}
}
