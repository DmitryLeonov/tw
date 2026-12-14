"""Game loop: connects, plays turns, and handles events."""

from __future__ import annotations

import asyncio
import logging
from typing import Optional

from .api import EVENT_TIMEOUT_SECONDS, GameApiClient
from .models import ActionMessage, Observation
from .strategy import IGameStrategy

logger = logging.getLogger(__name__)


class FatalRejoinError(RuntimeError):
    """The server rejected a re-join with a verdict it will not lift (§13.2).

    This is NOT the ordinary stop: exhausting the reconnect budget is the
    designed way to leave a match whose server disappeared (§13.1.5, exit
    code 0), while a fatal verdict means the server refuses this client for
    the match. All three reference clients report it with exit code 1
    (AGENTS §13.1.7), so it travels out of run() as its own
    exception instead of hiding in the clean-stop return."""

    def __init__(self, verdict: str) -> None:
        super().__init__(verdict)
        self.verdict = verdict


class _Disconnected:
    """Sentinel type: the WebSocket itself was lost.

    Distinct from None, which means "no event arrived within the timeout
    but the connection is alive". A bare string sentinel could collide
    with data."""

    def __repr__(self) -> str:  # pragma: no cover - diagnostics only
        return "<disconnected>"


# Returned by _wait_for_observation when the connection is gone.
DISCONNECTED = _Disconnected()

# Pause between failed reconnect attempts in _recover. All three
# reference clients use the same 2 s backoff (Go loop.go, C#
# GameLoop.cs) so that with the default max_retries=10 every client
# exits ~20 s after the server disappears — none of them can survive
# into the next server run. The retries used to run back-to-back and
# the Python client died ~1 s after a server shutdown.
RECONNECT_DELAY_SECONDS = 2.0

# Join rejections the server will not lift for this match, so retrying is
# pointless (AGENTS §13.2). "game stopped" is unreachable over HTTP today and
# matched for compatibility with older servers (§13.2). "registration is
# closed" is the other legacy marker — deliberately NOT matched here: §13.2
# fixes the asymmetry (Go and C# match both legacy strings, Python only
# "game stopped"), so this tuple is the whole Python set. "removed by the
# operator" is the reserved-name verdict of a console removal — it stands
# until the match is restarted (twserver/AGENTS §15.7).
_FATAL_JOIN_MARKERS = (
    "game stopped",
    "match is full",
    "already registered",
    "game already started",
    "removed by the operator",
)


def _is_fatal_join_verdict(error: Exception) -> bool:
    """One place decides which join errors end the client (§13.2) — the
    recovery path and the wait-for-next-game path must agree."""
    message = str(error).lower()
    return any(marker in message for marker in _FATAL_JOIN_MARKERS)


class GameLoop:
    """Orchestrates the game loop over the canonical interaction scheme
    (AGENTS §6.1):

      - the WebSocket event stream is the state channel — the server pushes
        CONNECTED + OBSERVATION on every (re)connect and TURN_RESOLVED +
        OBSERVATION after every resolved turn;
      - actions are sent over the same WebSocket;
      - HTTP carries only join, the state slice used for recovery and the
        final snapshot, and the leaderboard;
      - one rule decides when a turn may be played: an OBSERVATION whose
        turn is greater than the one already played. STILL_ALIVE,
        ACTION_ACCEPTED, TURN_RESOLVED and ERROR are ordinary events, not
        turn signals;
      - if the event stream goes silent, exactly one HTTP state slice is
        taken. A slice that succeeds and is newer ends the wait; a slice
        that fails means the connection is dead and the client reconnects
        per §13.2.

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
        # resets the budget on every iteration.
        self._reconnects = 0
        self._last_progress_turn: Optional[int] = None

    def _note_progress(self, observation: Observation) -> None:
        """Reset the reconnect budget only when the turn actually advanced.

        Parity with the Go client (loop.go resets on turn growth) and the
        C# client (resolves the turn): a reconnect that leaves the turn
        where it was is not evidence of a healthy connection, so it must
        keep counting towards max_reconnects (AGENTS §13.1).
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
        stop after the server disappears, §13.1.5) and raises
        FatalRejoinError when a join is rejected fatally — the two have
        different exit codes (§13.1.7).
        """
        logger.info("Starting game loop")

        max_reconnects = self.max_retries

        # The connection is opened inside _play_game, through the same
        # recovery path as every later dial.
        try:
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

        # --- First connection. The WS handshake is an ordinary connection
        # attempt (§13.1.8), so a failure must not escape run() as a fatal
        # error: it is logged here, the wait below then reports the missing
        # connection as DISCONNECTED, and _recover/_reconnect retry it with
        # the shared budget and the 2 s backoff — or find game_over over HTTP
        # and move on to waiting for the next match (§13.4). Same ordering as
        # connectOrReconnect in Go and ConnectOrRecoverAsync in C#
        # A dial that is already up (the wait-for-next-game path
        # reconnected) is left alone.
        if self._ws is None:
            try:
                self._ws = await self.api_client.connect()
                logger.info("WebSocket connected")
            except Exception as exc:
                logger.warning("WebSocket connect failed: %s", exc)

        # --- First state arrives on the state channel, exactly like every
        # later one: the server sends CONNECTED + OBSERVATION right after
        # the handshake (round_manager.Connect), so no HTTP read is needed.
        # not_before = -1 accepts that observation whatever its turn.
        observation = await self._wait_for_observation()
        if observation is DISCONNECTED:
            logger.warning("Connection lost before the first observation")
            observation = await self._recover(max_reconnects)
            if observation is None:
                return None
        elif observation is None:
            # Defensive only: with the §6.1 fallback a live connection
            # always yields a state or the DISCONNECTED sentinel.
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
        # submitted_turn enforces "one action per turn" (§6.1). A wait can
        # end with nothing new (paused match, waiting to start); re-deciding
        # and re-submitting then pushes a second action for the same turn
        # into the server queue, which the engine rejects with ERROR
        # ("action already submitted for this turn"). It is reset whenever a
        # new WebSocket is established: the action may have been lost with
        # the old connection, and a duplicate costs only an ERROR.
        submitted_turn = -1

        while not observation.game_over:
            # Turn 0 is the first playable turn: the engine accepts
            # actions for it even before the game starts (they wait in
            # the action queue until start). Do NOT wait for turn > 0 —
            # that would hand bots a free first turn (AGENTS §6).
            if observation.turn != submitted_turn:
                # Decide action. The strategy is student-edited code: an
                # exception from it must not reach main (traceback, exit 1,
                # and the server keeps the registration — a restart with the
                # same name is a fatal 409 until the match is restarted).
                # Route it through the same recovery path a connection
                # failure takes, the verdict C# pins for a throwing
                # strategy (#322).
                try:
                    action = self.strategy.decide(observation)
                except Exception:
                    logger.exception("Strategy failed — reconnecting")
                    observation = await self._recover(max_reconnects)
                    if observation is None:
                        return None
                    self._note_progress(observation)
                    submitted_turn = -1
                    continue

                # Build and submit action message
                msg = ActionMessage(type="ACTION", turn=observation.turn, actions=[action])
                success = await self.api_client.submit_action(msg)
                if not success:
                    logger.error("Failed to submit action — reconnecting")
                    observation = await self._recover(max_reconnects)
                    if observation is None:
                        return None
                    self._note_progress(observation)
                    submitted_turn = -1
                    continue

                submitted_turn = observation.turn
                logger.info(
                    "Turn %d: submitted %s action (target=%s)",
                    observation.turn,
                    action.type,
                    f"({action.target.x}, {action.target.y})" if action.target else "none",
                )

            # Wait for the next turn's observation on the state channel
            next_obs = await self._wait_for_observation(observation.turn)
            if next_obs is DISCONNECTED:
                logger.warning("Connection lost — attempting recovery")
                observation = await self._recover(max_reconnects)
                if observation is None:
                    return None
                self._note_progress(observation)
                submitted_turn = -1
                continue
            if next_obs is None:
                # Nothing new arrived while the connection stayed alive:
                # the match is paused or waiting to start. Overwriting the
                # observation with None made the loop condition raise
                # AttributeError on it, and re-submitting the
                # same turn is what submitted_turn now prevents.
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
            within max_retries×2 s ≈ 20 s (§13.1.5).

        Returns True when the client may resume playing with the current
        token. Raises FatalRejoinError on a fatal join verdict (§13.2) —
        that is exit code 1, not the clean stop of the exhausted budget
        (§13.1.7).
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
                if _is_fatal_join_verdict(exc):
                    logger.info("Cannot re-join: %s", exc)
                    raise FatalRejoinError(str(exc)) from exc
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
        """Reconnect until a fresh Observation arrives.

        _reconnect returns the result of _wait_for_observation, which may
        be the DISCONNECTED sentinel when the fresh WebSocket died again
        while waiting. Callers used to check only for None and then read
        .game_over/.turn on the sentinel — AttributeError instead of a
        retry. Every attempt, including the ones that end DISCONNECTED,
        counts against max_reconnects. The counter lives on the instance
        and is reset only by _note_progress, so attempts accumulate across
        call sites — a connection that keeps dying without turn progress
        reaches the cap instead of churning forever.
        Returns the Observation, or None when the loop must stop.
        Raises FatalRejoinError straight through: a verdict the server will
        not lift must not be swallowed by the retry loop (§13.2).
        """
        while True:
            # §13.1.5: the backoff belongs to the attempt, not
            # to how the previous attempt ended. Sleeping only after a
            # DISCONNECTED result let a flapping connection — the dial and
            # the state arrive, but the socket dies before the turn resolves
            # — burn the whole budget in milliseconds, because every
            # _reconnect then succeeded and returned without a pause.
            # Gating the sleep on self._reconnects (reset only by
            # _note_progress, i.e. by real turn progress) also covers the
            # retries spread over several _recover calls, which is what the
            # Go and C# play loops do: they back off before every dial that
            # follows a recovery without progress.
            if self._reconnects:
                await asyncio.sleep(RECONNECT_DELAY_SECONDS)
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

    async def _reconnect(self) -> Optional[Observation]:
        """Recover after a lost WebSocket connection.

        Flow required by twclients/AGENTS.md §13: on WS loss check
        game_over via HTTP first. During a match the server keeps a
        disconnected player registered with its token alive
        (twserver/AGENTS §15), so when the state check succeeds the
        WebSocket is reconnected with the SAME token — an unconditional
        re-join would hit "player name ... already registered" and kill
        the client after a single recoverable disconnect.
        Only when the token was invalidated (StopGame) does the client
        re-join for a fresh one.
        Returns the next Observation, the DISCONNECTED sentinel when the
        fresh connection was lost again (also on retryable join/connect
        errors), or None to stop the loop.
        Raises FatalRejoinError on a re-join rejection the server will not
        lift (§13.2) — the verdict has to reach run(), not be counted as one
        more reconnect attempt.
        """
        token_valid = False
        try:
            obs = self.api_client.get_observation()
            if obs.game_over:
                # Not a stop: the caller returns to the game-over branch,
                # which prints the final state and waits for the next match
                # (§13.4).
                logger.info("Game is over — waiting for the next match")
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
                # Fatal re-join rejections (twclients/AGENTS §13.2): the
                # server will not accept this client again in this match.
                # The verdict stops the whole loop, and run_game maps it to
                # exit code 1 — a refusal by the server is a failure, not the
                # designed clean stop of an exhausted budget (§13.1.7).
                if _is_fatal_join_verdict(exc):
                    logger.info("Cannot re-join: %s", exc)
                    raise FatalRejoinError(str(exc)) from exc
                # Anything else (network error, timeout, transient 5xx)
                # is retryable per §13.2: raising out of _reconnect let it
                # escape run() and bypassed max_reconnects.
                # Return the sentinel so _recover counts the attempt and
                # retries.
                logger.warning("Re-join failed: %s", exc)
                return DISCONNECTED

        try:
            self._ws = await self.api_client.connect()
        except Exception as exc:
            # Same rule as above: a failed WS handshake is recoverable and
            # must count against max_reconnects, not crash run().
            logger.warning("WebSocket connect failed: %s", exc)
            return DISCONNECTED
        if rejoined:
            logger.info("Re-joined and reconnected to WebSocket")
        else:
            logger.info("Reconnected to WebSocket with the existing token")
        # Fresh connection: the server pushes CONNECTED + OBSERVATION with
        # the current state, so this wait accepts any turn (not_before=-1)
        # instead of insisting on a newer one — resuming after a reconnect
        # needs no HTTP read (§6.1).
        return await self._wait_for_observation()

    async def _wait_for_observation(self, not_before: int = -1) -> "Observation | None | _Disconnected":
        """Wait for the next state on the WebSocket state channel.

        Canonical turn rule (AGENTS §6.1): the next state is the first
        OBSERVATION whose turn is greater than not_before; not_before < 0
        (a fresh connection) accepts whatever the server pushes there.
        Everything else is an ordinary event, not a turn signal: STILL_ALIVE
        is the heartbeat, ACTION_ACCEPTED only says the action entered the
        turn's queue, TURN_RESOLVED announces the verdicts and the
        OBSERVATION that follows them, and ERROR is the verdict of one
        rejected action — the turn resolves on the server clock regardless,
        so none of them ends the wait.

        If the event stream stays silent for EVENT_TIMEOUT_SECONDS, exactly
        one HTTP state slice is taken — the fallback of §6.1, not a polling
        loop. A slice that fails means the peer is gone even though the
        socket still looks alive, which is reported as DISCONNECTED so the
        caller runs the §13.2 recovery (the old HTTP-polling
        clients logged such failures and kept polling, leaving the client a
        zombie on a half-open connection).

        Returns the Observation; None when nothing new arrived and the
        connection is alive; DISCONNECTED when the WebSocket itself was lost.
        """
        if self._ws is None:
            return DISCONNECTED

        while True:
            event = await self.api_client.receive_event(timeout=EVENT_TIMEOUT_SECONDS)
            if event is None:
                if self.api_client._ws is None:
                    return DISCONNECTED

                # Silent event stream on a live socket: one state slice.
                try:
                    slice_obs = self.api_client.get_observation()
                except Exception as exc:
                    logger.warning("Event stream silent and state check failed: %s", exc)
                    return DISCONNECTED
                if slice_obs.game_over or slice_obs.turn > not_before:
                    logger.info(
                        "State taken from the HTTP slice: turn=%d score=%d "
                        "(event budget %ss)",
                        slice_obs.turn,
                        slice_obs.score,
                        EVENT_TIMEOUT_SECONDS,
                    )
                    return slice_obs
                logger.info(
                    "Event stream silent, state unchanged — game may be paused or "
                    "waiting to start, continuing to wait (turn %d)",
                    slice_obs.turn,
                )
                continue

            logger.debug("Received event type=%s turn=%d", event.type, event.turn)

            if event.type == "OBSERVATION":
                if event.observation is None:
                    # Parity with Go, which warns on this frame: an
                    # OBSERVATION without a payload is a server anomaly,
                    # and silently dropping it left no trace (#330).
                    logger.warning("OBSERVATION event without a payload — ignored")
                    continue
                obs = event.observation
                if obs.game_over or obs.turn > not_before:
                    return obs
                logger.debug(
                    "Observation of an already played turn ignored: turn=%d, waiting for >%d",
                    obs.turn, not_before,
                )
                continue

            if event.type == "GAME_OVER":
                logger.info("Server announced game over: %s", event.message)
                # The event carries no payload (round_manager.broadcastGameOver),
                # so this HTTP read is the only way to get the final snapshot.
                # get_observation is a synchronous HTTP call — awaiting it
                # raised TypeError, swallowed below, so the final state was
                # lost. A snapshot that cannot be read still has to be a
                # finished match: _play_game reads a plain None as "the
                # reconnect budget is spent" and exits the process instead of
                # waiting for the next game (§13.4). The synthetic snapshot is
                # what the Go client does in the same case (loop.go).
                try:
                    obs = self.api_client.get_observation()
                    return obs
                except Exception as exc:
                    logger.warning(
                        "final state could not be read after game over: %s", exc,
                    )
                    return Observation.final_snapshot()

            if event.type == "ERROR":
                # A rejected action must NOT end the wait: the main loop
                # treats a plain None as "nothing new, keep waiting" and
                # would immediately re-decide and re-submit the same turn —
                # a hot submit→ERROR loop until the server's per-player
                # pending-action cap is hit. The turn resolves
                # on the server clock regardless, so keep waiting for the
                # next TURN_RESOLVED + OBSERVATION.
                logger.error("Server error: %s", event.message)
                continue

            # TURN_RESOLVED, ACTION_ACCEPTED, STILL_ALIVE (server
            # heartbeat), CONNECTED and any other event: the state itself
            # is what ends the wait, so keep waiting.
            continue

    def _print_final_state(self, observation: Observation) -> None:
        """Log the final game state.

        Routed through the logger instead of print(): §11 requires the
        client output to reach both the console and the log file, and
        print() bypassed the dual writer — the final report was visible
        only in the terminal, while Go and C# log the same block.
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
        """Log the current leaderboard from the HTTP API (see)."""
        try:
            data = self.api_client.get_leaderboard()
            status = data.get("status", {})
            leaderboard = data.get("leaderboard")
            if not isinstance(leaderboard, list):
                # Parity with Go/C#: a response without a list (missing key
                # or null) is a data problem and must be reported as one —
                # an empty table printed silently blamed the scoreboard,
                # and a null reaching the loop turned into a network error
                # from the except below (#326).
                logger.warning("Leaderboard response has no list")
                leaderboard = []
            logger.info("Leaderboard:")
            for rank, player in enumerate(leaderboard, 1):
                # Go skips non-object entries and defaults a missing score;
                # C# reads the fields with TryGetProperty. Unchecked indexing
                # here turned a malformed payload into a KeyError swallowed
                # by the except below — reported as "Could not fetch
                # leaderboard", which points at the network, not the data.
                if not isinstance(player, dict):
                    continue
                logger.info("  %s. %s: score=%s", rank,
                            player.get("player_id", "?"), player.get("score", "?"))
            logger.info("Game status: %s", status)
        except Exception as exc:
            logger.warning("Could not fetch leaderboard: %s", exc)
