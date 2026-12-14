package server

import (
	"context"
	"fmt"
	"testing"
	"time"

	"twserver/internal/game"
)

// gatedAgent is a bot strategy that stays inside Decide until the test opens
// the gate. It gives the test a moment when every bot is started but nobody
// has submitted anything yet, so the inbound queue can be filled on purpose.
type gatedAgent struct {
	name string
	gate chan struct{}
}

func (a *gatedAgent) Decide(ctx context.Context, obs *game.Observation) (*game.Action, error) {
	select {
	case <-a.gate:
		return &game.Action{Type: "pass"}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (a *gatedAgent) Name() string     { return a.name }
func (a *gatedAgent) Strategy() string { return "simple" }

// TestShutdown_ReleasesBotsParkedOnTheActionQueue pins the shutdown order
// inside Server.Shutdown: the event loop goes down before the
// bots.
//
// A bot loop blocks in RoundManager.SubmitAction writing into the shared
// inbound queue. While the match is paused that queue is not drained at
// all, so in a match bigger than the queue the surplus bots stay parked in
// that send. Cancelling the bot contexts does not release them —
// SubmitAction waits on the queue or on the loop context — so
// botManager.Shutdown's wg.Wait would never return and the console `quit`
// would hang holding s.mu.
//
// Since the audit the production queue capacity covers the per-player
// fairness cap (actionQueueCapacity: maxPending × max_players), so a legal
// roster can no longer fill the queue and park senders. The parking state
// is still worth pinning — it is what any future capacity regression or
// raised maxPending would bring back — so the test shrinks the queue
// through the in-package field before the match starts.
func TestShutdown_ReleasesBotsParkedOnTheActionQueue(t *testing.T) {
	const slots = 300 // more bots than the deliberately small queue below

	engine := game.NewEngine(game.Config{
		MaxPlayers: slots,
		MaxTurns:   200,
		// Long turn window: the match must not advance or end while the
		// queue is parked.
		TurnDelay: 30 * time.Second,
		Width:     40,
		Height:    40,
	})
	// StartGame only fills the slots with bots when the config enables them,
	// so the server is built from a config; the agents themselves are
	// replaced below with gated ones.
	cfg := DefaultConfig()
	cfg.BotsEnabled = true
	cfg.MaxPlayers = slots
	cfg.MaxTurns = 200
	cfg.TurnDelay = "30s"
	cfg.Width = 40
	cfg.Height = 40
	srv := NewWithConfig(engine, cfg)
	srv.rounds.SetResultsDir(t.TempDir())
	// Park the surplus bots without waiting for a 2400-slot queue:
	// the production capacity formula is pinned separately by
	// TestActionQueue_CapacityCoversFairnessBound.
	srv.rounds.actionCh = make(chan playerAction, 4)
	t.Cleanup(srv.Shutdown)

	gate := make(chan struct{})
	agents := make([]PlayerAgent, slots)
	for i := range agents {
		agents[i] = &gatedAgent{name: fmt.Sprintf("Bot-gated-%d", i+1), gate: gate}
	}
	srv.botManager = NewBotManager(engine, srv.rounds, agents)

	if started, err := srv.StartGame(); !started || err != nil {
		t.Fatalf("start game: started=%v err=%v", started, err)
	}

	// Freeze turn processing first: after Pause the loop stops reading
	// actionCh (the pause branch has no action case), so every action the
	// bots submit from now on stays in the queue.
	srv.rounds.Pause()
	close(gate)

	// Precondition: the queue is full, which means at least slots-256 bot
	// goroutines are parked inside SubmitAction.
	deadline := time.Now().Add(10 * time.Second)
	for len(srv.rounds.actionCh) < cap(srv.rounds.actionCh) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := len(srv.rounds.actionCh); got != cap(srv.rounds.actionCh) {
		st := engine.Status()
		srv.rounds.mu.Lock()
		paused := srv.rounds.paused
		srv.rounds.mu.Unlock()
		t.Fatalf("expected the inbound queue to be full (bots parked in SubmitAction), got %d/%d "+
			"(bots=%d players=%d pending=%d turn=%d paused=%v)",
			got, cap(srv.rounds.actionCh), srv.botManager.Count(), st.Players,
			st.PendingActions, st.Turn, paused)
	}

	done := make(chan struct{})
	go func() {
		srv.Shutdown()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		// Unblock the parked bots so the goroutine (and the test binary)
		// can still finish: only bringing the loop down releases the send.
		srv.rounds.Shutdown()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("Server.Shutdown did not recover after stopping the event loop")
		}
		t.Fatal("Server.Shutdown deadlocked: botManager.Shutdown waited for bots " +
			"parked in SubmitAction (audit #202 — the event loop must go down first)")
	}
}
