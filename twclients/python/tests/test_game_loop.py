"""Tests for game loop reconnection (re-join with a fresh token) and logging setup."""

import asyncio
import logging

import pytest

from client.game_loop import DISCONNECTED, GameLoop
from client.models import Event, JoinResponse, Observation
from main import setup_logging


def make_observation(game_over: bool = False) -> Observation:
    return Observation(
        match_id="m1",
        player_id="p1",
        turn=1,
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
        pass


class DeadLoop(GameLoop):
    """GameLoop whose observation wait stops right after reconnection."""

    async def _wait_for_observation(self):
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


def test_reconnect_exits_when_join_reports_game_stopped():
    api = FakeApi(state_raises=True,
                  join_error="join failed with status 400: game stopped — restart to play again")
    loop = DeadLoop(api_client=api, strategy=None)

    result = asyncio.run(loop._reconnect())

    assert result is None
    assert api.connects == 0


def test_reconnect_raises_on_unexpected_join_error():
    api = FakeApi(state_raises=True, join_error="join failed with status 500: boom")
    loop = DeadLoop(api_client=api, strategy=None)

    with pytest.raises(RuntimeError):
        asyncio.run(loop._reconnect())


def test_game_over_event_returns_final_observation():
    """On WS GAME_OVER the loop fetches the final observation via HTTP.
    get_observation is synchronous — the old code awaited it, the
    TypeError was swallowed by except Exception and the final state was
    lost (audit #53)."""
    class GameOverApi:
        player_name = "StudentBot"

        def __init__(self):
            self._ws = object()  # connection still alive

        async def receive_event(self, timeout=10.0):
            return Event(type="GAME_OVER", turn=5, message="game over")

        def get_observation(self):
            return make_observation(game_over=True)

    loop = GameLoop(api_client=GameOverApi(), strategy=None)
    loop._ws = object()

    result = asyncio.run(loop._wait_for_observation())

    assert result is not None
    assert result.game_over


def test_reconnect_exits_when_join_reports_already_registered():
    """AGENTS §13.2: 'player name ... already registered' is fatal — the
    client must stop gracefully, not crash (audit #49)."""
    api = FakeApi(state_raises=True, join_error=(
        'join failed with status 409: {"error":"player name \\"StudentBot\\" '
        'already registered as p1"}'
    ))
    loop = DeadLoop(api_client=api, strategy=None)

    result = asyncio.run(loop._reconnect())

    assert result is None
    assert api.connects == 0


def test_reconnect_keeps_live_token_without_rejoin():
    """Mid-match the server keeps a disconnected player registered with a
    live token (twserver/AGENTS §15): when the HTTP state check succeeds
    the WS must reconnect with the SAME token — no re-join (audit #47)."""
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
    disconnect (audit #47)."""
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
    # payload data (audit #57).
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
