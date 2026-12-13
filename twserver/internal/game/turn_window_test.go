package game

import (
	"testing"
	"time"
)

// TestRemainingTurnWindow: the event loop asks the engine how much of the
// current turn is left when its own deadline fires too early — the engine
// round clock can start later than the loop timer (Engine.Join restarts it for
// the first participant). Re-arming with a full TurnDelay in that case would
// stretch the turn to up to two TurnDelays, so the answer must reflect the
// elapsed window and never be negative.
func TestRemainingTurnWindow(t *testing.T) {
	const delay = 200 * time.Millisecond
	e := NewEngine(Config{MaxPlayers: 2, MaxTurns: 5, TurnDelay: delay, Width: 10, Height: 10})
	if _, err := e.Join("Alice"); err != nil {
		t.Fatalf("join: %v", err)
	}
	e.BeginRound()

	time.Sleep(60 * time.Millisecond)
	got := e.RemainingTurnWindow()
	if got > delay-60*time.Millisecond {
		t.Fatalf("remaining = %v, want at most %v — the elapsed window must be subtracted",
			got, delay-60*time.Millisecond)
	}
	if got <= 0 {
		t.Fatalf("remaining = %v, want a positive window left", got)
	}

	// Past the window the answer is clamped at zero, never negative.
	time.Sleep(delay)
	if got := e.RemainingTurnWindow(); got != 0 {
		t.Fatalf("remaining = %v after the window expired, want 0", got)
	}
}
