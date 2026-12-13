package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"twserver/internal/game"
)

type Server struct {
	engine     *game.Engine
	rounds     *RoundManager
	botManager *BotManager
	viewer     *Viewer
	config     *GameConfig

	// mu guards the lifecycle fields below (gameStarted, shutdownCtx,
	// shutdownCancel) and serializes StartGame/StopGame.
	// Entry points are concurrent by design — HTTP handlers, the console
	// goroutine and the game-over handler — and without this lock two
	// racing StartGame calls could double-close gameStarted (panic) and an
	// interleaved Stop/Stop/Restart/Restart could leave two run() loops
	// over one engine (twserver/AGENTS §4, §7). All waits performed under
	// mu are bounded, so the lock is never held indefinitely.
	mu             sync.Mutex
	shutdownCtx    context.Context
	shutdownCancel context.CancelFunc
	gameStarted    chan struct{}
	// stdinClosed is set by the console loop when stdin reaches EOF or is
	// not readable at all. The game-over handler uses it to decide whether
	// waiting for Enter makes sense: with no stdin there is nobody to press
	// it, so the game is stopped immediately (twserver/AGENTS §15.5).
	stdinClosed bool
	// shutdownHook is registered by the process owner (cmd/server) and run
	// by the console "quit" after Server.Shutdown and before os.Exit: it
	// drains the HTTP server and closes the log file, so a quit no longer
	// cuts in-flight HTTP/SSE requests mid-response.
	shutdownHook func()
}

// SetShutdownHook registers a function the console "quit" runs after
// Server.Shutdown and before the process exits. cmd/server uses it to call
// http.Server.Shutdown (bounded drain) and close the log file.
func (s *Server) SetShutdownHook(h func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.shutdownHook = h
}

// runShutdownHook invokes the registered shutdown hook, if any. Called by
// the console quit after Server.Shutdown has released s.mu.
func (s *Server) runShutdownHook() {
	s.mu.Lock()
	hook := s.shutdownHook
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
}

// maxRequestBodyBytes bounds the body of every HTTP request
// (twserver/AGENTS §5 rule 4; api-spec "Общие положения": the body limit
// is global, not per-endpoint). Join reads it while decoding; the
// body-less console endpoints wrap it so a future handler change cannot
// silently drop the limit.
const maxRequestBodyBytes = 4096

// New creates a minimal Server without configuration: no bots, no
// results/log directories from config, no game over handler, no viewer
// monitoring. It exists for tests; every production startup path goes
// through NewWithConfig (main.go uses DefaultConfig when no config file
// is given), so the production behavior never diverges from the
// configured one.
func New(e *game.Engine) *Server {
	ctx, cancel := context.WithCancel(context.Background())
	gameStarted := make(chan struct{})
	rm := NewRoundManager(e, gameStarted)
	bm := NewBotManager(e, rm, nil)
	rm.SetBotBookkeeping(bm)
	// The coordinator, not the engine, knows whether the match is running
	// and whether it is paused — the viewer asks it through matchLifecycle.
	v := NewViewer(e, bm, rm)

	return &Server{
		engine:         e,
		rounds:         rm,
		botManager:     bm,
		viewer:         v,
		shutdownCtx:    ctx,
		shutdownCancel: cancel,
		gameStarted:    gameStarted,
	}
}

// NewWithConfig creates a Server with full configuration, including bot setup.
// Bots are NOT started here — they are started on demand via Start().
func NewWithConfig(e *game.Engine, cfg *GameConfig) *Server {
	ctx, cancel := context.WithCancel(context.Background())

	gameStarted := make(chan struct{})
	rm := NewRoundManager(e, gameStarted)
	// Both startup paths in main.go now always carry a results directory
	// (LoadConfig / DefaultConfig), so the RoundManager default only remains
	// as the floor for a hand-built config: results are never switched off
	// by configuration.
	if rd := cfg.ResultsDir; rd != "" {
		rm.SetResultsDir(rd)
	}

	// Bot agents are rebuilt from config on every match start (see
	// BotManager.SetAgentFactory), so no strategy state crosses matches.
	// The startup call below only validates the bot settings early:
	// LoadConfig already validated the config; a hand-built invalid one
	// is logged and results in no bots rather than a silent surprise.
	if _, err := BuildBotList(cfg); err != nil {
		log.Printf("Bot setup failed, starting without bots: %v", err)
	}

	bm := NewBotManager(e, rm, nil)
	bm.SetAgentFactory(func() ([]PlayerAgent, error) { return BuildBotList(cfg) })
	rm.SetBotBookkeeping(bm)
	if d, err := time.ParseDuration(cfg.BotDecisionTimeout); err == nil && d > 0 {
		bm.SetDecisionTimeout(d)
	}
	v := NewViewer(e, bm, rm)
	if d, err := time.ParseDuration(cfg.ViewerUpdateInterval); err == nil && d > 0 {
		v.SetUpdateInterval(d)
	}

	s := &Server{
		engine:         e,
		rounds:         rm,
		botManager:     bm,
		viewer:         v,
		config:         cfg,
		shutdownCtx:    ctx,
		shutdownCancel: cancel,
		gameStarted:    gameStarted,
	}

	// Game over: the server waits for Enter to stop the GAME (twserver/AGENTS
	// §15.5). Enter runs StopGame — clients are disconnected, tokens
	// invalidated, registration reopens — and the server process keeps
	// running in the waiting-for-start state, so the wording must not promise
	// to stop the process.
	// The Console goroutine is the sole stdin owner, so this handler must NOT
	// read stdin itself — a second bufio.Scanner on os.Stdin would steal
	// bytes from the console loop and the Enter press would reach neither
	// reader reliably. The console loop turns Enter into StopGame; if stdin
	// is closed (headless run, redirected /dev/null) nobody can press it and
	// the game is stopped right away.
	rm.SetGameOverHandler(func() {
		if s.stdinIsClosed() {
			log.Printf("Game over. Console stdin is closed — stopping the game.")
			s.StopGame()
			log.Printf("Game stopped. Waiting for start.")
			return
		}
		log.Printf("Game over. Press Enter to stop the game — the server will switch to waiting for the next match.")
	})

	v.StartMonitoring(ctx)

	return s
}

// Shutdown gracefully stops the Round Manager and all components.
//
// The whole sequence runs under s.mu, like every other lifecycle entry
// (StartGame/StopGame): Shutdown reads s.shutdownCancel and tears the round
// loop down, while a concurrent StopGame recreates the shutdown context and
// calls rounds.Restart(). Without serialization, a console `quit` racing with
// POST /api/v1/stop could read the old cancel and then run rounds.Shutdown()
// after StopGame's Restart — a live HTTP server with a dead event loop, and a
// later StartGame would wait the full Ready() timeout and report success over
// a dead loop. Every wait below is bounded (bot loops and the
// run loop react to context cancellation), so the lock is held only briefly.
//
// The event loop goes down FIRST, before the bots: a bot loop
// blocks in RoundManager.SubmitAction waiting for the shared inbound queue,
// and while the match is paused that queue is not drained at all. With a
// match larger than the queue (256 slots), the surplus bots are parked in
// that send, so botManager.Shutdown's wg.Wait would wait forever for bots
// that only its own cancellation cannot release — cancelling the loop context
// first is what lets every blocked SubmitAction return.
func (s *Server) Shutdown() {
	s.mu.Lock()
	defer s.mu.Unlock()

	cancel := s.shutdownCancel
	cancel()
	// Quitting through the console while a match is running is also a game
	// stop, so it has to leave a results record before the process exits
	// Shutdown() first brings the run loop down, so no
	// broadcastGameOver can race with this save.
	s.rounds.Shutdown()
	s.rounds.SaveResultsOnStop()
	s.botManager.Shutdown()
}

// Stop stops the game — invalidates all tokens, disconnects clients, resets state.
// Clients reconnecting with old tokens get "unauthorized"; after max_retries they exit.
func (s *Server) Stop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isLocalhost(r.RemoteAddr) {
		http.Error(w, "forbidden — console commands allowed from localhost only", http.StatusForbidden)
		return
	}
	if !limitBody(w, r) {
		return
	}
	log.Printf("Game stopped via /api/v1/stop — invalidating tokens and disconnecting clients")
	s.StopGame()
	writeJSON(w, http.StatusOK, map[string]string{"status": "game stopped"})
}

// StopGame performs the full game stop sequence: invalidates tokens, disconnects
// clients, resets engine state, shuts down bots, and restarts the round manager.
// Used by both the API handler and the console command.
//
// The whole sequence runs under s.mu: a concurrent StopGame (or a StopGame
// racing with StartGame) must never interleave Stop/Restart calls, otherwise
// two run() loops would process the same engine (twserver/AGENTS §4, §7).
func (s *Server) StopGame() {
	s.mu.Lock()
	defer s.mu.Unlock()

	// 0. Invalidate all tokens so reconnecting clients get "unauthorized".
	s.engine.ClearTokens()

	// 1. Close all WS connections (no GAME_OVER needed — clients exit on reconnect auth failure).
	s.rounds.cleanupAll()

	// 2. Cancel shutdown context to stop Viewer monitoring goroutine.
	s.shutdownCancel()

	// 3. Stop the RoundManager event loop.
	s.rounds.Stop()

	// 3b. A match stopped before its natural end must leave the same results
	// record as one that finished on its own. Safe here: the run
	// loop is down, the engine has not been reset yet, and a match that ended
	// naturally has already been saved by broadcastGameOver.
	s.rounds.SaveResultsOnStop()

	// 4. Reset engine state. Reset also clears the stopped flag and the
	// reserved names — step 8 repeats the flag part to make the intent of
	// this sequence explicit.
	s.engine.Reset()

	// 5. Clear players and recreate gameStarted channel.
	s.engine.ClearPlayers()
	s.resetGameStartedLocked()

	// 6. Shutdown old bots.
	s.botManager.Shutdown()
	s.botManager.ResetContext()

	// 7. Restart the RoundManager event loop.
	s.rounds.Restart()

	// 8. Allow new player registrations.
	s.engine.ResetStopped()

	// 9. Recreate shutdown context and restart Viewer monitoring.
	ctx, cancel := context.WithCancel(context.Background())
	s.shutdownCtx = ctx
	s.shutdownCancel = cancel
	if s.viewer != nil {
		s.viewer.StartMonitoring(ctx)
		// The match is gone and registration is open again: tell the page it
		// is back in the "Waiting" phase instead of leaving the finished
		// match on screen until the next tick.
		s.viewer.NotifyChange()
	}
}

// PauseHTTP handles POST /api/v1/pause — stops the event loop from processing actions.
func (s *Server) PauseHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
		return
	}
	if !isLocalhost(r.RemoteAddr) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden — console commands allowed from localhost only"})
		return
	}
	if !limitBody(w, r) {
		return
	}
	s.Pause()
	writeJSON(w, http.StatusOK, map[string]string{"status": "game paused"})
}

// ResumeHTTP handles POST /api/v1/resume — unblocks the event loop.
func (s *Server) ResumeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
		return
	}
	if !isLocalhost(r.RemoteAddr) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden — console commands allowed from localhost only"})
		return
	}
	if !limitBody(w, r) {
		return
	}
	s.Resume()
	writeJSON(w, http.StatusOK, map[string]string{"status": "game resumed"})
}

// RemoveHTTP handles POST /api/v1/remove — the operator drops a registered
// participant while the registration window is open: its connection is closed
// and the registration itself is undone (slot, token and spawn cell released).
// That is the same policy a WebSocket disconnect applies in that window
// (twserver/AGENTS §15.7) triggered from the outside, so no second
// removal mechanism appears: DropConnection and Engine.RemovePlayer are the
// very calls the WS handler already makes.
//
// A match that has started is never touched: during a match a participant is
// kept on purpose — territory, score and the chance to reconnect survive — so
// removing one there would break the reconnect contract the clients rely on
//
// The removal also reserves the participant's name for the rest of the match
// A dropped client that reconnects and re-joins under the same
// name gets a fatal 409, so an accidentally launched copy cannot sneak back
// in. The reservation is lifted by the full restart behind stop.
func (s *Server) RemoveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
		return
	}
	if !isLocalhost(r.RemoteAddr) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden — console commands allowed from localhost only"})
		return
	}
	if !limitBody(w, r) {
		return
	}
	var req struct {
		PlayerID string `json:"player_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	id := strings.TrimSpace(req.PlayerID)
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "player_id is required"})
		return
	}

	// The window check and the removal are atomic under s.mu: StartGame counts
	// human players and spawns bots under the same lock, so a participant
	// cannot be removed halfway through the start (same rule as the WS
	// handler's deferred cleanup).
	s.mu.Lock()
	if s.gameHasStartedLocked() {
		s.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "game already started — players can be removed only before the start",
		})
		return
	}
	p := s.engine.Players()[id]
	if p == nil {
		s.mu.Unlock()
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown player " + id})
		return
	}
	// DropConnection first: closing the outbound queue makes the WS writer
	// send the close frame, and the handler's deferred cleanup then finds no
	// clientState entry, so DisconnectAndForget returns false and the player
	// is not removed a second time.
	connected := s.rounds.DropConnection(id)
	// The reserved-name variant: the operator's removal closes the name for
	// the rest of the match, so the dropped client's reconnect re-join gets
	// a fatal 409 instead of registering a fresh player under the same
	// name.
	s.engine.RemovePlayerReserved(id)
	s.mu.Unlock()

	// The removal resolves no turn, so without this the client would stay on
	// the viewer page until the next viewer_update_interval tick.
	s.viewer.NotifyChange()

	log.Printf("Player %s (%s) removed by the operator before the game started — registration removed", p.ID, p.Name)
	writeJSON(w, http.StatusOK, map[string]any{
		"status":       "player removed",
		"player_id":    p.ID,
		"disconnected": connected,
	})
}

// Pause stops the event loop from processing actions and advancing turns.
func (s *Server) Pause() {
	s.rounds.Pause()
	// Pause resolves no turn, so the monitoring loop would keep showing the
	// old phase until the next updateInterval tick.
	s.viewer.NotifyChange()
}

// Resume unblocks the event loop to resume processing.
func (s *Server) Resume() {
	s.rounds.Resume()
	s.viewer.NotifyChange()
}

// resetGameStartedLocked performs the channel swap. Callers must hold s.mu.
func (s *Server) resetGameStartedLocked() {
	ch := make(chan struct{})
	s.rounds.SetGameStarted(ch)
	s.gameStarted = ch
}

// markStdinClosed records that stdin reached EOF, i.e. no console command or
// Enter can ever arrive. Called by the console loop before it exits.
func (s *Server) markStdinClosed() {
	s.mu.Lock()
	s.stdinClosed = true
	s.mu.Unlock()
}

// stdinIsClosed reports whether the console has given up on stdin.
func (s *Server) stdinIsClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stdinClosed
}

// GetViewer returns the Viewer instance, or nil if not configured.
func (s *Server) GetViewer() *Viewer {
	return s.viewer
}

// GetBotManager returns the BotManager instance, or nil if not configured.
func (s *Server) GetBotManager() *BotManager {
	return s.botManager
}

// canStartGame reports whether a game may be started from a user entry
// point (console or /api/v1/start). Starting a match that nobody plays is
// pointless: the turn loop would only burn max_turns with everyone passing.
// A match is startable when the engine already has participants (registered
// humans or bots from a previous round) or when bots are enabled and will
// be spawned to fill the slots by StartGame.
func (s *Server) canStartGame() error {
	if len(s.engine.Players()) > 0 {
		return nil
	}
	if s.config != nil && s.config.BotsEnabled && s.config.MaxPlayers > 0 {
		return nil
	}
	return errors.New("cannot start: no players registered")
}

// gameHasStarted reports whether StartGame already closed the gameStarted
// channel. The check runs under s.mu because StartGame/StopGame replace or
// close the channel under the same lock.
func (s *Server) gameHasStarted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gameHasStartedLocked()
}

// gameHasStartedLocked is gameHasStarted for callers already holding s.mu.
func (s *Server) gameHasStartedLocked() bool {
	select {
	case <-s.gameStarted:
		return true
	default:
		return false
	}
}

// StartGame manually starts the game (unblocks the registration delay).
// Results:
//   - (true, nil)  — this call started the match;
//   - (false, nil) — the match is already running;
//   - (false, err) — the match cannot be started, e.g. it has already
//     finished. A finished match must be stopped first (console Enter or
//     /api/v1/stop), which resets engine state, tokens and connections.
//     Reopening registration on a finished match would advertise a "live"
//     game that rejects every action with "game is over".
//
// Also spawns bots to fill remaining player slots, and does so before
// gameStarted is closed: the round loop wakes on that channel, signals
// ready and arms the first turn, so a participant registered later can miss
// turn 0. A pause left over from the registration window is
// cleared here — pause is match-scoped.
//
// Runs under s.mu so the check-and-close of gameStarted is atomic (two
// racing callers must not both close it — double close panics) and bots
// cannot be spawned halfway through a concurrent StopGame. Every wait
// below is bounded, so the lock is held for at most a few seconds.
func (s *Server) StartGame() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Whatever the outcome, the viewer's phase may have changed (waiting →
	// playing, or the "already running" answer on a finished match), and no
	// turn has been resolved to wake the monitoring loop.
	defer s.viewer.NotifyChange()

	select {
	case <-s.gameStarted:
		if s.engine.IsGameOver() {
			return false, errors.New("game is over — stop the match before starting a new one")
		}
		s.engine.ResetStopped()
		return false, nil
	default:
		s.engine.ResetStopped()

		// Pause is match-scoped: a pause pressed in the registration
		// window must not be carried into the match that is starting
		// (see RoundManager.ClearPause).
		s.rounds.ClearPause()

		// Spawn bots to fill remaining player slots BEFORE the start
		// signal is released: closing gameStarted wakes the round loop,
		// which signals ready and arms the first turn, so a participant
		// registered afterwards can miss turn 0 entirely — the loop may
		// resolve it while StartBotsOnDemand is still joining players
		// (measured: at ready time only 2..11 of 21 bots were registered).
		// Bots register through engine.Join/RoundManager.ConnectBot, which
		// do not require the start signal, so this order costs nothing
		if s.config != nil {
			humanCount := s.botManager.HumanPlayerCount()
			botCount := s.config.MaxPlayers - humanCount
			if botCount > 0 && s.config.BotsEnabled {
				log.Printf("Starting %d bots (human players: %d, max: %d)", botCount, humanCount, s.config.MaxPlayers)
				if err := s.botManager.StartBotsOnDemand(botCount); err != nil {
					log.Printf("Warning: failed to start bots: %v", err)
				}
			}
		}

		// Final roster check under the same s.mu that fences the WS
		// disconnect cleanup: canStartGame is answered outside this lock,
		// so the last participant can drop (or every bot spawn can be
		// skipped — reserved names from operator removals) between that
		// answer and here. Starting an empty match would leave the turn
		// loop spinning: ResolveExpiredTurn refuses to resolve with no
		// players, game over never fires, and the expired turn timer is
		// re-armed with a zero window — a busy loop until StopGame.
		if len(s.engine.Players()) == 0 {
			return false, errors.New("cannot start: no players registered")
		}

		close(s.gameStarted)

		// Wait for round manager to enter the main loop (game is actually processing).
		// Stoppable timer — see the note above.
		readyTimer := time.NewTimer(5 * time.Second)
		defer readyTimer.Stop()
		select {
		case <-s.rounds.Ready():
			return true, nil
		case <-readyTimer.C:
			log.Printf("Warning: round manager ready timeout")
			return true, nil
		}
	}
}

var upgrader = websocket.Upgrader{
	ReadBufferSize:  4096,
	WriteBufferSize: 4096,
	CheckOrigin:     func(r *http.Request) bool { return true },
}

// Health reports that the server process is alive. The request method is
// deliberately not checked: monitors and launcher scripts poll this endpoint
// with whatever method they have at hand, and api-spec §2 documents that any
// method on this path answers the same 200. The state-changing
// and read-only API endpoints do check their method (§4-§8).
func (s *Server) Health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) Join(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// Registration window (twserver/AGENTS §15): new participants are
	// admitted only before the match starts. Once StartGame closed
	// gameStarted, /join stays closed until the match is stopped (a
	// finished match must be stopped before a new one starts)
	// which recreates the channel. Bots spawned by StartGame register
	// through engine.Join directly and are not affected.
	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)).Decode(&req); err != nil {
		// A name over the §3 limit always exceeds the body cap, so the
		// decode fails before the explicit check below can run. Report
		// that case as a name-length problem, not as malformed input
		// ("invalid JSON" was misleading).
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": fmt.Sprintf("request body too large — player name must be at most %d bytes", game.MaxNameBytes),
			})
			return
		}
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	name := strings.TrimSpace(req.Name)
	// api-spec §3: name is at most MaxNameBytes. Checked here for the
	// plain 400 status; engine.Join enforces the same rule for every
	// other path (built-in bots), so it cannot be bypassed.
	if len(name) > game.MaxNameBytes {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": fmt.Sprintf("player name is too long (max %d bytes)", game.MaxNameBytes),
		})
		return
	}
	// The started check and the registration run under one s.mu hold
	// (the body is already decoded — s.mu is never held across network
	// IO): StartGame counts humans and spawns bots under the same lock
	// before closing gameStarted, so a player cannot slip into the
	// roster halfway through the start.
	s.mu.Lock()
	if s.gameHasStartedLocked() {
		s.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "game already started — new players can join only before the start",
		})
		return
	}
	p, err := s.engine.Join(name)
	if err != nil {
		s.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	s.mu.Unlock()
	// Registration of a participant belongs in the match trail the log has
	// to restore (twserver/AGENTS §12). The name is safe to print: engine.Join
	// rejects control characters.
	log.Printf("Player %s (%s) registered", p.ID, p.Name)
	writeJSON(w, http.StatusCreated, map[string]any{"player_id": p.ID, "token": p.Token, "websocket_url": "/ws"})
}

func (s *Server) Start(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isLocalhost(r.RemoteAddr) {
		http.Error(w, "forbidden — console commands allowed from localhost only", http.StatusForbidden)
		return
	}
	if !limitBody(w, r) {
		return
	}
	if err := s.canStartGame(); err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	started, err := s.StartGame()
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	if started {
		log.Printf("Game started manually via /api/v1/start")
		writeJSON(w, http.StatusOK, map[string]string{"status": "game started"})
	} else {
		writeJSON(w, http.StatusOK, map[string]string{"status": "game already started"})
	}
}

func (s *Server) State(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	token := bearer(r)
	p, ok := s.engine.Authenticate(token)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	o, err := s.engine.Observation(p.ID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusOK, o)
}

// Leaderboard returns the current standings. GET /api/v1/leaderboard.
func (s *Server) Leaderboard(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": s.engine.Status(), "leaderboard": s.engine.Leaderboard(), "results": s.engine.Results()})
}

// Results returns the final match results. GET /api/v1/results.
func (s *Server) Results(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	board := s.engine.Leaderboard()
	writeJSON(w, http.StatusOK, map[string]any{
		// Turn number, NOT the leader's score (previous bug: a leading
		// player's score was reported as the turn).
		"turn":        s.engine.Turn(),
		"leaderboard": board,
		"results":     s.engine.Results(),
	})
}

// WebSocket liveness timeouts (twserver/AGENTS §8: every network operation
// has a timeout). Package variables so tests can shorten the windows.
var (
	// wsWriteWait bounds a single write (event or ping). Without it a
	// stalled client's TCP buffer could block the writer goroutine — and
	// keep the connection alive — forever.
	wsWriteWait = 10 * time.Second
	// wsPongWait bounds how long the reader waits without hearing from the
	// client (frames or pongs). It is armed right after the upgrade, so a
	// client that connects and stays silent is dropped even before the
	// first ping.
	wsPongWait = 120 * time.Second
	// wsPingPeriod is the keepalive interval; must stay below wsPongWait.
	wsPingPeriod = 25 * time.Second
)

func (s *Server) WebSocket(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	if token == "" {
		token = bearer(r)
	}
	p, ok := s.engine.Authenticate(token)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	// A match that ended naturally keeps its players and tokens until the
	// operator stops it, but its event loop has already exited: an action
	// arriving here would sit in the inbound queue forever and the client
	// would wait for a verdict that can never be produced (the pending
	// counter would not even drop, so the flood cap would answer
	// "too many pending actions" for a game that is simply over). The
	// handshake is refused the way /join is refused after the start; the
	// client learns the real state from the HTTP state check it performs
	// on a failed handshake (twclients/AGENTS §13.2).
	if s.engine.IsGameOver() {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "game is over — stop the match before reconnecting",
		})
		return
	}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}

	// Registration is atomic with respect to StopGame: the
	// stop clears tokens and wipes the client map under s.mu, so the token
	// is re-checked and the connection registered under that same lock.
	// Either the registration lands before the teardown — cleanupAll then
	// closes it — or the token is already dead and the connection is
	// refused. Without this, a session authenticated before the stop could
	// re-enter the wiped map afterwards and keep receiving the next
	// match's broadcasts.
	s.mu.Lock()
	p, ok = s.engine.Authenticate(token)
	if !ok {
		s.mu.Unlock()
		_ = conn.Close()
		return
	}

	// Connect stamps the generation atomically with the registration:
	// fetching it in a second call could capture a concurrent reconnect's
	// generation and the deferred cleanup would evict the live connection
	outbound, gen := s.rounds.Connect(p.ID)
	if outbound == nil {
		// The event loop exited between the game-over check above and the
		// registration (natural end of the match races the handshake):
		// there is no consumer for this connection's actions — drop it.
		// The client learns the real state from the HTTP state check it
		// performs on a failed connection (twclients/AGENTS §13.2).
		// The connected flag is deliberately left untouched: this path
		// returns before the deferred cleanup below, so a flag set here
		// would stay true for the rest of the process — the viewer,
		// /api/v1/status and the leaderboard would show a player who was
		// never registered.
		s.mu.Unlock()
		_ = conn.Close()
		return
	}
	s.engine.SetConnected(p.ID, true)
	s.mu.Unlock()

	defer func() {
		// Disconnect policy:
		//  - during the match: the player stays registered — territory,
		//    score and the reconnect option survive (turns pass for them);
		//  - before the match started: the registration is undone — slot,
		//    token and spawn cell are released, so a drive-by client cannot
		//    squat a slot.
		// The decision and the removal run under s.mu: StartGame counts
		// human players and spawns bots under the same lock, so a client
		// cannot be removed halfway through the start.
		s.mu.Lock()
		started := s.gameHasStartedLocked()
		if !started && s.rounds.DisconnectAndForget(p.ID, gen) {
			s.engine.RemovePlayer(p.ID)
			log.Printf("Player %s (%s) disconnected before the game started — registration removed", p.ID, p.Name)
		}
		s.mu.Unlock()

		if started {
			// SetConnected(false) is fenced by the same generation check as
			// Disconnect: after a reconnect the old handler's deferred
			// cleanup must not mark the live connection's player
			// disconnected — that stale "connected:false"
			// stayed visible in the viewer, Observation.players and the
			// leaderboard for the rest of the match.
			if s.rounds.Disconnect(p.ID, gen) {
				s.engine.SetConnected(p.ID, false)
			}
		}
		_ = conn.Close()
	}()

	go wsWriter(conn, outbound)

	conn.SetReadLimit(64 * 1024)
	// Arm the read deadline immediately: a client that connects and never
	// sends a frame must not pin the reader goroutine until the first ping
	// (25 s) — or forever, if that ping write stalls.
	conn.SetReadDeadline(time.Now().Add(wsPongWait))
	// Reset read deadline on pong (keeps connection alive during inactivity).
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(wsPongWait))
	})

	for {
		var msg game.ActionMessage
		if err := conn.ReadJSON(&msg); err != nil {
			return
		}
		s.rounds.SubmitAction(p.ID, msg)
	}
}

// wsWriterConn is the part of *websocket.Conn the outbound pump uses. The
// narrow interface exists so the close-on-error behaviour of wsWriter is
// testable without a live socket.
type wsWriterConn interface {
	SetWriteDeadline(t time.Time) error
	WriteMessage(messageType int, data []byte) error
	WriteJSON(v any) error
	Close() error
}

// wsWriter drains one player's outbound queue into their socket.
//
// Every exit closes the socket. The queue-closed path used to do it
// explicitly, but the two write-error paths only returned: a client whose
// TCP buffer stalled stayed half-connected until the reader's pong deadline
// (wsPongWait) expired, so for up to that long the player was still
// registered with connected: true in the viewer, /api/v1/status and the
// leaderboard while nothing reached them. The deferred Close is idempotent
// with the handler's own deferred Close.
func wsWriter(conn wsWriterConn, outbound <-chan game.Event) {
	pingTicker := time.NewTicker(wsPingPeriod)
	defer pingTicker.Stop()
	defer conn.Close()

	for {
		select {
		case event, open := <-outbound:
			if !open {
				conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
				_ = conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}
			conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
			if err := conn.WriteJSON(event); err != nil {
				return
			}
		case <-pingTicker.C:
			conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
			if err := conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

func bearer(r *http.Request) string {
	v := r.Header.Get("Authorization")
	if strings.HasPrefix(v, "Bearer ") {
		return strings.TrimPrefix(v, "Bearer ")
	}
	return ""
}

// isLocalhost checks if the request comes from localhost/127.0.0.1.
// Used to restrict console commands (start, stop, pause, resume) to local access only.
func isLocalhost(remoteAddr string) bool {
	// remoteAddr can be "IP:port" or just "IP" for some connections.
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		// No port — use the whole string.
		host = remoteAddr
	}
	return host == "127.0.0.1" || host == "::1" || host == "localhost"
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// limitBody enforces maxRequestBodyBytes on a request (api-spec "Общие
// положения": the limit is global). It bounds r.Body with MaxBytesReader
// and rejects an oversized declared body with 413 before the handler
// does any work. Returns false when the response has already been
// written. Endpoints that parse the body (Join) get the bound through
// MaxBytesReader; body-less console endpoints are protected by the
// declared-length check (an undeclared/chunked body is never read by
// those handlers, so it cannot consume server resources).
func limitBody(w http.ResponseWriter, r *http.Request) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	if r.ContentLength > maxRequestBodyBytes {
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return false
	}
	return true
}
