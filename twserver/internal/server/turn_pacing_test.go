package server

import (
	"testing"
	"time"

	"twserver/internal/game"
)

// TestRun_TurnDelayPacesTheMatch is the regression test for audit #200: a turn
// is exactly TurnDelay long, so a match of max_turns turns lasts
// max_turns × turn_delay whatever the participants do. Two clients submit their
// action for every turn as soon as the turn opens — the fastest behaviour a
// client can have — and the TURN_RESOLVED events must still arrive one
// TurnDelay apart. Before the fix the last submission resolved the turn
// immediately, so a match ran at maximum speed and turn_delay only worked as a
// ceiling for the slowest client.
func TestRun_TurnDelayPacesTheMatch(t *testing.T) {
	const (
		turns = 4
		delay = 150 * time.Millisecond
	)
	rm, engine, gameStarted := newRecordingRoundManager(t, game.Config{
		MaxPlayers: 2,
		MaxTurns:   turns,
		TurnDelay:  delay,
		Width:      10,
		Height:     10,
	})
	for _, name := range []string{"P1", "P2"} {
		if _, err := engine.Join(name); err != nil {
			t.Fatalf("join %s: %v", name, err)
		}
	}
	outbound, _ := rm.Connect("p01")
	rm.Connect("p02") // second participant: its queue is never read, it stays small

	close(gameStarted)
	<-rm.Ready()
	// The loop arms the first turn deadline right after signalling ready.
	matchStart := time.Now()

	// Collect the turn resolutions with the time they were broadcast.
	type stamp struct {
		turn int
		at   time.Time
	}
	resolved := make(chan stamp, turns)
	go func() {
		for ev := range outbound {
			if ev.Type == "TURN_RESOLVED" {
				resolved <- stamp{turn: ev.Turn, at: time.Now()}
			}
		}
	}()

	// Act as early as possible in every turn window.
	for turn := 0; turn < turns; turn++ {
		for engine.Turn() < turn {
			time.Sleep(2 * time.Millisecond)
		}
		if engine.Turn() != turn {
			// The window was already gone (scheduler stall). The pacing
			// assertions below do not depend on these submissions, so the
			// match simply continues.
			continue
		}
		for _, id := range []string{"p01", "p02"} {
			rm.SubmitAction(id, game.ActionMessage{
				Type: "ACTION", Turn: turn, Actions: []game.Action{{Type: "pass"}},
			})
		}
	}

	var seen []stamp
	deadline := time.Now().Add(time.Duration(turns) * delay * 4)
	for len(seen) < turns && time.Now().Before(deadline) {
		select {
		case s := <-resolved:
			seen = append(seen, s)
		case <-time.After(2 * time.Second):
			t.Fatal("no TURN_RESOLVED event received")
		}
	}
	if len(seen) != turns {
		t.Fatalf("got %d TURN_RESOLVED events, want %d", len(seen), turns)
	}

	// The submissions really were in place early: every turn applied an action
	// for both participants, so the pacing was observed while the turn was
	// fully served, not because the clients were idle.
	for turn := 0; turn < turns; turn++ {
		if n := len(engine.ResultsForTurn(turn)); n != 2 {
			t.Fatalf("turn %d: %d results, want 2 — the participants' actions must be applied", turn, n)
		}
	}

	for i, s := range seen {
		if s.turn != i {
			t.Fatalf("resolution #%d reports turn %d, want %d", i, s.turn, i)
		}
	}
	// Every turn lives its full window: the first resolution comes no earlier
	// than TurnDelay after the loop started, and consecutive resolutions are at
	// least TurnDelay apart.
	if first := seen[0].at.Sub(matchStart); first < delay {
		t.Errorf("turn 0 resolved after %v, want at least %v", first, delay)
	}
	for i := 1; i < len(seen); i++ {
		if gap := seen[i].at.Sub(seen[i-1].at); gap < delay {
			t.Errorf("turn %d resolved %v after turn %d, want at least %v",
				seen[i].turn, gap, seen[i-1].turn, delay)
		}
	}
}
