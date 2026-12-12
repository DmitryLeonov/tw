package server

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io"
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
	events        chan viewerEvent
	done          chan struct{}
	headerWritten bool
}

// viewerEvent is an event sent to a viewer client.
type viewerEvent struct {
	Type    string
	Payload interface{}
}

// Viewer provides HTTP endpoints for the game visualization interface.
// It broadcasts game state updates to connected SSE clients.
type Viewer struct {
	mu             sync.RWMutex
	clients        map[*viewerClient]bool
	engine         *game.Engine
	botManager     *BotManager
	updateInterval time.Duration
}

// NewViewer creates a new Viewer.
func NewViewer(engine *game.Engine, botManager *BotManager) *Viewer {
	return &Viewer{
		clients:        make(map[*viewerClient]bool),
		engine:         engine,
		botManager:     botManager,
		updateInterval: 5 * time.Second,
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
// during idle periods (e.g. while clients are connecting before game start).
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
			case <-stateTicker.C:
				v.broadcastState()
			case <-ctx.Done():
				return
			}
		}
	}()
}

// broadcastState sends the current game state to all connected viewers.
func (v *Viewer) broadcastState() {
	v.mu.RLock()
	clients := make([]*viewerClient, 0, len(v.clients))
	for c := range v.clients {
		clients = append(clients, c)
	}
	v.mu.RUnlock()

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
// feeds the bot bookkeeping and returns the payload for SSE/JSON responses.
func (v *Viewer) viewerState() map[string]interface{} {
	return buildViewerState(v.engine, v.botManager.BotIDs(), v.botManager.LogEntries())
}

// minimalState returns a cell-less snapshot for the moments when no
// per-player Observation is available (no players registered yet, or every
// candidate disappeared between Leaderboard() and Observation()).
// Dimensions come from the engine, not constants (twserver/AGENTS §7, §10).
func minimalState(engine *game.Engine, status game.Status) map[string]interface{} {
	cfg := engine.Config()
	return map[string]interface{}{
		"match_id":  status.MatchID,
		"turn":      status.Turn,
		"max_turns": status.MaxTurns,
		"game_over": status.GameOver,
		"width":     cfg.Width,
		"height":    cfg.Height,
		"players":   []map[string]interface{}{},
		"cells":     []map[string]interface{}{},
	}
}

// buildViewerState assembles the viewer snapshot payload (state + history)
// from the engine and the bot bookkeeping. It is a function rather than a
// Viewer method because the results writer (RoundManager) needs the very
// same payload for the HTML results snapshot — one implementation, no
// second state builder (twserver/AGENTS §9).
func buildViewerState(engine *game.Engine, botIDs map[string]bool, entries []BotLogEntry) map[string]interface{} {
	status := engine.Status()
	leaderboard := engine.Leaderboard()

	// Build minimal state when no players exist.
	if len(leaderboard) == 0 {
		return minimalState(engine, status)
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
		return minimalState(engine, status)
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
// stale state stream layout after a viewer redeploy (audit #160).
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

// ServeViewer serves the viewer page at /viewer.
func (v *Viewer) ServeViewer(w http.ResponseWriter, r *http.Request) {
	v.ServeIndex(w, r)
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

	// Send initial state.
	state := v.viewerState()
	data, _ := json.Marshal(state)
	fmt.Fprintf(w, "event: state\ndata: %s\n\n", string(data))
	flusher.Flush()

	// Send initial history.
	entries := v.botManager.LogEntries()
	hdata, _ := json.Marshal(entries)
	fmt.Fprintf(w, "event: history\ndata: %s\n\n", string(hdata))
	flusher.Flush()

	// Keep connection open.
	done := r.Context().Done()
	for {
		select {
		case ev := <-client.events:
			switch ev.Type {
			case "state":
				fmt.Fprintf(w, "event: state\ndata: %s\n\n", ev.Payload)
			case "history":
				fmt.Fprintf(w, "event: history\ndata: %s\n\n", ev.Payload)
			}
			flusher.Flush()
		case <-done:
			v.mu.Lock()
			delete(v.clients, client)
			v.mu.Unlock()
			close(client.done)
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
// unknown non-API paths (audit #115): viewer.html is the only embedded
// asset, so there are no other static files to serve. The response must
// carry the same §12.1 no-cache headers as the index routes — the fallback
// hands out the same page (audit #160).
func (v *Viewer) ServeStatic(w http.ResponseWriter, r *http.Request) {
	v.writeViewerHTML(w)
}

// ServeViewerAssets serves the viewer HTML as a template with data injection.
func (v *Viewer) ServeViewerAssets(w http.ResponseWriter, r *http.Request) {
	v.ServeIndex(w, r)
}

// ServeViewerAPI serves viewer API endpoints.
func (v *Viewer) ServeViewerAPI(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case path == "/api/v1/viewer/state" || path == "/api/v1/viewer/state/":
		v.ServeState(w, r)
	case path == "/api/v1/viewer/events" || path == "/api/v1/viewer/events/":
		v.ServeEvents(w, r)
	case path == "/api/v1/viewer/history" || path == "/api/v1/viewer/history/":
		v.ServeHistory(w, r)
	default:
		http.NotFound(w, r)
	}
}

// ServeViewerPage serves the viewer HTML page.
func (v *Viewer) ServeViewerPage(w http.ResponseWriter, r *http.Request) {
	v.ServeIndex(w, r)
}

// ServeViewerRoot serves the viewer at /.
func (v *Viewer) ServeViewerRoot(w http.ResponseWriter, r *http.Request) {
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
		// HTML fallback is only for non-API paths (audit #115).
		if strings.HasPrefix(path, "/api/v1/") {
			writeUnknownEndpoint(w)
			return
		}
		// Single-page viewer: unknown non-API paths still get the page.
		v.ServeStatic(w, r)
	}
}
