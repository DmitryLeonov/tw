package game

import (
	"sync"
	"testing"
	"time"
)

// TestTurnSignal_ConsistentPair pins the TurnSignal contract without
// racing: the channel handed out for turn T closes exactly when T
// resolves, and the next call returns the advanced turn with a fresh,
// still-open channel.
func TestTurnSignal_ConsistentPair(t *testing.T) {
	engine := NewEngine(Config{
		MaxPlayers: 1,
		MaxTurns:   10,
		// Minimal turn window: the test resolves the turn through the
		// deadline, the only path that advances a turn.
		TurnDelay: time.Millisecond,
		Width:     10,
		Height:    10,
	})
	p, err := engine.Join("P1")
	if err != nil {
		t.Fatalf("join: %v", err)
	}

	turn0, ch0 := engine.TurnSignal()
	if turn0 != 0 {
		t.Fatalf("expected turn 0, got %d", turn0)
	}

	// Resolve turn 0: Submit only queues the action, the deadline resolves it.
	res := engine.Submit(p.ID, ActionMessage{
		Type: "ACTION", Turn: 0, Actions: []Action{{Type: "pass"}},
	})
	if res.RejectError != nil {
		t.Fatalf("submit: %v", res.RejectError)
	}
	time.Sleep(2 * time.Millisecond) // past the turn deadline
	if !engine.ResolveExpiredTurn() {
		t.Fatal("turn 0 was not resolved by the deadline")
	}

	// The signal that belonged to turn 0 must now be closed.
	select {
	case _, ok := <-ch0:
		if ok {
			t.Fatal("signal channel carried a value — the engine signals by close")
		}
	default:
		t.Fatal("signal channel for the resolved turn is still open")
	}

	// The next pair must be consistent: advanced turn, fresh open channel.
	turn1, ch1 := engine.TurnSignal()
	if turn1 != 1 {
		t.Fatalf("expected turn 1 after resolution, got %d", turn1)
	}
	if ch1 == ch0 {
		t.Fatal("TurnSignal returned the closed channel again")
	}
	select {
	case _, ok := <-ch1:
		if ok {
			t.Fatal("fresh signal channel carried a value")
		}
		t.Fatal("fresh signal channel is already closed")
	default:
	}
}

// TestTurnSignal_PairIsAtomic: TurnSignal must return (turn, signal) from a
// single consistent snapshot (audit #40). The engine closes the signal
// channel when the current turn resolves, so once e.Turn() has passed T,
// the signal that belonged to turn T must already be closed. With the two
// locks taken separately (e.mu for turn, turnChangedMu for the channel), a
// resolution landing between the two reads hands the caller the NEXT
// turn's still-open channel together with the old turn number.
//
// The interleaving window is nanoseconds wide and is only reachable when
// the scheduler interrupts TurnSignal between its two lock acquisitions,
// so this is a stress test: six tight observer loops over a fast-resolving
// engine, run under -race (its instrumentation adds the scheduling noise
// that makes the window hittable). On the old two-lock implementation it
// recorded an inconsistent pair in 5/5 local runs; on the fixed
// single-snapshot implementation it can never record one.
func TestTurnSignal_PairIsAtomic(t *testing.T) {
	engine := NewEngine(Config{
		MaxPlayers: 1,
		MaxTurns:   1 << 20,
		// One-millisecond turn window: the resolver goroutine below keeps
		// resolving as fast as the deadline allows, which is what makes
		// close/swap of the signal channel frequent enough for the stress
		// loop to be meaningful.
		TurnDelay: time.Millisecond,
		Width:     10,
		Height:    10,
	})
	p, err := engine.Join("P1")
	if err != nil {
		t.Fatalf("join: %v", err)
	}

	stop := make(chan struct{})
	var rwg sync.WaitGroup

	// Resolver: queues one action and resolves the turn through the deadline
	// (the only path that advances a turn), driving constant turn++ and
	// close/swap of the signal channel.
	rwg.Add(1)
	go func() {
		defer rwg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			engine.Submit(p.ID, ActionMessage{
				Type: "ACTION", Turn: engine.Turn(), Actions: []Action{{Type: "pass"}},
			})
			engine.ResolveExpiredTurn()
		}
	}()

	// Observers: every returned pair must be self-consistent — if the
	// engine has already resolved turn T, the signal for T is closed.
	// Counters are per-observer to keep the hot loop as tight as
	// possible (maximize observations per second, maximize the chance
	// of hitting the interleaving window on the old code).
	const observers = 6
	const iterations = 60000
	var mu sync.Mutex
	skews := 0
	checks := 0
	var owg sync.WaitGroup
	for o := 0; o < observers; o++ {
		owg.Add(1)
		go func(o int) {
			defer owg.Done()
			_ = o
			for i := 0; i < iterations; i++ {
				turn, ch := engine.TurnSignal()
				// resolveTurnLocked increments turn and closes the
				// signal under the same write lock, so a later
				// Turn() > turn implies the close already happened.
				if engine.Turn() > turn {
					select {
					case _, ok := <-ch:
						if ok {
							mu.Lock()
							skews++
							mu.Unlock()
						}
					default:
						mu.Lock()
						skews++
						mu.Unlock()
					}
				}
				mu.Lock()
				checks++
				mu.Unlock()
			}
		}(o)
	}
	owg.Wait()
	close(stop)
	rwg.Wait()

	if checks == 0 {
		t.Fatal("observers made no progress")
	}
	if skews != 0 {
		t.Errorf("TurnSignal returned an inconsistent (turn, signal) pair in %d of %d observations (audit #40)", skews, checks)
	}
}
