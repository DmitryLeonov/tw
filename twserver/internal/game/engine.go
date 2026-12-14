package game

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"sort"
	"sync"
	"time"
	"unicode"
)

// Engine manages the authoritative game state. All turn resolution happens
// inside the engine; the Round Manager only observes state changes and
// broadcasts events to connected clients.
type Engine struct {
	mu            sync.RWMutex
	cfg           Config
	matchID       string
	turn          int
	gameOver      bool
	stopped       bool // set when the match ends on its own; Join refuses until Reset/ResetStopped
	cells         map[Point]*Cell
	players       map[string]*Player
	tokenToPlayer map[string]string
	pending       map[string]Action
	results       []Result
	roundStarted  time.Time

	// reservedNames holds names the operator removed from the match
	// (POST /api/v1/remove). A reserved name cannot register
	// again until the match is fully restarted — Reset clears the set —
	// so a student who launched several client copies and had the extras
	// dropped cannot sneak back in through a reconnect re-join.
	reservedNames map[string]bool

	// playerIDSeq counts every player ever registered in this process.
	// Player IDs are taken from it instead of len(players)+1: RemovePlayer
	// shrinks the roster, and deriving the next ID from its size handed a
	// removed player's ID to the next joiner — e.players[id] = p then
	// silently overwrote a LIVE participant, who lost their name and cells
	// while the removed player's stale token started authenticating as the
	// newcomer. The counter never rewinds, not even in
	// ClearPlayers: a RoundManager session of a previous match can still be
	// keyed by an old ID while the new match is already registering players.
	playerIDSeq int

	// turnChanged is recreated after every resolution. Callers must use
	// TurnSignal() to get a fresh channel each time. It is guarded by
	// e.mu together with turn so that TurnSignal can hand out a
	// consistent (turn, signal) pair — resolveLocked already holds e.mu
	// when it closes and swaps the channel.
	turnChanged chan struct{}
}

// maxBoardDim is the upper bound NewEngine clamps width/height to. It keeps
// the largest single WS frame (the full OBSERVATION) inside the smallest
// client-side read limit — the Python websockets default of 1 MiB.
const maxBoardDim = 100

// DefaultMarkThreshold is the scoring cap used when the configuration leaves
// mark_threshold unset or non-positive. It lives in the engine (not only in
// the config loader) because Config.Mark has no other meaning for
// MarkThreshold <= 0: the cap would be zero and no player could ever score.
const DefaultMarkThreshold = 5

// DefaultMaxTurns is the match length used by every configuration path when
// max_turns is unset or non-positive: the env fallback in cmd/server, the
// config loader defaults, the loader fallback and the engine clamp. One
// constant so the paths cannot drift apart.
const DefaultMaxTurns = 200

func NewEngine(cfg Config) *Engine {
	// Lower bound 1: an explicit max_players: 1 is a legitimate solo match
	// (useful for tests/debugging) and must be honoured. Only invalid
	// values (< 1) are clamped — previously they were silently replaced
	// by 30, turning a misconfigured max_players into a 30-slot match.
	if cfg.MaxPlayers < 1 {
		cfg.MaxPlayers = 1
	}
	if cfg.MaxTurns <= 0 {
		cfg.MaxTurns = DefaultMaxTurns
	}
	if cfg.TurnDelay <= 0 {
		cfg.TurnDelay = 15 * time.Second
	}
	// Lower bound, not a substitution: a map smaller than 10×10 is clamped to
	// 10×10 — the smallest size the engine can place starting positions on —
	// instead of being replaced by the default 40. Silently growing a
	// deliberately small test map to 40×40 hid the misconfiguration
	// (docs/api-spec.md §Configuration defaults).
	if cfg.Width < 10 {
		cfg.Width = 10
	}
	if cfg.Height < 10 {
		cfg.Height = 10
	}
	// Upper bound, also a clamp: the full OBSERVATION travels over WS as one
	// frame, and the smallest client-side read limit is the Python websockets
	// default max_size = 1 MiB (~133×133 cells). 100×100 keeps the largest
	// snapshot (~0.6 MiB of cells) inside every client's limit, so a larger
	// request is lowered to 100 rather than refused at startup or silently
	// breaking clients mid-match.
	if cfg.Width > maxBoardDim {
		cfg.Width = maxBoardDim
	}
	if cfg.Height > maxBoardDim {
		cfg.Height = maxBoardDim
	}
	// Upper bound for the roster, structural rather than invented: every
	// participant starts on its own cell, so the map itself is the ceiling.
	// Without it max_players is unbounded (neither the config loader nor
	// MAX_PLAYERS caps it) while Join builds one spawnPositions slice of that
	// length per join under the engine mutex, and BuildBotList creates the
	// same number of bot agents.
	if cfg.MaxPlayers > cfg.Width*cfg.Height {
		cfg.MaxPlayers = cfg.Width * cfg.Height
	}
	// A non-positive cap would make Config.Mark return 0 for any territory,
	// so nobody could ever score; the documented default takes over. The
	// config loader applies the same default (bot_config.go), this clamp
	// covers every other way of building an engine.
	if cfg.MarkThreshold <= 0 {
		cfg.MarkThreshold = DefaultMarkThreshold
	}
	id := randomHex(8)
	e := &Engine{
		cfg: cfg, matchID: id, cells: make(map[Point]*Cell),
		players: make(map[string]*Player), tokenToPlayer: make(map[string]string),
		pending: make(map[string]Action), roundStarted: time.Now(),
		turnChanged: make(chan struct{}),
	}
	e.initMap()
	return e
}

func (e *Engine) initMap() {
	for y := 0; y < e.cfg.Height; y++ {
		for x := 0; x < e.cfg.Width; x++ {
			e.cells[Point{x, y}] = &Cell{X: x, Y: y, Health: 3, Type: initialCellType(x, y)}
		}
	}
}

// initialCellType is the single source of truth for the map layout: a cell's
// type before any player touched it. Reset, ClearPlayers and RemovePlayer
// restore cells through this function so a base or a conquered cell can never
// permanently overwrite the underlying terrain (resource income depends on
// Type == "resource", twserver/AGENTS §3.1).
func initialCellType(x, y int) string {
	if (x*17+y*31)%37 == 0 {
		return "resource"
	}
	return "normal"
}

// MaxNameBytes is the api-spec §3 limit for a player name, measured in
// bytes after trimming. It is enforced here, in the engine, so no path —
// REST join or built-in bot registration — can bypass it.
const MaxNameBytes = 4096

func (e *Engine) Join(name string) (*Player, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stopped {
		return nil, errors.New("game stopped — restart to play again")
	}
	if len(e.players) >= e.cfg.MaxPlayers {
		return nil, errors.New("match is full")
	}
	if name == "" {
		return nil, errors.New("player name is required")
	}
	if len(name) > MaxNameBytes {
		return nil, fmt.Errorf("player name is too long (max %d bytes)", MaxNameBytes)
	}
	// Control characters are rejected here, at the single registration
	// choke point, because the name is written verbatim into the server log
	// (registration, disconnect, turn errors) and into the results files:
	// a newline in a name forges an extra log line and breaks the results
	// table. Escaping every consumer instead would leave the poisoned value
	// in the match record.
	if r, bad := firstControlRune(name); bad {
		return nil, fmt.Errorf("player name must not contain control characters (found U+%04X)", r)
	}
	// Reject duplicate player names.
	for _, existing := range e.players {
		if existing.Name == name {
			return nil, fmt.Errorf("player name %q already registered as %s", name, existing.ID)
		}
	}
	// A name the operator removed from this match stays closed until the
	// match is fully restarted (Reset). The wording carries the marker the
	// reference clients treat as a fatal join verdict (twclients/AGENTS
	// §13.2) — retrying is pointless while the reservation stands.
	if e.reservedNames[name] {
		return nil, fmt.Errorf("player name %q was removed by the operator — re-registration is closed until the match is restarted", name)
	}
	e.playerIDSeq++
	id := fmt.Sprintf("p%02d", e.playerIDSeq)
	token := randomHex(24)
	n := len(e.players)
	if n == 0 {
		e.roundStarted = time.Now()
	}
	positions := spawnPositions(e.cfg.Width, e.cfg.Height, e.cfg.MaxPlayers)
	pos := e.freeSpawnPositionLocked(positions, n)
	p := &Player{ID: id, Name: name, Token: token, X: pos.X, Y: pos.Y, Energy: initialEnergy, Connected: false}
	e.players[id] = p
	e.tokenToPlayer[token] = id
	cell := e.cells[pos]
	cell.Owner, cell.Health, cell.Type = id, baseCellHealth, "base"
	return clonePlayer(p), nil
}

// NameTaken reports whether a player name is unavailable for registration:
// either an active player holds it, or the operator removed that name from
// this match and the reservation stands until Reset. Bot startup consults
// it before Join so a human who legitimately took a name from the bot
// rotation only skips that one agent instead of failing the
// whole starting.
func (e *Engine) NameTaken(name string) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	for _, existing := range e.players {
		if existing.Name == name {
			return true
		}
	}
	return e.reservedNames[name]
}

// firstControlRune returns the first control rune of s and whether there is
// one. It scans runes rather than bytes so a multi-byte control character
// (U+0080..U+009F) is reported by its code point. The boolean is required,
// not optional: NUL is a control rune and would be indistinguishable from
// "none found" in a rune-only result.
func firstControlRune(s string) (rune, bool) {
	for _, r := range s {
		if unicode.IsControl(r) {
			return r, true
		}
	}
	return 0, false
}

const (
	// initialEnergy is the energy every participant starts a match with
	// (Join and Reset keep these values in lockstep).
	initialEnergy = 5
	// baseCellHealth is the health of a player's base cell.
	baseCellHealth = 5
)

func spawnPositions(w, h, count int) []Point {
	out := make([]Point, 0, count)
	cx, cy := float64(w-1)/2, float64(h-1)/2
	rx, ry := float64(w)*0.42, float64(h)*0.42
	for i := 0; i < count; i++ {
		a := 2*math.Pi*float64(i)/float64(count) - math.Pi/2
		out = append(out, Point{int(math.Round(cx + rx*math.Cos(a))), int(math.Round(cy + ry*math.Sin(a)))})
	}
	return out
}

// freeSpawnPositionLocked picks the start cell of the (n+1)-th participant:
// the n-th point on the spawn ellipse, or the next free one when that base
// is already owned. The index is len(players) (Join), and RemovePlayer
// shrinks that count — a WS disconnect before the match started releases
// the registration (server.go) — so a plain positions[n] would hand the
// newcomer the base of a still-registered player: the assignment in Join
// overwrites cell.Owner, the victim ends up owning nothing and is
// eliminated at the first resolution while its actions keep being
// accepted.
//
// Falling back to the requested index when every listed position is taken
// keeps the accepted behaviour on maps too small for max_players, where
// spawnPositions itself repeats cells.
func (e *Engine) freeSpawnPositionLocked(positions []Point, n int) Point {
	for i := range positions {
		pos := positions[(n+i)%len(positions)]
		if cell := e.cells[pos]; cell != nil && cell.Owner == "" {
			return pos
		}
	}
	return positions[n]
}

func (e *Engine) Authenticate(token string) (*Player, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	id, ok := e.tokenToPlayer[token]
	if !ok {
		return nil, false
	}
	p, ok := e.players[id]
	if !ok {
		return nil, false
	}
	return clonePlayer(p), true
}

func (e *Engine) SetConnected(playerID string, connected bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if p := e.players[playerID]; p != nil {
		p.Connected = connected
	}
}

func (e *Engine) Observation(playerID string) (*Observation, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	p := e.players[playerID]
	if p == nil {
		return nil, errors.New("unknown player")
	}
	o := &Observation{
		MatchID: e.matchID, PlayerID: playerID, Turn: e.turn, GameOver: e.gameOver,
		Width: e.cfg.Width, Height: e.cfg.Height, Energy: p.Energy, Score: p.Score,
		AvailableActions: []string{"expand", "attack", "fortify", "pass"},
		Cells:            make([]Cell, 0, len(e.cells)), Players: make([]PublicPlayer, 0, len(e.players)),
		ExpandTargets:  e.expandTargets(playerID),
		AttackTargets:  e.attackTargets(playerID),
		FortifyTargets: e.fortifyTargets(playerID),
	}
	for _, c := range e.cells {
		o.Cells = append(o.Cells, *c)
	}
	sort.Slice(o.Cells, func(i, j int) bool {
		if o.Cells[i].Y == o.Cells[j].Y {
			return o.Cells[i].X < o.Cells[j].X
		}
		return o.Cells[i].Y < o.Cells[j].Y
	})
	territory := e.territoryCountsLocked()
	for _, other := range e.players {
		o.Players = append(o.Players, PublicPlayer{
			ID: other.ID, Name: other.Name, X: other.X, Y: other.Y, Score: other.Score,
			Energy: other.Energy, Territory: territory[other.ID],
			Connected: other.Connected, Eliminated: other.Eliminated,
		})
	}
	sort.Slice(o.Players, func(i, j int) bool { return o.Players[i].ID < o.Players[j].ID })
	return o, nil
}

// SubmitResult bundles the action submission result with the turn number so
// the Round Manager can atomically queue ACTION_ACCEPTED alongside the
// submission. Submit always returns a non-nil result: a rejection is carried
// in RejectError (Accepted == false), so the consumer never nil-checks.
type SubmitResult struct {
	Turn        int
	Action      Action
	Accepted    bool
	RejectError error
}

// Submit queues one action of the current turn. It never resolves the turn:
// Config.TurnDelay is the turn period, not only a ceiling. A turn is resolved
// exclusively when its deadline expires (ResolveExpiredTurn, armed by the
// RoundManager), so a match lasts max_turns × turn_delay no matter how fast
// participants submit — a client that sends its action 5 ms after the
// Observation does not accelerate the match, and a match whose participants
// never act still advances one turn per TurnDelay. Resolving early once every
// active player had submitted made the turn duration depend on the
// fastest participant and turned turn_delay into an unused ceiling: with
// event-driven clients a 200-turn match ran in seconds instead of 200 ×
// turn_delay.
func (e *Engine) Submit(playerID string, msg ActionMessage) *SubmitResult {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.gameOver {
		return &SubmitResult{Turn: e.turn, RejectError: errors.New("game is over")}
	}
	if _, ok := e.players[playerID]; !ok {
		return &SubmitResult{Turn: e.turn, RejectError: errors.New("unknown player")}
	}
	if e.players[playerID].Eliminated {
		// Eliminated players are skipped by the resolver, so accepting
		// their actions would only fake an "accepted" response and put an
		// action into pending that no Result is ever produced for
		return &SubmitResult{Turn: e.turn, RejectError: errors.New("player is eliminated")}
	}
	if msg.Type != "ACTION" {
		return &SubmitResult{Turn: e.turn, RejectError: errors.New("message type must be ACTION")}
	}
	if msg.Turn != e.turn {
		return &SubmitResult{Turn: e.turn, RejectError: fmt.Errorf("stale turn: current turn is %d", e.turn)}
	}
	if _, exists := e.pending[playerID]; exists {
		return &SubmitResult{Turn: e.turn, RejectError: errors.New("action already submitted for this turn")}
	}
	if len(msg.Actions) != 1 {
		return &SubmitResult{Turn: e.turn, RejectError: errors.New("exactly one action is required per turn")}
	}

	action := msg.Actions[0]
	e.pending[playerID] = action

	return &SubmitResult{
		Turn:     e.turn,
		Action:   action,
		Accepted: true,
	}
}

// ResolveExpiredTurn resolves the current turn if the timeout has elapsed.
// Returns true if a resolution actually happened (prevents double-resolution).
// This is the only path that advances a turn: Submit only queues actions, so
// the deadline doubles as the turn period — the guard below refuses to resolve
// a turn that has not lived its full TurnDelay even when every participant has
// already acted.
// A turn with NO submitted actions resolves as well: players that did not act
// simply pass. A turn must never wait forever for the first action — an idle
// game would otherwise deadlock the event loop (twserver AGENTS §5).
// Double resolution is prevented by the roundStarted timestamp, which
// resolveTurnLocked refreshes on every resolution.
func (e *Engine) ResolveExpiredTurn() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.gameOver || len(e.players) == 0 {
		return false
	}
	if time.Since(e.roundStarted) < e.cfg.TurnDelay {
		return false
	}
	e.resolveTurnLocked()
	return true
}

// BeginRound restarts the round clock for the current (not yet resolved)
// turn. The event loop calls it when it enters the main loop at game start
// so that the first turn gets a full TurnDelay window instead of resolving
// immediately against the stale timestamp left by engine creation or Join.
func (e *Engine) BeginRound() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.roundStarted = time.Now()
}

// RemainingTurnWindow returns the time left before the current turn expires,
// measured on the engine's round clock, and never a negative value. The event
// loop asks it when its deadline fired early. In the current flow this is a
// safety barrier rather than a normal path: StartGame starts the clock before
// the manager arms the timer and BeginRound re-arms it when the loop enters —
// Engine.Join restarts the clock only for the very first participant, before
// the loop ever runs — so an early fire means the two clocks drifted apart
// for some other reason; re-arming with a full TurnDelay would silently
// stretch that turn to up to two TurnDelays.
func (e *Engine) RemainingTurnWindow() time.Duration {
	e.mu.RLock()
	defer e.mu.RUnlock()
	remaining := e.cfg.TurnDelay - time.Since(e.roundStarted)
	if remaining < 0 {
		return 0
	}
	return remaining
}

// ResumeRoundClock shifts the round start timestamp forward by the time the
// match spent paused, so a paused match does not burn its turn window, and
// returns the time left before the current turn expires. The RoundManager
// calls it on resume and re-arms its deadline with the returned remainder
// (twserver/AGENTS §4).
func (e *Engine) ResumeRoundClock(pausedFor time.Duration) time.Duration {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.roundStarted = e.roundStarted.Add(pausedFor)
	remaining := e.cfg.TurnDelay - time.Since(e.roundStarted)
	if remaining < 0 {
		return 0
	}
	return remaining
}

func (e *Engine) resolveTurnLocked() {
	ids := make([]string, 0, len(e.players))
	for id := range e.players {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	// Resolve in rotating player order to avoid a permanent first-player advantage.
	if len(ids) > 0 {
		offset := e.turn % len(ids)
		ids = append(ids[offset:], ids[:offset]...)
	}
	for _, id := range ids {
		p := e.players[id]
		if p.Eliminated {
			continue
		}
		a, ok := e.pending[id]
		if !ok {
			a = Action{Type: "pass"}
		}
		r := e.applyActionLocked(p, a)
		e.results = append(e.results, r)
	}
	// Players that ended the round owning no cells are eliminated: they
	// skip action resolution and energy income from now on (the checks
	// above and below already honor the flag).
	e.updateEliminationLocked()
	for _, p := range e.players {
		if !p.Eliminated {
			income := 1
			for _, c := range e.cells {
				if c.Owner == p.ID && c.Type == "resource" {
					income++
				}
			}
			p.Energy += income
			if p.Energy > 20 {
				p.Energy = 20
			}
		}
	}
	e.turn++
	e.pending = make(map[string]Action)
	e.roundStarted = time.Now()
	if e.turn >= e.cfg.MaxTurns {
		// Invariant: gameOver is never set without stopped — both flags
		// flip here, at the same instant, under the same lock. Join and
		// the registration checks rely on it: they test gameOver alone
		// and still answer "game stopped" because a finished match is
		// already closed to new participants. Do not set one flag
		// without the other.
		e.gameOver = true
		// Registration closes when the match ends; StopGame/Reset reopen
		// it (ResetStopped). Join answers "game stopped — restart to play
		// again" in the window between game over and stop.
		e.stopped = true
	}

	// Signal turn completion: close the current channel and swap in a
	// fresh one. This runs under e.mu (held by the resolver), and
	// TurnSignal/WaitForTurn read the channel under e.mu too, so the
	// (turn, signal) pair handed to callers never straddles a resolution
	close(e.turnChanged)
	e.turnChanged = make(chan struct{})
}

// updateEliminationLocked marks registered players that own no cells as
// eliminated. Callers must hold e.mu (write).
func (e *Engine) updateEliminationLocked() {
	owned := make(map[string]int, len(e.players))
	for _, c := range e.cells {
		if c.Owner != "" {
			owned[c.Owner]++
		}
	}
	for _, p := range e.players {
		if owned[p.ID] == 0 {
			p.Eliminated = true
		}
	}
}

func (e *Engine) applyActionLocked(p *Player, a Action) Result {
	r := Result{Turn: e.turn, PlayerID: p.ID, Action: a, Accepted: false}
	if a.Type == "pass" {
		r.Accepted = true
		return r
	}
	// The action type is whitelisted before any target check: an unknown
	// type is invalid regardless of where it was aimed (or whether it was
	// aimed at all), so its reason must not depend on the target
	// ({"type":"nuke"} with no target used to answer "target is required").
	switch a.Type {
	case "expand", "attack", "fortify":
	default:
		r.Reason = "unknown action"
		return r
	}
	if a.Target == nil {
		r.Reason = "target is required"
		return r
	}
	pt := *a.Target
	c := e.cells[pt]
	if c == nil {
		r.Reason = "target is outside the map"
		return r
	}
	switch a.Type {
	case "expand":
		if !e.adjacentToOwnedLocked(p.ID, pt) {
			r.Reason = "target must be adjacent to your territory"
			return r
		}
		if c.Owner != "" {
			r.Reason = "target is not neutral"
			return r
		}
		if p.Energy < 1 {
			r.Reason = "not enough energy"
			return r
		}
		p.Energy--
		c.Owner = p.ID
		c.Health = 3
		p.Score++
		r.Accepted = true
	case "attack":
		if !e.adjacentToOwnedLocked(p.ID, pt) {
			r.Reason = "target must be adjacent to your territory"
			return r
		}
		if c.Owner == "" || c.Owner == p.ID {
			r.Reason = "target must belong to an enemy"
			return r
		}
		if p.Energy < 2 {
			r.Reason = "not enough energy"
			return r
		}
		p.Energy -= 2
		c.Health -= 2
		if c.Health <= 0 {
			if old := e.players[c.Owner]; old != nil {
				old.Score -= 2
				if old.Score < 0 {
					old.Score = 0
				}
			}
			c.Owner = p.ID
			c.Health = 3
			p.Score += 3
		}
		r.Accepted = true
	case "fortify":
		if c.Owner != p.ID {
			r.Reason = "you can only fortify your own cell"
			return r
		}
		if p.Energy < 2 {
			r.Reason = "not enough energy"
			return r
		}
		p.Energy -= 2
		c.Health += 2
		if c.Health > 7 {
			c.Health = 7
		}
		r.Accepted = true
	default:
		r.Reason = "unknown action"
	}
	return r
}

func (e *Engine) adjacentToOwnedLocked(playerID string, target Point) bool {
	neighbors := []Point{
		{target.X - 1, target.Y}, {target.X + 1, target.Y},
		{target.X, target.Y - 1}, {target.X, target.Y + 1},
	}
	for _, pt := range neighbors {
		// Wrap around edges (toroidal map).
		pt.X = (pt.X + e.cfg.Width) % e.cfg.Width
		pt.Y = (pt.Y + e.cfg.Height) % e.cfg.Height
		if c := e.cells[pt]; c != nil && c.Owner == playerID {
			return true
		}
	}
	return false
}

// expandTargets returns neutral cells adjacent to the player's territory.
// They are published to the player through Observation.ExpandTargets; the
// engine itself never needs an exported form.
func (e *Engine) expandTargets(playerID string) []Point {
	var targets []Point
	for _, c := range e.cells {
		if c.Owner == "" && e.adjacentToOwnedLocked(playerID, Point{c.X, c.Y}) {
			targets = append(targets, Point{c.X, c.Y})
		}
	}
	return targets
}

// attackTargets returns enemy cells adjacent to the player's territory
// (published through Observation.AttackTargets).
func (e *Engine) attackTargets(playerID string) []Point {
	var targets []Point
	for _, c := range e.cells {
		if c.Owner != "" && c.Owner != playerID && e.adjacentToOwnedLocked(playerID, Point{c.X, c.Y}) {
			targets = append(targets, Point{c.X, c.Y})
		}
	}
	return targets
}

// fortifyTargets returns the player's own cells (published through
// Observation.FortifyTargets).
func (e *Engine) fortifyTargets(playerID string) []Point {
	var targets []Point
	for _, c := range e.cells {
		if c.Owner == playerID {
			targets = append(targets, Point{c.X, c.Y})
		}
	}
	return targets
}

// territoryCountsLocked counts cells owned by each player. Callers must hold
// at least the read lock. Shared by Observation and Leaderboard so the two
// views can never disagree about territory (twserver/AGENTS §3).
func (e *Engine) territoryCountsLocked() map[string]int {
	territory := make(map[string]int, len(e.players))
	for _, c := range e.cells {
		if c.Owner != "" {
			territory[c.Owner]++
		}
	}
	return territory
}

func (e *Engine) Leaderboard() []PublicPlayer {
	e.mu.RLock()
	defer e.mu.RUnlock()
	// Count territory per player.
	territory := e.territoryCountsLocked()
	out := make([]PublicPlayer, 0, len(e.players))
	for _, p := range e.players {
		out = append(out, PublicPlayer{
			ID: p.ID, Name: p.Name, X: p.X, Y: p.Y, Score: p.Score,
			Energy: p.Energy, Territory: territory[p.ID],
			Connected: p.Connected, Eliminated: p.Eliminated,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Territory != out[j].Territory {
			return out[i].Territory > out[j].Territory
		}
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		// Final tie-break: equal Territory and Score must still produce one
		// deterministic order (alphabetical by name, then ID) — otherwise
		// leaderboard, /api/v1/leaderboard and results files shuffle between
		// calls.
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (e *Engine) Status() Status {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return Status{
		MatchID:        e.matchID,
		Turn:           e.turn,
		MaxTurns:       e.cfg.MaxTurns,
		GameOver:       e.gameOver,
		Players:        len(e.players),
		MaxPlayers:     e.cfg.MaxPlayers,
		PendingActions: len(e.pending),
	}
}

// Turn returns the current turn number.
func (e *Engine) Turn() int {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.turn
}

// Players returns a snapshot of the players map. The returned Player
// values are copies — mutating them cannot affect engine state, so the
// live internal pointers are never exposed (AGENTS §5).
func (e *Engine) Players() map[string]*Player {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make(map[string]*Player, len(e.players))
	for k, v := range e.players {
		cp := *v
		out[k] = &cp
	}
	return out
}

func (e *Engine) Results() []Result {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]Result, len(e.results))
	copy(out, e.results)
	return out
}

func clonePlayer(p *Player) *Player { c := *p; return &c }
func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// TurnSignal returns the current turn number and a channel that is closed
// when that turn resolves. The pair comes from a single snapshot of e.mu,
// so the channel always belongs to the returned turn. The
// caller must call this again after the channel closes to get the next
// turn's signal channel.
func (e *Engine) TurnSignal() (int, <-chan struct{}) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.turn, e.turnChanged
}

// WaitForTurn blocks until the engine's turn is greater than the given turn.
func (e *Engine) WaitForTurn(turn int, ctx context.Context) {
	for {
		e.mu.RLock()
		current := e.turn
		ch := e.turnChanged
		e.mu.RUnlock()
		if current > turn {
			return
		}
		select {
		case _, ok := <-ch:
			if !ok {
				// Channel closed — get a fresh one and retry.
				continue
			}
		case <-ctx.Done():
			return
		}
	}
}

func (e *Engine) IsGameOver() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.gameOver
}

func (e *Engine) Config() Config {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.cfg
}

func (e *Engine) ResultsForTurn(turn int) []Result {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]Result, 0)
	for _, result := range e.results {
		if result.Turn == turn {
			out = append(out, result)
		}
	}
	return out
}

// Reset resets the game state to turn 0 while keeping all registered players.
// Cells are restored to their initial state, pending actions and results are cleared.
// It also clears stopped and the reserved names: the reset behind StopGame is
// precisely the point where registration opens again (StartGame reaches the
// same effect through ResetStopped, without touching the state).
func (e *Engine) Reset() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.stopped = false
	e.turn = 0
	e.gameOver = false
	e.pending = make(map[string]Action)
	e.results = nil
	e.roundStarted = time.Now()
	// The full restart behind StopGame is the end of the operator removal
	// window: names dropped from the previous match may register again
	e.reservedNames = nil

	// Recreate turnChanged channel (under e.mu, like every other access
	// to it). Waiters on the old channel get their close.
	close(e.turnChanged)
	e.turnChanged = make(chan struct{})

	// Reset all cells to their true initial state: ownership and health are
	// cleared AND the underlying terrain type is restored. Without the type
	// restore a cell that once hosted a base stays "base" forever, silently
	// deleting a resource from the map (income counts Type == "resource").
	for y := 0; y < e.cfg.Height; y++ {
		for x := 0; x < e.cfg.Width; x++ {
			cell := e.cells[Point{x, y}]
			cell.Owner = ""
			cell.Health = 3
			cell.Type = initialCellType(x, y)
		}
	}

	// Reset players: keep them, but reset scores and elimination
	// (cells are restored to initial state above).
	for _, p := range e.players {
		p.Score = 0
		p.Eliminated = false
		p.Energy = initialEnergy
		// Re-establish the base cell the player received at Join: without
		// it every kept player owns zero cells and the first resolution
		// eliminates the whole match.
		if cell := e.cells[Point{p.X, p.Y}]; cell != nil {
			cell.Owner = p.ID
			cell.Health = baseCellHealth
			cell.Type = "base"
		}
	}
}

// ResetStopped clears the stopped flag, allowing new players to join.
func (e *Engine) ResetStopped() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.stopped = false
}

// ClearTokens invalidates all player tokens. Reconnecting clients will get
// "unauthorized" on both HTTP state and WebSocket endpoints.
func (e *Engine) ClearTokens() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.tokenToPlayer = make(map[string]string)
}

// RemovePlayer drops one participant from the match and releases the cells
// they owned. It exists to undo a failed registration (built-in bot startup
// rollback): a half-registered player would occupy a slot, hold a token and
// keep the engine waiting for an action that can never arrive
// (twserver/AGENTS §3.1). Returns false when the player does not exist.
func (e *Engine) RemovePlayer(playerID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.removePlayerLocked(playerID, false)
}

// RemovePlayerReserved removes a participant like RemovePlayer and reserves
// their name for the rest of the match: while the reservation stands, Join
// rejects that name. Only the operator's console removal uses
// this — a WebSocket disconnect before the start (twserver/AGENTS §15.7)
// must leave the name free, because there the student left on their own.
// Reset (the full match restart behind StopGame) lifts every reservation.
func (e *Engine) RemovePlayerReserved(playerID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.removePlayerLocked(playerID, true)
}

// removePlayerLocked is the single removal body shared by RemovePlayer and
// RemovePlayerReserved; the caller holds e.mu.
func (e *Engine) removePlayerLocked(playerID string, reserveName bool) bool {
	p := e.players[playerID]
	if p == nil {
		return false
	}
	delete(e.players, playerID)
	if p.Token != "" {
		delete(e.tokenToPlayer, p.Token)
	}
	delete(e.pending, playerID)
	if reserveName {
		if e.reservedNames == nil {
			e.reservedNames = make(map[string]bool)
		}
		e.reservedNames[p.Name] = true
	}
	for _, c := range e.cells {
		if c.Owner == playerID {
			c.Owner = ""
			// A neutral cell always has base health: without this reset a
			// cell the removed player had fortified (or a base at 5) stays
			// tougher than the rest of the map for whoever takes it next.
			c.Health = 3
			// Release the cell with its original terrain: a former base
			// must not stay "base" on a resource cell forever.
			c.Type = initialCellType(c.X, c.Y)
		}
	}
	return true
}

// ClearPlayers removes all players and resets cells to initial state.
// Used before restarting bots after a stop/reset.
func (e *Engine) ClearPlayers() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.players = make(map[string]*Player)
	e.tokenToPlayer = make(map[string]string)
	e.pending = make(map[string]Action)
	e.results = nil
	e.turn = 0
	e.gameOver = false
	e.roundStarted = time.Now()

	// Recreate the turnChanged channel under e.mu and close it
	// unconditionally, exactly like Reset. Every close site in the engine
	// swaps in a fresh channel under the same lock, so the channel is
	// always open here; and this method is only reachable from paths that
	// have already stopped the event loop (stop/reset), so no receiver
	// can be waiting on it. A select guard here could only paper over a
	// channel closed without replacement — that is a bug, not a state to
	// survive.
	close(e.turnChanged)
	e.turnChanged = make(chan struct{})

	for y := 0; y < e.cfg.Height; y++ {
		for x := 0; x < e.cfg.Width; x++ {
			cell := e.cells[Point{x, y}]
			cell.Owner = ""
			cell.Health = 3
			cell.Type = initialCellType(x, y)
		}
	}
}
