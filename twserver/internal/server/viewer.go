package server

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"twserver/internal/game"
)

//go:embed viewer.html
var viewerFS embed.FS

// viewerClient represents a connected SSE viewer.
type viewerClient struct {
	events chan viewerEvent
	done   chan struct{}
}

// viewerEvent is an event sent to a viewer client.
type viewerEvent struct {
	Type    string
	Payload interface{}
}

// MatchPhase is the lifecycle phase of the match, reported to the viewer as
// the "phase" field so the page can show more than "Playing". The server
// classifies the phase — the browser only renders the label, it never
// derives game state itself (twserver/AGENTS §7).
type MatchPhase string

const (
	// PhaseWaiting — the match has not entered the turn loop: the server is
	// in the registration window before StartGame, or back in it after
	// StopGame reset the match.
	PhaseWaiting MatchPhase = "waiting"
	// PhasePlaying — the match is running and turns are being processed.
	PhasePlaying MatchPhase = "playing"
	// PhasePaused — the operator paused the running match (console `pause`
	// or POST /api/v1/pause). Pause is match-scoped.
	PhasePaused MatchPhase = "paused"
	// PhaseStopped — the match has reached its end (max_turns) and the
	// operator has not stopped it yet: this is the window where the console
	// waits for Enter (twserver/AGENTS §15.5). StopGame resets the match and
	// reopens registration, so the phase goes back to waiting.
	PhaseStopped MatchPhase = "stopped"
)

// matchLifecycle is the narrow view of the round coordinator the viewer
// needs to tell the phases apart: whether the match entered the turn loop
// and whether it is paused. Both flags belong to the coordinator, not to the
// engine (twserver/AGENTS §4), so the viewer asks for them instead of
// reaching into RoundManager.
type matchLifecycle interface {
	// MatchStarted reports whether the event loop has entered the main
	// processing loop, i.e. the match is really running.
	MatchStarted() bool
	// MatchPaused reports whether the operator paused the match.
	MatchPaused() bool
}

// resolveMatchPhase classifies the match for the viewer. The order matters:
// a finished match is "stopped" even though its event loop has already
// exited, and a match that never entered the loop is "waiting" even if
// pause was pressed during the registration window. A nil
// lifecycle means there is no coordinator to ask, which leaves only the
// engine-side verdicts.
func resolveMatchPhase(engine *game.Engine, lc matchLifecycle) MatchPhase {
	if engine.Status().GameOver {
		return PhaseStopped
	}
	if lc == nil || !lc.MatchStarted() {
		return PhaseWaiting
	}
	if lc.MatchPaused() {
		return PhasePaused
	}
	return PhasePlaying
}

// Viewer provides HTTP endpoints for the game visualization interface.
// It broadcasts game state updates to connected SSE clients.
type Viewer struct {
	mu             sync.RWMutex
	clients        map[*viewerClient]bool
	engine         *game.Engine
	botManager     *BotManager
	lifecycle      matchLifecycle
	updateInterval time.Duration
	// refreshCh asks the monitoring loop to broadcast a snapshot outside of
	// its normal triggers (turn resolution and the updateInterval tick).
	// Buffered size 1, created once and never replaced, so NotifyChange is
	// safe while StartMonitoring is being restarted by StopGame.
	refreshCh chan struct{}
}

// NewViewer creates a new Viewer. lifecycle supplies the running/paused
// flags the Status field needs; nil is accepted and pins the phase to the
// engine-side verdicts (used by tests that have no coordinator).
func NewViewer(engine *game.Engine, botManager *BotManager, lifecycle matchLifecycle) *Viewer {
	return &Viewer{
		clients:        make(map[*viewerClient]bool),
		engine:         engine,
		botManager:     botManager,
		lifecycle:      lifecycle,
		updateInterval: 5 * time.Second,
		refreshCh:      make(chan struct{}, 1),
	}
}

// SetUpdateInterval sets the periodic SSE state broadcast interval.
// Must be called before StartMonitoring.
func (v *Viewer) SetUpdateInterval(d time.Duration) {
	if d > 0 {
		v.updateInterval = d
	}
}

// StartMonitoring begins watching for turn resolution events and broadcasting
// state updates to all connected SSE clients. Also sends periodic state
// broadcasts (every updateInterval, default 5s) so the viewer stays current
// during idle periods (e.g. while clients are connecting before game start),
// and reacts to NotifyChange so lifecycle changes reach the page at once.
func (v *Viewer) StartMonitoring(ctx context.Context) {
	if v == nil || ctx == nil {
		return
	}
	interval := v.updateInterval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	go func() {
		stateTicker := time.NewTicker(interval)
		defer stateTicker.Stop()
		for {
			_, signalCh := v.engine.TurnSignal()
			select {
			case <-signalCh:
				v.broadcastState()
				v.broadcastHistory()
			case <-v.refreshCh:
				// Lifecycle change (start/pause/resume/stop): the turn
				// signal will not fire for it, so push a fresh snapshot now
				// instead of leaving the old phase on the page until the
				// next tick.
				v.broadcastState()
			case <-stateTicker.C:
				v.broadcastState()
			case <-ctx.Done():
				return
			}
		}
	}()
}

// NotifyChange asks the monitoring loop to broadcast a fresh snapshot right
// away. Its normal triggers are turn resolution and the updateInterval tick,
// so a lifecycle change that resolves no turn — start, pause, resume, stop —
// would otherwise keep the previous phase on the page for up to
// viewer_update_interval (5 s by default). Non-blocking: one pending refresh
// is enough, the snapshot is rebuilt from live state when it is handled.
func (v *Viewer) NotifyChange() {
	if v == nil {
		return
	}
	select {
	case v.refreshCh <- struct{}{}:
	default:
	}
}

// broadcastState sends the current game state to all connected viewers.
func (v *Viewer) broadcastState() {
	v.mu.RLock()
	clients := make([]*viewerClient, 0, len(v.clients))
	for c := range v.clients {
		clients = append(clients, c)
	}
	v.mu.RUnlock()
	if len(clients) == 0 {
		// Nobody is watching: skip building the snapshot (a full board
		// walk on every turn and every viewer_update_interval tick).
		// SSE connections send their initial state inline, not through
		// this path, so no subscriber ever misses a frame.
		return
	}

	state := v.viewerState()
	data, _ := json.Marshal(state)

	for _, c := range clients {
		select {
		case c.events <- viewerEvent{Type: "state", Payload: string(data)}:
		case <-c.done:
			// Client disconnected; skip.
		default:
			// Drop slow clients.
		}
	}
}

// broadcastHistory sends the current bot action history.
func (v *Viewer) broadcastHistory() {
	v.mu.RLock()
	clients := make([]*viewerClient, 0, len(v.clients))
	for c := range v.clients {
		clients = append(clients, c)
	}
	v.mu.RUnlock()
	if len(clients) == 0 {
		return // see broadcastState: no subscriber, no snapshot
	}

	entries := v.botManager.LogEntries()
	data, _ := json.Marshal(entries)

	for _, c := range clients {
		select {
		case c.events <- viewerEvent{Type: "history", Payload: string(data)}:
		case <-c.done:
			// Client disconnected; skip.
		default:
		}
	}
}

// viewerState is the Viewer-side adapter of the shared state builder: it
// feeds the bot bookkeeping and the lifecycle phase and returns the payload
// for SSE/JSON responses.
func (v *Viewer) viewerState() map[string]interface{} {
	return buildViewerState(v.engine, v.botManager.BotIDs(), v.botManager.LogEntries(),
		resolveMatchPhase(v.engine, v.lifecycle))
}

// minimalState returns a cell-less snapshot for the moments when no
// per-player Observation is available (no players registered yet, or every
// candidate disappeared between Leaderboard() and Observation()).
// Dimensions come from the engine, not constants (twserver/AGENTS §7, §10).
// The phase is carried here too: this is exactly the frame the viewer shows
// before the first player joins, so "Waiting" must survive it.
func minimalState(engine *game.Engine, status game.Status, phase MatchPhase) map[string]interface{} {
	cfg := engine.Config()
	return map[string]interface{}{
		"match_id":  status.MatchID,
		"turn":      status.Turn,
		"max_turns": status.MaxTurns,
		"game_over": status.GameOver,
		"phase":     string(phase),
		"width":     cfg.Width,
		"height":    cfg.Height,
		"players":   []map[string]interface{}{},
		"cells":     []map[string]interface{}{},
	}
}

// buildViewerState assembles the viewer snapshot payload (state + history)
// from the engine, the bot bookkeeping and the match phase. It is a function
// rather than a Viewer method because the results writer (RoundManager) needs
// the very same payload for the HTML results snapshot — one implementation,
// no second state builder (twserver/AGENTS §9).
func buildViewerState(engine *game.Engine, botIDs map[string]bool, entries []BotLogEntry, phase MatchPhase) map[string]interface{} {
	status := engine.Status()
	leaderboard := engine.Leaderboard()

	// Build minimal state when no players exist.
	if len(leaderboard) == 0 {
		return minimalState(engine, status, phase)
	}

	// Players can vanish between Leaderboard() and Observation() (a
	// concurrent StopGame clears them). Try every candidate and fall back
	// to the minimal snapshot: dereferencing a nil Observation would panic
	// inside the monitoring goroutine and take the whole process down.
	var obs *game.Observation
	for _, p := range leaderboard {
		if o, err := engine.Observation(p.ID); err == nil {
			obs = o
			break
		}
	}
	if obs == nil {
		return minimalState(engine, status, phase)
	}

	// Build player list with bot info.
	players := make([]map[string]interface{}, 0, len(leaderboard))
	botOnly := make([]map[string]interface{}, 0)
	for _, p := range leaderboard {
		entry := map[string]interface{}{
			"id":         p.ID,
			"name":       p.Name,
			"x":          p.X,
			"y":          p.Y,
			"score":      p.Score,
			"energy":     p.Energy,
			"territory":  p.Territory,
			"connected":  p.Connected,
			"eliminated": p.Eliminated,
			"is_bot":     botIDs[p.ID],
		}
		players = append(players, entry)
		if botIDs[p.ID] {
			botOnly = append(botOnly, entry)
		}
	}

	// Build cells list.
	cells := make([]map[string]interface{}, 0, len(obs.Cells))
	for _, c := range obs.Cells {
		cells = append(cells, map[string]interface{}{
			"x":      c.X,
			"y":      c.Y,
			"owner":  c.Owner,
			"type":   c.Type,
			"health": c.Health,
		})
	}

	return map[string]interface{}{
		"match_id":    status.MatchID,
		"turn":        status.Turn,
		"max_turns":   status.MaxTurns,
		"game_over":   status.GameOver,
		"phase":       string(phase),
		"width":       obs.Width,
		"height":      obs.Height,
		"players":     players,
		"bot_players": botOnly,
		"cells":       cells,
		"history":     entries,
	}
}

// writeViewerHTML writes the embedded viewer page with the §12.1 headers.
// Every path that hands out viewer HTML — the index routes and the SPA
// fallback — must carry the no-cache set: a cached page keeps polling a
// stale state stream layout after a viewer redeploy.
func (v *Viewer) writeViewerHTML(w http.ResponseWriter) {
	file, err := viewerFS.Open("viewer.html")
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	defer file.Close()

	data, err := io.ReadAll(file)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")
	_, _ = w.Write(data)
}

// ServeIndex serves the viewer HTML page.
func (v *Viewer) ServeIndex(w http.ResponseWriter, r *http.Request) {
	v.writeViewerHTML(w)
}

// ServeState serves the current game state as JSON.
func (v *Viewer) ServeState(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	state := v.viewerState()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(state)
}

// ServeEvents serves Server-Sent Events for real-time updates.

// viewerWriteWait bounds a single SSE write (the initial payloads and every
// event). Package variable so tests can shorten the window.
var viewerWriteWait = 30 * time.Second

func (v *Viewer) ServeEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	rc := http.NewResponseController(w)

	// net/http arms the write deadline once per request and does NOT
	// re-arm it on every flush. The server-wide WriteTimeout (>= 60 s,
	// main.go) used to cut every SSE stream on a schedule — the page
	// showed "Disconnected" for the EventSource retry window once a
	// minute — and clearing the deadline outright fixed that but let a
	// peer that stops reading (full receive window, no FIN) block a write
	// forever: the handler goroutine, the socket and the v.clients entry
	// leaked, on an endpoint without authentication. Re-arm a bounded
	// deadline before every write instead: the stream lives as long as
	// each individual write completes (monitoring ticks guarantee writes
	// every viewer_update_interval), and a stalled write ends the stream
	// through the same cleanup path as a disconnect (twserver AGENTS §8).
	deadlineSupported := true
	armWriteDeadline := func() {
		if !deadlineSupported {
			return
		}
		if err := rc.SetWriteDeadline(time.Now().Add(viewerWriteWait)); err != nil {
			// A wrapper without deadline support keeps the ordinary
			// timeout: degraded (periodic reconnect), not broken.
			deadlineSupported = false
			log.Printf("viewer SSE: write deadline could not be set: %v", err)
		}
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	client := &viewerClient{
		events: make(chan viewerEvent, 32),
		done:   make(chan struct{}),
	}

	v.mu.Lock()
	v.clients[client] = true
	v.mu.Unlock()

	// unregister is the single teardown path: a client disconnect, a
	// write error and a stalled write all end the stream the same way.
	unregister := func() {
		v.mu.Lock()
		delete(v.clients, client)
		v.mu.Unlock()
		close(client.done)
	}

	// writeEvent arms the per-write deadline, writes one SSE frame and
	// flushes. A write error means the peer is gone or stalled.
	writeEvent := func(format string, args ...any) bool {
		armWriteDeadline()
		if _, err := fmt.Fprintf(w, format, args...); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	// Send initial state.
	state := v.viewerState()
	data, _ := json.Marshal(state)
	if !writeEvent("event: state\ndata: %s\n\n", string(data)) {
		unregister()
		return
	}

	// Send initial history.
	entries := v.botManager.LogEntries()
	hdata, _ := json.Marshal(entries)
	if !writeEvent("event: history\ndata: %s\n\n", string(hdata)) {
		unregister()
		return
	}

	// Keep connection open.
	done := r.Context().Done()
	for {
		select {
		case ev := <-client.events:
			switch ev.Type {
			case "state":
				if !writeEvent("event: state\ndata: %s\n\n", ev.Payload) {
					unregister()
					return
				}
			case "history":
				if !writeEvent("event: history\ndata: %s\n\n", ev.Payload) {
					unregister()
					return
				}
			}
		case <-done:
			unregister()
			return
		}
	}
}

// ServeHistory serves the bot action history as JSON.
func (v *Viewer) ServeHistory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	entries := v.botManager.LogEntries()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(entries)
}

// ServeStatic serves the embedded viewer page. It is the fallback for
// unknown non-API paths: viewer.html is the only embedded
// asset, so there are no other static files to serve. The response must
// carry the same §12.1 no-cache headers as the index routes — the fallback
// hands out the same page.
func (v *Viewer) ServeStatic(w http.ResponseWriter, r *http.Request) {
	v.writeViewerHTML(w)
}

// ServeViewerPage serves the viewer HTML page.
func (v *Viewer) ServeViewerPage(w http.ResponseWriter, r *http.Request) {
	v.ServeIndex(w, r)
}

// ServeViewerHandler is a unified handler for viewer routes.
func (v *Viewer) ServeViewerHandler(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path

	// Exact route matches.
	switch path {
	case "/", "/viewer":
		v.ServeViewerPage(w, r)
	case "/api/v1/viewer/state":
		v.ServeState(w, r)
	case "/api/v1/viewer/events":
		v.ServeEvents(w, r)
	case "/api/v1/viewer/history":
		v.ServeHistory(w, r)
	default:
		// The mux mounts the whole "/api/v1/viewer/" subtree on this
		// handler, so an unknown path under it lands here instead of
		// reaching the "/api/v1/" → NotFound pattern. api-spec §1 promises
		// the JSON error envelope for every unknown /api/v1/ path, so the
		// HTML fallback is only for non-API paths.
		if strings.HasPrefix(path, "/api/v1/") {
			writeUnknownEndpoint(w)
			return
		}
		// Single-page viewer: unknown non-API paths still get the page.
		v.ServeStatic(w, r)
	}
}
