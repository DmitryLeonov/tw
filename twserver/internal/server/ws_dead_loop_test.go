package server

import "testing"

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
