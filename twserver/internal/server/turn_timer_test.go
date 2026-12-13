package server

import (
	"testing"
	"time"

	"twserver/internal/game"
)

// newRecordingRoundManager builds a RoundManager whose run loop records the
// result of every turn-timer Stop() (audit #39). The gameStarted channel is
// left OPEN: run() sits in the waiting phase and cannot arm any turn timer
// until the test closes it, so enabling recording here happens-before every
// loop read of the flag.
func newRecordingRoundManager(t *testing.T, cfg game.Config) (*RoundManager, *game.Engine, chan struct{}) {
	t.Helper()
	engine := game.NewEngine(cfg)
	gameStarted := make(chan struct{})
	rm := NewRoundManager(engine, gameStarted)
	rm.SetResultsDir(t.TempDir())
	// The run loop is live from NewRoundManager on and may write a results
	// file into the test's TempDir; without this it outlives the test and
	// TempDir's cleanup removes the directory under it ("directory not
	// empty", audit #205). Registered after SetResultsDir on purpose: cleanups
	// run LIFO, so the loop is shut down before the TempDir is removed.
	t.Cleanup(rm.Shutdown)
	rm.mu.Lock()
	rm.recordTurnTimer = true
	rm.mu.Unlock()
	return rm, engine, gameStarted
}

// recordedTimerStops returns the Stop() results recorded so far: true means
// the timer was still armed and Stop() removed it from the runtime heap.
func recordedTimerStops(rm *RoundManager) []bool {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	return append([]bool(nil), rm.turnTimerStops...)
}

// awaitTurn blocks until the engine has resolved past turn n.
func awaitTurn(t *testing.T, engine *game.Engine, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for engine.Turn() <= n && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if engine.Turn() <= n {
		t.Fatalf("turn %d was not resolved", n)
	}
}

// awaitGameOver drains the outbound events until GAME_OVER arrives
// (cleanupAll closes the channel right after broadcasting it, and buffered
// values stay readable after close).
func awaitGameOver(t *testing.T, outbound chan game.Event) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case ev, ok := <-outbound:
			if !ok {
				t.Fatal("connection closed before GAME_OVER was broadcast")
			}
			if ev.Type == "GAME_OVER" {
				return
			}
		case <-deadline:
			t.Fatal("GAME_OVER was not broadcast")
		}
	}
}

// TestRun_TurnTimersAreStoppedOnRearm: every re-arm of the turn deadline
// must Stop the previous timer — an unstopped timer stays armed in the
// runtime heap until it fires (audit #39). A turn now resolves exactly when
// its deadline fires (turn_delay is the turn period, audit #200), so the
// timer being replaced at a re-arm has already fired and Stop() reports
// false; the invariant this test pins is that every armed timer is stopped
// exactly once and none leaks. The still-armed case (Stop() reports true) is
// pinned by TestPause_StopsTurnTimerImmediately. The old code never called
// Stop() and armed a fresh timer per turn, so it recorded nothing at all.
func TestRun_TurnTimersAreStoppedOnRearm(t *testing.T) {
	rm, engine, gameStarted := newRecordingRoundManager(t, game.Config{
		MaxPlayers: 1,
		MaxTurns:   10,
		TurnDelay:  20 * time.Millisecond,
		Width:      10,
		Height:     10,
	})

	if _, err := engine.Join("P1"); err != nil {
		t.Fatalf("join: %v", err)
	}
	outbound, _ := rm.Connect("p01")

	close(gameStarted)
	<-rm.Ready()

	for turn := 0; turn < 10; turn++ {
		rm.SubmitAction("p01", game.ActionMessage{
			Type: "ACTION", Turn: turn, Actions: []game.Action{{Type: "pass"}},
		})
		awaitTurn(t, engine, turn)
	}
	awaitGameOver(t, outbound)

	// Shutdown waits for run() to return, so the deferred stop of the
	// final turn timer has already been recorded.
	rm.Shutdown()

	stops := recordedTimerStops(rm)
	// 10 turns: the timer armed for each turn is stopped when the next
	// turn is armed (9 re-arms) plus the final timer stopped when the loop
	// exits.
	if len(stops) != 10 {
		t.Fatalf("expected 10 recorded timer stops, got %d: %v", len(stops), stops)
	}
	for i, wasArmed := range stops {
		if wasArmed {
			t.Errorf("stop #%d: turn timer was replaced before it fired — a turn must live its full TurnDelay", i)
		}
	}
}

// TestPause_StopsTurnTimerImmediately: entering pause must Stop the armed
// turn timer, not just forget its channel (audit #39). TurnDelay is 1s and
// the pause happens at 200ms, so the recorded Stop() at pause time must
// report true. After Resume the remaining-window timer fires normally
// (next recorded stop: false), and the loop exit stops the armed next-turn
// timer (true).
func TestPause_StopsTurnTimerImmediately(t *testing.T) {
	rm, engine, gameStarted := newRecordingRoundManager(t, game.Config{
		MaxPlayers: 1,
		MaxTurns:   10,
		TurnDelay:  1 * time.Second,
		Width:      10,
		Height:     10,
	})

	if _, err := engine.Join("P1"); err != nil {
		t.Fatalf("join: %v", err)
	}
	rm.Connect("p01")

	close(gameStarted)
	<-rm.Ready()
	time.Sleep(200 * time.Millisecond) // consume part of turn 0's window

	rm.Pause()
	time.Sleep(300 * time.Millisecond) // let the ctlCh wake-up settle

	if turn := engine.Turn(); turn != 0 {
		t.Fatalf("turn advanced during pause (turn=%d)", turn)
	}
	stops := recordedTimerStops(rm)
	if len(stops) != 1 {
		t.Fatalf("expected 1 recorded timer stop after Pause, got %d: %v", len(stops), stops)
	}
	if !stops[0] {
		t.Fatal("Pause did not Stop the armed turn timer (audit #39)")
	}

	rm.Resume()
	awaitTurn(t, engine, 0) // the remaining window expires and resolves turn 0

	rm.Shutdown()

	stops = recordedTimerStops(rm)
	if len(stops) != 3 {
		t.Fatalf("expected 3 recorded timer stops, got %d: %v", len(stops), stops)
	}
	if stops[1] {
		t.Error("the resumed turn timer was replaced while still armed")
	}
	if !stops[2] {
		t.Error("the next-turn timer was left armed at loop exit")
	}
}
