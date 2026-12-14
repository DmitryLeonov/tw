package server

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"twserver/internal/game"
)

// TestActionQueue_CapacityCoversFairnessBound: the shared inbound queue must
// be able to hold every participant's full per-player fairness cap at once.
// With the old hardcoded 256 and a legal max_players=40 (8×40=320 > 256),
// the 257th submission parked its sender while the loop was not draining the
// queue — a paused match or the pre-start window — and a WS reader parked in
// SubmitAction stops refreshing its pong deadline and gets dropped mid-match.
func TestActionQueue_CapacityCoversFairnessBound(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 40,
		MaxTurns:   100,
		TurnDelay:  time.Second,
		Width:      40,
		Height:     40,
	})
	rm := NewRoundManager(engine, make(chan struct{}))
	defer rm.Stop()

	if want := defaultMaxPendingActions * 40; cap(rm.actionCh) < want {
		t.Fatalf("actionCh capacity %d, want at least %d (max_players × per-player cap)", cap(rm.actionCh), want)
	}

	ids := make([]string, 0, 40)
	for i := 0; i < 40; i++ {
		p, err := engine.Join(fmt.Sprintf("P%02d", i))
		if err != nil {
			t.Fatalf("join %d: %v", i, err)
		}
		rm.Connect(p.ID)
		ids = append(ids, p.ID)
	}

	// gameStarted is never closed, so the loop never drains the queue —
	// the same consumer-less state a pause produces. Every player submits
	// exactly its fairness cap; none may block.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, id := range ids {
			for j := 0; j < defaultMaxPendingActions; j++ {
				rm.SubmitAction(id, game.ActionMessage{
					Type:    "ACTION",
					Actions: []game.Action{{Type: "pass"}},
				})
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("submissions blocked: the queue cannot hold the fairness bound of the roster")
	}
}

func newTestRoundManager(t *testing.T) (*RoundManager, *game.Engine) {
	t.Helper()
	engine := game.NewEngine(game.Config{
		MaxPlayers: 4,
		MaxTurns:   10,
		TurnDelay:  500 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
	rm := NewRoundManager(engine, func() chan struct{} { c := make(chan struct{}); close(c); return c }())
	// Game over writes a results file; keep test artifacts out of the repo.
	rm.SetResultsDir(t.TempDir())
	return rm, engine
}

// --- Connect / Disconnect ---

func TestConnect_SendsConnectedAndObservation(t *testing.T) {
	rm, engine := newTestRoundManager(t)
	defer rm.Shutdown()

	engine.Join("Alice")

	outbound, _ := rm.Connect("p01")

	// Drain events.
	var events []game.Event
	for {
		select {
		case ev := <-outbound:
			events = append(events, ev)
		default:
			goto done
		}
	}
done:
	// We should have received events. Check types.
	hasConnected := false
	hasObservation := false
	for _, ev := range events {
		if ev.Type == "CONNECTED" {
			hasConnected = true
		}
		if ev.Type == "OBSERVATION" {
			hasObservation = true
		}
	}
	if !hasConnected {
		t.Error("expected CONNECTED event")
	}
	if !hasObservation {
		t.Error("expected OBSERVATION event")
	}
}

func TestConnect_GenerationIncrements(t *testing.T) {
	rm, _ := newTestRoundManager(t)
	defer rm.Shutdown()

	_, gen1 := rm.Connect("p01")
	if gen1 != 0 {
		t.Errorf("expected generation == 0 for first connect, got %d", gen1)
	}

	// Simulate reconnect — generation should increment.
	_, gen2 := rm.Connect("p01")
	if gen2 <= gen1 {
		t.Errorf("expected generation %d > %d, got %d", gen2, gen1, gen2)
	}
}

func TestDisconnect_StaleGenerationIgnored(t *testing.T) {
	rm, _ := newTestRoundManager(t)
	defer rm.Shutdown()

	_, gen1 := rm.Connect("p01")

	// Reconnect to get a new generation.
	outbound2, gen2 := rm.Connect("p01")
	if gen2 <= gen1 {
		t.Fatalf("reconnect must increment the generation, got %d -> %d", gen1, gen2)
	}

	// Disconnect with old generation should be ignored: the live
	// connection must keep receiving events.
	rm.Disconnect("p01", gen1)
	for len(outbound2) > 0 {
		<-outbound2
	}
	rm.enqueue("p01", game.Event{Type: "CONNECTED", Message: "still alive"})
	select {
	case ev := <-outbound2:
		if ev.Message != "still alive" {
			t.Errorf("unexpected event after stale-generation Disconnect: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("live connection lost after stale-generation Disconnect")
	}
}

// TestDisconnect_ReturnsWhetherGenerationWasCurrent: the
// bool return lets the WS handler fence its deferred SetConnected(false)
// on the same generation check as Disconnect — true only while the
// caller still owns the player's connection, false once a reconnect has
// superseded it. refined the already-closed sub-case: an
// entry closed by the server (cleanupAll, enqueue overflow) still
// belongs to its own handler, so Disconnect keeps returning true for it
// and the handler clears the connected flag.
func TestDisconnect_ReturnsWhetherGenerationWasCurrent(t *testing.T) {
	rm, _ := newTestRoundManager(t)
	defer rm.Shutdown()

	_, gen1 := rm.Connect("p01")
	if !rm.Disconnect("p01", gen1) {
		t.Fatal("Disconnect must return true for the current generation")
	}
	if !rm.Disconnect("p01", gen1) {
		t.Error("Disconnect must stay true while the generation is current, even once closed")
	}

	_, gen2 := rm.Connect("p01")
	if rm.Disconnect("p01", gen1) {
		t.Error("Disconnect must return false for a stale generation after a reconnect")
	}
	if !rm.Disconnect("p01", gen2) {
		t.Error("Disconnect must return true for the new current generation")
	}
}

// TestDisconnect_AfterServerInitiatedTeardownIsStillCurrent:
// both server-initiated teardown paths — cleanupAll (natural game over,
// StopGame, run() exit) and the outbound-queue overflow disconnect
// (twserver/AGENTS §16.6) — close the entry before the WS handler's
// deferred cleanup runs. The old code reported those handlers as stale
// (false), so SetConnected(false) was skipped and the engine kept every
// external player "connected" after the match ended.
func TestDisconnect_AfterServerInitiatedTeardownIsStillCurrent(t *testing.T) {
	rm, _ := newTestRoundManager(t)
	defer rm.Shutdown()

	// Path 1: cleanupAll wipes the client map (game over path).
	_, gen1 := rm.Connect("p01")
	rm.cleanupAll()
	if !rm.Disconnect("p01", gen1) {
		t.Error("Disconnect after cleanupAll must return true — the handler owns the connected flag")
	}

	// Path 2: enqueue overflow closes the entry but keeps it in the map.
	outbound, gen2 := rm.Connect("p02")
	for i := 0; i < cap(outbound)+1; i++ {
		rm.enqueue("p02", game.Event{Type: "OBSERVATION"})
	}
	if !rm.Disconnect("p02", gen2) {
		t.Error("Disconnect after an overflow disconnect must return true")
	}

	// The fence must survive both: a reconnect supersedes the handler.
	_, gen3 := rm.Connect("p03")
	if rm.Disconnect("p03", gen3-1) {
		t.Error("Disconnect for a superseded generation must stay false after a teardown")
	}
}

// TestConnect_GenerationIsAtomicWithRegistration: the WS
// handler used to read the generation back in a second call after Connect.
// A concurrent reconnect between the two calls handed the old handler the
// NEW connection's generation, and its deferred Disconnect then evicted
// the live connection. Connect must hand back the generation stamped into
// its own clientState, and a stale handler's cleanup must be a no-op.
func TestConnect_GenerationIsAtomicWithRegistration(t *testing.T) {
	rm, _ := newTestRoundManager(t)
	defer rm.Shutdown()

	outbound1, gen1 := rm.Connect("p01")

	// A reconnect lands before the old handler "captures" its generation.
	outbound2, gen2 := rm.Connect("p01")
	if gen2 <= gen1 {
		t.Fatalf("second connect must get a newer generation: %d -> %d", gen1, gen2)
	}

	// The first handler cleans up with its OWN generation: the live
	// connection must survive.
	if rm.DisconnectAndForget("p01", gen1) {
		t.Fatal("stale handler evicted the live connection")
	}

	for len(outbound2) > 0 {
		<-outbound2
	}
	rm.enqueue("p01", game.Event{Type: "CONNECTED", Message: "alive"})
	select {
	case ev := <-outbound2:
		if ev.Message != "alive" {
			t.Errorf("unexpected event on the live connection: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("live connection lost after stale handler cleanup")
	}
	_ = outbound1
}

// TestDropConnection_FencesHandlerCleanup: the operator's
// removal endpoint closes a connection without holding the generation the
// WS handler captured at Connect, so it fences rm.gen instead. The handler's
// deferred cleanup must then find no entry — DisconnectAndForget and
// Disconnect stay false — so the player is never torn down twice. A later
// Connect for the same id starts clean behind the bumped generation.
func TestDropConnection_FencesHandlerCleanup(t *testing.T) {
	rm, _ := newTestRoundManager(t)
	defer rm.Shutdown()

	if rm.DropConnection("p01") {
		t.Fatal("DropConnection for an unconnected player must report false")
	}

	outbound, gen := rm.Connect("p01")
	if !rm.DropConnection("p01") {
		t.Fatal("DropConnection for a connected player must report true")
	}

	// The queue is closed, not merely drained: the writer goroutine will
	// send the close frame and exit.
	deadline := time.After(time.Second)
	var closed bool
	for !closed {
		select {
		case _, open := <-outbound:
			closed = !open
		case <-deadline:
			t.Fatal("DropConnection must close the outbound queue")
		}
	}

	// The handler finishes and cleans up with its own generation: the
	// removal fence holds — DisconnectAndForget finds no entry and stays
	// false, so the player is not torn down twice.
	if rm.DisconnectAndForget("p01", gen) {
		t.Error("DisconnectAndForget after DropConnection must stay false")
	}
	// Disconnect keeps its semantics: a server-deleted entry is
	// still owned by its generation (the handler may clear the engine
	// connected flag), only a superseded handler gets false.
	if !rm.Disconnect("p01", gen) {
		t.Error("Disconnect after a server-side drop stays true")
	}
	if rm.DropConnection("p01") {
		t.Error("second DropConnection must report false")
	}

	// A reconnect after the removal gets a newer generation, and the
	// superseded handler must not evict it.
	_, gen2 := rm.Connect("p01")
	if gen2 <= gen {
		t.Fatalf("reconnect after DropConnection must get a newer generation: %d -> %d", gen, gen2)
	}
	if rm.DisconnectAndForget("p01", gen) {
		t.Error("the superseded handler must not evict the new connection")
	}
}

// --- SubmitAction ---

func TestSubmitAction_SendsEvent(t *testing.T) {
	rm, engine := newTestRoundManager(t)
	defer rm.Shutdown()

	engine.Join("Alice")
	engine.Join("Bob")

	outbound1, _ := rm.Connect("p01")
	rm.Connect("p02")

	// Drain initial CONNECTED + OBSERVATION events.
	for len(outbound1) > 0 {
		<-outbound1
	}

	// Submit a pass action.
	rm.SubmitAction("p01", game.ActionMessage{
		Type:    "ACTION",
		Turn:    0,
		Actions: []game.Action{{Type: "pass"}},
	})

	// Wait for ACTION_ACCEPTED.
	select {
	case ev := <-outbound1:
		if ev.Type != "ACTION_ACCEPTED" {
			t.Errorf("expected ACTION_ACCEPTED, got %s", ev.Type)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for ACTION_ACCEPTED")
	}
}

func TestSubmitAction_GameOver(t *testing.T) {
	// The turn resolves when its deadline expires, not when both players
	// have submitted, so TurnDelay stays far below the collectors' idle
	// window below.
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   1,
		TurnDelay:  100 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
	rm := NewRoundManager(engine, func() chan struct{} { c := make(chan struct{}); close(c); return c }())
	rm.SetResultsDir(t.TempDir())
	defer rm.Shutdown()

	engine.Join("Alice")
	engine.Join("Bob")

	outbound1, _ := rm.Connect("p01")
	outbound2, _ := rm.Connect("p02")

	// Drain initial CONNECTED + OBSERVATION events.
	for len(outbound1) > 0 {
		<-outbound1
	}
	for len(outbound2) > 0 {
		<-outbound2
	}

	// Both submit pass to resolve turn 0 → game over.
	rm.SubmitAction("p01", game.ActionMessage{Type: "ACTION", Turn: 0, Actions: []game.Action{{Type: "pass"}}})
	rm.SubmitAction("p02", game.ActionMessage{Type: "ACTION", Turn: 0, Actions: []game.Action{{Type: "pass"}}})

	// Collect events from both players.
	var events1, events2 []game.Event
	done1 := make(chan struct{})
	done2 := make(chan struct{})
	go func() {
		defer close(done1)
		for {
			select {
			case ev, ok := <-outbound1:
				if !ok {
					return
				}
				events1 = append(events1, ev)
			case <-time.After(500 * time.Millisecond):
				return
			}
		}
	}()
	go func() {
		defer close(done2)
		for {
			select {
			case ev, ok := <-outbound2:
				if !ok {
					return
				}
				events2 = append(events2, ev)
			case <-time.After(500 * time.Millisecond):
				return
			}
		}
	}()

	// Wait for both goroutines.
	<-done1
	<-done2

	// Both should have received GAME_OVER.
	hasGameOver1, hasGameOver2 := false, false
	for _, ev := range events1 {
		if ev.Type == "GAME_OVER" {
			hasGameOver1 = true
		}
	}
	for _, ev := range events2 {
		if ev.Type == "GAME_OVER" {
			hasGameOver2 = true
		}
	}
	if !hasGameOver1 {
		t.Error("player 1: expected GAME_OVER event")
	}
	if !hasGameOver2 {
		t.Error("player 2: expected GAME_OVER event")
	}
}

// --- Forced stop (console stop/quit, API /api/v1/stop) ---

// Regression test: Stop()+Restart() (the StopGame cycle behind "stop")
// used to crash the process with "close of closed channel" when the new
// run() closed the ready channel that the previous loop had already closed.
func TestRestart_ReadyChannelNoDoubleClose(t *testing.T) {
	rm, engine := newTestRoundManager(t)
	defer rm.Shutdown()

	engine.Join("Alice")
	rm.Connect("p01")
	time.Sleep(100 * time.Millisecond)

	// Two full stop/restart cycles, mirroring repeated stop/start games.
	for i := 0; i < 2; i++ {
		rm.Stop()
		rm.Restart()

		select {
		case <-rm.Ready():
			// The new loop re-signaled readiness (fresh channel).
		case <-time.After(3 * time.Second):
			t.Fatalf("cycle %d: ready not closed after Restart", i+1)
		}
	}
}

// Regression test: a forced stop must not invoke the game over handler.
// Previously the ctx.Done branch called broadcastGameOver, whose handler
// blocks on console input in production — so Stop()/Shutdown() hung in
// wg.Wait() forever (same deadlock as the Enter-to-stop flow).
func TestStop_ForcedDoesNotInvokeGameOverHandler(t *testing.T) {
	rm, engine := newTestRoundManager(t)

	handlerCalled := make(chan struct{})
	// Production-like handler: it waits for user input (blocks) before the
	// server calls StopGame. An empty handler would return instantly and
	// hide the deadlock.
	rm.SetGameOverHandler(func() {
		close(handlerCalled)
		select {} // block forever, like bufio.Scanner waiting for Enter
	})

	engine.Join("Alice")
	rm.Connect("p01")

	// Give the loop a turn to start processing.
	time.Sleep(100 * time.Millisecond)

	stopped := make(chan struct{})
	go func() {
		rm.Stop() // console "stop" / API stop path
		close(stopped)
	}()

	select {
	case <-stopped:
		// OK
	case <-time.After(3 * time.Second):
		t.Fatal("Stop() deadlocked on a forced shutdown")
	}

	select {
	case <-handlerCalled:
		t.Error("game over handler must not run on a forced stop")
	default:
	}

	// The round manager must be usable again (StopGame calls Restart).
	rm.Restart()
	defer rm.Shutdown()
}

// --- Game over handler ---

// Regression test: the game over handler is invoked from the run() goroutine
// and may itself call Stop() (like the server's StopGame does after waiting
// for Enter). It must run on its own goroutine, otherwise run() waits for
// wg.Wait() of itself and the server hangs on "Stopping game...".
func TestGameOverHandler_CanStopWithoutDeadlock(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   1,
		TurnDelay:  500 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
	rm := NewRoundManager(engine, func() chan struct{} { c := make(chan struct{}); close(c); return c }())
	rm.SetResultsDir(t.TempDir())
	defer rm.Shutdown()

	stopped := make(chan struct{})
	rm.SetGameOverHandler(func() {
		rm.Stop() // blocks forever if the handler runs on the run() goroutine
		close(stopped)
	})

	engine.Join("Alice")
	engine.Join("Bob")

	outbound1, _ := rm.Connect("p01")
	outbound2, _ := rm.Connect("p02")
	for len(outbound1) > 0 {
		<-outbound1
	}
	for len(outbound2) > 0 {
		<-outbound2
	}

	rm.SubmitAction("p01", game.ActionMessage{Type: "ACTION", Turn: 0, Actions: []game.Action{{Type: "pass"}}})
	rm.SubmitAction("p02", game.ActionMessage{Type: "ACTION", Turn: 0, Actions: []game.Action{{Type: "pass"}}})

	select {
	case <-stopped:
		// OK: handler completed, no deadlock.
	case <-time.After(5 * time.Second):
		t.Fatal("gameOverHandler deadlocked with the run() event loop")
	}
}

// --- Event ordering ---

func TestSubmitAction_EventOrdering(t *testing.T) {
	rm, engine := newTestRoundManager(t)
	defer rm.Shutdown()

	engine.Join("Alice")
	engine.Join("Bob")

	outbound1, _ := rm.Connect("p01")
	rm.Connect("p02")

	// Drain initial CONNECTED + OBSERVATION events.
	for len(outbound1) > 0 {
		<-outbound1
	}

	// Submit both actions.
	rm.SubmitAction("p01", game.ActionMessage{Type: "ACTION", Turn: 0, Actions: []game.Action{{Type: "pass"}}})
	rm.SubmitAction("p02", game.ActionMessage{Type: "ACTION", Turn: 0, Actions: []game.Action{{Type: "pass"}}})

	// Collect events until we see TURN_RESOLVED.
	var events []game.Event
	for {
		select {
		case ev := <-outbound1:
			events = append(events, ev)
			if ev.Type == "TURN_RESOLVED" {
				goto checkOrder
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timeout waiting for TURN_RESOLVED")
		}
	}
checkOrder:
	// Verify ordering: ACTION_ACCEPTED must come before TURN_RESOLVED.
	actionAcceptedIdx := -1
	turnResolvedIdx := -1
	for i, ev := range events {
		if ev.Type == "ACTION_ACCEPTED" && actionAcceptedIdx == -1 {
			actionAcceptedIdx = i
		}
		if ev.Type == "TURN_RESOLVED" && turnResolvedIdx == -1 {
			turnResolvedIdx = i
		}
	}
	if actionAcceptedIdx == -1 {
		t.Error("expected ACTION_ACCEPTED event")
	}
	if turnResolvedIdx == -1 {
		t.Error("expected TURN_RESOLVED event")
	}
	if actionAcceptedIdx > turnResolvedIdx {
		t.Errorf("ACTION_ACCEPTED (idx %d) came after TURN_RESOLVED (idx %d)", actionAcceptedIdx, turnResolvedIdx)
	}
}

// --- Shutdown ---

func TestShutdown_StopsEventLoop(t *testing.T) {
	rm, _ := newTestRoundManager(t)

	// Shutdown should complete without deadlock.
	done := make(chan struct{})
	go func() {
		rm.Shutdown()
		close(done)
	}()

	select {
	case <-done:
		// Success.
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown did not complete within timeout (possible deadlock)")
	}
}

// --- Bounded queue disconnect ---

// TestEnqueue_FullQueue: when a client's outbound queue is full, enqueue
// must disconnect it — close the channel, stop delivering, and fence the
// generation so a reconnect cannot inherit this connection's slot.
func TestEnqueue_FullQueue(t *testing.T) {
	// Open gameStarted channel: the run loop stays parked before the main
	// loop, so no turn events interfere while the queue is filled.
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2, MaxTurns: 10, TurnDelay: 500 * time.Millisecond, Width: 20, Height: 20,
	})
	rm := NewRoundManager(engine, make(chan struct{}))
	defer rm.Shutdown()
	rm.SetResultsDir(t.TempDir())

	outbound, gen1 := rm.Connect("p01")

	// Drain the CONNECTED and OBSERVATION events, then fill the channel
	// to its exact capacity.
	for len(outbound) > 0 {
		<-outbound
	}
	capacity := cap(outbound)
	for i := 0; i < capacity; i++ {
		outbound <- game.Event{Type: "FILL"}
	}

	rm.mu.Lock()
	genBefore := rm.gen
	rm.mu.Unlock()

	// Overflow: the event cannot fit, so the connection is torn down.
	rm.enqueue("p01", game.Event{Type: "OVERFLOW"})

	rm.mu.Lock()
	genAfter := rm.gen
	cs := rm.clients["p01"]
	rm.mu.Unlock()
	if !cs.closed {
		t.Error("client must be marked closed after queue overflow")
	}
	if genAfter <= genBefore {
		t.Errorf("generation must be fenced on overflow disconnect: before=%d after=%d", genBefore, genAfter)
	}

	// All FILL events are still readable, the OVERFLOW event never is,
	// and the channel is closed behind them.
	var got []game.Event
	for ev := range outbound {
		got = append(got, ev)
	}
	if len(got) != capacity {
		t.Fatalf("drained %d events, want exactly %d (the closed channel must end the range)", len(got), capacity)
	}
	for _, ev := range got {
		if ev.Type == "OVERFLOW" {
			t.Fatal("overflowed event must not be delivered")
		}
	}

	// Enqueuing again must be a no-op, not a send on a closed channel.
	rm.enqueue("p01", game.Event{Type: "TEST2"})

	// A reconnect gets a fresh generation — the stale one must not be
	// handed out again.
	if _, gen2 := rm.Connect("p01"); gen2 <= gen1 {
		t.Errorf("reconnect generation = %d, want > %d", gen2, gen1)
	}
}

// --- Concurrent safety ---

func TestRoundManager_ConcurrentSubmit(t *testing.T) {
	rm, engine := newTestRoundManager(t)
	defer rm.Shutdown()

	engine.Join("Alice")
	engine.Join("Bob")

	outbound1, _ := rm.Connect("p01")
	rm.Connect("p02")

	// Submit from multiple goroutines concurrently.
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			rm.SubmitAction("p01", game.ActionMessage{
				Type:    "ACTION",
				Turn:    0,
				Actions: []game.Action{{Type: "pass"}},
			})
		}(i)
	}
	wg.Wait()

	// Drain events without blocking.
	var count int
	for {
		select {
		case <-outbound1:
			count++
		default:
			goto done
		}
	}
done:
	// At least one ACTION_ACCEPTED should have been sent.
	if count == 0 {
		t.Error("expected at least one event")
	}
}

// --- Stale-connection action gate (twserver/AGENTS §4.3) ---

func TestRun_DropsStaleGenerationAction(t *testing.T) {
	rm, engine := newTestRoundManager(t)
	defer rm.Shutdown()

	engine.Join("Alice") // player p01 in the engine

	// First connection becomes stale after the second register.
	_, staleGen, _ := rm.register("p01", false)
	// register returns the outbound channel and its generation; the
	// second call supersedes the first.
	current, curGen, _ := rm.register("p01", false)
	if curGen <= staleGen {
		t.Fatalf("expected generation to increase, got %d -> %d", staleGen, curGen)
	}

	// Stale action: invalid msg type — if it reached the engine it would be
	// rejected with an ERROR event on the CURRENT connection.
	rm.actionCh <- playerAction{
		playerID: "p01",
		msg:      game.ActionMessage{Type: "BOGUS", Turn: 0},
		gen:      staleGen,
	}

	select {
	case ev := <-current:
		if ev.Type == "ERROR" {
			t.Fatalf("stale-generation action was processed: %+v", ev)
		}
	case <-time.After(300 * time.Millisecond):
	}

	// Current-generation action must go through the engine and produce ERROR.
	rm.SubmitAction("p01", game.ActionMessage{Type: "BOGUS", Turn: 0})

	deadline := time.After(2 * time.Second)
	for {
		select {
		case ev := <-current:
			if ev.Type == "ERROR" {
				return // gate works: only the fresh generation was processed
			}
		case <-deadline:
			t.Fatal("fresh-generation action produced no ERROR event")
		}
	}
}

func TestSubmitAction_DropsClosedConnection(t *testing.T) {
	rm, engine := newTestRoundManager(t)
	engine.Join("Alice")

	gen := rm.ConnectBot("p01")
	rm.Disconnect("p01", gen)
	rm.Shutdown() // stop the loop so the queue check below is race-free

	rm.SubmitAction("p01", game.ActionMessage{Type: "ACTION", Turn: 0})

	select {
	case pa := <-rm.actionCh:
		t.Fatalf("action from closed connection was enqueued: %+v", pa)
	default:
	}
}

// --- Concurrent lifecycle transitions under -race (twserver/AGENTS §7) ---

func TestRoundManager_ConcurrentControlRace(t *testing.T) {
	rm, engine := newTestRoundManager(t)
	engine.Join("Alice")
	// Fixed temp dir: t.TempDir() must not be called from the racing
	// goroutines (one dir per call would leak; t must stay on the test
	// goroutine).
	raceResultsDir := t.TempDir()

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				rm.Pause()
				rm.Resume()
				rm.ConnectBot("p01")
				rm.SetResultsDir(raceResultsDir)
				rm.SetGameOverHandler(func() {})
				rm.SubmitAction("p01", game.ActionMessage{Type: "ACTION", Turn: 0})
				<-rm.Ready()
			}
		}(i)
	}

	time.Sleep(200 * time.Millisecond)
	rm.Stop()
	time.Sleep(20 * time.Millisecond)
	rm.Restart()
	time.Sleep(100 * time.Millisecond)
	rm.Stop()
	rm.Restart()
	time.Sleep(50 * time.Millisecond)

	close(stop)
	wg.Wait()
	rm.Shutdown()
}

// --- Per-player inbound cap (fairness of the shared action queue) ---

func TestSubmitAction_PerPlayerPendingCap(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 4,
		MaxTurns:   10,
		TurnDelay:  500 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
	// gameStarted is NOT closed: run() stays in the waiting phase and does
	// not drain actionCh, so queue occupancy is deterministic.
	rm := NewRoundManager(engine, make(chan struct{}))
	rm.SetResultsDir(t.TempDir())
	defer rm.Shutdown()

	outbound, _, _ := rm.register("p01", false)

	const overflow = 5
	for i := 0; i < defaultMaxPendingActions+overflow; i++ {
		rm.SubmitAction("p01", game.ActionMessage{Type: "ACTION", Turn: 0, Actions: []game.Action{{Type: "pass"}}})
	}

	if n := len(rm.actionCh); n != defaultMaxPendingActions {
		t.Errorf("expected %d queued actions, got %d", defaultMaxPendingActions, n)
	}

	// Every rejected action must still get an ERROR response.
	var errs int
	for len(outbound) > 0 {
		if ev := <-outbound; ev.Type == "ERROR" {
			errs++
		}
	}
	if errs != overflow {
		t.Errorf("expected %d ERROR responses, got %d", overflow, errs)
	}
}

// TestSubmitAction_PerPlayerCapSpansReconnects: the fairness cap belongs to
// the participant, not to one connection. A reconnect builds a fresh
// clientState, but the old connection's actions still sit in the queue (the
// pre-start loop never drains it — the same consumer-less state a pause
// produces). With per-connection counting every reconnect granted a fresh
// cap: repeated reconnects multiplied one player's share of the shared
// queue past its reservation and parked the sender in the blocking send.
func TestSubmitAction_PerPlayerCapSpansReconnects(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 4,
		MaxTurns:   10,
		TurnDelay:  500 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
	// gameStarted is NOT closed: run() stays in the waiting phase and does
	// not drain actionCh, so queue occupancy is deterministic.
	rm := NewRoundManager(engine, make(chan struct{}))
	rm.SetResultsDir(t.TempDir())
	defer rm.Shutdown()

	p, err := engine.Join("Reconnector")
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	rm.Connect(p.ID)

	for i := 0; i < defaultMaxPendingActions; i++ {
		rm.SubmitAction(p.ID, game.ActionMessage{Type: "ACTION", Turn: 0, Actions: []game.Action{{Type: "pass"}}})
	}
	if n := len(rm.actionCh); n != defaultMaxPendingActions {
		t.Fatalf("expected %d queued actions, got %d", defaultMaxPendingActions, n)
	}

	// Reconnect: the old generation's actions stay queued, so the cap must
	// still be exhausted for the new connection.
	outbound2, _ := rm.Connect(p.ID)
	done := make(chan struct{})
	go func() {
		defer close(done)
		rm.SubmitAction(p.ID, game.ActionMessage{Type: "ACTION", Turn: 0, Actions: []game.Action{{Type: "pass"}}})
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("SubmitAction blocked after a reconnect: the reconnect granted a fresh cap and the queue passed the fairness reservation")
	}

	if n := len(rm.actionCh); n != defaultMaxPendingActions {
		t.Errorf("reconnected submission must be rejected, not queued: queued=%d", n)
	}
	var sawOverflow bool
	for len(outbound2) > 0 {
		if ev := <-outbound2; ev.Type == "ERROR" && strings.Contains(ev.Message, "too many pending actions") {
			sawOverflow = true
		}
	}
	if !sawOverflow {
		t.Error("the rejected submission must get an ERROR response on the new connection")
	}
}

// TestSubmitAction_PendingCountDrainsAcrossGenerations: actions dropped by
// the generation gate must still release the participant's pending slot —
// otherwise the queue drains but the cap stays exhausted and the reconnected
// player is rejected for a game that is simply processing its backlog.
func TestSubmitAction_PendingCountDrainsAcrossGenerations(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 4,
		MaxTurns:   10,
		TurnDelay:  500 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
	gameStarted := make(chan struct{})
	rm := NewRoundManager(engine, gameStarted)
	rm.SetResultsDir(t.TempDir())
	defer rm.Shutdown()

	p, err := engine.Join("Flapper")
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	rm.Connect(p.ID)
	for i := 0; i < defaultMaxPendingActions; i++ {
		rm.SubmitAction(p.ID, game.ActionMessage{Type: "ACTION", Turn: 0, Actions: []game.Action{{Type: "pass"}}})
	}
	// Reconnect so every queued action is stale when the loop starts.
	rm.Connect(p.ID)

	close(gameStarted)
	<-rm.Ready()

	deadline := time.Now().Add(5 * time.Second)
	for {
		rm.mu.Lock()
		n := rm.pendingActions[p.ID]
		rm.mu.Unlock()
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pending count stuck at %d after reconnect: stale-generation drops must decrement it", n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// --- Pause / Resume turn clock ---

// TestPause_FreezesTurnClock: while paused the pending turn deadline must not
// fire and must not be carried over into the resumed game — after Resume the
// current turn still gets the window it had left. Previously the timer kept
// running during the pause and the turn resolved the moment the loop resumed,
// turning actions submitted during the pause into "stale turn" rejections.
func TestPause_FreezesTurnClock(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   10,
		TurnDelay:  1 * time.Second,
		Width:      10,
		Height:     10,
	})
	rm := NewRoundManager(engine, func() chan struct{} { c := make(chan struct{}); close(c); return c }())
	rm.SetResultsDir(t.TempDir())
	defer rm.Shutdown()

	if _, err := engine.Join("P1"); err != nil {
		t.Fatalf("join: %v", err)
	}
	rm.Connect("p01")

	<-rm.Ready()
	time.Sleep(200 * time.Millisecond) // consume part of turn 0's window

	rm.Pause()
	time.Sleep(1500 * time.Millisecond) // longer than the whole TurnDelay

	if turn := engine.Turn(); turn != 0 {
		t.Fatalf("turn advanced during pause (turn=%d)", turn)
	}

	rm.Resume()
	time.Sleep(100 * time.Millisecond)
	if turn := engine.Turn(); turn != 0 {
		t.Fatalf("turn resolved immediately after Resume — the pause did not freeze the deadline (turn=%d)", turn)
	}

	// The remaining ~800ms window must still expire normally.
	deadline := time.Now().Add(2 * time.Second)
	for engine.Turn() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if engine.Turn() == 0 {
		t.Fatal("turn did not resolve after the resumed deadline")
	}
}

// TestPause_QueuedActionsStayValid: an action submitted while paused is
// processed against the turn that was current when the pause began — the
// frozen clock keeps that turn open.
func TestPause_QueuedActionsStayValid(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   10,
		TurnDelay:  300 * time.Millisecond,
		Width:      10,
		Height:     10,
	})
	rm := NewRoundManager(engine, func() chan struct{} { c := make(chan struct{}); close(c); return c }())
	rm.SetResultsDir(t.TempDir())
	defer rm.Shutdown()

	if _, err := engine.Join("P1"); err != nil {
		t.Fatalf("join: %v", err)
	}
	outbound, _ := rm.Connect("p01")
	<-rm.Ready()

	rm.Pause()
	rm.SubmitAction("p01", game.ActionMessage{Type: "ACTION", Turn: 0, Actions: []game.Action{{Type: "pass"}}})
	time.Sleep(500 * time.Millisecond) // longer than the whole TurnDelay
	if turn := engine.Turn(); turn != 0 {
		t.Fatalf("turn advanced during pause (turn=%d)", turn)
	}
	rm.Resume()

	// The queued action must be accepted for turn 0, not rejected as stale.
	// After Resume the turn still has its deadline to serve, so
	// TURN_RESOLVED follows ACTION_ACCEPTED once that window expires; the
	// wait below is bounded well above TurnDelay.
	sawAccepted := false
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case ev := <-outbound:
			if ev.Type == "ACTION_ACCEPTED" {
				sawAccepted = true
			}
			if ev.Type == "TURN_RESOLVED" && ev.Turn == 0 && sawAccepted {
				return
			}
			if ev.Type == "ERROR" {
				t.Fatalf("action queued during pause rejected: %s", ev.Message)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("action queued during pause was never processed after Resume")
		}
	}
	t.Fatal("turn 0 was not resolved with the action queued during the pause")
}

// TestPause_HeartbeatKeepsClientsAlive: connected clients must keep receiving
// STILL_ALIVE while the match is paused, otherwise they disconnect on their
// own liveness timeout.
func TestPause_HeartbeatKeepsClientsAlive(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   10,
		TurnDelay:  10 * time.Second, // no turn resolution during the test
		Width:      10,
		Height:     10,
	})
	rm := NewRoundManager(engine, func() chan struct{} { c := make(chan struct{}); close(c); return c }())
	rm.SetResultsDir(t.TempDir())
	defer rm.Shutdown()

	if _, err := engine.Join("P1"); err != nil {
		t.Fatalf("join: %v", err)
	}
	outbound, _ := rm.Connect("p01")
	<-rm.Ready()

	rm.Pause()

	deadline := time.Now().Add(5 * time.Second) // heartbeat interval is 3s
	for time.Now().Before(deadline) {
		select {
		case ev := <-outbound:
			if ev.Type == "STILL_ALIVE" {
				rm.Resume()
				return
			}
		case <-time.After(100 * time.Millisecond):
		}
	}
	t.Fatal("no STILL_ALIVE heartbeat was sent while paused")
}

// --- Generation fence on disconnect ---

// TestDisconnect_GenerationFence: an action that entered actionCh from a
// connection which then died must never be attributed to the player's next
// connection. Previously Disconnect left rm.clients[playerID] in place with
// the same generation, so after a reconnect the run loop matched the stale
// queued action against the NEW clientState (identical generation) and
// submitted it to the engine on behalf of the dead connection.
func TestDisconnect_GenerationFence(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   10,
		TurnDelay:  10 * time.Second, // nothing resolves during the test
		Width:      10,
		Height:     10,
	})
	rm := NewRoundManager(engine, func() chan struct{} { c := make(chan struct{}); close(c); return c }())
	rm.SetResultsDir(t.TempDir())
	defer rm.Shutdown()

	if _, err := engine.Join("P1"); err != nil {
		t.Fatalf("join: %v", err)
	}
	_, gen1 := rm.Connect("p01")
	<-rm.Ready()

	// Pause the loop so the queued action is NOT processed before the
	// disconnect/reconnect cycle rewrites the client state.
	rm.Pause()

	rm.SubmitAction("p01", game.ActionMessage{
		Type: "ACTION", Turn: 0, Actions: []game.Action{{Type: "expand", Target: &game.Point{X: 5, Y: 5}}},
	})

	rm.Disconnect("p01", gen1)

	outbound2, gen2 := rm.Connect("p01")
	if gen2 == gen1 {
		t.Fatalf("reconnect must get a new generation (both are %d)", gen2)
	}

	rm.Resume()

	// The stale action must be dropped by the generation gate: the new
	// connection receives no ACTION_ACCEPTED/ERROR for it and the engine
	// never sees it.
	select {
	case ev := <-outbound2:
		if ev.Type == "ACTION_ACCEPTED" || ev.Type == "ERROR" {
			t.Fatalf("stale action from the dead connection was processed: %s (turn %d, %q)", ev.Type, ev.Turn, ev.Message)
		}
	case <-time.After(1200 * time.Millisecond):
	}
	if st := engine.Status(); st.PendingActions != 0 {
		t.Errorf("stale action reached the engine: pending=%d", st.PendingActions)
	}

	// The new connection must still work normally.
	rm.SubmitAction("p01", game.ActionMessage{Type: "ACTION", Turn: 0, Actions: []game.Action{{Type: "pass"}}})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case ev := <-outbound2:
			if ev.Type == "ACTION_ACCEPTED" {
				return
			}
			if ev.Type == "ERROR" {
				t.Fatalf("action from the live connection rejected: %s", ev.Message)
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("action from the live connection was never processed")
		}
	}
}

// --- Turn resolution driven by the run loop ---

// waitForCond polls cond until it holds or the deadline expires.
func waitForCond(t *testing.T, d time.Duration, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// nextEvent returns the next event from outbound, failing the test when
// nothing arrives within d (or the channel is closed).
func nextEvent(t *testing.T, outbound chan game.Event, d time.Duration) game.Event {
	t.Helper()
	select {
	case ev, ok := <-outbound:
		if !ok {
			t.Fatal("outbound channel closed while waiting for an event")
		}
		return ev
	case <-time.After(d):
		t.Fatal("timed out waiting for an event")
	}
	return game.Event{}
}

// TestRun_TimeoutResolvesTurn: with no actions submitted, the run loop's
// turn deadline must resolve the turn (players pass) and broadcast
// TURN_RESOLVED + OBSERVATION (twserver/AGENTS §5).
func TestRun_TimeoutResolvesTurn(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2, MaxTurns: 10, TurnDelay: 200 * time.Millisecond, Width: 20, Height: 20,
	})
	if _, err := engine.Join("Alice"); err != nil {
		t.Fatal(err)
	}
	rm := NewRoundManager(engine, func() chan struct{} { c := make(chan struct{}); close(c); return c }())
	defer rm.Shutdown()
	rm.SetResultsDir(t.TempDir())

	outbound, _ := rm.Connect("p01")
	// Drain the CONNECTED/OBSERVATION pair delivered at Connect.
	for len(outbound) > 0 {
		<-outbound
	}

	waitForCond(t, 3*time.Second, func() bool { return engine.Turn() >= 2 }, "two turns to resolve on timeout")

	// The engine recorded implicit passes for the idle turn...
	res := engine.ResultsForTurn(0)
	if len(res) != 1 || res[0].PlayerID != "p01" || !res[0].Accepted || res[0].Action.Type != "pass" {
		t.Errorf("turn 0 results = %+v, want one accepted implicit pass for p01", res)
	}

	// ...and the client saw TURN_RESOLVED followed by OBSERVATION for it.
	var sawResolved, sawObservation bool
collect:
	for i := 0; i < 20; i++ {
		select {
		case ev := <-outbound:
			if ev.Type == "TURN_RESOLVED" && ev.Turn == 0 {
				sawResolved = true
			}
			if ev.Type == "OBSERVATION" && sawResolved {
				sawObservation = true
				break collect
			}
		case <-time.After(time.Second):
			break collect
		}
	}
	if !sawResolved {
		t.Error("no TURN_RESOLVED event for turn 0")
	}
	if !sawObservation {
		t.Error("no OBSERVATION event after TURN_RESOLVED")
	}
}

// TestRun_DisconnectMidTurnStillResolves: a participant dropping after
// another has submitted must not stall the turn — the round still resolves
// on the deadline, the submitter's action is applied, the disconnected
// player resolves as a pass, and the surviving client gets TURN_RESOLVED.
func TestRun_DisconnectMidTurnStillResolves(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2, MaxTurns: 10, TurnDelay: 300 * time.Millisecond, Width: 20, Height: 20,
	})
	alice, err := engine.Join("Alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Join("Bob"); err != nil {
		t.Fatal(err)
	}
	rm := NewRoundManager(engine, func() chan struct{} { c := make(chan struct{}); close(c); return c }())
	defer rm.Shutdown()
	rm.SetResultsDir(t.TempDir())

	out1, _ := rm.Connect("p01")
	_, gen2 := rm.Connect("p02")
	for len(out1) > 0 {
		<-out1
	}

	target := game.Point{X: alice.X + 1, Y: alice.Y}
	rm.SubmitAction("p01", game.ActionMessage{
		Type: "ACTION", Turn: 0, Actions: []game.Action{{Type: "expand", Target: &target}},
	})

	// Mid-turn: Bob's connection drops before the deadline.
	rm.Disconnect("p02", gen2)

	waitForCond(t, 3*time.Second, func() bool { return engine.Turn() >= 1 }, "the turn to resolve on timeout")

	res := engine.ResultsForTurn(0)
	if len(res) != 2 {
		t.Fatalf("turn 0 results = %+v, want two entries", res)
	}
	var a, b game.Result
	for _, r := range res {
		if r.PlayerID == "p01" {
			a = r
		} else {
			b = r
		}
	}
	if !a.Accepted || a.Action.Type != "expand" {
		t.Errorf("p01 result = %+v, want accepted expand", a)
	}
	if !b.Accepted || b.Action.Type != "pass" {
		t.Errorf("p02 result = %+v, want accepted implicit pass", b)
	}

	// The surviving client still receives the turn verdict; the dropped
	// client's channel is closed.
	seenResolved := false
resolveEvents:
	for i := 0; i < 20 && !seenResolved; i++ {
		select {
		case ev := <-out1:
			if ev.Type == "TURN_RESOLVED" && ev.Turn == 0 {
				seenResolved = true
			}
		case <-time.After(time.Second):
			break resolveEvents
		}
	}
	if !seenResolved {
		t.Error("p01 never received TURN_RESOLVED for turn 0")
	}
}

// TestMatchStarted_MatchPaused: the read-only lifecycle flags the viewer
// classifies its Status from. They must follow the event loop
// not the registration window, and pause must stay match-scoped.
func TestMatchStarted_MatchPaused(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   10,
		TurnDelay:  1 * time.Second,
		Width:      10,
		Height:     10,
	})
	gameStarted := make(chan struct{})
	rm := NewRoundManager(engine, gameStarted)
	rm.SetResultsDir(t.TempDir())
	defer rm.Shutdown()

	if rm.MatchStarted() {
		t.Error("MatchStarted is true while the registration window is open")
	}
	if rm.MatchPaused() {
		t.Error("MatchPaused is true for a fresh match")
	}

	close(gameStarted)
	select {
	case <-rm.Ready():
	case <-time.After(3 * time.Second):
		t.Fatal("event loop never entered the main loop")
	}
	if !rm.MatchStarted() {
		t.Error("MatchStarted is false after the loop entered the match")
	}

	// A pause pressed inside the match is visible to the viewer.
	rm.Pause()
	if !rm.MatchPaused() {
		t.Error("MatchPaused is false after Pause")
	}
	rm.Resume()
	if rm.MatchPaused() {
		t.Error("MatchPaused is true after Resume")
	}

	// Tearing the match down clears the pause and puts the loop back in the
	// registration window, so the next match does not look already running.
	rm.Pause()
	rm.SetGameStarted(make(chan struct{}))
	rm.Stop()
	rm.Restart()
	if rm.MatchPaused() {
		t.Error("Restart kept a pause from the previous match")
	}
	if rm.MatchStarted() {
		t.Error("MatchStarted is true after Restart with a fresh registration window")
	}
}
