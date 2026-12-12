"""Game loop: connects, plays turns, and handles events."""

from __future__ import annotations

import asyncio
import logging
from typing import Optional

from .api import GameApiClient
from .models import ActionMessage, Event, Observation
from .strategy import IGameStrategy

logger = logging.getLogger(__name__)


class _Disconnected:
    """Sentinel type: the WebSocket itself was lost.

    Distinct from None, which means "no event arrived within the timeout
    but the connection is alive". A bare string sentinel could collide
    with data (audit #57)."""

    def __repr__(self) -> str:  # pragma: no cover - diagnostics only
        return "<disconnected>"


# Returned by _wait_for_observation when the connection is gone.
DISCONNECTED = _Disconnected()

# Pause between failed reconnect attempts in _recover. All three
# reference clients use the same 2 s backoff (Go loop.go, C#
# GameLoop.cs) so that with the default max_retries=10 every client
# exits ~20 s after the server disappears — none of them can survive
# into the next server run. The retries used to run back-to-back and
# the Python client died ~1 s after a server shutdown (audit #102).
RECONNECT_DELAY_SECONDS = 2.0


class GameLoop:
    """Orchestrates the game loop: connect → observe → decide → submit → repeat.

    Usage::

        loop = GameLoop(api_client, strategy)
        asyncio.run(loop.run())
    """

    def __init__(self, api_client: GameApiClient, strategy: IGameStrategy, max_retries: int = 10) -> None:
        self.api_client = api_client
        self.strategy = strategy
        self.max_retries = max_retries
        self._ws = None
        # Reconnect attempts made since the last turn progress (see
        # _note_progress). Instance state, not a local of run(): _recover
        # must be able to carry the count across call sites, otherwise a
        # connection that reconnects cleanly but never lets a turn resolve
        # resets the budget on every iteration (audit #128).
        self._reconnects = 0
        self._last_progress_turn: Optional[int] = None

    def _note_progress(self, observation: Observation) -> None:
        """Reset the reconnect budget only when the turn actually advanced.

        Parity with the Go client (loop.go resets on turn growth) and the
        C# client (resolves the turn): a reconnect that leaves the turn
        where it was is not evidence of a healthy connection, so it must
        keep counting towards max_reconnects (AGENTS §13.1, audit #128).
        """
        if self._last_progress_turn is None or observation.turn > self._last_progress_turn:
            self._last_progress_turn = observation.turn
            self._reconnects = 0

    async def run(self) -> None:
        """Game loop across games: play → game over → wait for the next match.

        A game over does NOT end the client (AGENTS §13.4): the final state
        is printed, then _wait_for_next_game stays alive until the server
        resets the match, re-joins per §13.2 and plays the next game. run()
        returns when the reconnect budget is exhausted (the designed ~20 s
        stop after the server disappears, §13.1.5) or a join is rejected
        fatally.
        """
        logger.info("Starting game loop")

        max_reconnects = self.max_retries

        # Everything from the first connect on must run inside the
        # try/finally: a failing initial connect() used to skip the
        # finally and leak the HTTP client / sockets (audit #88).
        try:
            # --- Connect ---
            self._ws = await self.api_client.connect()
            logger.info("WebSocket connected")

            while True:
                observation = await self._play_game(max_reconnects)
                if observation is None:
                    # Reconnect budget exhausted or fatal join rejection —
                    # clean stop (§13.1.5/§13.1.7).
                    return

                # --- Game over: print, then stay alive for the next game ---
                self._print_final_state(observation)
                self._print_leaderboard()
                logger.info("Game over — final score: %d", observation.score)

                if not await self._wait_for_next_game(max_reconnects):
                    return
        finally:
            await self.api_client.close()

    async def _play_game(self, max_reconnects: int) -> Optional[Observation]:
        """Play one match: initial observation, then observe → decide →
        submit until the game ends.

        Returns the final (game_over) observation, or None when the client
        must stop: the reconnect budget was exhausted or a re-join was
        rejected fatally. The budget is per game — a fresh game starts with
        a fresh connection (AGENTS §13.4).
        """
        self._reconnects = 0
        self._last_progress_turn = None

        # --- Receive initial events until we get an OBSERVATION ---
        observation = await self._wait_for_observation()
        if observation is DISCONNECTED:
            logger.warning("Connection lost before the first observation")
            observation = await self._recover(max_reconnects)
            if observation is None:
                return None
        elif observation is None:
            logger.error("Failed to receive initial observation")
            return None

        self._note_progress(observation)
        logger.info(
            "Initial state: turn=%d score=%d energy=%d cells=%d",
            observation.turn,
            observation.score,
            observation.energy,
            len(observation.get_owned_cells()),
        )

        # --- Main loop ---
        while not observation.game_over:
            # Turn 0 is the first playable turn: the engine accepts
            # actions for it even before the game starts (they wait in
            # the action queue until start). Do NOT wait for turn > 0 —
            # that would hand bots a free first turn (AGENTS §6).

            # Decide action
            action = self.strategy.decide(observation)

            # Build and submit action message
            msg = ActionMessage(type="ACTION", turn=observation.turn, actions=[action])
            success = await self.api_client.submit_action(msg)
            if not success:
                logger.error("Failed to submit action — reconnecting")
                observation = await self._recover(max_reconnects)
                if observation is None:
                    return None
                self._note_progress(observation)
                continue

            logger.info(
                "Turn %d: submitted %s action (target=%s)",
                observation.turn,
                action.type,
                f"({action.target.x}, {action.target.y})" if action.target else "none",
            )

            # Wait for turn resolution and next observation
            next_obs = await self._wait_for_observation()
            if next_obs is DISCONNECTED:
                logger.warning("Connection lost — attempting recovery")
                observation = await self._recover(max_reconnects)
                if observation is None:
                    return None
                self._note_progress(observation)
                continue
            if next_obs is None:
                # Event timeout, ws is alive — keep the previous
                # observation and keep waiting. Overwriting it with
                # None made the loop condition raise AttributeError on
                # the sentinel (audit #87).
                continue

            observation = next_obs
            self._note_progress(observation)

            logger.info(
                "Turn %d complete: score=%d energy=%d game_over=%s",
                observation.turn,
                observation.score,
                observation.energy,
                observation.game_over,
            )

        return observation

    async def _wait_for_next_game(self, max_reconnects: int) -> bool:
        """AGENTS §13.4: after a game over the client stays alive and waits
        for the server to reset the match (StopGame invalidates all tokens
        and reopens the join window, twserver/AGENTS §15). The HTTP state
        is polled every RECONNECT_DELAY_SECONDS:

          - state still game_over → the server is up, the operator simply
            has not started the next game yet: keep waiting, the failure
            budget is untouched;
          - state check fails (token invalidated) → re-join for a fresh
            token per §13.2; success means the next game window is open;
          - a fatal join rejection or an exhausted failure budget stops
            the client — a server process that disappears is still fatal
            within max_retries×2 s ≈ 20 s (§13.1.5, audit #102).

        Returns True when the client may resume playing with the current
        token.
        """
        logger.info("Waiting for the server to start the next game")
        failures = 0
        while True:
            await asyncio.sleep(RECONNECT_DELAY_SECONDS)

            try:
                obs = self.api_client.get_observation()
            except Exception as exc:
                logger.info("State check failed, re-joining for the next game: %s", exc)
            else:
                if not obs.game_over:
                    # Engine reset while our token stayed valid — resume.
                    logger.info("Match reset, resuming: turn=%d", obs.turn)
                    return True
                failures = 0  # the server is alive: waiting here is by design
                continue

            try:
                self.api_client.join(self.api_client.player_name)
                logger.info("Re-joined game for the next match")
            except Exception as exc:
                message = str(exc).lower()
                if ("game stopped" in message or "match is full" in message
                        or "already registered" in message
                        or "game already started" in message):
                    logger.info("Cannot re-join: %s", exc)
                    return False
                logger.warning("Re-join failed: %s", exc)
                failures += 1
                if failures >= max_reconnects:
                    logger.info("Max reconnects reached while waiting for "
                                "the next game, stopping")
                    return False
                continue

            # The old WebSocket was closed by StopGame — dial the fresh
            # token's connection before resuming. A failed dial is not
            # fatal here: _play_game's recovery path retries it through
            # _recover with the new token.
            try:
                self._ws = await self.api_client.connect()
                logger.info("Reconnected to WebSocket for the next game")
            except Exception as exc:
                logger.warning("WebSocket connect failed after re-join: %s", exc)
            return True

    async def _recover(self, max_reconnects: int) -> Optional[Observation]:
        """Reconnect until a fresh Observation arrives (audit #87).

        _reconnect returns the result of _wait_for_observation, which may
        be the DISCONNECTED sentinel when the fresh WebSocket died again
        while waiting. Callers used to check only for None and then read
        .game_over/.turn on the sentinel — AttributeError instead of a
        retry. Every attempt, including the ones that end DISCONNECTED,
        counts against max_reconnects. The counter lives on the instance
        and is reset only by _note_progress, so attempts accumulate across
        call sites — a connection that keeps dying without turn progress
        reaches the cap instead of churning forever (audit #128).
        Returns the Observation, or None when the loop must stop.
        """
        while True:
            self._reconnects += 1
            if self._reconnects >= max_reconnects:
                logger.info("Max reconnects reached (%d), stopping", max_reconnects)
                return None
            observation = await self._reconnect()
            if observation is None:
                return None
            if observation is not DISCONNECTED:
                return observation
            logger.warning("Still disconnected after recovery — retrying")
            await asyncio.sleep(RECONNECT_DELAY_SECONDS)

    async def _reconnect(self) -> Optional[Observation]:
        """Recover after a lost WebSocket connection.

        Flow required by twclients/AGENTS.md §13: on WS loss check
        game_over via HTTP first. During a match the server keeps a
        disconnected player registered with its token alive
        (twserver/AGENTS §15), so when the state check succeeds the
        WebSocket is reconnected with the SAME token — an unconditional
        re-join would hit "player name ... already registered" and kill
        the client after a single recoverable disconnect (audit #47).
        Only when the token was invalidated (StopGame) does the client
        re-join for a fresh one.
        Returns the next Observation, the DISCONNECTED sentinel when the
        fresh connection was lost again (also on retryable join/connect
        errors), or None to stop the loop.
        """
        token_valid = False
        try:
            obs = self.api_client.get_observation()
            if obs.game_over:
                logger.info("Game is over — stopping")
                return obs
            token_valid = True
        except Exception as exc:
            logger.info("State check failed (token invalidated?) %s", exc)

        rejoined = False
        if not token_valid:
            try:
                self.api_client.join(self.api_client.player_name)
                rejoined = True
            except Exception as exc:
                message = str(exc).lower()
                # Fatal re-join rejections (twclients/AGENTS §13.2): the
                # server will not accept this client again in this match.
                if ("game stopped" in message or "match is full" in message
                        or "already registered" in message
                        or "game already started" in message):
                    logger.info("Cannot re-join: %s", exc)
                    return None
                # Anything else (network error, timeout, transient 5xx)
                # is retryable per §13.2: raising out of _reconnect let it
                # escape run() and bypassed max_reconnects (audit #88).
                # Return the sentinel so _recover counts the attempt and
                # retries.
                logger.warning("Re-join failed: %s", exc)
                return DISCONNECTED

        try:
            self._ws = await self.api_client.connect()
        except Exception as exc:
            # Same rule as above: a failed WS handshake is recoverable and
            # must count against max_reconnects, not crash run() (#88).
            logger.warning("WebSocket connect failed: %s", exc)
            return DISCONNECTED
        if rejoined:
            logger.info("Re-joined and reconnected to WebSocket")
        else:
            logger.info("Reconnected to WebSocket with the existing token")
        return await self._wait_for_observation()

    async def _wait_for_observation(self) -> "Observation | None | _Disconnected":
        """Receive WebSocket events until an OBSERVATION is found.

        Returns the Observation; None on event timeout (connection is
        still alive); DISCONNECTED when the WebSocket itself was lost.
        """
        if self._ws is None:
            return DISCONNECTED

        while True:
            event = await self.api_client.receive_event(timeout=10.0)
            if event is None:
                if self.api_client._ws is None:
                    return DISCONNECTED
                logger.warning("Timeout waiting for event")
                return None

            logger.debug("Received event type=%s turn=%d", event.type, event.turn)

            if event.type == "OBSERVATION" and event.observation is not None:
                return event.observation

            if event.type == "GAME_OVER":
                logger.info("Server announced game over: %s", event.message)
                # Try to get final observation. get_observation is a
                # synchronous HTTP call — awaiting it raised TypeError,
                # swallowed below, so the final state was lost (#53).
                try:
                    obs = self.api_client.get_observation()
                    return obs
                except Exception:
                    return None

            if event.type == "ERROR":
                # A rejected action must NOT return None: the main loop
                # treats None as "event timeout, keep waiting" and would
                # immediately re-decide and re-submit the same turn — a
                # hot submit→ERROR loop until the server's per-player
                # pending-action cap is hit (audit #86). The turn resolves
                # on the server clock regardless, so keep waiting for the
                # next TURN_RESOLVED + OBSERVATION.
                logger.error("Server error: %s", event.message)
                continue

            if event.type == "TURN_RESOLVED":
                # Continue waiting for OBSERVATION
                continue

            if event.type == "ACTION_ACCEPTED":
                # Continue waiting for TURN_RESOLVED + OBSERVATION
                continue

            if event.type == "STILL_ALIVE":
                # Server heartbeat — just keep waiting
                continue

            # CONNECTED and other events — skip
            continue

    def _print_final_state(self, observation: Observation) -> None:
        """Log the final game state.

        Routed through the logger instead of print(): §11 requires the
        client output to reach both the console and the log file, and
        print() bypassed the dual writer — the final report was visible
        only in the terminal, while Go and C# log the same block (#197).
        """
        logger.info("=" * 50)
        logger.info("GAME OVER")
        logger.info("=" * 50)
        logger.info("Match ID:   %s", observation.match_id)
        logger.info("Your ID:    %s", observation.player_id)
        logger.info("Final Turn: %s", observation.turn)
        logger.info("Your Score: %s", observation.score)
        logger.info("Cells Owned: %s", len(observation.get_owned_cells()))
        logger.info("-" * 50)

        # All players, highest score first.
        for player in sorted(observation.players, key=lambda p: p.score, reverse=True):
            marker = " <-- YOU" if player.player_id == observation.player_id else ""
            status = "eliminated" if player.eliminated else ("connected" if player.connected else "disconnected")
            logger.info(
                "  %s: score=%s pos=(%s,%s) status=%s%s",
                player.player_id, player.score, player.x, player.y, status, marker,
            )
        logger.info("=" * 50)

    def _print_leaderboard(self) -> None:
        """Log the current leaderboard from the HTTP API (see #197)."""
        try:
            data = self.api_client.get_leaderboard()
            status = data.get("status", {})
            leaderboard = data.get("leaderboard", [])
            logger.info("Leaderboard:")
            for rank, player in enumerate(leaderboard, 1):
                logger.info("  %s. %s: score=%s", rank, player['player_id'], player['score'])
            logger.info("Game status: %s", status)
        except Exception as exc:
            logger.warning("Could not fetch leaderboard: %s", exc)
