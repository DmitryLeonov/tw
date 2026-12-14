package server

import (
	"sync"
	"testing"
	"time"

	"twserver/internal/game"
)

// A match that ends naturally leaves its RoundManager loop exited while the
// match itself stays in place — tokens, players and the engine state survive
// until the operator stops it. The WS handler refuses a handshake once the
// engine reports game over, but that check runs before the upgrade; a
// handshake that crosses the finish line in between used to register a
// connection into a dead match. Its actions went into the inbound queue with
// nobody reading it, the per-player pending counter never dropped, and every
// later action was rejected as "too many pending actions" for a game that is
// simply over. Registration is now gated on the loop being alive.
func TestRoundManager_RegistrationRefusedAfterLoopExit(t *testing.T) {
	rm, engine := newTestRoundManager(t)
	defer rm.Shutdown()

	p, err := engine.Join("Alice")
	if err != nil {
		t.Fatal(err)
	}

	// The game-over shape: the event loop is down, the match is not torn down.
	rm.Stop()

	if _, gen, ok := rm.register(p.ID, false); ok {
		t.Errorf("register accepted a connection into a dead loop (generation %d)", gen)
	}
	if ch, gen := rm.Connect(p.ID); ch != nil {
		t.Errorf("Connect returned a queue for a dead loop (generation %d)", gen)
	}
	rm.mu.Lock()
	n := len(rm.clients)
	rm.mu.Unlock()
	if n != 0 {
		t.Errorf("dead-loop registration left %d client entries behind", n)
	}

	// StopGame restarts the loop, and registration works again.
	rm.Restart()
	ch, _, ok := rm.register(p.ID, false)
	if !ok || ch == nil {
		t.Error("register refused a connection after the loop was restarted")
	}
}

// TestRoundManager_LoopExitFencesBeforeCleanup: the exit path itself must
// fence registrations before cleanupAll wipes the client map. On natural
// game over a WS handshake that passed the engine's game-over gate before
// the last turn resolved reaches register exactly in the window between the
// loop abandoning the map and the liveness flag being cleared — with the
// old order (cleanupAll in the body, flag cleared by the deferred
// function) the flag was still true there, and the handshake landed as an
// orphan in the already-wiped map. The hook freezes exitLoop inside that
// window: register and Connect must refuse, and after the window closes the
// teardown must be complete.
func TestRoundManager_LoopExitFencesBeforeCleanup(t *testing.T) {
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
	p2, err := engine.Join("Bob")
	if err != nil {
		t.Fatal(err)
	}
	ch1, _ := rm.Connect(p1.ID)

	blocked := make(chan struct{})
	release := make(chan struct{})
	var letPass sync.Once
	pass := func() { letPass.Do(func() { close(release) }) }
	// Whatever the assertions below decide, the hook must not stay blocked:
	// Shutdown waits for the event loop, and the loop is parked in the hook.
	defer pass()
	rm.mu.Lock()
	rm.loopExitHook = func() {
		close(blocked)
		<-release
	}
	rm.mu.Unlock()
	defer func() {
		rm.mu.Lock()
		rm.loopExitHook = nil
		rm.mu.Unlock()
	}()

	// Nobody submits: the single turn expires, the loop resolves it,
	// broadcasts game over and enters exitLoop.
	select {
	case <-blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop never reached the exit window")
	}

	// The window that used to be broken: the flag is already false, so a
	// late handshake must be refused even though the client map still
	// holds live entries.
	if _, _, ok := rm.register(p2.ID, false); ok {
		t.Error("register accepted a connection inside the loop-exit window")
	}
	if ch, _ := rm.Connect(p2.ID); ch != nil {
		t.Error("Connect returned a queue inside the loop-exit window")
	}

	pass()

	// After the window closes the teardown is complete: p1's queue is
	// closed (its writer can drain and exit) and the map is wiped.
	closed := make(chan struct{})
	go func() {
		for range ch1 {
		}
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Error("client queue still open after the loop exited")
	}
	rm.mu.Lock()
	n := len(rm.clients)
	rm.mu.Unlock()
	if n != 0 {
		t.Errorf("loop exit left %d client entries behind", n)
	}
}

// The same gate seen from the bot side: ConnectBot must not create a client
// state the loop will never serve.
func TestRoundManager_ConnectBotAfterLoopExit(t *testing.T) {
	rm, engine := newTestRoundManager(t)
	defer rm.Shutdown()

	p, err := engine.Join("Bot-1")
	if err != nil {
		t.Fatal(err)
	}
	rm.Stop()

	rm.ConnectBot(p.ID)
	rm.mu.Lock()
	n := len(rm.clients)
	rm.mu.Unlock()
	if n != 0 {
		t.Errorf("ConnectBot registered %d clients against a dead loop", n)
	}
}
