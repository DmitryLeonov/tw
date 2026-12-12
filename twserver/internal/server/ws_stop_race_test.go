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

// TestStopGame_WSRegistrationAfterStopDoesNotLeak (audit #110): the WS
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

// dialWSRaw is dialWS without the t.Fatalf: a rejected upgrade (401) is a
// legitimate outcome of the race and must not fail the test from a
// non-test goroutine.
func dialWSRaw(ts *httptest.Server, token string) (*websocket.Conn, error) {
	url := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws?token=" + token
	conn, _, err := websocket.DefaultDialer.Dial(url, nil)
	return conn, err
}
