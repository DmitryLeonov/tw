package game

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"twclient/internal/api"
	"twclient/internal/models"
	"twclient/internal/strategy"
)

// reconnectDelay is the pause between failed reconnect attempts. All
// three reference clients use the same 2 s backoff (C# GameLoop.cs,
// Python game_loop.py) so that with the default max_retries=10 every
// client exits ~20 s after the server disappears — none of them can
// survive into the next server run.
const reconnectDelay = 2 * time.Second

// defaultEventTimeout bounds one wait for the next OBSERVATION on the state
// channel.
//
// The server broadcasts STILL_ALIVE every 3 s in every wait state — the
// registration window, a pause and the game itself
// (twserver/internal/server/round_manager.go) — so a healthy connection
// always has traffic. Silence for longer than this means the event channel
// stopped delivering even though the TCP socket may still look alive, and the
// loop switches to the HTTP state slice instead of waiting forever
// The same 10 s budget is the Python binding's recv timeout.
const defaultEventTimeout = 10 * time.Second

// errFatalJoin marks a re-join rejection that the server will never lift for
// this match (AGENTS §13.2). Run stops on it instead of spending the whole
// reconnect budget on a fatal condition.
var errFatalJoin = errors.New("join rejected")

// gameOverFound reports that the §13.2 HTTP state check inside
// connectOrReconnect found the match already finished. Returning it as a
// plain dial error sent playGame down the reconnect-budget path: the client
// burned ~20 s of backoff against a /ws handshake the server will not accept
// until the operator stops the match (api-spec §11) and then exited, while
// the explicit game-over branch of the same client waits for the next match.
// §13.4 requires both paths to land in the same wait state.
// The final observation travels with it so Run can print it.
type gameOverFound struct {
	obs *models.Observation
	err error // the WebSocket dial failure it was found behind
}

func (e *gameOverFound) Error() string {
	return fmt.Sprintf("game over detected via HTTP state: %v", e.err)
}

func (e *gameOverFound) Unwrap() error { return e.err }

// Loop orchestrates the game loop over the canonical interaction scheme
// (twclients/AGENTS §6.1):
//
//   - the WebSocket event stream is the state channel — the server pushes
//     CONNECTED + OBSERVATION on every (re)connect and TURN_RESOLVED +
//     OBSERVATION after every resolved turn;
//   - actions are sent over the same WebSocket;
//   - HTTP carries only join, the state slice used for recovery and the final
//     snapshot, and the leaderboard;
//   - one rule decides when a turn may be played: an OBSERVATION whose turn
//     is greater than the one already played. STILL_ALIVE, ACTION_ACCEPTED,
//     TURN_RESOLVED and ERROR are ordinary events, not turn signals;
//   - if the event stream goes silent, exactly one HTTP state slice is taken.
//     A slice that succeeds and is newer ends the wait; a slice that fails
//     means the connection is dead and the client reconnects per §13.2.
type Loop struct {
	api      *api.Client
	strategy strategy.Strategy
	logger   *slog.Logger
	// maxRetries is the reconnect budget of one game (§13.1.5).
	maxRetries int
	// eventTimeout bounds one "waiting for the next observation" window.
	// Expiry is informational only (the game may be paused or waiting to
	// start) — see awaitNextObservation.
	eventTimeout time.Duration
}

// New creates a new Loop.
func New(apiClient *api.Client, strat strategy.Strategy) *Loop {
	return &Loop{
		api:          apiClient,
		strategy:     strat,
		logger:       slog.Default(),
		maxRetries:   10,
		eventTimeout: defaultEventTimeout,
	}
}

// NewWithLogger creates a Loop with a custom logger and max retries.
func NewWithLogger(apiClient *api.Client, strat strategy.Strategy, logger *slog.Logger, maxRetries int) *Loop {
	l := New(apiClient, strat)
	l.logger = logger
	l.maxRetries = maxRetries
	return l
}

// Run executes the game loop across games. A game over does NOT end the
// client (AGENTS §13.4): the final state is printed, then the loop waits
// for the server to reset the match, re-joins per §13.2 and plays the
// next game. Run returns when the context is cancelled, on a fatal join
// rejection, or when the reconnect budget is exhausted (the designed
// ~20 s stop after the server disappears, §13.1.5).
func (l *Loop) Run(ctx context.Context) error {
	l.logger.Info("starting game loop")

	for {
		obs, gameOver, err := l.playGame(ctx)
		if err != nil {
			return err
		}
		if !gameOver {
			// Reconnect budget exhausted — clean stop (§13.1.5/§13.1.7).
			return nil
		}

		// Game over — print final state, then stay alive for the next game.
		l.logger.Info("game over", "final_turn", obs.Turn, "final_score", obs.Score)
		l.printFinalState(ctx, obs)

		resume, err := l.waitForNextGame(ctx)
		if err != nil {
			return err
		}
		if !resume {
			return nil
		}
		l.logger.Info("match reset, ready for the next game")
	}
}

// playGame runs one game: connect, then observe → decide → submit until the
// match ends. Returns the final observation and gameOver=true, or
// gameOver=false when the reconnect budget is exhausted (clean stop), or an
// error on context cancellation / fatal join rejection.
func (l *Loop) playGame(ctx context.Context) (*models.Observation, bool, error) {
	// Main game loop with reconnect. The budget is per game: a fresh game
	// starts with a fresh connection (AGENTS §13.4).
	maxReconnects := l.maxRetries
	reconnects := 0
	lastProgressTurn := -1

	// The current state. It starts empty on purpose: the first observation
	// arrives on the state channel, exactly like every later one — the old
	// code read it over HTTP before dialing, which is the second state
	// source this client used to have (§18.1, removed by the refactoring).
	var obs *models.Observation

	for {
		select {
		case <-ctx.Done():
			l.logger.Info("context cancelled, stopping game loop")
			return obs, false, ctx.Err()
		default:
		}

		// Connect (or reconnect) via WebSocket.
		conn, err := l.connectOrReconnect(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return obs, false, ctx.Err()
			}
			// The §13.2 state check found the match already finished:
			// this is a game over, not a connection failure — the
			// wait-for-next-game state is Run's job (§13.4).
			var over *gameOverFound
			if errors.As(err, &over) {
				return over.obs, true, nil
			}
			// A fatal re-join rejection will not change between attempts:
			// retrying it burns the whole reconnect budget (~20 s of backoff)
			// and exits with the wrong reason. Stop now, like Python/C# do
			// (AGENTS §13.2).
			if errors.Is(err, errFatalJoin) {
				l.logger.Error("re-join rejected by server, stopping", "error", err)
				return obs, false, err
			}
			l.logger.Error("failed to connect WebSocket", "error", err)
			reconnects++
			if reconnects >= maxReconnects {
				l.logger.Info("max reconnects reached, stopping", "max_reconnects", maxReconnects)
				// Budget exhaustion is the designed stop (§13.1.5: every
				// client ends ~20 s after the server disappears), so it is
				// a clean exit — Python returns from run() and C# breaks
				// the loop, both with code 0. Returning an error here made
				// main() exit 1 for the same scenario (AGENTS §13.1.7).
				return obs, false, nil
			}
			if !sleepBackoff(ctx, reconnectDelay) {
				return obs, false, ctx.Err()
			}
			continue
		}
		// The counter is NOT reset here. A server that accepts
		// the upgrade and immediately drops the socket used to reset it on
		// every dial, so max_reconnects was unreachable and the loop ran
		// forever. Only real progress (the turn advanced) resets it.

		// Play on this connection until the game ends (err == nil) or the
		// connection breaks.
		next, err := l.runOnConnection(ctx, conn, obs)
		if next != nil {
			obs = next
			if obs.Turn > lastProgressTurn {
				reconnects = 0
				lastProgressTurn = obs.Turn
			}
		}
		if err == nil {
			// Game over.
			if obs == nil {
				// GAME_OVER arrived before any state did; Run still needs a
				// non-nil final snapshot to print.
				obs = &models.Observation{GameOver: true}
			}
			return obs, true, nil
		}
		if ctx.Err() != nil {
			return obs, false, ctx.Err()
		}
		l.logger.Warn("connection lost, will reconnect", "error", err)

		// Before reconnecting, run the §13.2 state check over HTTP: if the
		// match is over, this is a game over and not a connection failure
		// (the wait-for-next-game state is Run's job, §13.4).
		newObs, checkErr := l.api.GetObservation(ctx)
		if checkErr == nil {
			if newObs.GameOver {
				l.logger.Info("game over detected via HTTP state")
				return newObs, true, nil
			}
		} else if ctx.Err() != nil {
			return obs, false, ctx.Err()
		}

		reconnects++
		if reconnects >= maxReconnects {
			l.logger.Info("max reconnects reached, stopping", "max_reconnects", maxReconnects)
			// Same canonical exit as the connect-failure branch above
			// (AGENTS §13.1.7): budget exhaustion is the
			// designed ~20 s stop, Python returns from run() and C#
			// breaks the loop — both with code 0.
			return obs, false, nil
		}
		// Backoff parity with the connect-failure path: the
		// "connection lost" path used to hammer the server.
		if !sleepBackoff(ctx, reconnectDelay) {
			return obs, false, ctx.Err()
		}
		// Continue to reconnect on next iteration.
	}
}

// sleepBackoff waits out the reconnect backoff (§13.1.5) but returns early
// when the context is cancelled: an uncancelled time.Sleep kept the process
// alive for the whole delay after Ctrl+C, so a stop pressed during the
// backoff looked like a hang. It reports whether the wait
// finished normally.
func sleepBackoff(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// waitForNextGame implements AGENTS §13.4: after a game over the client
// stays alive and waits for the server to reset the match (StopGame
// invalidates all tokens and reopens the join window, twserver/AGENTS §15).
// The HTTP state is polled every reconnectDelay:
//   - state still game_over → the server is up, the operator simply has
//     not started the next game yet: keep waiting, the failure budget is
//     untouched;
//   - state check fails (token invalidated) → re-join for a fresh token
//     per §13.2; success means the next game window is open;
//   - a fatal join rejection or an exhausted failure budget stops the
//     client — a server process that disappears is still fatal within
//     max_retries×reconnectDelay ≈ 20 s (§13.1.5).
//
// Returns true when the client may resume playing with the current token.
func (l *Loop) waitForNextGame(ctx context.Context) (bool, error) {
	l.logger.Info("waiting for the server to start the next game")
	failures := 0
	for {
		select {
		case <-ctx.Done():
			l.logger.Info("context cancelled while waiting for the next game")
			return false, ctx.Err()
		case <-time.After(reconnectDelay):
		}

		obs, err := l.api.GetObservation(ctx)
		if err == nil {
			if !obs.GameOver {
				// Engine reset while our token stayed valid — resume.
				l.logger.Info("match reset, resuming", "turn", obs.Turn)
				return true, nil
			}
			failures = 0 // the server is alive: waiting here is by design
			continue
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}

		// Token no longer accepted (StopGame invalidated it) or the server
		// is unreachable — try a fresh join (§13.2).
		l.logger.Info("state check failed, re-joining for the next game", "error", err)
		joinResp, joinErr := l.api.Join(ctx, l.api.PlayerName())
		if joinErr == nil {
			l.logger.Info("re-joined game", "player_id", joinResp.PlayerID)
			return true, nil
		}
		if isFatalJoinError(joinErr.Error()) {
			l.logger.Info("join rejected — game cannot continue, exiting")
			return false, fmt.Errorf("%w: %w", errFatalJoin, joinErr)
		}
		failures++
		if failures >= l.maxRetries {
			l.logger.Info("max reconnects reached while waiting for the next game, stopping",
				"max_reconnects", l.maxRetries)
			return false, nil
		}
	}
}

// connectOrReconnect establishes or re-establishes a WebSocket connection.
// When the dial fails, the HTTP state check with the existing token decides
// what happened (same flow as the Python and C# clients, AGENTS §13.2):
// the server keeps a disconnected player registered with its token alive
// during a match (twserver/AGENTS §15), so a valid token means the failure
// was transient and the dial is simply retried with the SAME token — an
// unconditional re-join would hit "player name ... already registered" and
// kill the client after one recoverable disconnect.
// Only an invalidated token (StopGame/game reset invalidates all tokens)
// triggers a re-join for a fresh one.
func (l *Loop) connectOrReconnect(ctx context.Context) (*api.WSConnection, error) {
	l.logger.Info("connecting to WebSocket")
	conn, err := l.api.ConnectWebSocket(ctx)
	if err == nil {
		l.logger.Info("WebSocket connected")
		return conn, nil
	}

	// Dial failed — is the token still valid?
	newObs, checkErr := l.api.GetObservation(ctx)
	if checkErr == nil {
		if newObs.GameOver {
			l.logger.Info("game over detected via HTTP state during reconnect")
			return nil, &gameOverFound{obs: newObs, err: err}
		}
		l.logger.Info("token still valid, reconnecting with the existing token")
		conn, err = l.api.ConnectWebSocket(ctx)
		if err != nil {
			// ConnectWebSocket already says "WebSocket dial failed" —
			// repeating the prefix here doubled it in the log.
			return nil, err
		}
		l.logger.Info("WebSocket connected")
		return conn, nil
	}

	// Token no longer accepted (e.g. StopGame invalidated it) — re-join
	// with a fresh token (happens after game reset). The re-join goes
	// through the SHARED API client: Join sends no Authorization header
	// and adopts the new token/wsURL on success (a failed join leaves
	// them untouched), so no throwaway http.Client is needed. The old
	// code built a fresh api.Client (and http.Client) for every attempt —
	// a new client for every reconnect (AGENTS §9, §10.3; the Python
	// client re-joins through its shared client too).
	l.logger.Info("state check failed, re-joining game with fresh token", "error", checkErr)
	joinResp, joinErr := l.api.Join(ctx, l.api.PlayerName())
	if joinErr != nil {
		// Fatal re-join rejections mean the server will not accept
		// this client again in this match — exit gracefully
		// (twclients/AGENTS §13.2).
		if isFatalJoinError(joinErr.Error()) {
			l.logger.Info("join rejected — game cannot continue, exiting")
			return nil, fmt.Errorf("%w: %w", errFatalJoin, joinErr)
		}
		return nil, fmt.Errorf("%w (re-join also failed: %v)", err, joinErr)
	}
	// Join already stored the new token and WebSocket endpoint on this
	// client (client.go Join), no UpdateToken/UpdateWSURL round-trip.
	l.logger.Info("re-joined game", "player_id", joinResp.PlayerID)

	conn, err = l.api.ConnectWebSocket(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w (after re-join)", err)
	}
	l.logger.Info("WebSocket connected")
	return conn, nil
}

// isFatalJoinError reports whether a join error is fatal: the server will
// not accept this client again in this match, so re-join must stop and the
// client exits gracefully (twclients/AGENTS §13.2). "registration is
// closed" is the legacy string kept for older servers.
func isFatalJoinError(errStr string) bool {
	return strings.Contains(errStr, "registration is closed") ||
		strings.Contains(errStr, "game stopped") ||
		strings.Contains(errStr, "match is full") ||
		strings.Contains(errStr, "already registered") ||
		strings.Contains(errStr, "game already started") ||
		strings.Contains(errStr, "removed by the operator")
}

// runOnConnection plays on a single WebSocket connection.
// Returns the latest observation and nil when the game ends, or the latest
// observation and an error when the connection breaks.
// decideSafely calls strategy.Decide under a recover guard. A panic in a
// student-edited strategy must not kill the process: an exit code of 2 is
// not part of the documented contract (§13.1.7), and dying mid-match leaves
// the server holding the registration (twserver/AGENTS §15) so a restart
// with the same name is a fatal 409 until the match is restarted. The panic
// is reported and turned into an error the caller routes through the normal
// recovery path — the same verdict a strategy exception produces in C#.
func (l *Loop) decideSafely(obs *models.Observation) (action *models.Action, err error) {
	defer func() {
		if r := recover(); r != nil {
			l.logger.Error("strategy panicked", "panic", r, "turn", obs.Turn)
			action, err = nil, fmt.Errorf("strategy panicked: %v", r)
		}
	}()
	return l.strategy.Decide(obs), nil
}

func (l *Loop) runOnConnection(ctx context.Context, conn *api.WSConnection, obs *models.Observation) (*models.Observation, error) {
	defer conn.Close()

	// The state channel carries the current state on every connection: the
	// server sends CONNECTED + OBSERVATION right after the handshake
	// (round_manager.Connect), so resuming after a reconnect needs no HTTP
	// read. notBefore = -1 accepts that first observation whatever its turn.
	next, gameOver, err := l.awaitNextObservation(ctx, conn, -1)
	if err != nil {
		return obs, err
	}
	if next != nil {
		obs = next
	}
	if gameOver {
		return obs, nil
	}
	if obs == nil {
		// Neither the event stream nor the state slice produced a state on a
		// fresh connection — treat it as a dead connection and reconnect.
		return obs, errors.New("no observation received on the new connection")
	}
	l.logger.Info("observation received", "turn", obs.Turn, "score", obs.Score)

	// submittedTurn enforces "one action per turn" (§6.1). A wait can end
	// with nothing new (paused match, waiting to start); re-submitting then
	// would push a second action for the same turn into the server queue and
	// earn an ERROR verdict for it.
	submittedTurn := -1

	for !obs.GameOver {
		select {
		case <-ctx.Done():
			return obs, ctx.Err()
		default:
		}

		// Turn 0 is the first playable turn: the engine accepts actions for it
		// even before the game starts (they wait in the action queue until
		// start). Do NOT wait for turn > 0 — that would hand bots a free
		// first turn (twclients/AGENTS §6).
		if obs.Turn != submittedTurn {
			action, err := l.decideSafely(obs)
			if err != nil {
				// A strategy failure leaves this turn unplayed; route it
				// through the same dead-connection path as any other
				// mid-turn failure so recovery and the reconnect budget
				// apply instead of killing the process.
				return obs, err
			}
			msg := api.BuildActionMessage(obs.Turn, action)

			if err := conn.SubmitAction(msg); err != nil {
				l.logger.Error("failed to submit action", "error", err, "turn", obs.Turn)
				// Connection is likely dead — exit to reconnect.
				return obs, fmt.Errorf("WebSocket write failed: %w", err)
			}
			submittedTurn = obs.Turn
			l.logger.Info("action submitted", "turn", obs.Turn, "action", msg.Actions[0].Type)
		}

		next, gameOver, err := l.awaitNextObservation(ctx, conn, obs.Turn)
		if err != nil {
			return obs, err
		}
		if gameOver {
			if next != nil {
				obs = next
			}
			return obs, nil
		}
		if next == nil {
			// Nothing new arrived while the connection stayed alive: the
			// match is paused or waiting to start: this is not an
			// error and must not drop a healthy WebSocket — keep waiting on
			// the same connection.
			continue
		}

		l.logger.Info("turn resolved",
			"previous_turn", obs.Turn, "new_turn", next.Turn, "score", next.Score)
		obs = next
	}

	return obs, nil
}

// awaitNextObservation implements the turn rule of the canonical scheme
// (twclients/AGENTS §6.1): the next state is the first OBSERVATION event
// whose turn is greater than notBefore; with notBefore < 0 (a fresh
// connection) any observation is accepted.
//
// Everything else the server pushes is an ordinary event, not a turn signal:
// STILL_ALIVE is the heartbeat, ACTION_ACCEPTED only says the action entered
// the turn's queue, TURN_RESOLVED announces the verdicts and the OBSERVATION
// that follows it, and ERROR is the verdict of one rejected action — the turn
// resolves on the server clock regardless, so none of them ends the wait
// (is the same rule in the Python client).
//
// If the event stream stays silent for eventTimeout, exactly one HTTP state
// slice is taken — the fallback of §6.1, not a polling loop. A slice that
// fails means the peer is gone even though the socket looks alive: that is
// reported as a lost connection so the caller runs the §13.2 recovery
// (the old HTTP-polling loop logged such failures and kept
// polling, which left the client a zombie on a half-open connection).
//
// Returns:
//   - (obs, false, nil)  a newer state arrived;
//   - (obs, true, nil)   the game is over; obs may be nil if the final state
//     could not be read;
//   - (nil, false, nil)  nothing new, the connection is alive — keep waiting;
//   - (nil, false, err)  the connection is gone or the context was cancelled.
func (l *Loop) awaitNextObservation(ctx context.Context, conn *api.WSConnection, notBefore int) (*models.Observation, bool, error) {
	timer := time.NewTimer(l.eventTimeout)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()

		case evt, ok := <-conn.Events():
			if !ok {
				// The read pump stopped: the connection is dead.
				return nil, false, conn.Err()
			}
			// The budget measures how long the stream has said nothing, not how
			// long this wait has lasted, so any event restarts it — a STILL_ALIVE
			// heartbeat included. C# (a fresh CTS per event) and Python (a fresh
			// recv() timeout per event) do the same. Without the restart a paused
			// match would take an HTTP slice every eventTimeout even while the
			// server heartbeats, which is the timer polling §6.1 forbids.
			resetBudget(timer, l.eventTimeout)

			switch evt.Type {
			case "OBSERVATION":
				if evt.Observation == nil {
					l.logger.Warn("OBSERVATION event without a payload", "turn", evt.Turn)
					continue
				}
				if evt.Observation.GameOver || evt.Observation.Turn > notBefore {
					return evt.Observation, evt.Observation.GameOver, nil
				}
				l.logger.Debug("observation for an already played turn ignored",
					"turn", evt.Observation.Turn, "waiting_for", notBefore+1)

			case "GAME_OVER":
				// The event carries no observation (round_manager.broadcastGameOver),
				// so this is the one place where the HTTP slice belongs to the
				// normal path rather than to a fallback.
				l.logger.Info("GAME_OVER received via WebSocket", "message", evt.Message)
				final, err := l.finalState(ctx)
				if err != nil {
					l.logger.Warn("final state unavailable", "error", err)
				}
				return final, true, nil

			case "ERROR":
				// A rejected action (stale turn, duplicate, not enough
				// energy) must stay diagnosable: the loop logs every send,
				// accepted or not.
				l.logger.Error("server rejected action",
					"message", evt.Message, "turn", evt.Turn)

			case "ACTION_ACCEPTED":
				l.logger.Debug("action accepted", "turn", evt.Turn)

			case "TURN_RESOLVED":
				l.logger.Debug("turn resolved", "turn", evt.Turn, "results", len(evt.Results))

			case "STILL_ALIVE":
				// Server heartbeat — proves the connection is alive, which is
				// all the loop needs while the match is paused or not started.
				l.logger.Debug("server heartbeat", "turn", evt.Turn)

			default:
				l.logger.Debug("event received", "type", evt.Type, "turn", evt.Turn)
			}

		case <-timer.C:
			obs, err := l.api.GetObservation(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return nil, false, ctx.Err()
				}
				return nil, false, fmt.Errorf("event stream silent and state check failed: %w", err)
			}
			if obs.GameOver || obs.Turn > notBefore {
				l.logger.Info("state taken from the HTTP slice",
					"turn", obs.Turn, "score", obs.Score, "event_timeout", l.eventTimeout.String())
				return obs, obs.GameOver, nil
			}
			l.logger.Info("event stream silent, state unchanged — game may be paused or waiting to start, continuing to wait",
				"turn", obs.Turn, "event_timeout", l.eventTimeout.String())
			timer.Reset(l.eventTimeout)
		}
	}
}

// resetBudget restarts a timer that has not necessarily fired. Go 1.22 timers
// keep a fired value in the channel, so Stop() alone is not enough: the stale
// value would make the next select return immediately and the event wait would
// degrade into an HTTP read per loop iteration.
func resetBudget(t *time.Timer, d time.Duration) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	t.Reset(d)
}

// finalState reads the last snapshot after GAME_OVER. The event does not
// carry one, so this HTTP read is the only way to print the result.
func (l *Loop) finalState(ctx context.Context) (*models.Observation, error) {
	return l.api.GetObservation(ctx)
}

// printFinalState prints the final game state including leaderboard.
// Output goes through the logger so it reaches both stdout and the log
// file (twclients/AGENTS §12.1), and the leaderboard fetch respects the
// caller's context instead of an uncancellable background one.
func (l *Loop) printFinalState(ctx context.Context, obs *models.Observation) {
	l.logger.Info("========== GAME OVER ==========")
	l.logger.Info("final state",
		"turn", obs.Turn,
		"score", obs.Score,
		"energy", obs.Energy,
		"territory", countOwnedCells(obs))

	// Print leaderboard if available.
	l.logger.Info("fetching final leaderboard")
	leaderboard, err := l.api.GetLeaderboard(ctx)
	if err != nil {
		l.logger.Error("failed to get final leaderboard", "error", err)
	} else {
		if lb, ok := leaderboard["leaderboard"].([]interface{}); ok {
			l.logger.Info("--- Final Leaderboard ---")
			for i, entry := range lb {
				if m, ok := entry.(map[string]interface{}); ok {
					// The score is a JSON number, but a malformed or
					// missing field must not panic the shutdown path.
					score := 0
					if f, ok := m["score"].(float64); ok {
						score = int(f)
					}
					l.logger.Info("leaderboard entry",
						"rank", i+1, "player_id", m["player_id"], "points", score)
				}
			}
		} else {
			// The request succeeded, so the silence is about the payload:
			// without this the client announces "fetching final
			// leaderboard" and then reports nothing at all — neither an
			// error nor a warning — when the response has no
			// "leaderboard" key or holds something other than a list.
			l.logger.Warn("leaderboard response has no list")
		}
	}
	l.logger.Info("==============================")
}

// countOwnedCells counts how many cells the player owns.
func countOwnedCells(obs *models.Observation) int {
	count := 0
	for _, cell := range obs.Cells {
		if cell.Owner == obs.PlayerID {
			count++
		}
	}
	return count
}
