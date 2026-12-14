package server

import (
	"context"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"twserver/internal/game"
)

// clientState tracks per-player WebSocket connection state including a
// generation counter that invalidates stale connections on reconnect.
// The socket itself is owned by the WS handler in server.go: RoundManager
// only closes the outbound queue, and the handler's writer goroutine drains
// it, sends the close frame and closes the connection.
type clientState struct {
	outbound   chan game.Event
	generation int64
	closed     bool
	// bot marks players that have no WebSocket connection (built-in bots).
	// Events are not enqueued for them because nobody would drain the queue.
	bot bool
	// overflowLogged suppresses a log flood from a persistently flooding
	// client: the first rejection per connection generation is logged.
	overflowLogged bool
}

// RoundManager is the single authoritative coordinator for game rounds.
// It receives actions from WebSocket handlers, submits them to the engine,
// and broadcasts TURN_RESOLVED + OBSERVATION events to all connected clients.
//
// Architecture:
//   - One run() goroutine serialises all action processing and round resolution.
//   - The WS handler writes actions into one bounded inbound queue (actionCh,
//     sized by actionQueueCapacity: max(256, per-player cap × max_players))
//     instead of calling the engine directly. Every queued action is
//     stamped with the player's connection generation; run() drops actions whose
//     generation was superseded by a reconnect or whose connection was closed.
//   - The run() goroutine reads actions, calls engine.Submit() and queues
//     ACTION_ACCEPTED for the accepted ones. A turn resolves when its
//     turn_delay deadline fires — submissions never accelerate it — and
//     run() then broadcasts TURN_RESOLVED followed by OBSERVATION to every
//     connected client.
//
// Event ordering guarantee (per client):
//
//	ACTION_ACCEPTED → TURN_RESOLVED → OBSERVATION
//
// This is guaranteed because all events are queued from the single run() goroutine.
type RoundManager struct {
	engine *game.Engine

	// mu guards ALL mutable fields below (clients, ctx/cancel, gameStarted,
	// ready, paused, resultsDir, gameOverHandler). run() snapshots
	// what it needs under mu; no other goroutine touches them unlocked
	// (twserver/AGENTS §7). ctlCh is created once and never replaced, so
	// the run loop may read it without the lock.
	mu      sync.Mutex
	clients map[string]*clientState // playerID -> current clientState
	gen     int64                   // monotonically increasing generation counter

	actionCh chan playerAction // actions from WS handlers

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	gameStarted chan struct{} // closed when registration delay expires or game is manually started
	ready       chan struct{} // closed when run() enters the main loop (game is actually processing)
	readyOnce   sync.Once     // guards close(ready); reset whenever ready is recreated

	paused bool
	// loopRunning reports whether the current run() goroutine is alive.
	// A match that ended naturally leaves the loop exited while tokens
	// stay valid until StopGame — register must refuse such late
	// handshakes: an action for a dead loop sits in actionCh forever and
	// the per-player pending cap then rejects everything with "too many
	// pending actions" for a game that is simply over.
	loopRunning bool
	// ctlCh wakes the run loop when Pause/Resume changes the paused flag:
	// a blocked select must not sit through the whole turn deadline just
	// to notice the state change. Buffered size 1; senders use a
	// non-blocking ping (at most one state change is pending at a time).
	ctlCh chan struct{}

	resultsDir      string // directory for saving results files
	gameOverHandler func() // called when game ends (max turns) — triggers full server stop

	// bots supplies the bot bookkeeping (bot IDs + action history) for the
	// HTML results snapshot. Optional: a hand-built RoundManager without a
	// BotManager still writes the text table and a board-only snapshot.
	bots botBookkeeping

	// resultsSaved records that the CURRENT match already has its results
	// printed and saved by the game-over path (broadcastGameOver). StopGame
	// and Shutdown use it to add the same record for a match stopped before
	// its natural end without writing a second file. Restart
	// clears it together with the other match-scoped state.
	//
	// saveMu guards the whole "check the flag -> write the record -> keep the
	// flag" sequence, not just the flag: the write is file IO
	// so it must not run under mu, and without a dedicated lock two callers
	// (REST stop racing with a console quit, or a natural game over racing
	// with a stop) both see the flag clear and record the same match twice.
	// Order is saveMu -> mu; mu is never held while acquiring saveMu.
	saveMu       sync.Mutex
	resultsSaved bool

	// actionOutcome receives the FACTUAL verdict for every action: the
	// per-action Result produced at turn resolution (twserver/AGENTS §9)
	// plus message-level submit rejections. BotManager routes it into the
	// bot history for built-in bots; WS players receive the same
	// information as ERROR / TURN_RESOLVED events instead.
	actionOutcome func(playerID string, turn int, actionType string, accepted bool, reason string)

	maxPending int // per-player inbound action cap (0 -> defaultMaxPendingActions)

	// pendingActions counts, per participant, the actions sitting in the
	// inbound queue but not yet taken by run(). The cap is a property of the
	// participant, not of one connection: a reconnect creates a fresh
	// clientState, but the old connection's actions still occupy actionCh,
	// so counting per connection let repeated reconnects (a paused match
	// does not drain the queue at all) multiply one player's share past the
	// queue's reservation and park a sender in the blocking send. Every
	// popped action decrements — including ones dropped by the generation
	// gate — and the map is rebuilt when the match is torn down.
	pendingActions map[string]int

	// turnTimer is the current turn deadline timer. Only the run()
	// goroutine arms/stops it (armTurnTimer/stopTurnTimer); every re-arm
	// and the loop exit Stop() the previous timer — an unstopped timer
	// stays armed in the runtime heap until it fires.
	turnTimer *time.Timer

	// Test instrumentation: when recordTurnTimer is set (before the loop
	// is started or before gameStarted is closed), each Stop() of a turn
	// timer appends its result to turnTimerStops under rm.mu.
	recordTurnTimer bool
	turnTimerStops  []bool

	// Test instrumentation: when recordExitDefers is set (before the loop
	// is started), the loop-exit defers append their names to exitDefers
	// under rm.mu in execution order: "flag" for the loopRunning clear,
	// "done" for wg.Done. Tests pin the order — see
	// TestRun_ClearsLivenessFlagBeforeSignallingExit.
	recordExitDefers bool
	exitDefers       []string

	// Test instrumentation: faultBeforeTextWrite, when set before a save,
	// receives the freshly claimed text file right before its content is
	// written. Tests use it to force a post-claim write failure (closing
	// the file yields "file already closed") and observe the pair rollback.
	faultBeforeTextWrite func(textFile *os.File)

	// Test instrumentation: loopExitHook and resultsWriteHook, when set, run
	// at the two points their names describe (exitLoop between the
	// registration fence and the teardown; PrintResults right before the
	// first filesystem call of a results save). Both are read under rm.mu and
	// called without the lock, so a test may install or clear them while the
	// loop is live.
	loopExitHook     func()
	resultsWriteHook func()
}

type playerAction struct {
	playerID string
	msg      game.ActionMessage
	// gen is the connection generation at submission time; run() drops the
	// action if the player's current generation differs (stale connection).
	// Event replies go through rm.enqueue (client lookup by playerID), so
	// the action itself carries no channel.
	gen int64
}

// defaultMaxPendingActions bounds how many actions of ONE player may sit in
// the inbound queue unprocessed. A client exceeding it gets an ERROR per
// rejected action (the shared queue stays fair for everyone else); the
// first rejection per connection generation is logged.
const defaultMaxPendingActions = 8

// actionQueueCapacity sizes the shared inbound queue so the per-player
// fairness cap can never park a sender: every participant must be able to
// hold its full cap (maxPending per player) without the queue filling up.
// The per-player cap is accounted per participant across connection
// generations (pendingActions), so the reservation holds through reconnects.
// The old hardcoded 256 was unrelated to both constants — with
// max_players ≥ 33 the sum of the caps exceeded the queue, and one burst
// (or any action submitted while the match is paused: the event loop does
// not drain the queue during a pause) wedged a WS reader inside
// SubmitAction until its pong deadline dropped the connection. 256 stays
// as the floor for small rosters.
func actionQueueCapacity(maxPending, maxPlayers int) int {
	if n := maxPending * maxPlayers; n > 256 {
		return n
	}
	return 256
}

func NewRoundManager(engine *game.Engine, gameStarted chan struct{}) *RoundManager {
	ctx, cancel := context.WithCancel(context.Background())
	rm := &RoundManager{
		engine:         engine,
		clients:        make(map[string]*clientState),
		actionCh:       make(chan playerAction, actionQueueCapacity(defaultMaxPendingActions, engine.Config().MaxPlayers)),
		ctx:            ctx,
		cancel:         cancel,
		gameStarted:    gameStarted,
		ready:          make(chan struct{}),
		ctlCh:          make(chan struct{}, 1),
		resultsDir:     DefaultResultsDir,
		maxPending:     defaultMaxPendingActions,
		pendingActions: make(map[string]int),
	}
	// The loop is about to start: register must accept registrations from
	// the first moment the manager exists (set before launching the
	// goroutine — nothing can observe the manager yet; run() clears the
	// flag on every exit path).
	rm.loopRunning = true
	rm.wg.Add(1)
	go rm.run()
	return rm
}

// --- Synchronised accessors (all guarded by rm.mu, twserver/AGENTS §7) ---

// loopContext returns the current event-loop context.
func (rm *RoundManager) loopContext() context.Context {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	return rm.ctx
}

// setLoopContext installs a fresh context for the event loop (Restart/Reset).
func (rm *RoundManager) setLoopContext(ctx context.Context, cancel context.CancelFunc) {
	rm.mu.Lock()
	rm.ctx = ctx
	rm.cancel = cancel
	rm.mu.Unlock()
}

// cancelLoopContext cancels the current event-loop context.
func (rm *RoundManager) cancelLoopContext() {
	rm.mu.Lock()
	if rm.cancel != nil {
		rm.cancel()
	}
	rm.mu.Unlock()
}

// gameStartedCh returns the current game-start signal channel.
func (rm *RoundManager) gameStartedCh() chan struct{} {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	return rm.gameStarted
}

// signalReady closes the ready channel once when run() enters its main loop.
// Once-guarded: a second run() (Restart) must not close an already-closed
// ready channel, and the reset of ready/readyOnce happens under rm.mu too.
func (rm *RoundManager) signalReady() {
	rm.mu.Lock()
	rm.readyOnce.Do(func() { close(rm.ready) })
	rm.mu.Unlock()
}

// SetResultsDir sets the directory where results files are saved.
func (rm *RoundManager) SetResultsDir(dir string) {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	rm.resultsDir = dir
}

// SetBotBookkeeping wires the bot manager whose IDs and action history go
// into the HTML results snapshot. Wire it once at construction; the results
// writer reads it under rm.mu.
func (rm *RoundManager) SetBotBookkeeping(b botBookkeeping) {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	rm.bots = b
}

// SetGameOverHandler sets the callback called when the game ends naturally.
func (rm *RoundManager) SetGameOverHandler(h func()) {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	rm.gameOverHandler = h
}

// SetActionOutcome registers the callback that receives the factual engine
// verdict for actions (twserver/AGENTS §9). Called from run() outside rm.mu;
// the handler must do its own synchronization.
func (rm *RoundManager) SetActionOutcome(h func(playerID string, turn int, actionType string, accepted bool, reason string)) {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	rm.actionOutcome = h
}

// reportOutcome invokes the action-outcome handler (if set) outside rm.mu.
func (rm *RoundManager) reportOutcome(playerID string, turn int, actionType string, accepted bool, reason string) {
	rm.mu.Lock()
	h := rm.actionOutcome
	rm.mu.Unlock()
	if h != nil {
		h(playerID, turn, actionType, accepted, reason)
	}
}

// Connect registers a new WebSocket connection for a player.
// If the player already has a connection, the old one is invalidated
// (its generation is superseded). Returns the outbound event channel
// that the WS writer goroutine reads from.
func (rm *RoundManager) Connect(playerID string) (chan game.Event, int64) {
	ch, gen, ok := rm.register(playerID, false)
	if !ok {
		// The event loop is gone (natural game over awaiting StopGame):
		// the caller must drop the connection instead of feeding a queue
		// nobody reads.
		return nil, 0
	}

	// Send CONNECTED and initial OBSERVATION.
	rm.enqueue(playerID, game.Event{
		Type:    "CONNECTED",
		Message: "connected to Territory Wars",
	})
	if observation, err := rm.engine.Observation(playerID); err == nil {
		rm.enqueue(playerID, game.Event{
			Type:        "OBSERVATION",
			Turn:        observation.Turn,
			Observation: observation,
		})
	}

	return ch, gen
}

// ConnectBot registers a built-in bot player that has no WebSocket connection.
// Bots submit actions through the inbound action queue and never read
// events, so nothing is enqueued for them.
// ConnectBot registers a built-in bot (no WebSocket) and returns its
// connection generation.
func (rm *RoundManager) ConnectBot(playerID string) int64 {
	_, gen, _ := rm.register(playerID, true)
	return gen
}

// register performs the shared connection bookkeeping: it invalidates a
// previous connection for the same player and installs the new client state.
// register installs the clientState under rm.mu and returns the outbound
// channel together with the generation stamped into it. Callers must use
// this generation for Disconnect/DisconnectAndForget: reading it back
// afterwards is racy — a concurrent reconnect replaces the entry and the
// stale handler would then evict the live connection.
func (rm *RoundManager) register(playerID string, bot bool) (chan game.Event, int64, bool) {
	rm.mu.Lock()

	// The event loop is the only consumer of actionCh. After a natural
	// game over it has exited (StopGame tears the match down later), so
	// a registration landing here would never be served — refuse it.
	if !rm.loopRunning {
		rm.mu.Unlock()
		return nil, 0, false
	}

	// Invalidate old connection if one exists (reconnect).
	if old := rm.clients[playerID]; old != nil && !old.closed {
		old.closed = true
		// Close the old outbound channel so its writer goroutine exits.
		close(old.outbound)
		rm.gen++
	}

	gen := rm.gen

	ch := make(chan game.Event, 256)
	rm.clients[playerID] = &clientState{
		outbound:   ch,
		generation: gen,
		closed:     false,
		bot:        bot,
	}
	rm.mu.Unlock()

	return ch, gen, true
}

// Disconnect marks a connection as closed. If this is still the current
// connection for the player (generation match), the channel is closed.
// Stale connections are silently ignored.
// Disconnect fences the generation and reports whether the caller still
// owns the player's connection state: true when the given generation is
// the player's current connection — including when the server already
// tore that connection down (cleanupAll wiped the map, or enqueue
// overflow closed the entry) — false only when a newer connection
// superseded it. The WS handler defers SetConnected(false) behind this
// return: a stale handler whose player already reconnected gets false
// and must leave that state alone (same fence as
// DisconnectAndForget), but a handler whose connection
// the server itself closed must still clear the engine connected flag
// (after a natural game over every external player stayed
// "connected" in the viewer, Observation.players and the leaderboard).
func (rm *RoundManager) Disconnect(playerID string, gen int64) bool {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	cs := rm.clients[playerID]
	if cs == nil {
		// cleanupAll wiped the client map (natural game over, StopGame,
		// or the run() exit) and no reconnect replaced the
		// entry: the teardown was server-initiated, the flag belongs to
		// this handler.
		return true
	}
	if cs.generation != gen {
		// Superseded by a reconnect — the live connection owns the
		// player state now.
		return false
	}
	if !cs.closed {
		cs.closed = true
		close(cs.outbound)
		// Fence the generation: entries are intentionally kept in rm.clients
		// (run() validates actions against them), so without bumping rm.gen a
		// later Connect would hand the new clientState the SAME generation and
		// actions from the dead connection still sitting in actionCh would pass
		// the generation gate and be attributed to the new client.
		// Do NOT delete from rm.clients — the run() loop checks
		// rm.clients[pa.playerID] to validate actions. If the entry
		// is removed, subsequent actions from this playerID are silently
		// dropped. The entry stays so reconnect via Connect() works
		// and the run() loop can still see the player.
		rm.gen++
	}
	// Generation still current even when the entry was already closed: that
	// close was server-initiated for this very connection (enqueue overflow,
	// §16.6) — nobody else owns the flag.
	return true
}

// Forget drops the connection bookkeeping of a player that no longer exists
// in the engine (registration rollback). Unlike Disconnect it deletes the
// entry: any action that still arrives for this playerID must be dropped by
// run() rather than attributed to a live client (twserver/AGENTS §4.3).
func (rm *RoundManager) Forget(playerID string) {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	cs := rm.clients[playerID]
	if cs == nil {
		return
	}
	if !cs.closed {
		cs.closed = true
		close(cs.outbound)
	}
	delete(rm.clients, playerID)
	// Fence the generation: a registration for the same playerID must never
	// inherit this connection's generation. Engine IDs are monotonic now,
	// so this is defence in depth rather than the primary
	// guard it was when IDs were reused after RemovePlayer.
	rm.gen++
}

// enqueue sends an event to a player's outbound channel. If the channel
// is full, the player is disconnected.
func (rm *RoundManager) enqueue(playerID string, event game.Event) {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	cs := rm.clients[playerID]
	if cs == nil || cs.closed {
		return
	}
	// Bots never read their outbound queue — skip enqueueing events for them.
	if cs.bot {
		return
	}
	select {
	case cs.outbound <- event:
	default:
		// Queue full — disconnect this player. Fence the generation like
		// Disconnect does: the kept entry must not let a reconnect inherit
		// this connection's generation.
		cs.closed = true
		close(cs.outbound)
		rm.gen++
	}
}

// run is the single event-loop goroutine. It processes actions, monitors
// turn resolution, and broadcasts events.
// armTurnTimer stops the previous turn deadline timer and arms a new one
// for d. Every re-arm in the run loop goes through it so no turn timer is
// ever left armed in the runtime heap after the loop has moved on
// Only the run() goroutine calls it.
func (rm *RoundManager) armTurnTimer(d time.Duration) <-chan time.Time {
	rm.stopTurnTimer()
	rm.turnTimer = time.NewTimer(d)
	return rm.turnTimer.C
}

// rearmTurnDelay picks the wait for a turn whose deadline fired without the
// engine resolving it. With the current lifecycle that fire is unreachable
// (the timer is armed on the refreshed round clock, so the window has always
// elapsed) — this is a safety barrier for a future change to the round-clock
// lifecycle, and its normal answer is the remainder of the engine round
// clock. An empty roster is the degenerate case: ResolveExpiredTurn refuses
// to resolve when there are no players and never sets game over, so the
// remainder is always 0 and a zero-length timer fires again immediately —
// the loop would burn a core until the operator stops the match. Idle at the
// normal turn cadence instead. StartGame refuses to start an empty match,
// so this only covers a roster that emptied while the loop was running.
func (rm *RoundManager) rearmTurnDelay() time.Duration {
	if len(rm.engine.Players()) == 0 {
		if d := rm.engine.Config().TurnDelay; d > 0 {
			return d
		}
		return time.Second
	}
	return rm.engine.RemainingTurnWindow()
}

// stopTurnTimer stops the current turn deadline timer. The Stop() result
// is recorded when instrumentation is enabled (tests): true means the
// timer was still armed and got removed from the runtime heap.
func (rm *RoundManager) stopTurnTimer() {
	if rm.turnTimer == nil {
		return
	}
	wasArmed := rm.turnTimer.Stop()
	rm.turnTimer = nil
	if rm.recordTurnTimer {
		rm.mu.Lock()
		rm.turnTimerStops = append(rm.turnTimerStops, wasArmed)
		rm.mu.Unlock()
	}
}

func (rm *RoundManager) run() {
	// The loop is the only consumer of actionCh: clear the liveness flag
	// on every exit path, whatever caused the exit (register refuses
	// late WS handshakes once it is false; NewRoundManager/Restart set
	// it before launching this goroutine). The clear is redundant on
	// normal exits (exitLoop already cleared it) and covers a panicking
	// exit, but it runs unconditionally — so its position below matters.
	//
	// Defer order matters (LIFO): BOTH the turn-timer stop and the
	// loopRunning clear must run BEFORE wg.Done releases wg.Wait.
	// turnTimer is owned by exactly one run() at a time, and Restart
	// re-opens registration (loopRunning = true) for the next match right
	// after that wait: a flag clear landing after wg.Done could close
	// registration for the whole next match (see
	// TestRun_ClearsLivenessFlagBeforeSignallingExit). Whatever exit path
	// the loop takes, the last armed turn timer must be stopped — until
	// Go 1.23 an unstopped timer stays in the runtime timer heap until it
	// fires.
	defer func() {
		if rm.recordExitDefers {
			rm.mu.Lock()
			rm.exitDefers = append(rm.exitDefers, "done")
			rm.mu.Unlock()
		}
		rm.wg.Done()
	}()
	defer func() {
		rm.mu.Lock()
		rm.loopRunning = false
		if rm.recordExitDefers {
			rm.exitDefers = append(rm.exitDefers, "flag")
		}
		rm.mu.Unlock()
	}()
	defer rm.stopTurnTimer()

	// Track the last resolved turn to avoid re-broadcasting.
	lastResolvedTurn := -1

	// Monitor turn resolution.
	var turnSignal <-chan struct{}
	currentTurn, signalCh := rm.engine.TurnSignal()
	turnSignal = signalCh

	// Timeout: nil means no timeout is active.
	var timeoutCh <-chan time.Time

	// Heartbeat ticker — broadcast STILL_ALIVE every 3s so clients
	// know the server is alive even when no turns are resolving.
	// This must be created BEFORE the gameStarted wait so idle clients
	// don't time out while waiting for the game to start.
	heartbeat := time.NewTicker(3 * time.Second)
	defer heartbeat.Stop()

	// Snapshot the loop context and game-start signal once. run() is the only
	// consumer; Stop/Reset/Restart replace the fields under rm.mu strictly
	// between wg.Wait() and a new run() goroutine, so the snapshot is stable.
	ctx := rm.loopContext()
	gameStarted := rm.gameStartedCh()

	// Wait for registration delay to expire before allowing the first turn.
	// Also listen for ctx cancellation so Stop() can unblock this.
	// Include heartbeat so idle clients don't time out while waiting.
	for {
		select {
		case <-gameStarted:
			goto mainLoop
		case <-ctx.Done():
			// Stop/Shutdown during the registration window: like every
			// other run() exit this one must close the outbound queues.
			// The WS writer goroutines own the sockets and release them
			// only after their queue is closed and drained, so returning
			// without cleanupAll left connections hanging until the pong
			// deadline (wsPongWait) — a console quit in this window only
			// looked clean because os.Exit killed the process.
			rm.exitLoop()
			return
		case <-heartbeat.C:
			// Broadcast STILL_ALIVE to all connected clients (waiting for game start).
			players := rm.engine.Leaderboard()
			for _, p := range players {
				rm.enqueue(p.ID, game.Event{
					Type:    "STILL_ALIVE",
					Message: "server alive",
				})
			}
		}
	}
mainLoop:

	// Signal that the main loop has started — game is actually processing now.
	rm.signalReady()

	// Arm the turn timer immediately and restart the engine round clock: a
	// turn must resolve after TurnDelay even if nobody submits an action
	// (idle players pass). Waiting for the first action before arming would
	// deadlock a game whose clients never act (twserver AGENTS §5).
	rm.engine.BeginRound()
	timeoutCh = rm.armTurnTimer(rm.engine.Config().TurnDelay)

	for {
		rm.mu.Lock()
		paused := rm.paused
		rm.mu.Unlock()

		if paused {
			// Pause freezes the turn clock (twserver/AGENTS §4): the pending
			// turn deadline is stopped and dropped, and the engine round
			// clock is shifted by the pause duration on resume, so the turn
			// still gets its remaining window and actions queued during
			// the pause stay valid for the still-current turn instead of
			// arriving stale into an immediately resolved turn.
			// Heartbeats keep connected clients from timing out while
			// paused.
			rm.stopTurnTimer() // Stop it, do not just forget it
			timeoutCh = nil
			pauseStart := time.Now()

		pauseWait:
			for {
				select {
				case <-ctx.Done():
					// Forced stop (StopGame/Shutdown): tokens are already invalid and
					// connections are closed by the caller — no game-over broadcast.
					rm.exitLoop()
					return
				case <-rm.ctlCh:
					rm.mu.Lock()
					stillPaused := rm.paused
					rm.mu.Unlock()
					if stillPaused {
						continue // spurious wake-up
					}
					// Resumed: re-arm the deadline with the time the current
					// turn had left when the pause began.
					remaining := rm.engine.ResumeRoundClock(time.Since(pauseStart))
					timeoutCh = rm.armTurnTimer(remaining)
					break pauseWait
				case <-heartbeat.C:
					// Broadcast STILL_ALIVE so clients survive the pause.
					players := rm.engine.Leaderboard()
					for _, p := range players {
						rm.enqueue(p.ID, game.Event{
							Type:    "STILL_ALIVE",
							Message: "server alive",
						})
					}
				}
			}
			continue
		}

		select {
		case <-ctx.Done():
			// Forced stop (StopGame/Shutdown): tokens are already invalid and
			// connections are closed by the caller — no game-over broadcast.
			rm.exitLoop()
			return

		case <-rm.ctlCh:
			// Pause/Resume state changed: re-evaluate at the top of the
			// loop. Without this case a Pause arriving while the loop is
			// blocked below would only take effect when the turn deadline
			// fires — the pause would not freeze anything.
			continue

		case pa := <-rm.actionCh:
			// actionCh is created in NewRoundManager and never closed —
			// this receive cannot yield ok==false. A bare return here on
			// a hypothetical close would skip cleanupAll and leave every
			// WS writer goroutine blocked on a queue nobody drains.

			// Check if this player's connection is still valid: the action is
			// dropped when the connection was closed or when a reconnect
			// superseded its generation (stale connection protection,
			// twserver/AGENTS §4.3). The pending count is per participant,
			// so it decrements for every popped action — including the ones
			// the generation gate drops.
			rm.mu.Lock()
			if rm.pendingActions[pa.playerID] > 0 {
				rm.pendingActions[pa.playerID]-- // action leaves the inbound queue
			}
			cs := rm.clients[pa.playerID]
			if cs == nil || cs.closed || cs.generation != pa.gen {
				rm.mu.Unlock()
				continue
			}
			rm.mu.Unlock()

			// Submit action to engine.
			result := rm.engine.Submit(pa.playerID, pa.msg)

			if result.RejectError != nil {
				rm.enqueue(pa.playerID, game.Event{
					Type:    "ERROR",
					Turn:    result.Turn,
					Message: result.RejectError.Error(),
				})
				// Message-level rejection (stale turn, duplicate submit,
				// ...): no Result will ever be produced for it, so report
				// the verdict here. Actions that pass this gate get their
				// factual per-action Result at resolution (see
				// broadcastResolvedTurn).
				actionType := ""
				if len(pa.msg.Actions) == 1 {
					actionType = pa.msg.Actions[0].Type
				}
				rm.reportOutcome(pa.playerID, result.Turn, actionType, false, result.RejectError.Error())
				continue
			}

			// Send ACTION_ACCEPTED — the message entered the current turn's
			// queue; the per-action outcome is decided at resolution.
			rm.enqueue(pa.playerID, game.Event{
				Type: "ACTION_ACCEPTED",
				Turn: result.Turn,
			})

			// Deliberately no "did the last action resolve the turn?" check
			// here: a turn is resolved only when its TurnDelay deadline fires
			// (case <-timeoutCh below). turn_delay is the turn period, so the
			// participant that submits first does not accelerate the match and
			// the others keep their whole window.

		case _, ok := <-turnSignal:
			// The engine signals resolution by CLOSING the channel, so a
			// firing here is always that close (ok==false — a closed
			// channel never carries values, making any ok==true branch
			// and any "drain" unreachable). Every resolution
			// is executed by run() itself and each resolution site
			// re-fetches the (turn, signal) pair immediately, so this
			// case only re-syncs the pair; TURN_RESOLVED broadcasts
			// happen at the resolution sites.
			if !ok {
				currentTurn, signalCh = rm.engine.TurnSignal()
				turnSignal = signalCh
			}
			continue

		case <-timeoutCh:
			// Timeout expired — resolve the turn.
			resolved := rm.engine.ResolveExpiredTurn()
			if resolved {
				resolvedTurn := currentTurn
				if resolvedTurn > lastResolvedTurn {
					rm.broadcastResolvedTurn(resolvedTurn)
					lastResolvedTurn = resolvedTurn
				}

				if rm.engine.IsGameOver() {
					rm.broadcastGameOver()
					rm.exitLoop()
					return
				}

				// Get the next turn's signal channel.
				currentTurn, signalCh = rm.engine.TurnSignal()
				turnSignal = signalCh

				// Start timeout for the new turn.
				timeoutCh = rm.armTurnTimer(rm.engine.Config().TurnDelay)
			} else {
				// Safety barrier, not a reachable path with the current
				// lifecycle: the timer is only armed with a full TurnDelay
				// after roundStarted was refreshed, or with the exact
				// remainder after Resume, and a Go timer never fires before
				// its deadline — so the window has always elapsed here and
				// ResolveExpiredTurn returns true. Kept in case the round
				// clock lifecycle ever changes: re-arming with a full
				// TurnDelay on an early fire would stretch the turn to up
				// to two TurnDelays.
				timeoutCh = rm.armTurnTimer(rm.rearmTurnDelay())
			}

		case <-heartbeat.C:
			// Broadcast STILL_ALIVE to all connected clients (during game).
			players := rm.engine.Leaderboard()
			for _, p := range players {
				rm.enqueue(p.ID, game.Event{
					Type:    "STILL_ALIVE",
					Message: "server alive",
				})
			}
		}
	}
}

func (rm *RoundManager) broadcastResolvedTurn(resolvedTurn int) {
	results := rm.engine.ResultsForTurn(resolvedTurn)
	players := rm.engine.Leaderboard()

	// Factual per-action verdicts of this turn feed the bot history
	// (BotManager filters to its own bots; twserver/AGENTS §9).
	for _, res := range results {
		rm.reportOutcome(res.PlayerID, res.Turn, res.Action.Type, res.Accepted, res.Reason)
	}

	for _, player := range players {
		rm.enqueue(player.ID, game.Event{
			Type:    "TURN_RESOLVED",
			Turn:    resolvedTurn,
			Results: results,
		})
		if observation, err := rm.engine.Observation(player.ID); err == nil {
			rm.enqueue(player.ID, game.Event{
				Type:        "OBSERVATION",
				Turn:        observation.Turn,
				Observation: observation,
			})
		}
	}
}

func (rm *RoundManager) broadcastGameOver() {
	// Enqueue GAME_OVER before touching the filesystem. The event loop is
	// the only sender and StopGame waits for it under s.mu, so a slow or
	// hung results directory would otherwise delay the end-of-match event
	// for every client and freeze everything that needs s.mu behind
	// StopGame (twserver AGENTS §5: long operations must not block the
	// game loop). The one-record-per-match claim is taken under saveMu in
	// recordResults, so a game over racing with a stop still cannot record
	// the match twice — only the order of the two steps changed.
	players := rm.engine.Leaderboard()
	for _, player := range players {
		rm.enqueue(player.ID, game.Event{
			Type:    "GAME_OVER",
			Message: "game has ended",
		})
	}

	// Print results to stdout and record that this match is saved, so a
	// later StopGame does not write the same match twice.
	rm.recordResults()

	// Call the game over handler (e.g., prompt for Enter to stop).
	// The handler may block on console input or call back into Stop()/StopGame,
	// which waits for this very goroutine — so it must run on its own goroutine.
	rm.mu.Lock()
	handler := rm.gameOverHandler
	rm.mu.Unlock()
	if handler != nil {
		go handler()
	}
}

// resultsText renders the results tables. One rendering is shared by stdout
// and the record file. ok=false when no players are registered.
func (rm *RoundManager) resultsText() (string, bool) {
	lb := rm.engine.Leaderboard()
	if len(lb) == 0 {
		return "", false
	}

	st := rm.engine.Status()

	var sb strings.Builder
	sb.WriteString("\n=== Game Results ===\n")
	// Turns actually resolved by the engine (engine.turn only advances on
	// resolution), so a match stopped early shows fewer than the configured
	// maximum instead of looking like a finished game.
	sb.WriteString(fmt.Sprintf("Turns played: %d of %d\n", st.Turn, st.MaxTurns))
	gameOver := "no"
	if st.GameOver {
		gameOver = "yes"
	}
	sb.WriteString(fmt.Sprintf("Game over: %s\n\n", gameOver))
	sb.WriteString(fmt.Sprintf("%-4s %-20s %-8s %-8s %-10s\n", "Rank", "Name", "Territory", "Score", "Alive"))
	sb.WriteString(strings.Repeat("-", 55) + "\n")
	for i, p := range lb {
		alive := "yes"
		if p.Eliminated {
			alive = "no"
		}
		sb.WriteString(fmt.Sprintf("%-4d %-20s %-8d %-8d %-10s\n", i+1, p.Name, p.Territory, p.Score, alive))
	}

	// Second table sorted by name.
	sb.WriteString("\n=== Results by Name ===\n")
	sb.WriteString(fmt.Sprintf("%-20s %-8s %-8s %-8s %-10s\n", "Name", "Territory", "Score", "Mark", "Alive"))
	sb.WriteString(strings.Repeat("-", 55) + "\n")
	names := make([]game.PublicPlayer, len(lb))
	copy(names, lb)
	sort.Slice(names, func(i, j int) bool { return names[i].Name < names[j].Name })
	cfg := rm.engine.Config()
	for _, p := range names {
		alive := "yes"
		if p.Eliminated {
			alive = "no"
		}
		sb.WriteString(fmt.Sprintf("%-20s %-8d %-8d %-8d %-10s\n", p.Name, p.Territory, p.Score, cfg.Mark(p.Territory), alive))
	}
	sb.WriteString("\n")
	return sb.String(), true
}

// PrintResults prints the leaderboard to stdout and saves to a file.
// Single implementation of the printed results table: the
// game-over save and the console "results" command share it, so the
// operator always sees the same columns (Territory, Score, Mark).
//
// Callers that must honour the one-record-per-match contract go through
// recordResults (save paths) or ShowResults (console): calling PrintResults
// directly mints a new record per invocation and races the other save
// paths inside uniqueResultsPair.
//
// The error reports whether the TEXT record made it to disk — that is the
// record the results directory is consumed through. A snapshot failure does
// not invalidate it and returns nil.
func (rm *RoundManager) PrintResults() error {
	text, ok := rm.resultsText()
	if !ok {
		return nil
	}

	fmt.Print(text)

	rm.mu.Lock()
	resultsDir := rm.resultsDir
	bots := rm.bots
	writeHook := rm.resultsWriteHook
	rm.mu.Unlock()

	// One timestamp for the whole record: the text table and the HTML
	// snapshot of the viewer page belong to the same match.
	// Seconds matter — with the old minute granularity two matches ending
	// in the same minute overwrote each other's record.
	stamp := resultsTimestamp()
	if writeHook != nil {
		writeHook()
	}
	if err := os.MkdirAll(resultsDir, 0755); err != nil {
		log.Printf("Warning: failed to create results dir %s: %v", resultsDir, err)
		return fmt.Errorf("create results dir: %w", err)
	}

	// The pair is claimed in one step so the two names of one match always
	// carry the same counter suffix, even when another server process saves
	// into the same results directory in the same second.
	textFile, htmlFile, err := uniqueResultsPair(resultsDir, stamp)
	if err != nil {
		log.Printf("Warning: failed to create results files: %v", err)
		return fmt.Errorf("create results files: %w", err)
	}
	textPath := textFile.Name()
	htmlPath := htmlFile.Name()
	if rm.faultBeforeTextWrite != nil {
		rm.faultBeforeTextWrite(textFile)
	}
	if _, err := textFile.WriteString(text); err != nil {
		_ = textFile.Close()
		_ = htmlFile.Close()
		// The text record did not make it: roll back the whole claimed
		// pair, the same rollback uniqueResultsPair documents — both names
		// were created by this call (O_EXCL), so removing them deletes only
		// our own claim. Leaving a zero-byte txt behind would pair it with
		// nothing while the retried save takes the next suffix.
		_ = os.Remove(htmlPath)
		_ = os.Remove(textPath)
		log.Printf("Warning: failed to save results to %s: %v", textPath, err)
		return fmt.Errorf("write %s: %w", textPath, err)
	}
	if err := textFile.Close(); err != nil {
		log.Printf("Warning: failed to close results file %s: %v", textPath, err)
	}
	log.Printf("Results saved to %s", textPath)

	// HTML snapshot: the viewer page with the state frozen at save time, so
	// the finished match can be reviewed later without a running server.
	// A snapshot failure never invalidates the text record above.
	// The phase is fixed to "stopped" rather than derived: this record only
	// ever describes a match that has ended — naturally, or because the
	// operator stopped it — while the coordinator's live flags describe
	// whatever loop happens to be running at save time.
	state, entries := snapshotStateAndHistory(rm.engine, bots, PhaseStopped)
	page, err := renderSnapshotHTML(state, entries)
	if err != nil {
		_ = htmlFile.Close()
		// The name was claimed with the pair; with no page to put into it,
		// remove it so the record degrades to text-only.
		_ = os.Remove(htmlPath)
		log.Printf("Warning: failed to render results snapshot: %v", err)
		return nil
	}
	if _, err := htmlFile.Write(page); err != nil {
		_ = htmlFile.Close()
		_ = os.Remove(htmlPath)
		log.Printf("Warning: failed to save results snapshot to %s: %v", htmlPath, err)
		return nil
	}
	if err := htmlFile.Close(); err != nil {
		log.Printf("Warning: failed to close results snapshot file %s: %v", htmlPath, err)
	}
	log.Printf("Results snapshot saved to %s", htmlPath)
	return nil
}

// ShowResults is the console "results" entry point: the table always
// reaches stdout, but the record file goes through the shared save
// contract — recordResults claims the one-record-per-match flag under
// saveMu, so repeated presses no longer mint a file per keypress and
// cannot race the game over/stop saves inside uniqueResultsPair.
// When the match was already recorded (by this command or
// the game over/stop path) only the table is printed again — and a save
// that FAILED also prints only once: PrintResults puts the table on stdout
// before any file IO, so the fallback print below must not repeat it.
//
// Only a finished match is recorded: resultsSaved is
// match-scoped, so a `results` press during the match used to claim the
// flag with a partial table and the real end-of-match record was never
// written — the results directory then held one file saying
// "Game over: no". The table itself stays available at any time.
func (rm *RoundManager) ShowResults() {
	if rm.engine.IsGameOver() {
		if recorded, printed := rm.recordResults(); recorded || printed {
			return // the table already reached stdout through PrintResults
		}
	}
	if text, ok := rm.resultsText(); ok {
		fmt.Print(text)
	}
}

// recordResults writes the results record of the current match at most once.
// saveMu makes the flag check, the file write and the flag
// update one critical section: StopGame, Shutdown and the natural game-over
// path can otherwise all observe "not saved yet" while the first of them is
// still doing the IO, and one match ends up with two or three records.
//
// The flag is claimed before the write, so a second caller cannot slip in
// behind the first one's IO; if the write fails the claim is released again
// and the match can still be recorded by a later stop.
//
// Returns (recorded, printed): recorded is true when this call was the one
// that recorded the match; printed reports that PrintResults already sent
// the table to stdout — it prints before any file IO, so a failed record
// must not make a console caller print the table a second time.
func (rm *RoundManager) recordResults() (recorded, printed bool) {
	rm.saveMu.Lock()
	defer rm.saveMu.Unlock()

	rm.mu.Lock()
	claimed := !rm.resultsSaved
	if claimed {
		rm.resultsSaved = true
	}
	rm.mu.Unlock()

	if !claimed {
		return false, false
	}
	// PrintResults prints the table before the first file call, so once it
	// is entered the stdout copy is already out.
	if err := rm.PrintResults(); err != nil {
		rm.mu.Lock()
		rm.resultsSaved = false
		rm.mu.Unlock()
		return false, true
	}
	return true, true
}

// exitLoop ends the event loop in the only safe order: fence registrations
// first (loopRunning=false makes register refuse), then tear the
// connections down. The reverse order — cleanupAll while the flag is still
// true, the deferred clear afterwards — left a window on natural game over:
// a WS handshake that had passed the engine's game-over gate could still
// register into the map the loop had just wiped, producing an orphan whose
// queues nobody reads until its pong deadline (120 s).
func (rm *RoundManager) exitLoop() {
	rm.mu.Lock()
	rm.loopRunning = false
	hook := rm.loopExitHook
	rm.mu.Unlock()
	if hook != nil {
		hook()
	}
	rm.cleanupAll()
}

func (rm *RoundManager) cleanupAll() {
	rm.mu.Lock()
	defer rm.mu.Unlock()

	// Close all outbound queues. Do NOT close the sockets here: the WS
	// writer goroutine owns the socket — it drains the queued events
	// (including the GAME_OVER enqueued by broadcastGameOver just before
	// this call), sends the close frame and only then the connection is
	// closed (server.go). Closing here discarded the pending GAME_OVER
	// and left clients with an abnormal 1006 close.
	// On the Stop path no GAME_OVER is queued — clients get
	// "unauthorized" on reconnect because tokens were invalidated by Stop().
	for _, cs := range rm.clients {
		if !cs.closed {
			cs.closed = true
			close(cs.outbound)
		}
	}
	rm.clients = make(map[string]*clientState)
	// Match-scoped too: actions left in actionCh when the loop exits are
	// never popped. Their per-participant counts must not leak into the
	// next match and eat its fairness cap, and the entries themselves must
	// not leak either: the queue is bounded and sized for exactly one
	// match's counted sends (actionQueueCapacity = cap × max_players), so
	// stale entries would park the next match's senders inside
	// SubmitAction's send until the new loop drains them.
drainActionQueue:
	for {
		select {
		case <-rm.actionCh:
		default:
			break drainActionQueue
		}
	}
	rm.pendingActions = make(map[string]int)
	// Fence the generation so actions queued by the old connections can
	// never match the generation of clients registered after the wipe
	rm.gen++
}

// DisconnectAndForget drops a pre-start participant entirely: the outbound
// channel is closed, the clientState entry is deleted (not kept as in
// Disconnect) and the generation is fenced. Returns true only when the
// given generation is still the current one — a stale handler must never
// evict a player who already reconnected.
func (rm *RoundManager) DisconnectAndForget(playerID string, gen int64) bool {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	cs := rm.clients[playerID]
	if cs == nil || cs.generation != gen || cs.closed {
		return false
	}
	cs.closed = true
	close(cs.outbound)
	rm.gen++
	delete(rm.clients, playerID)
	return true
}

// DropConnection closes the current connection of a participant and removes
// its clientState entry, without requiring the connection generation.
// DisconnectAndForget needs the generation the WS handler captured at Connect;
// the operator-facing removal endpoint has no such handle, so it fences rm.gen
// instead. The consequence is the same fence in the other direction: the
// closing handler's deferred cleanup finds no entry, DisconnectAndForget
// returns false and the player is not removed twice. Player IDs
// are never reused (§3 rule 7), so the deleted entry cannot be picked up by a
// later participant either. Returns false when the player has no connection
// registered (registered through /join but never opened a WebSocket).
func (rm *RoundManager) DropConnection(playerID string) bool {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	cs := rm.clients[playerID]
	if cs == nil {
		return false
	}
	if !cs.closed {
		cs.closed = true
		// The writer goroutine drains this queue, sends the close frame and
		// closes the socket (§4 rule 5) — the reader in the WS handler wakes
		// up and the handler finishes normally.
		close(cs.outbound)
	}
	rm.gen++
	delete(rm.clients, playerID)
	return true
}

// SubmitAction sends an action to the event loop for processing.
// The WS handler calls this instead of engine.Submit() directly. The action
// is stamped with the player's current connection generation; run() drops it
// if a reconnect or disconnect supersedes that generation. The fairness cap
// is counted per participant across generations (pendingActions), so a
// reconnect cannot refresh the cap while the old connection's actions still
// sit in the queue.
func (rm *RoundManager) SubmitAction(playerID string, msg game.ActionMessage) {
	rm.mu.Lock()
	cs := rm.clients[playerID]
	if cs == nil || cs.closed {
		rm.mu.Unlock()
		return // connection already gone — run() would drop it anyway
	}
	gen := cs.generation
	ctx := rm.ctx
	maxPending := rm.maxPending
	if maxPending <= 0 {
		maxPending = defaultMaxPendingActions
	}
	if rm.pendingActions[playerID] >= maxPending {
		// Per-player fairness cap: the shared inbound queue must not be
		// occupied by one flooding client. Reject with ERROR (every action
		// gets a response) and log only the first rejection per connection.
		first := !cs.overflowLogged
		cs.overflowLogged = true
		rm.mu.Unlock()
		if first {
			log.Printf("player %s exceeded %d unprocessed actions — further actions rejected until the queue drains", playerID, maxPending)
		}
		rm.enqueue(playerID, game.Event{
			Type:    "ERROR",
			Turn:    msg.Turn,
			Message: "too many pending actions — wait for the current turn to resolve",
		})
		actionType := ""
		if len(msg.Actions) == 1 {
			actionType = msg.Actions[0].Type
		}
		rm.reportOutcome(playerID, msg.Turn, actionType, false, "too many pending actions")
		return
	}
	rm.pendingActions[playerID]++
	rm.mu.Unlock()

	select {
	case rm.actionCh <- playerAction{
		playerID: playerID,
		msg:      msg,
		gen:      gen,
	}:
	case <-ctx.Done():
	}
}

// Stop halts the event loop and waits for it to exit.
// Used by the "stop" command to fully halt turn processing.
func (rm *RoundManager) Stop() {
	rm.cancelLoopContext()
	rm.wg.Wait()
}

// SaveResultsOnStop records the outcome of a match that ends without the
// natural game-over path — StopGame or a console quit while turns were still
// being played. Any stop of a running match has to leave the same results
// record as a match that finished on its own.
//
// It is a no-op when the match never entered the main loop (stopping during
// registration would save an untouched board) or when this match's results
// have already been saved. Call it after Stop()/Shutdown (the run loop can
// then no longer reach broadcastGameOver concurrently) and before the engine
// is reset. Returns true when a results file was written.
func (rm *RoundManager) SaveResultsOnStop() bool {
	rm.mu.Lock()
	running := false
	select {
	case <-rm.ready:
		running = true
	default:
	}
	rm.mu.Unlock()

	if !running {
		return false
	}
	// One critical section for check + write + flag: StopGame
	// and Shutdown may run concurrently, and the write is file IO.
	// The stdout copy is the console's concern (ShowResults), not the
	// stop path's: only the record matters here.
	recorded, _ := rm.recordResults()
	return recorded
}

// Restart creates a fresh context and restarts the event loop.
// Must be called only after Stop (the previous run() goroutine must have
// exited) — otherwise two loops would process the same engine.
func (rm *RoundManager) Restart() {
	ctx, cancel := context.WithCancel(context.Background())
	rm.setLoopContext(ctx, cancel)
	rm.mu.Lock()
	// Pause is match-scoped: StopGame tears the match down
	// so a pause from the previous match must not freeze the next one.
	// The new run() reads this flag on its first iteration.
	rm.paused = false
	// Results are match-scoped too: the next match has to produce its own
	// results file, whether it ends naturally or is stopped.
	rm.resultsSaved = false
	// Fresh ready channel with the Once re-armed: the closing run() must be
	// able to signal the new loop, and a stale close must never panic.
	rm.ready = make(chan struct{})
	rm.readyOnce = sync.Once{}
	// The new loop is about to start: re-open registration (run() clears
	// the flag when it exits).
	rm.loopRunning = true
	rm.mu.Unlock()
	rm.wg.Add(1)
	go rm.run()
}

// Shutdown gracefully stops the Round Manager.
func (rm *RoundManager) Shutdown() {
	rm.cancelLoopContext()
	rm.wg.Wait()
}

// ClearPause drops a pause left over from the registration window so a new
// match always starts running. Pause is match-scoped: Restart
// performs the same reset when the previous match is torn down, but a
// `pause` pressed while the server waits for the first start had no reset —
// the event loop entered the match already paused, froze before turn 0 and
// waited for a Resume nobody knew to send.
func (rm *RoundManager) ClearPause() {
	rm.mu.Lock()
	rm.paused = false
	rm.mu.Unlock()
}

// Pause stops the event loop from processing actions and advancing turns.
// Clients can still connect, but no turns will resolve until Resume is called.
func (rm *RoundManager) Pause() {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	if !rm.paused {
		rm.paused = true
		// Wake the run loop: a select blocked on the turn deadline must
		// not run the whole window just to notice the pause.
		rm.wakeLoopLocked()
	}
}

// Resume unblocks the event loop so it resumes processing actions and turns.
func (rm *RoundManager) Resume() {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	if rm.paused {
		rm.paused = false
		rm.wakeLoopLocked()
	}
}

// wakeLoopLocked pings the run loop's control channel. Callers hold rm.mu.
// The channel is buffered (1) and the flag can only flip once per consumed
// ping, so a full channel means the pending wake-up already covers this
// state change.
func (rm *RoundManager) wakeLoopLocked() {
	select {
	case rm.ctlCh <- struct{}{}:
	default:
	}
}

// SetGameStarted replaces the gameStarted channel.
// Used to keep Server.gameStarted and RoundManager.gameStarted in sync.
func (rm *RoundManager) SetGameStarted(ch chan struct{}) {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	select {
	case <-rm.gameStarted:
	default:
		close(rm.gameStarted)
	}
	rm.gameStarted = ch
}

// Ready returns the channel that is closed when the run() loop enters the
// main processing loop. Used by StartGame() to wait until the game is
// actually processing before returning success.
func (rm *RoundManager) Ready() <-chan struct{} {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	return rm.ready
}

// MatchStarted reports whether the event loop has entered the main
// processing loop, i.e. the match is really running rather than waiting in
// the registration window. It is the viewer's "Waiting" vs "Playing"
// discriminator (twserver/AGENTS §9) — a read-only peek at `ready` under
// mu, the same way SaveResultsOnStop reads it.
func (rm *RoundManager) MatchStarted() bool {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	select {
	case <-rm.ready:
		return true
	default:
		return false
	}
}

// MatchPaused reports whether the operator paused the match. Read-only part
// of the same viewer-facing lifecycle contract; pause stays match-scoped,
// so this is false again after Restart.
func (rm *RoundManager) MatchPaused() bool {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	return rm.paused
}
