package server

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"twserver/internal/game"
)

// TestStopGame_WSRegistrationAfterStopDoesNotLeak: the WS
// handler authenticated the player and registered the connection without
// holding the lifecycle lock, so StopGame could tear the match down
// (ClearTokens + cleanupAll) in between — the handler then re-inserted a
// live entry into the freshly wiped client map, and the next match's
// broadcasts flowed into a connection belonging to the stopped match.
//
// A completed handshake means the handler has already authenticated, so
// StopGame called while handshakes are in flight lands in the Authenticate →
// Connect window. The invariant: once StopGame returns, no client that
// registered before it may remain in the RoundManager.
func TestStopGame_WSRegistrationAfterStopDoesNotLeak(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 64,
		MaxTurns:   10,
		TurnDelay:  500 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
	srv := New(engine)
	srv.rounds.SetResultsDir(t.TempDir())
	ts := httptest.NewServer(testMux(srv))
	defer func() {
		srv.Shutdown()
		ts.Close()
	}()

	const attempts = 30
	const perAttempt = 32
	leaked := 0
	for i := 0; i < attempts; i++ {
		var wg sync.WaitGroup
		var mu sync.Mutex
		var conns []*websocket.Conn
		for j := 0; j < perAttempt; j++ {
			id, token := joinPlayer(t, ts, fmt.Sprintf("Racer%d", j))
			if id == "" {
				t.Fatal("join returned no player id")
			}
			wg.Add(1)
			go func(token string) {
				defer wg.Done()
				conn, err := dialWSRaw(ts, token)
				if err != nil {
					return // rejected: the stop won the race, which is fine
				}
				mu.Lock()
				conns = append(conns, conn)
				mu.Unlock()
			}(token)
		}
		srv.StopGame()
		wg.Wait()

		srv.rounds.mu.Lock()
		remaining := len(srv.rounds.clients)
		srv.rounds.mu.Unlock()
		if remaining != 0 {
			leaked++
		}

		mu.Lock()
		for _, conn := range conns {
			_ = conn.Close()
		}
		conns = nil
		mu.Unlock()
	}
	if leaked != 0 {
		t.Errorf("%d of %d StopGame calls left a WS client registered after the teardown", leaked, attempts)
	}
}

// TestWSHandler_ReconnectKeepsPlayerConnected: the deferred
// cleanup of a WS handler marked the player disconnected unconditionally,
// even when its generation had already been superseded by a reconnect. The
// stale handler then left connected:false in the viewer, Observation.players
// and the leaderboard for the rest of the match. The generation fence that
// Disconnect already applied must also fence SetConnected(false).
func TestWSHandler_ReconnectKeepsPlayerConnected(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2, MaxTurns: 200, TurnDelay: 100 * time.Millisecond, Width: 10, Height: 10,
	})
	srv := New(engine)
	srv.rounds.SetResultsDir(t.TempDir())
	ts := httptest.NewServer(testMux(srv))
	defer func() {
		srv.Shutdown()
		ts.Close()
	}()

	// Registration closes once the match starts, so join first.
	id, token := joinPlayer(t, ts, "Reconnector")
	if _, err := srv.StartGame(); err != nil {
		t.Fatalf("start: %v", err)
	}

	conn1, err := dialWSRaw(ts, token)
	if err != nil {
		t.Fatalf("first dial: %v", err)
	}

	// Reconnect with the same token: register() closes the old outbound,
	// the old handler's writer sends the close frame and the stale handler
	// returns — its deferred cleanup now runs while the new connection
	// (a newer generation) is already live.
	conn2, err := dialWSRaw(ts, token)
	if err != nil {
		t.Fatalf("reconnect dial: %v", err)
	}
	defer conn2.Close()

	conn1.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		if _, _, err := conn1.ReadMessage(); err != nil {
			break
		}
	}
	_ = conn1.Close()

	// The stale handler's defer runs right after its reader exits. Poll
	// the leaderboard: connected must never flip to false while the
	// reconnected socket is live.
	deadline := time.Now().Add(2 * time.Second)
	for {
		connected := false
		for _, p := range srv.engine.Leaderboard() {
			if p.ID == id {
				connected = p.Connected
			}
		}
		if !connected {
			t.Fatal("stale WS handler marked the reconnected player disconnected (audit #150)")
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestGameOver_WSHandlerClearsConnectedFlag: when the match
// ends naturally, run() calls cleanupAll — it closes the outbound queues
// and wipes rm.clients BEFORE the WS handlers notice the close frame.
// The deferred Disconnect then used to report those handlers as stale,
// SetConnected(false) was skipped, and the viewer/leaderboard/Observation
// kept every external player "connected" until the server process exited
// (live run.sh probe: Go and C# clients exited gracefully, ss showed no
// sockets, yet both stayed connected:true). The handler that owned the
// connection must clear the flag even when the server tore the
// connection down.
func TestGameOver_WSHandlerClearsConnectedFlag(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 1, MaxTurns: 1, TurnDelay: 50 * time.Millisecond, Width: 10, Height: 10,
	})
	srv := New(engine)
	srv.rounds.SetResultsDir(t.TempDir())
	ts := httptest.NewServer(testMux(srv))
	defer func() {
		srv.Shutdown()
		ts.Close()
	}()

	id, token := joinPlayer(t, ts, "Finisher")
	conn, err := dialWSRaw(ts, token)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	if _, err := srv.StartGame(); err != nil {
		t.Fatalf("start: %v", err)
	}

	// Read until the writer goroutine drains the queue, sends the close
	// frame and closes the socket — the moment the handler's
	// deferred cleanup runs.
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			break
		}
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		connected := true
		for _, p := range srv.engine.Leaderboard() {
			if p.ID == id {
				connected = p.Connected
			}
		}
		if !connected {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("player stayed connected after the game ended (audit #165)")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// dialWSRaw is dialWS without the t.Fatalf: a rejected upgrade (401) is a
// legitimate outcome of the race and must not fail the test from a
// non-test goroutine.
func dialWSRaw(ts *httptest.Server, token string) (*websocket.Conn, error) {
	url := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws?token=" + token
	conn, _, err := websocket.DefaultDialer.Dial(url, nil)
	return conn, err
}

// TestWSHandler_RefusedRegistrationLeavesPlayerDisconnected: the handshake
// marked the player connected before trying to register the connection, and
// when the registration failed (the event loop is gone — the state a natural
// game over leaves behind while the tokens are still alive) the handler
// returned without reaching its deferred cleanup. The flag stayed true for
// the rest of the process: the viewer, /api/v1/status and the leaderboard
// showed a participant who was never registered.
//
// The event loop is taken down directly here because the natural race
// (game over between the IsGameOver check and Connect) cannot be timed from
// a test; the state is the same — loop stopped, tokens alive, upgrade and
// Authenticate succeed, only the registration fails.
func TestWSHandler_RefusedRegistrationLeavesPlayerDisconnected(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2, MaxTurns: 200, TurnDelay: 100 * time.Millisecond, Width: 10, Height: 10,
	})
	srv := New(engine)
	srv.rounds.SetResultsDir(t.TempDir())
	ts := httptest.NewServer(testMux(srv))
	defer func() {
		srv.Shutdown()
		ts.Close()
	}()

	id, token := joinPlayer(t, ts, "Refused")

	srv.rounds.Stop()

	conn, err := dialWSRaw(ts, token)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	// The socket is upgraded and then dropped by the handler; drain it so
	// the handler's exit is observed before the flag is checked.
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			break
		}
	}
	_ = conn.Close()

	deadline := time.Now().Add(1 * time.Second)
	for {
		for _, p := range srv.engine.Leaderboard() {
			if p.ID == id && p.Connected {
				t.Fatal("a refused WS registration left the player marked connected")
			}
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
}
