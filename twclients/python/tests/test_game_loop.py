"""Tests for the game loop: the canonical interaction scheme (AGENTS §6.1),
reconnection and re-join with a fresh token (§13.2), the wait for the next
game (§13.4) and the logging setup."""

import asyncio
import logging

import pytest

from client.api import EVENT_TIMEOUT_SECONDS
from client.game_loop import DISCONNECTED, FatalRejoinError, GameLoop, _FATAL_JOIN_MARKERS
from client.models import Action, Event, JoinResponse, Observation, PublicPlayer
from main import setup_logging


def make_observation(game_over: bool = False, turn: int = 1) -> Observation:
    return Observation(
        match_id="m1",
        player_id="p1",
        turn=turn,
        game_over=game_over,
        width=40,
        height=40,
        energy=5,
        score=10,
        cells=[],
        players=[],
        available_actions=["pass"],
    )


class FakeApi:
    """Stub API client recording reconnection interactions."""

    def __init__(self, *, state_raises=False, game_over=False,
                 join_error=None, ws_error=None):
        self.player_name = "StudentBot"
        self.state_raises = state_raises
        self.game_over = game_over
        self.join_error = join_error
        self.ws_error = ws_error
        self.joined_names = []
        self.connects = 0
        self.closed = False

    def get_observation(self):
        if self.state_raises:
            raise RuntimeError("observation failed with status 401: unauthorized")
        return make_observation(self.game_over)

    def join(self, name):
        if self.join_error:
            raise RuntimeError(self.join_error)
        self.joined_names.append(name)
        return JoinResponse(player_id="p1", token="fresh-token", websocket_url="/ws")

    async def connect(self):
        self.connects += 1
        if self.ws_error:
            raise self.ws_error
        return object()  # dummy ws

    async def close(self):
        self.closed = True


class DeadLoop(GameLoop):
    """GameLoop whose observation wait stops right after reconnection."""

    async def _wait_for_observation(self, not_before: int = -1):
        return make_observation()


def test_reconnect_rejoins_with_fresh_token():
    """AGENTS §13.2: WS loss -> HTTP check -> Join (new token) -> reconnect."""
    api = FakeApi(state_raises=True)  # old token was invalidated
    loop = DeadLoop(api_client=api, strategy=None)

    result = asyncio.run(loop._reconnect())

    assert api.joined_names == ["StudentBot"]
    assert api.connects == 1
    assert result is not None


def test_reconnect_stops_when_game_over():
    api = FakeApi(game_over=True)
    loop = DeadLoop(api_client=api, strategy=None)

    result = asyncio.run(loop._reconnect())

    assert api.joined_names == []  # no re-join after game over
    assert api.connects == 0
    assert result is not None and result.game_over


def test_reconnect_raises_when_join_reports_game_stopped():
    """AGENTS §13.2/§13.1.7: a verdict the server will not lift
    ends the loop as an error, not as the clean stop of an exhausted budget —
    the Go client returns errFatalJoin and C# reports GameOutcome.Fatal, and
    both exit 1."""
    api = FakeApi(state_raises=True,
                  join_error="join failed with status 400: game stopped — restart to play again")
    loop = DeadLoop(api_client=api, strategy=None)

    with pytest.raises(FatalRejoinError):
        asyncio.run(loop._reconnect())

    assert api.connects == 0


def test_reconnect_retries_on_unexpected_join_error():
    """AGENTS §13.2: only the listed join rejections are fatal; anything
    else (5xx, network) is retryable. The old bare raise escaped run()
    and bypassed max_reconnects — the previous version of
    this test pinned that wrong behaviour."""
    api = FakeApi(state_raises=True, join_error="join failed with status 500: boom")
    loop = DeadLoop(api_client=api, strategy=None)

    result = asyncio.run(loop._reconnect())

    assert result is DISCONNECTED
    assert api.connects == 0


@pytest.mark.parametrize("marker", _FATAL_JOIN_MARKERS)
def test_operator_removal_verdict_is_fatal(marker):
    """AGENTS §13.2,: the server reserves the name of a client
    the operator removed (twserver POST /api/v1/remove) until the match is
    restarted, so its re-join verdict — matched by every marker below —
    ends the client as FatalRejoinError (exit 1), not as a retryable loss."""
    api = FakeApi(
        state_raises=True,
        join_error=f'join failed with status 409: {{"error":"player name \\"S\\\" '
                   f'{marker} — re-registration is closed until the match is restarted"}}',
    )
    loop = DeadLoop(api_client=api, strategy=None)

    with pytest.raises(FatalRejoinError):
        asyncio.run(loop._reconnect())


def test_reconnect_returns_sentinel_on_connect_failure():
    """A failed WebSocket handshake during recovery is recoverable: it
    must become the DISCONNECTED sentinel (counted, retried), not an
    exception out of run()."""
    api = FakeApi(ws_error=OSError("connection refused"))
    loop = DeadLoop(api_client=api, strategy=None)

    result = asyncio.run(loop._reconnect())

    assert result is DISCONNECTED
    assert api.connects == 1


def test_recover_backoff_between_retries(monkeypatch):
    """_recover retried back-to-back — with max_retries=10
    the Python client died ~1 s after the server disappeared while the
    C# client survived ~50 s (5 s delay) and could re-register into the
    NEXT server run. All three clients now share the same 2 s backoff."""
    import client.game_loop as gl

    assert gl.RECONNECT_DELAY_SECONDS == 2.0  # parity pin: Go/C# use 2 s

    sleeps = []

    async def fake_sleep(delay):
        sleeps.append(delay)

    monkeypatch.setattr(gl.asyncio, "sleep", fake_sleep)

    api = FakeApi(state_raises=True,
                  join_error="join request failed: connection refused")
    loop = DeadLoop(api_client=api, strategy=None)

    result = asyncio.run(loop._recover(3))

    assert result is None  # stopped at max_reconnects
    # Two failed attempts before the cap, each followed by one backoff.
    assert sleeps == [gl.RECONNECT_DELAY_SECONDS] * 2


def test_game_over_event_returns_final_observation():
    """§6.1: the GAME_OVER event carries no payload
    (twserver/internal/server/round_manager.go broadcastGameOver sends only
    the type and a message), so the final snapshot must be read over HTTP —
    this is the one state read the canonical scheme keeps at the end of a
    match. get_observation is synchronous — the old code awaited it, the
    TypeError was swallowed by except Exception and the final state was
    lost."""
    class GameOverApi:
        player_name = "StudentBot"

        def __init__(self):
            self._ws = object()  # connection still alive
            self.state_calls = 0

        async def receive_event(self, timeout=10.0):
            return Event(type="GAME_OVER", turn=5, message="game over")

        def get_observation(self):
            self.state_calls += 1
            return make_observation(game_over=True, turn=7)

    api = GameOverApi()
    loop = GameLoop(api_client=api, strategy=None)
    loop._ws = object()

    result = asyncio.run(loop._wait_for_observation())

    assert result is not None
    assert result.game_over
    assert result.turn == 7, "the final snapshot did not come from the HTTP state read"
    assert api.state_calls == 1


def test_game_over_event_with_unreadable_state_still_reports_a_finished_match():
    """§13.4: a GAME_OVER whose final snapshot cannot be read is still a game
    over. Returning None made _play_game report "reconnect budget exhausted"
    and run() exited the process instead of waiting for the next match — the
    Go client keeps a synthetic game_over snapshot in the same case."""
    class UnreadableGameOverApi:
        player_name = "StudentBot"

        def __init__(self):
            self._ws = object()  # connection still alive

        async def receive_event(self, timeout=10.0):
            return Event(type="GAME_OVER", turn=5, message="game over")

        def get_observation(self):
            raise RuntimeError("observation failed with status 500")

    api = UnreadableGameOverApi()
    loop = GameLoop(api_client=api, strategy=None)
    loop._ws = object()

    result = asyncio.run(loop._wait_for_observation())

    assert result is not None, "the game-over branch reported a stop, not a match end"
    assert result.game_over
    assert result.cells == [] and result.players == []


def test_unreadable_final_snapshot_waits_for_the_next_game(monkeypatch):
    """Same case one level up: run() must reach the wait for the next match
    (§13.4) instead of returning from the loop as if the budget were spent."""
    events = [
        Event(type="OBSERVATION", turn=1, observation=make_observation()),
        Event(type="GAME_OVER", turn=1, message="game over"),
    ]

    class UnreadableScriptedApi(ScriptedApi):
        def get_observation(self):
            raise RuntimeError("observation failed with status 500")

        def get_leaderboard(self):
            return {"status": {"turn": 1}, "leaderboard": []}

    api = UnreadableScriptedApi(events)

    class NextGameLoop(SingleGameLoop):
        waited = False

        async def _wait_for_next_game(self, max_reconnects: int) -> bool:
            self.waited = True
            return False

    loop = NextGameLoop(api_client=api, strategy=PassStrategy())
    asyncio.run(loop.run())

    assert loop.waited, "the client exited instead of waiting for the next match"
    assert api.closed


def test_reconnect_raises_when_join_reports_already_registered():
    """AGENTS §13.2: 'player name ... already registered' is fatal — the
    client must stop, not crash, and not report it as a clean
    stop."""
    api = FakeApi(state_raises=True, join_error=(
        'join failed with status 409: {"error":"player name \\"StudentBot\\" '
        'already registered as p1"}'
    ))
    loop = DeadLoop(api_client=api, strategy=None)

    with pytest.raises(FatalRejoinError) as exc:
        asyncio.run(loop._reconnect())

    assert "already registered" in str(exc.value)
    assert api.connects == 0


def test_reconnect_keeps_live_token_without_rejoin():
    """Mid-match the server keeps a disconnected player registered with a
    live token (twserver/AGENTS §15): when the HTTP state check succeeds
    the WS must reconnect with the SAME token — no re-join."""
    api = FakeApi()  # state check succeeds: token is still valid
    loop = DeadLoop(api_client=api, strategy=None)

    result = asyncio.run(loop._reconnect())

    assert api.joined_names == []  # token alive → no re-join
    assert api.connects == 1
    assert result is not None


def test_reconnect_survives_disconnect_with_live_token():
    """Live-server behaviour: re-joining while still registered answers
    409 "already registered". The old unconditional re-join raised out of
    _reconnect and exited the client with code 1 after one recoverable
    disconnect."""
    api = FakeApi(join_error=(
        'join failed with status 409: {"error":"player name \\"StudentBot\\" '
        'already registered as p1"}'
    ))
    loop = DeadLoop(api_client=api, strategy=None)

    result = asyncio.run(loop._reconnect())

    assert api.connects == 1
    assert result is not None


def test_wait_for_observation_reports_disconnected():
    loop = GameLoop(api_client=FakeApi(), strategy=None)
    loop._ws = None
    result = asyncio.run(loop._wait_for_observation())
    assert result is DISCONNECTED
    # The sentinel must not be a bare string that could collide with
    # payload data.
    assert not isinstance(result, str)


def test_api_client_join_updates_token():
    """Real join() must store the fresh token on the client for re-join."""
    from client.api import GameApiClient

    class FakeResp:
        status_code = 200

        @staticmethod
        def json():
            return {"player_id": "p1", "token": "fresh", "websocket_url": "/ws"}

    client = GameApiClient(base_url="http://localhost:8080", token="old",
                           player_name="StudentBot")
    client._http_client.post = lambda *a, **k: FakeResp()  # type: ignore[assignment]
    try:
        result = client.join("StudentBot")
        assert result.token == "fresh"
        assert client.token == "fresh"
    finally:
        client._http_client.close()


def test_setup_logging_adds_stream_and_file_handler(tmp_path):
    """basicConfig must run first, otherwise stdout logging stays unconfigured."""
    root = logging.getLogger()
    saved_handlers, saved_level = root.handlers[:], root.level
    try:
        root.handlers.clear()
        log_file = tmp_path / "logs" / "bot.log"
        setup_logging("INFO", str(log_file))
        kinds = [type(h) for h in root.handlers]
        assert logging.StreamHandler in kinds
        assert logging.FileHandler in kinds
        assert any(isinstance(h, logging.FileHandler)
                   and log_file.name in h.baseFilename for h in root.handlers)
    finally:
        for h in root.handlers:
            if isinstance(h, logging.FileHandler):
                h.close()
        root.handlers = saved_handlers
        root.level = saved_level


def test_setup_logging_accepts_shared_level_values():
    """log_level accepts DEBUG, INFO, WARN, WARNING, ERROR — the same set as
    the Go client (twclients/AGENTS §11). The old getattr()
    lookup had no WARN, so the Go value silently degraded to INFO."""
    root = logging.getLogger()
    saved_handlers, saved_level = root.handlers[:], root.level
    try:
        root.handlers.clear()
        setup_logging("WARN")
        assert root.level == logging.WARNING
    finally:
        for h in root.handlers:
            if isinstance(h, logging.FileHandler):
                h.close()
        root.handlers = saved_handlers
        root.level = saved_level


def test_setup_logging_unknown_level_warns_and_falls_back_to_info():
    """A log_level outside the shared set (DEBUG, INFO, WARN, WARNING, ERROR)
    must fall back to INFO and say so in the log, not fail silently. The old
    getattr() lookup also accepted CRITICAL/FATAL/NOTSET — values the Go
    client does not have."""
    root = logging.getLogger()
    main_logger = logging.getLogger("main")
    saved_handlers, saved_level = root.handlers[:], root.level
    saved_main_handlers = main_logger.handlers[:]
    records = []
    capture = logging.Handler()
    capture.emit = records.append
    main_logger.addHandler(capture)
    try:
        root.handlers.clear()
        setup_logging("CRITICAL")
        assert root.level == logging.INFO
        assert any("unknown log_level" in r.getMessage() for r in records), \
            "unknown log_level must be reported in the log"
    finally:
        main_logger.handlers = saved_main_handlers
        for h in root.handlers:
            if isinstance(h, logging.FileHandler):
                h.close()
        root.handlers = saved_handlers
        root.level = saved_level


class PassStrategy:
    """Stub strategy: always pass, so submit counts are deterministic."""

    def decide(self, observation):
        return Action(type="pass")


class SingleGameLoop(GameLoop):
    """GameLoop pinned to one match: _wait_for_next_game (AGENTS §13.4)
    immediately says "stop" instead of waiting for the next game. Used by
    tests that end on game over and assert the single-match behaviour."""

    async def _wait_for_next_game(self, max_reconnects: int) -> bool:
        return False


class ScriptedApi:
    """Fake API replaying a fixed WS event script and counting submits."""

    player_name = "StudentBot"

    def __init__(self, events):
        self._events = list(events)
        self._ws = object()
        self.submits = 0
        self.closed = False

    async def connect(self):
        return self._ws

    async def submit_action(self, action_message):
        self.submits += 1
        return True

    async def receive_event(self, timeout=None):
        if self._events:
            return self._events.pop(0)
        return None

    def get_observation(self):
        return make_observation(game_over=True)

    def get_leaderboard(self):
        return {"status": {"turn": 5}, "leaderboard": []}

    async def close(self):
        self.closed = True


def test_rejected_action_does_not_resubmit_turn():
    """An ERROR event must not be conflated with an event
    timeout. The old code returned None on ERROR, the main loop treated
    that as 'keep waiting', fell through to decide+submit again and spun
    a hot submit→ERROR loop on the same turn (4 submits for 3 ERRORs).
    The fixed loop swallows ERROR inside _wait_for_observation and waits
    for the next OBSERVATION — exactly one submit per turn."""
    events = [
        Event(type="OBSERVATION", turn=1, observation=make_observation()),
        Event(type="ERROR", turn=1, message="invalid action"),
        Event(type="ERROR", turn=1, message="invalid action"),
        Event(type="ERROR", turn=1, message="invalid action"),
        Event(type="GAME_OVER", turn=1, message="game over"),
    ]
    api = ScriptedApi(events)
    loop = SingleGameLoop(api_client=api, strategy=PassStrategy())

    asyncio.run(loop.run())

    assert api.submits == 1, f"re-submitted the same turn {api.submits} times"
    assert api.closed


class FlakyApi:
    """Fake API whose WebSocket keeps dying; HTTP state stays valid."""

    player_name = "StudentBot"

    def __init__(self):
        self._ws = object()
        self.connects = 0
        self._events_seen = 0

    async def connect(self):
        self.connects += 1
        self._ws = object()
        return self._ws

    async def submit_action(self, action_message):
        return True

    async def receive_event(self, timeout=None):
        self._events_seen += 1
        if self._events_seen == 1:
            return Event(type="OBSERVATION", turn=1, observation=make_observation())
        if self._events_seen in (2, 3):
            # Connection dies: receive_event returns None and clears _ws,
            # which _wait_for_observation turns into the DISCONNECTED
            # sentinel — once in the main loop, once inside recovery.
            self._ws = None
            return None
        return Event(type="OBSERVATION", turn=2, observation=make_observation(game_over=True))

    def get_observation(self):
        return make_observation()  # token still valid, match not over

    def get_leaderboard(self):
        return {"status": {"turn": 2}, "leaderboard": []}

    async def close(self):
        pass


def test_recovery_survives_second_disconnect(monkeypatch):
    """_reconnect can return the DISCONNECTED sentinel (the
    fresh WS died again while waiting for OBSERVATION). The call sites
    checked only for None, so the sentinel reached the loop condition and
    the client crashed with AttributeError instead of retrying."""
    monkeypatch.setattr("client.game_loop.RECONNECT_DELAY_SECONDS", 0)
    api = FlakyApi()
    loop = SingleGameLoop(api_client=api, strategy=PassStrategy(), max_retries=10)

    asyncio.run(loop.run())  # must not raise

    assert api.connects == 3  # initial + two recovery attempts


class FlappingApi:
    """Fake API whose WebSocket dies right after delivering the observation
    of a turn that never advances: every reconnect succeeds, no progress."""

    player_name = "StudentBot"

    def __init__(self):
        self._ws = object()
        self.connects = 0
        self._receives = 0

    async def connect(self):
        self.connects += 1
        self._ws = object()
        return self._ws

    async def submit_action(self, action_message):
        return True

    async def receive_event(self, timeout=None):
        self._receives += 1
        if self.connects > 10:
            # Safety net: the old code churned forever, so end the game and
            # let the assertion report the missing cap instead of hanging.
            return Event(type="OBSERVATION", turn=1,
                         observation=make_observation(game_over=True))
        if self._receives % 2 == 1:
            return Event(type="OBSERVATION", turn=1, observation=make_observation())
        self._ws = None  # the fresh connection died before the turn resolved
        return None

    def get_observation(self):
        return make_observation()  # token still valid, turn unchanged

    def get_leaderboard(self):
        return {"status": {"turn": 1}, "leaderboard": []}

    async def close(self):
        pass


def test_flapping_connection_stops_at_max_reconnects(monkeypatch):
    """The reconnect counter was reset after every successful
    _recover, so a connection that reconnects cleanly but never lets a turn
    resolve churned forever — max_reconnects was unreachable, unlike Go
    (resets on turn progress) and C# (resets when the turn resolves)."""
    monkeypatch.setattr("client.game_loop.RECONNECT_DELAY_SECONDS", 0)
    api = FlappingApi()
    loop = GameLoop(api_client=api, strategy=PassStrategy(), max_retries=4)

    asyncio.run(loop.run())  # must return, not spin

    # initial connect + 3 recovery attempts; the 4th is refused by the cap
    assert api.connects == 4, f"reconnected {api.connects} times, want 4"


def test_flapping_reconnect_pays_the_backoff(monkeypatch):
    """ (§13.1.5): the pause was charged only after a DISCONNECTED
    result, so a connection that reconnects cleanly but never lets a turn
    resolve burned the whole budget in milliseconds — the client died at once
    instead of ~20 s after the server went bad, and could re-register into the
    NEXT server run. Every attempt after one without turn progress must pay the
    pause, including the attempts that looked successful."""
    import client.game_loop as gl

    delays = []

    async def fake_sleep(delay):
        delays.append(delay)

    monkeypatch.setattr(gl.asyncio, "sleep", fake_sleep)

    api = FlappingApi()
    loop = GameLoop(api_client=api, strategy=PassStrategy(), max_retries=4)

    asyncio.run(loop.run())

    assert api.connects == 4, f"reconnected {api.connects} times, want 4"
    assert delays == [gl.RECONNECT_DELAY_SECONDS] * 3, (
        f"backoff pauses = {delays}: the pause belongs to the attempt, not to how "
        "the previous attempt ended")


class ScriptedFlapApi:
    """Fake API replaying a script of "obsN" (observation of turn N) and
    "die" (the connection is lost) markers."""

    player_name = "StudentBot"

    def __init__(self, script):
        self._script = list(script)
        self._ws = object()
        self.connects = 0
        self.turn = 1
        self.game_over = False

    async def connect(self):
        self.connects += 1
        self._ws = object()
        return self._ws

    async def submit_action(self, action_message):
        return True

    async def receive_event(self, timeout=None):
        item = self._script.pop(0) if self._script else None
        if item is None:
            return None
        if item == "die":
            self._ws = None
            return None
        if item == "over":
            self.game_over = True
            return Event(type="GAME_OVER", turn=self.turn, message="game over")
        self.turn = int(item[3:])
        return Event(type="OBSERVATION", turn=self.turn,
                     observation=make_observation(turn=self.turn))

    def get_observation(self):
        return make_observation(turn=self.turn, game_over=self.game_over)

    def get_leaderboard(self):
        return {"status": {"turn": self.turn}, "leaderboard": []}

    async def close(self):
        pass


def test_turn_progress_refills_reconnect_budget(monkeypatch):
    """, the other half: only a reconnect WITHOUT turn progress
    counts. A client that loses the socket several times during a match
    that keeps advancing must survive — the budget refills on progress,
    exactly as in the Go and C# clients."""
    monkeypatch.setattr("client.game_loop.RECONNECT_DELAY_SECONDS", 0)
    api = ScriptedFlapApi(["obs1", "die", "obs2", "die", "obs3", "die", "obs4", "over"])
    loop = SingleGameLoop(api_client=api, strategy=PassStrategy(), max_retries=2)

    asyncio.run(loop.run())

    # 3 disconnects with max_retries=2: survivable because every recovery
    # was followed by a turn that advanced.
    assert api.connects == 4  # initial + 3 recoveries


# --- Canonical interaction scheme (AGENTS §6.1) -------------------------
#
# All three bindings run one scheme: the WS event stream is the state
# channel, actions go over the same socket, HTTP carries only join, the
# state slice (recovery / silence fallback / final snapshot) and the
# leaderboard. These tests pin that scheme for the Python binding; the Go
# pins are in internal/game/loop_test.go, the C# pins in
# Tests/GameLoopTests.cs.


class CanonicalApi:
    """Fake API for the §6.1 scheme.

    The WS script is the state channel. HTTP state reads are counted and
    configurable, so a test can tell "one slice on a silent stream" from
    "polling", and a slice that fails from a slice that is simply unchanged.
    """

    player_name = "StudentBot"

    def __init__(self, events, slices=None, slice_errors=0):
        self._events = list(events)
        # One slice result per silent window; the last one repeats.
        self._slices = list(slices) if slices else [make_observation(game_over=True)]
        self._slice_errors = slice_errors
        self._ws = object()
        self.state_calls = 0
        self.joins = 0
        self.connects = 0
        self.submits = 0
        self.submitted_turns = []
        self.event_timeouts = []
        self.closed = False

    async def connect(self):
        self.connects += 1
        self._ws = object()
        return self._ws

    async def submit_action(self, action_message):
        self.submits += 1
        self.submitted_turns.append(action_message.turn)
        return True

    async def receive_event(self, timeout=None):
        self.event_timeouts.append(timeout)
        return self._events.pop(0) if self._events else None

    def get_observation(self):
        self.state_calls += 1
        if self._slice_errors > 0:
            self._slice_errors -= 1
            raise RuntimeError("observation failed with status 401: unauthorized")
        return self._slices.pop(0) if len(self._slices) > 1 else self._slices[0]

    def join(self, name):
        self.joins += 1
        return JoinResponse(player_id="p1", token="fresh-token", websocket_url="/ws")

    def get_leaderboard(self):
        return {"status": {"turn": 5}, "leaderboard": []}

    async def close(self):
        self.closed = True


def test_event_budget_matches_the_other_bindings():
    """AGENTS §6.1: one shared 10 s event-wait budget replaced the old
    spread (Python had a 10 s call and a 30 s default in receive_event, Go
    polled HTTP every 500 ms, C# waited on its queue). Every wait in the
    loop must use the single constant."""
    assert EVENT_TIMEOUT_SECONDS == 10.0  # parity pin: Go/C# use 10 s

    api = CanonicalApi([
        Event(type="OBSERVATION", turn=1, observation=make_observation(turn=1)),
        Event(type="OBSERVATION", turn=2, observation=make_observation(turn=2, game_over=True)),
    ])
    asyncio.run(SingleGameLoop(api_client=api, strategy=PassStrategy()).run())

    assert api.event_timeouts, "the loop never waited on the event stream"
    assert set(api.event_timeouts) == {EVENT_TIMEOUT_SECONDS}, (
        f"event waits used the budgets {set(api.event_timeouts)}, want one shared 10 s")


def test_state_channel_is_websocket_only():
    """§6.1 rule 1: the WS stream is the state source, HTTP is not polled
    per turn. The slice here reports turn 99, a turn the stream never
    mentions — if the loop read it, the submitted turns would differ and
    the state counter would be non-zero."""
    api = CanonicalApi(
        [
            Event(type="OBSERVATION", turn=1, observation=make_observation(turn=1)),
            Event(type="ACTION_ACCEPTED", turn=1),
            Event(type="TURN_RESOLVED", turn=1),
            Event(type="OBSERVATION", turn=2, observation=make_observation(turn=2)),
            Event(type="OBSERVATION", turn=3, observation=make_observation(turn=3, game_over=True)),
        ],
        slices=[make_observation(turn=99)],
    )

    asyncio.run(SingleGameLoop(api_client=api, strategy=PassStrategy()).run())

    assert api.submitted_turns == [1, 2]
    assert api.state_calls == 0, "state was read over HTTP during the match (§6.1 polling is gone)"
    assert api.closed


def test_non_observation_events_do_not_advance_turn():
    """§6.1: STILL_ALIVE, ACTION_ACCEPTED, TURN_RESOLVED and ERROR are
    ordinary events, not turn signals, and an OBSERVATION of an already
    played turn is not a new state either. Only turn > the one already
    played ends the wait (keeps ERROR out of the resubmit path)."""
    api = CanonicalApi(
        [
            Event(type="OBSERVATION", turn=1, observation=make_observation(turn=1)),
            Event(type="STILL_ALIVE", turn=1),
            Event(type="ACTION_ACCEPTED", turn=1),
            Event(type="ERROR", turn=1, message="invalid action"),
            Event(type="TURN_RESOLVED", turn=1),
            Event(type="OBSERVATION", turn=1, observation=make_observation(turn=1)),  # stale
            Event(type="STILL_ALIVE", turn=1),
            Event(type="OBSERVATION", turn=2, observation=make_observation(turn=2)),
            Event(type="TURN_RESOLVED", turn=2),
            Event(type="OBSERVATION", turn=3, observation=make_observation(turn=3, game_over=True)),
        ],
        slices=[make_observation(turn=99)],
    )

    asyncio.run(SingleGameLoop(api_client=api, strategy=PassStrategy()).run())

    assert api.submitted_turns == [1, 2]
    assert api.connects == 1, "an ordinary event was treated as a connection problem"
    assert api.state_calls == 0


def test_event_budget_is_per_silence_not_per_wait():
    """§6.1: the 10 s budget measures how long the stream has said nothing, not
    how long the wait has lasted — every event restarts it, a STILL_ALIVE
    heartbeat included (Go resets its timer, C# builds a fresh CTS per event).
    A paused match that keeps heartbeating must never fall back to an HTTP
    slice, or the fallback degenerates into the timer polling §6.1 forbids."""
    events = [Event(type="OBSERVATION", turn=1, observation=make_observation(turn=1))]
    events += [Event(type="STILL_ALIVE", turn=1) for _ in range(20)]
    events += [Event(type="OBSERVATION", turn=2,
                     observation=make_observation(turn=2, game_over=True))]
    api = CanonicalApi(events, slices=[make_observation(turn=99)])

    asyncio.run(SingleGameLoop(api_client=api, strategy=PassStrategy()).run())

    assert api.submitted_turns == [1], "a heartbeat was treated as a new turn"
    assert api.state_calls == 0, (
        "a heartbeating stream is not silent, so the §6.1 slice must not fire")
    assert api.connects == 1


def test_silent_event_stream_takes_exactly_one_http_slice():
    """§6.1 fallback: silence on a live socket means exactly one state
    slice, and the state it reports is the one played. Not a polling loop,
    and not a disconnect — the socket is alive (replaced the old
    HTTP-polling clients' behaviour of polling every 500 ms)."""
    api = CanonicalApi(
        [
            Event(type="OBSERVATION", turn=1, observation=make_observation(turn=1)),
            None,  # event budget expired, connection still alive
            Event(type="OBSERVATION", turn=3, observation=make_observation(turn=3, game_over=True)),
        ],
        slices=[make_observation(turn=2)],
    )

    asyncio.run(SingleGameLoop(api_client=api, strategy=PassStrategy()).run())

    assert api.state_calls == 1, f"{api.state_calls} state reads for one silent window"
    assert api.submitted_turns == [1, 2]
    assert api.connects == 1, "silence on a live socket must not reconnect the client"


def test_silent_stream_with_unchanged_slice_never_resubmits():
    """A paused or not-yet-started match: the stream is quiet and the slice
    confirms the same turn, so the wait simply continues. No reconnect, and
    above all no second action for a turn that was already played — the
    engine rejects it with ERROR "action already submitted for this turn"
    (twserver/internal/game/engine.go). The old loop re-decided and
    re-submitted on every timeout."""
    api = CanonicalApi(
        [
            Event(type="OBSERVATION", turn=1, observation=make_observation(turn=1)),
            None, None, None,
            Event(type="OBSERVATION", turn=2, observation=make_observation(turn=2, game_over=True)),
        ],
        slices=[make_observation(turn=1)],
    )

    asyncio.run(SingleGameLoop(api_client=api, strategy=PassStrategy()).run())

    assert api.submitted_turns == [1], f"turn 1 was played {len(api.submitted_turns)} times"
    assert api.connects == 1, "an unchanged slice was treated as a lost connection"
    assert api.state_calls == 3  # exactly one slice per silent window


def test_silent_stream_with_failing_slice_is_a_lost_connection():
    """§6.1 +: the socket looks alive, but neither events nor the
    state slice arrive — a half-open connection. The wait must report
    DISCONNECTED and the caller must run the §13.2 recovery. The old
    HTTP-polling clients logged the failing read and kept polling, which
    left the client a zombie on a dead connection forever."""
    api = CanonicalApi(
        [
            Event(type="OBSERVATION", turn=1, observation=make_observation(turn=1)),
            None,  # silent stream, socket alive
            Event(type="OBSERVATION", turn=2, observation=make_observation(turn=2, game_over=True)),
        ],
        slices=[make_observation(turn=1)],  # the recovery state check: token alive
        slice_errors=1,
    )

    asyncio.run(SingleGameLoop(api_client=api, strategy=PassStrategy(), max_retries=5).run())

    assert api.state_calls == 2, "expected the failed slice plus the recovery state check"
    assert api.connects == 2, "the half-open connection was not replaced"
    assert api.joins == 0, "the token was still valid — recovery must not re-join (§13.2)"
    assert api.submitted_turns == [1]


def test_silent_stream_with_failing_slice_returns_the_disconnected_sentinel():
    """The same rule at the unit level: a silent stream plus a failing
    slice must come back as the DISCONNECTED sentinel, not None ("nothing
    new") and not an exception out of run()."""
    api = CanonicalApi([None], slice_errors=1)
    loop = GameLoop(api_client=api, strategy=PassStrategy())
    loop._ws = object()

    result = asyncio.run(loop._wait_for_observation(not_before=1))

    assert result is DISCONNECTED


def test_run_recovers_from_a_failed_initial_connect_and_closes(monkeypatch):
    """The initial connect() used to run before the
    try/finally, so a failing handshake skipped api_client.close() (leaked HTTP
    client) and escaped run() as a fatal error. The WS handshake is an ordinary
    connection attempt (§13.1.8): it is retried through the shared budget like
    every later dial — the Go and C# clients dial inside their recovery path
    too. Exhausting that budget is the designed clean stop (§13.1.5)."""
    monkeypatch.setattr("client.game_loop.RECONNECT_DELAY_SECONDS", 0)
    api = FakeApi(ws_error=OSError("connection refused"))
    loop = GameLoop(api_client=api, strategy=PassStrategy(), max_retries=3)

    asyncio.run(loop.run())  # must return, not raise

    assert api.connects == 3, "the failed initial dial must be retried through the budget"
    assert api.closed


def test_unknown_strategy_does_not_register(monkeypatch):
    """#324: run_game validates the strategy name BEFORE registering.
    The old order (join → strategy) leaked the API client and, worse,
    burned the player name: registration is not rolled back, so every
    later run hit a fatal 409 "already registered" until the match was
    restarted. C# validates first too — now all three do."""
    import main as main_mod

    attempts = {"register": 0, "client": 0}

    class FakeClient:
        def __init__(self, **kwargs):
            attempts["client"] += 1

        @staticmethod
        def register(base_url, name, timeout):
            attempts["register"] += 1
            return JoinResponse(player_id="p1", token="t", websocket_url="/ws")

        async def close(self):
            pass

    monkeypatch.setattr(main_mod, "GameApiClient", FakeClient)

    code = asyncio.run(main_mod.run_game("http://x", "Bot", 5, "no-such-strategy"))

    assert code == 1
    assert attempts["register"] == 0, "an unknown strategy must not reach registration"
    assert attempts["client"] == 0


def test_reconnect_raises_when_join_reports_game_already_started():
    """The server rejects joins after the match started
    (server.go Join); no client matched this fatal string — the client
    kept re-joining until max_reconnects instead of exiting.:
    the verdict leaves run() as an error so the process exits 1."""
    api = FakeApi(state_raises=True, join_error=(
        'join failed with status 409: {"error":"game already started — '
        'new players can join only before the start"}'
    ))
    loop = DeadLoop(api_client=api, strategy=None)

    with pytest.raises(FatalRejoinError):
        asyncio.run(loop._reconnect())

    assert api.connects == 0


class SurvivalApi:
    """Fake API for the AGENTS §13.4 wait-for-next-game contract.

    Game 1 ends with a WS GAME_OVER while the server is still up (the
    final observation is fetchable). Two polls later StopGame runs: the
    token is invalidated (401) and the join window reopens — the client
    must re-join and play game 2. Game 2 ends the same way, but the next
    join is rejected fatally ("game already started") — the deterministic
    stop of this test, and an error rather than a clean return (§13.1.7).
    """

    player_name = "StudentBot"

    def __init__(self):
        self._script = ["obs1", "over1"]
        self._ws = object()
        self.connects = 0
        self.joins = 0
        self.submits = 0
        self.turn = 1
        self.game_over = False
        self.token_alive = True
        self._over_polls = 0
        self.closed = False

    async def connect(self):
        self.connects += 1
        self._ws = object()
        return self._ws

    async def submit_action(self, action_message):
        self.submits += 1
        return True

    async def receive_event(self, timeout=None):
        item = self._script.pop(0) if self._script else None
        if item is None:
            return None
        if item.startswith("over"):
            self.game_over = True
            return Event(type="GAME_OVER", turn=self.turn, message="game over")
        self.turn = int(item[3:])
        return Event(type="OBSERVATION", turn=self.turn,
                     observation=make_observation(turn=self.turn))

    def get_observation(self):
        if not self.token_alive:
            raise RuntimeError("observation failed with status 401: unauthorized")
        if self.game_over:
            self._over_polls += 1
            if self._over_polls == 2:
                # StopGame: tokens invalidated, join window reopens.
                self.token_alive = False
                raise RuntimeError("observation failed with status 401: unauthorized")
        return make_observation(turn=self.turn, game_over=self.game_over)

    def join(self, name):
        self.joins += 1
        if self.joins == 2:
            raise RuntimeError('join failed with status 409: {"error":"game '
                               'already started — new players can join only '
                               'before the start"}')
        self.token_alive = True
        self._over_polls = 0
        self.game_over = False
        self._script = ["obs10", "over2"]
        return JoinResponse(player_id="p2", token="fresh-token", websocket_url="/ws")

    def get_leaderboard(self):
        return {"status": {"turn": self.turn}, "leaderboard": []}

    async def close(self):
        self.closed = True


def test_run_survives_game_over_and_plays_next_game(monkeypatch):
    """AGENTS §13.4: a game over must NOT end the client. The old code
    exited after printing the final state (the behaviour pinned in §14
    before the contract change): the client survived only via
    the §13.2 recovery path, and only when StopGame invalidated the token
    before the client saw game_over — Go/Python deterministically exited.
    Now the loop must re-join after the token invalidation and play the
    next match, and the fatal join that finally refuses it must leave run()
    as an error — exit code 1 in all three clients (§13.1.7).
    """
    monkeypatch.setattr("client.game_loop.RECONNECT_DELAY_SECONDS", 0)
    api = SurvivalApi()
    loop = GameLoop(api_client=api, strategy=PassStrategy(), max_retries=10)

    with pytest.raises(FatalRejoinError):
        asyncio.run(loop.run())  # must not hang

    assert api.joins == 2, f"expected one re-join + one fatal rejection, got {api.joins}"
    assert api.submits == 2, (
        f"client played {api.submits} turns across two games — it exited "
        f"after the first game over")
    assert api.connects == 2  # initial + reconnect after the re-join
    assert api.closed


class VanishedApi(SurvivalApi):
    """Game 1 ends while the server is still reachable; during the wait
    the server process disappears — every state check and join attempt
    fails with a network error."""

    def get_observation(self):
        if self._over_polls >= 1:
            raise RuntimeError("observation failed: connection refused")
        self._over_polls += 1
        return make_observation(turn=self.turn, game_over=self.game_over)

    def join(self, name):
        self.joins += 1
        raise RuntimeError("join request failed: connection refused")


def test_wait_for_next_game_stops_when_server_disappears(monkeypatch):
    """AGENTS §13.1.5/§13.4: waiting for the next game is unbounded while
    the server is up, but a server PROCESS that disappears must still
    stop the client within max_retries failed attempts (≈20 s with the
    2 s backoff) — no client may outlive the server run it joined."""
    monkeypatch.setattr("client.game_loop.RECONNECT_DELAY_SECONDS", 0)
    api = VanishedApi()
    loop = GameLoop(api_client=api, strategy=PassStrategy(), max_retries=3)

    asyncio.run(loop.run())  # must return, not spin

    assert api.joins == 3, f"expected 3 failed re-join attempts, got {api.joins}"
    assert api.submits == 1  # only game 1 was played
    assert api.closed


def test_final_report_goes_through_the_logger(caplog, capsys):
    """AGENTS §11: client output must reach the log file as well as the
    console. _print_final_state/_print_leaderboard used print(), which
    bypassed the dual writer — the final report of a match existed only in
    the terminal while Go and C# logged the same block."""

    class ReportApi:
        player_name = "StudentBot"

        @staticmethod
        def get_leaderboard():
            return {
                "status": {"turn": 7, "game_over": True},
                "leaderboard": [{"player_id": "p1", "score": 12}],
            }

    loop = GameLoop(api_client=ReportApi(), strategy=PassStrategy())
    obs = make_observation(game_over=True, turn=7)
    obs.players = [PublicPlayer(player_id="p1", x=1, y=2, score=12)]

    with caplog.at_level(logging.INFO, logger="client.game_loop"):
        loop._print_final_state(obs)
        loop._print_leaderboard()

    for expected in ("GAME OVER", "Match ID:   m1", "p1: score=12",
                     "Leaderboard:", "Game status:"):
        assert expected in caplog.text, f"{expected!r} missing from the log"

    # print() would put the same lines in stdout instead of log records.
    out = capsys.readouterr().out
    assert "GAME OVER" not in out
    assert "Leaderboard" not in out


class FlakyStrategy:
    """Stub strategy whose decide raises on the first call and passes
    afterwards — the shape of a bug in student-edited code."""

    def __init__(self):
        self.calls = 0

    def decide(self, observation):
        self.calls += 1
        if self.calls == 1:
            raise IndexError("strategy bug: index out of range")
        return Action(type="pass")


def test_strategy_exception_goes_through_recovery(monkeypatch, caplog):
    """#322: an exception from strategy.decide used to escape run() as a
    traceback and exit 1 while the server kept the registration — a restart
    with the same name is a fatal 409 until the match is restarted. C#
    routes a throwing strategy through connection recovery (ThrowingStrategy
    pins); Python must answer alike: the attempt goes through _recover, the
    budget applies, the match continues on the next observation, and the
    client closes cleanly."""
    monkeypatch.setattr("client.game_loop.RECONNECT_DELAY_SECONDS", 0)
    api = CanonicalApi([
        Event(type="OBSERVATION", turn=1, observation=make_observation(turn=1)),
        Event(type="OBSERVATION", turn=2, observation=make_observation(turn=2)),
        Event(type="OBSERVATION", turn=3, observation=make_observation(turn=3, game_over=True)),
    ], slices=[make_observation(turn=1)])
    strategy = FlakyStrategy()

    with caplog.at_level(logging.INFO, logger="client.game_loop"):
        asyncio.run(SingleGameLoop(api_client=api, strategy=strategy, max_retries=2).run())

    assert strategy.calls == 2, "the loop must decide again after recovery"
    assert api.connects == 2, "the strategy failure must go through the reconnect path"
    assert api.submitted_turns == [2], "the failed turn stays unplayed, the next one is played"
    assert api.closed, "run() must still close the API client"
    assert "Strategy failed" in caplog.text


def test_observation_event_without_payload_warns(caplog):
    """#330: the Go binding warns when an OBSERVATION frame carries no
    payload; Python silently dropped it, leaving no trace of a server
    anomaly. The frame must be skipped (the wait continues) with a warning."""
    api = CanonicalApi([
        Event(type="OBSERVATION", turn=1, observation=None),
        Event(type="OBSERVATION", turn=1, observation=make_observation(turn=1)),
        Event(type="OBSERVATION", turn=2, observation=make_observation(turn=2, game_over=True)),
    ])

    with caplog.at_level(logging.WARNING, logger="client.game_loop"):
        asyncio.run(SingleGameLoop(api_client=api, strategy=PassStrategy()).run())

    assert "OBSERVATION event without a payload" in caplog.text
    assert api.submitted_turns == [1], "the wait must continue to the real observation"


def test_legacy_registration_closed_marker_is_not_fatal_in_python():
    """§13.2 fixes the asymmetry as accepted policy: Go and C# match both
    legacy strings, Python only "game stopped" — "registration is closed"
    must stay OUT of the Python fatal set (the code was right, the comment
    claimed otherwise; this pin keeps the comment from being "fixed" the
    wrong way back)."""
    assert "registration is closed" not in _FATAL_JOIN_MARKERS
    assert "game stopped" in _FATAL_JOIN_MARKERS


def test_print_leaderboard_without_list_warns(caplog):
    """#326 parity with Go TestPrintFinalStateLeaderboardWithoutList and C#
    PrintFinalLeaderboard_ResponseWithoutList_WarnsAndKeepsWaiting: a
    leaderboard response without a list (null or missing key) is a data
    problem and must be reported as one — the old code printed an empty
    table silently, and a null reaching the loop turned into the network
    error message from the except."""

    class NoListApi:
        @staticmethod
        def get_leaderboard():
            return {"status": {"turn": 3}, "leaderboard": None}

    loop = GameLoop(api_client=NoListApi(), strategy=PassStrategy())
    with caplog.at_level(logging.WARNING, logger="client.game_loop"):
        loop._print_leaderboard()

    assert "Leaderboard response has no list" in caplog.text
    assert "Could not fetch leaderboard" not in caplog.text

    class MissingKeyApi:
        @staticmethod
        def get_leaderboard():
            return {"status": {"turn": 3}}

    loop = GameLoop(api_client=MissingKeyApi(), strategy=PassStrategy())
    caplog.clear()
    with caplog.at_level(logging.WARNING, logger="client.game_loop"):
        loop._print_leaderboard()

    assert "Leaderboard response has no list" in caplog.text
    assert "Could not fetch leaderboard" not in caplog.text


def test_print_leaderboard_malformed_entries_do_not_break_the_report(caplog):
    """A malformed leaderboard entry must not be reported as a fetch failure:
    Go skips non-object entries and defaults a missing score, C# reads the
    fields with TryGetProperty. Direct player['player_id'] indexing raised a
    KeyError that the except swallowed as "Could not fetch leaderboard" —
    pointing at the network instead of the data."""

    class BrokenApi:
        @staticmethod
        def get_leaderboard():
            return {
                "status": {"turn": 3},
                "leaderboard": [
                    {"player_id": "p1"},           # missing score
                    {"player_id": "p2", "score": 7},
                    "not-a-dict",                  # not an object at all
                ],
            }

    loop = GameLoop(api_client=BrokenApi(), strategy=PassStrategy())
    with caplog.at_level(logging.INFO, logger="client.game_loop"):
        loop._print_leaderboard()

    text = caplog.text
    assert "p2: score=7" in text
    assert "Could not fetch leaderboard" not in text


def test_setup_logging_unreachable_log_path_degrades_to_console(tmp_path, capsys):
    """AGENTS §12.1: an unreachable logs_dir must not kill the client —
    warning on stderr, console-only logging, process keeps running (the Go
    client's behaviour). mkdir/FileHandler used to raise a traceback before
    the first log line."""
    root = logging.getLogger()
    saved_handlers, saved_level = root.handlers[:], root.level
    try:
        root.handlers.clear()
        blocker = tmp_path / "blocked"
        blocker.write_text("not a directory")
        log_file = blocker / "bot.log"  # parent is a regular file
        setup_logging("INFO", str(log_file))  # must not raise

        kinds = [type(h) for h in root.handlers]
        assert logging.StreamHandler in kinds
        assert logging.FileHandler not in kinds
        assert not log_file.exists()

        err = capsys.readouterr().err
        assert "cannot create log directory" in err
        assert "cannot open log file" in err
    finally:
        for h in root.handlers:
            if isinstance(h, logging.FileHandler):
                h.close()
        root.handlers = saved_handlers
        root.level = saved_level


def test_setup_logging_console_output_goes_to_stdout(tmp_path, capsys):
    """AGENTS §12: the console half of the dual writer is stdout — Go writes
    through io.MultiWriter(os.Stdout, file), C# through Console.WriteLine.
    logging.basicConfig defaults to stderr, so the whole client transcript
    landed on stderr and `client.py > out.txt` captured nothing."""
    root = logging.getLogger()
    saved_handlers, saved_level = root.handlers[:], root.level
    try:
        root.handlers.clear()
        log_file = tmp_path / "bot.log"
        setup_logging("INFO", str(log_file))
        logging.getLogger("client.game_loop").info("GAME OVER")

        captured = capsys.readouterr()
        assert "GAME OVER" in captured.out, "console log must be on stdout"
        assert "GAME OVER" not in captured.err
        assert "GAME OVER" in log_file.read_text(), "the same line must reach the log file"
    finally:
        for h in root.handlers:
            if isinstance(h, logging.FileHandler):
                h.close()
        root.handlers = saved_handlers
        root.level = saved_level
