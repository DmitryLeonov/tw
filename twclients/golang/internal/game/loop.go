package game

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"twclient/internal/api"
	"twclient/internal/models"
	"twclient/internal/strategy"
)

// reconnectDelay is the pause between failed reconnect attempts. All
// three reference clients use the same 2 s backoff (C# GameLoop.cs,
// Python game_loop.py) so that with the default max_retries=10 every
// client exits ~20 s after the server disappears — none of them can
// survive into the next server run (audit #102).
const reconnectDelay = 2 * time.Second

// errFatalJoin marks a re-join rejection that the server will never lift for
// this match (AGENTS §13.2). Run stops on it instead of spending the whole
// reconnect budget on a fatal condition (audit #127).
var errFatalJoin = errors.New("join rejected")

// gameOverFound reports that the §13.2 HTTP state check inside
// connectOrReconnect found the match already finished. Returning it as a
// plain dial error sent playGame down the reconnect-budget path: the client
// burned ~20 s of backoff against a /ws handshake the server will not accept
// until the operator stops the match (api-spec §11) and then exited, while
// the explicit game-over branch of the same client waits for the next match.
// §13.4 requires both paths to land in the same wait state (audit #183).
// The final observation travels with it so Run can print it.
type gameOverFound struct {
	obs *models.Observation
	err error // the WebSocket dial failure it was found behind
}

func (e *gameOverFound) Error() string {
	return fmt.Sprintf("game over detected via HTTP state: %v", e.err)
}

func (e *gameOverFound) Unwrap() error { return e.err }

// Loop orchestrates the game loop: connecting via WebSocket, receiving
// observations via HTTP polling, delegating decisions to a Strategy, and
// submitting actions via WebSocket.
type Loop struct {
	api        *api.Client
	strategy   strategy.Strategy
	logger     *slog.Logger
	maxRetries int
	// pollTimeout bounds one "waiting for the turn to resolve" window.
	// Expiry is informational only (the game may be paused or waiting to
	// start) — see runOnConnection, audit #90.
	pollTimeout time.Duration
}

// New creates a new Loop.
func New(apiClient *api.Client, strat strategy.Strategy) *Loop {
	return &Loop{
		api:         apiClient,
		strategy:    strat,
		logger:      slog.Default(),
		maxRetries:  10,
		pollTimeout: 30 * time.Second,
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

// playGame runs one game: initial observation, the reconnect-guarded game
// loop, until the match ends. Returns the final observation and
// gameOver=true, or gameOver=false when the reconnect budget is exhausted
// (clean stop), or an error on context cancellation / fatal join rejection.
func (l *Loop) playGame(ctx context.Context) (*models.Observation, bool, error) {
	// Get initial observation.
	obs, err := l.api.GetObservation(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("failed to get initial observation: %w", err)
	}

	l.logger.Info("initial observation received", "turn", obs.Turn, "score", obs.Score)

	// Main game loop with reconnect. The budget is per game: a fresh game
	// starts with a fresh connection (AGENTS §13.4).
	maxReconnects := l.maxRetries
	reconnects := 0
	lastProgressTurn := obs.Turn
	for !obs.GameOver {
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
			// wait-for-next-game state is Run's job (§13.4, audit #183).
			var over *gameOverFound
			if errors.As(err, &over) {
				obs = over.obs
				break
			}
			// A fatal re-join rejection will not change between attempts:
			// retrying it burns the whole reconnect budget (~20 s of backoff)
			// and exits with the wrong reason. Stop now, like Python/C# do
			// (AGENTS §13.2, audit #127).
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
				// main() exit 1 for the same scenario (AGENTS §13.1.7,
				// audit #138).
				return obs, false, nil
			}
			time.Sleep(reconnectDelay)
			continue
		}
		// Audit #90: the counter is NOT reset here. A server that accepts
		// the upgrade and immediately drops the socket used to reset it on
		// every dial, so max_reconnects was unreachable and the loop ran
		// forever. Only real progress (the turn advanced) resets it.

		// Run the game loop on this connection until it breaks.
		obs, err = l.runOnConnection(ctx, conn, obs)
		if obs.Turn > lastProgressTurn {
			reconnects = 0
			lastProgressTurn = obs.Turn
		}
		if err != nil {
			if ctx.Err() != nil {
				return obs, false, ctx.Err()
			}
			l.logger.Warn("connection lost, will reconnect", "error", err)

			// Before reconnecting, check HTTP state — if game_over, end
			// the game (the wait-for-next-game state is Run's job, §13.4).
			newObs, checkErr := l.api.GetObservation(ctx)
			if checkErr == nil && newObs.GameOver {
				l.logger.Info("game over detected via HTTP state")
				obs = newObs
				break
			}

			reconnects++
			if reconnects >= maxReconnects {
				l.logger.Info("max reconnects reached, stopping", "max_reconnects", maxReconnects)
				// Same canonical exit as the connect-failure branch above
				// (AGENTS §13.1.7, audit #138): budget exhaustion is the
				// designed ~20 s stop, Python returns from run() and C#
				// breaks the loop — both with code 0.
				return obs, false, nil
			}
			// Backoff parity with the connect-failure path (#90): the
			// "connection lost" path used to hammer the server.
			time.Sleep(reconnectDelay)
			// Continue to reconnect on next iteration.
			continue
		}
		// err == nil means game over.
		break
	}

	return obs, true, nil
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
//     max_retries×reconnectDelay ≈ 20 s (§13.1.5, audit #102).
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
// kill the client after one recoverable disconnect (audit #47, audit #145).
// Only an invalidated token (StopGame/game reset invalidates all tokens)
// triggers a re-join for a fresh one.
func (l *Loop) connectOrReconnect(ctx context.Context) (*websocket.Conn, error) {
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
			return nil, fmt.Errorf("WebSocket dial failed: %w", err)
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
	// a new client for every reconnect (AGENTS §9, §10.3, audit #144;
	// the Python client re-joins through its shared client too).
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
		return nil, fmt.Errorf("WebSocket dial failed: %w (re-join also failed: %v)", err, joinErr)
	}
	// Join already stored the new token and WebSocket endpoint on this
	// client (client.go Join), no UpdateToken/UpdateWSURL round-trip.
	l.logger.Info("re-joined game", "player_id", joinResp.PlayerID)

	conn, err = l.api.ConnectWebSocket(ctx)
	if err != nil {
		return nil, fmt.Errorf("WebSocket dial failed after re-join: %w", err)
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
		strings.Contains(errStr, "game already started")
}

// runOnConnection runs the game loop on a single WebSocket connection.
// Uses HTTP polling for state updates and WebSocket only for action submission.
// Returns an error when the connection breaks, or nil when the game ends.
func (l *Loop) runOnConnection(ctx context.Context, conn *websocket.Conn, obs *models.Observation) (*models.Observation, error) {
	defer conn.Close()

	// Read loop: process incoming WebSocket messages (ping/pong, events).
	// Without this, server pings are never answered and the connection is
	// closed after the read deadline expires.
	done := make(chan struct{})
	gameOverReceived := false
	go func() {
		defer close(done)
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			// Control frames never reach this loop: gorilla's ReadMessage
			// hands pings to the ping handler installed in
			// ConnectWebSocket, which sends the pong serialized against
			// action writes (audit #52).
			var evt models.Event
			if err := json.Unmarshal(data, &evt); err == nil {
				switch evt.Type {
				case "GAME_OVER":
					gameOverReceived = true
					return
				case "ERROR":
					// A rejected action (stale turn, duplicate, not
					// enough energy) arrives as an ERROR event. Dropping
					// it silently made lost turns undiagnosable: the
					// main loop logs "action submitted" for every send,
					// accepted or not (audit #89).
					l.logger.Error("server rejected action",
						"message", evt.Message, "turn", evt.Turn)
				case "ACTION_ACCEPTED":
					l.logger.Debug("action accepted", "turn", evt.Turn)
				}
			}
		}
	}()

	// Main action loop.
	for !obs.GameOver {
		select {
		case <-ctx.Done():
			return obs, ctx.Err()
		default:
		}

		// Always fetch the latest observation before acting.
		// This ensures we submit at the current turn even if we reconnected
		// and the turn has advanced while we were disconnected.
		newObs, err := l.api.GetObservation(ctx)
		if err != nil {
			l.logger.Error("failed to get observation", "error", err)
			return obs, fmt.Errorf("failed to get observation: %w", err)
		}
		obs = newObs

		if obs.GameOver {
			break
		}

		// Turn 0 is the first playable turn: the engine accepts actions for it
		// even before the game starts (they wait in the action queue until
		// start). Do NOT wait for turn > 0 — that would hand bots a free
		// first turn (twclients/AGENTS §6).

		// Decide action.
		action := l.strategy.Decide(obs)

		// Build action message.
		msg := api.BuildActionMessage(obs.Turn, action)

		// Submit action via WebSocket.
		if err := l.api.SubmitActionWebSocket(conn, msg); err != nil {
			l.logger.Error("failed to submit action", "error", err, "turn", obs.Turn)
			// Connection is likely dead — exit to reconnect.
			return obs, fmt.Errorf("WebSocket write failed: %w", err)
		}

		l.logger.Info("action submitted", "turn", obs.Turn, "action", msg.Actions[0].Type)

		// Wait for turn resolution by polling observations via HTTP.
		// Audit #90: a poll-window expiry is NOT an error. A paused game
		// or a long pre-start wait simply does not advance the turn; the
		// old code treated 30s without progress as fatal, dropped a
		// healthy WebSocket and reconnected in a churn loop. A genuinely
		// dead connection is still detected — through the read loop (done)
		// and ctx cancellation.
		currentTurn := obs.Turn
		pollDeadline := time.Now().Add(l.pollTimeout)

		for obs.Turn == currentTurn && !obs.GameOver {
			select {
			case <-ctx.Done():
				return obs, ctx.Err()
			case <-done:
				// Read loop exited — check if it was GAME_OVER or connection error.
				if gameOverReceived {
					l.logger.Info("GAME_OVER received via WebSocket")
					return obs, nil
				}
				return obs, fmt.Errorf("WebSocket read loop exited")
			default:
			}

			time.Sleep(500 * time.Millisecond)
			newObs, err := l.api.GetObservation(ctx)
			if err != nil {
				l.logger.Error("failed to get observation during polling", "error", err)
				time.Sleep(1 * time.Second)
				continue
			}
			obs = newObs

			if obs.Turn != currentTurn {
				l.logger.Info("turn resolved", "previous_turn", currentTurn, "new_turn", obs.Turn, "score", obs.Score)
			} else if time.Now().After(pollDeadline) {
				l.logger.Info("turn not resolved within poll window — game may be paused or waiting to start, continuing to wait",
					"turn", currentTurn, "poll_timeout", l.pollTimeout.String())
				pollDeadline = time.Now().Add(l.pollTimeout)
			}
		}
	}

	<-done
	return obs, nil
}

// printFinalState prints the final game state including leaderboard.
// Output goes through the logger so it reaches both stdout and the log
// file (twclients/AGENTS §12.1), and the leaderboard fetch respects the
// caller's context instead of an uncancellable background one (#56).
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
