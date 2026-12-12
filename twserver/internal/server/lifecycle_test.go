package server

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
	"time"

	"twserver/internal/game"
)

// newLifecycleTestServer builds a minimal Server (no config, no bots) with a
// fast turn clock for lifecycle concurrency tests.
func newLifecycleTestServer(t *testing.T) *Server {
	t.Helper()
	engine := game.NewEngine(game.Config{
		MaxPlayers: 3,
		MaxTurns:   200,
		TurnDelay:  50 * time.Millisecond,
		Width:      10,
		Height:     10,
	})
	srv := New(engine)
	// The concurrency tests below run matches to completion; keep their
	// results files out of the package directory (audit #81).
	srv.rounds.SetResultsDir(t.TempDir())
	t.Cleanup(srv.Shutdown)
	return srv
}

// TestStartGame_ConcurrentSingleStarter: racing StartGame calls must close
// gameStarted exactly once (double close panics) and exactly one caller may
// observe the not-yet-started state.
func TestStartGame_ConcurrentSingleStarter(t *testing.T) {
	srv := newLifecycleTestServer(t)

	var wg sync.WaitGroup
	var mu sync.Mutex
	started := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if fresh, _ := srv.StartGame(); fresh {
				mu.Lock()
				started++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if started != 1 {
		t.Errorf("expected exactly 1 of 8 concurrent StartGame calls to report the start, got %d", started)
	}
}

// TestServer_ConcurrentStartStopStorm: concurrent StartGame/StopGame from
// multiple goroutines (HTTP + console + game-over handler entry points) must
// not panic and must leave exactly one live event loop: a clean stop followed
// by a start still advances turns.
func TestServer_ConcurrentStartStopStorm(t *testing.T) {
	srv := newLifecycleTestServer(t)

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			srv.StartGame()
		}()
		go func() {
			defer wg.Done()
			srv.StopGame()
		}()
	}
	wg.Wait()

	// Deterministic tail: after the storm the server must still behave —
	// stop cleanly, start again, register a player and see turns advance.
	srv.StopGame()
	if started, err := srv.StartGame(); !started || err != nil {
		t.Fatalf("expected StartGame to succeed after StopGame, got started=%v err=%v", started, err)
	}

	player, err := srv.engine.Join("P1")
	if err != nil {
		t.Fatalf("join after storm: %v", err)
	}
	srv.rounds.Connect(nil, player.ID)

	turn0 := srv.engine.Turn()
	deadline := time.Now().Add(3 * time.Second)
	for srv.engine.Turn() == turn0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if srv.engine.Turn() == turn0 {
		t.Fatal("event loop did not advance turns after concurrent start/stop storm")
	}
}

// TestServer_StopGameConcurrentWithGameOverHandler mirrors the production
// race between the game-over handler goroutine and a console/API stop: both
// call StopGame concurrently. Neither may panic and the loop must restart.
func TestServer_StopGameConcurrentWithGameOverHandler(t *testing.T) {
	srv := newLifecycleTestServer(t)
	srv.StartGame()

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			srv.StopGame()
		}()
	}
	wg.Wait()

	// The last StopGame must have left a running loop: Ready closes after
	// the restart once the game is started again.
	srv.StartGame()
	select {
	case <-srv.rounds.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("round manager did not become ready after concurrent StopGame calls")
	}
}

// TestBotManager_ConcurrentShutdownResetContext: bot lifecycle calls racing
// with each other must be free of data races on ctx/cancel (the bot
// goroutines must not read bm.ctx unlocked).
func TestBotManager_ConcurrentShutdownResetContext(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 3,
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

	agents, err := BuildBotList(&GameConfig{BotsEnabled: true, MaxPlayers: 3})
	if err != nil {
		t.Fatalf("build bot list: %v", err)
	}
	bm := NewBotManager(engine, rm, agents)
	if err := bm.StartBotsOnDemand(2); err != nil {
		t.Fatalf("start bots: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			bm.Count()
			bm.BotIDs()
		}()
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		bm.Shutdown()
	}()
	go func() {
		defer wg.Done()
		bm.ResetContext()
	}()
	wg.Wait()
}

// TestStartGame_FinishedMatchRefused: a match that ended naturally (max
// turns) stays game over until it is stopped. StartGame must not reopen it:
// previously it called ResetStopped, so Join accepted new clients into a
// dead match where every action was rejected with "game is over" (audit #32).
func TestStartGame_FinishedMatchRefused(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   1,
		TurnDelay:  50 * time.Millisecond,
		Width:      10,
		Height:     10,
	})
	srv := New(engine)
	srv.rounds.SetResultsDir(t.TempDir())
	defer srv.Shutdown()

	if _, err := engine.Join("P1"); err != nil {
		t.Fatalf("join: %v", err)
	}
	if started, err := srv.StartGame(); !started || err != nil {
		t.Fatalf("expected fresh start, got started=%v err=%v", started, err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for !engine.IsGameOver() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !engine.IsGameOver() {
		t.Fatal("game did not reach game over")
	}

	// Re-start must be refused and must not reopen the finished match.
	if started, err := srv.StartGame(); started || err == nil {
		t.Fatalf("expected StartGame to refuse a finished match, got started=%v err=%v", started, err)
	}
	if !engine.IsGameOver() {
		t.Fatal("refused StartGame must leave the match game over")
	}
	if _, err := engine.Join("P2"); err == nil {
		t.Error("Join into a finished match must stay rejected")
	}

	// The HTTP surface reports the refusal as 409.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/start", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	rec := httptest.NewRecorder()
	srv.Start(rec, req)
	if rec.Code != http.StatusConflict {
		t.Errorf("expected 409 from /api/v1/start on a finished match, got %d: %s", rec.Code, rec.Body.String())
	}

	// Stop first, then a new match starts normally.
	srv.StopGame()
	if started, err := srv.StartGame(); !started || err != nil {
		t.Fatalf("expected StartGame to succeed after StopGame, got started=%v err=%v", started, err)
	}
	if engine.IsGameOver() {
		t.Error("match restarted after StopGame must not be game over")
	}
	if _, err := engine.Join("P2"); err != nil {
		t.Errorf("Join after restart must be accepted: %v", err)
	}
}

// TestPause_DoesNotLeakIntoNextMatch (audit #82): pause is match-scoped.
// StopGame tears the match down, so the paused flag must not survive into
// the next one — pause → stop → start has to produce a running match, not
// one frozen until an explicit resume.
func TestPause_DoesNotLeakIntoNextMatch(t *testing.T) {
	srv := newLifecycleTestServer(t)
	engine := srv.engine

	if _, err := engine.Join("P1"); err != nil {
		t.Fatal(err)
	}
	if started, err := srv.StartGame(); !started || err != nil {
		t.Fatalf("start: started=%v err=%v", started, err)
	}

	// Let a couple of turns resolve, then pause and confirm the freeze.
	deadline := time.Now().Add(2 * time.Second)
	for engine.Turn() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if engine.Turn() == 0 {
		t.Fatal("turns did not advance before pause")
	}
	srv.Pause()
	time.Sleep(50 * time.Millisecond)
	frozen := engine.Turn()
	time.Sleep(400 * time.Millisecond)
	if engine.Turn() != frozen {
		t.Fatalf("turn advanced during pause: %d -> %d", frozen, engine.Turn())
	}

	srv.StopGame()

	if _, err := engine.Join("P1"); err != nil {
		t.Fatalf("rejoin: %v", err)
	}
	if started, err := srv.StartGame(); !started || err != nil {
		t.Fatalf("restart: started=%v err=%v", started, err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for engine.Turn() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if engine.Turn() == 0 {
		t.Fatal("new match after pause→stop→start started paused: turn stayed 0")
	}
}

// TestNoDeadLifecycleAPIs (audit #84): the only lifecycle entry points are
// StartGame/StopGame/Pause/Resume/Shutdown. ResetGameStarted existed on both
// Server and RoundManager with zero callers — StopGame performs the channel
// swap through resetGameStartedLocked — and was removed as dead code. This
// guard pins that the surface does not grow back.
func TestNoDeadLifecycleAPIs(t *testing.T) {
	for _, c := range []struct {
		what string
		typ  reflect.Type
	}{
		{"Server", reflect.TypeOf(&Server{})},
		{"RoundManager", reflect.TypeOf(&RoundManager{})},
	} {
		if _, ok := c.typ.MethodByName("ResetGameStarted"); ok {
			t.Errorf("%s.ResetGameStarted is dead code and must not exist", c.what)
		}
	}
}
