"""Tests for API URL construction and model serialization."""

import asyncio
import inspect
import json
import logging
import time
from itertools import repeat

import pytest
import websockets

from client.api import EVENT_TIMEOUT_SECONDS, GameApiClient, redact_ws_url
from client.models import Action, ActionMessage, Cell, Observation, Point


class TestUrlConstruction:
    """Test that WebSocket URLs are constructed correctly."""

    def test_http_to_ws(self):
        client = GameApiClient(base_url="http://localhost:8080", token="abc123")
        ws_url = client._build_ws_url()
        assert ws_url == "ws://localhost:8080/ws?token=abc123"

    def test_https_to_wss(self):
        client = GameApiClient(base_url="https://example.com", token="xyz")
        ws_url = client._build_ws_url()
        assert ws_url == "wss://example.com/ws?token=xyz"

    def test_trailing_slash_stripped(self):
        client = GameApiClient(base_url="http://localhost:8080/", token="abc")
        ws_url = client._build_ws_url()
        assert ws_url == "ws://localhost:8080/ws?token=abc"

    def test_port_preserved(self):
        client = GameApiClient(base_url="http://localhost:9090", token="token1")
        ws_url = client._build_ws_url()
        assert ws_url == "ws://localhost:9090/ws?token=token1"
    def test_websocket_url_from_join_response_is_used(self):
        """Audit #88: the WS path must come from the join response (as in
        the Go client), not from a hardcoded /ws."""
        client = GameApiClient(base_url="http://localhost:8080", token="abc",
                               websocket_url="/ws/v2")
        assert client._build_ws_url() == "ws://localhost:8080/ws/v2?token=abc"

    def test_join_updates_websocket_url(self):
        from client.models import JoinResponse  # noqa: F401

        class FakeResp:
            status_code = 200

            @staticmethod
            def json():
                return {"player_id": "p1", "token": "fresh",
                        "websocket_url": "/ws/v2"}

        client = GameApiClient(base_url="http://localhost:8080", token="old")
        client._http_client.post = lambda *a, **k: FakeResp()  # type: ignore[assignment]
        try:
            client.join("Bot")
            assert client._build_ws_url() == "ws://localhost:8080/ws/v2?token=fresh"
        finally:
            client._http_client.close()


class TestWsUrlLogging:
    """connect() must not write the player token into the logs (audit #46)."""

    def test_redact_ws_url_hides_token_value(self):
        assert (
            redact_ws_url("ws://localhost:8080/ws?token=abc123")
            == "ws://localhost:8080/ws?token=***"
        )
        assert redact_ws_url("ws://localhost:8080/ws") == "ws://localhost:8080/ws"

    def test_connect_logs_redacted_url(self, monkeypatch, caplog):
        token = "6187e126e401fe63f74f81cec7bbbbc0a81d383ce226cc3f"
        client = GameApiClient(base_url="http://localhost:8080", token=token)

        seen = {}

        class _FakeWS:
            async def close(self):
                pass

        def fake_connect(url, **kwargs):
            seen["url"] = url

            async def _resolve():
                return _FakeWS()

            return _resolve()

        monkeypatch.setattr(websockets, "connect", fake_connect)

        with caplog.at_level(logging.INFO, logger="client.api"):
            asyncio.run(client.connect())

        # The connection itself must still carry the real token...
        assert f"token={token}" in seen["url"]
        # ...but no log record may contain it.
        assert token not in caplog.text
        assert "Connecting to WebSocket" in caplog.text


class TestJoinStatusCodes:
    """api-spec §3 fixes the join success set as 200/201 (audit #196).

    The Go client used to require 201 exactly and C# accepted any 2xx; the
    pin keeps all three on the same pair.
    """

    @staticmethod
    def _join(client, status):
        class FakeResp:
            status_code = status
            text = '{"error":"unexpected"}'

            @staticmethod
            def json():
                return {"player_id": "p1", "token": "fresh",
                        "websocket_url": "/ws"}

        client._http_client.post = lambda *a, **k: FakeResp()  # type: ignore[assignment]
        try:
            return client.join("Bot")
        finally:
            client._http_client.close()

    @pytest.mark.parametrize("status", [200, 201])
    def test_documented_success_codes(self, status):
        client = GameApiClient(base_url="http://localhost:8080", token="old")
        result = self._join(client, status)
        assert result.player_id == "p1"
        assert client.token == "fresh"

    @pytest.mark.parametrize("status", [202, 204, 206])
    def test_other_2xx_is_an_error(self, status):
        client = GameApiClient(base_url="http://localhost:8080", token="old")
        with pytest.raises(RuntimeError) as exc:
            self._join(client, status)
        assert f"join failed with status {status}" in str(exc.value)


class TestWsHandshakeTimeout:
    """WS handshake must obey http_timeout, not the library default (audit #185).

    twclients/AGENTS §13.1.8 requires every network wait to be bounded by the
    configured timeout. websockets.connect defaults open_timeout to 10s, so a
    client with http_timeout=30 gave up on the handshake after 10s while its
    HTTP calls waited 30, and one with http_timeout=3 waited 10.
    """

    def test_open_timeout_follows_http_timeout(self, monkeypatch):
        seen = connect_kwargs(monkeypatch, timeout=30.0)
        assert seen["open_timeout"] == 30.0

    def test_short_http_timeout_shortens_handshake(self, monkeypatch):
        seen = connect_kwargs(monkeypatch, timeout=3.0)
        assert seen["open_timeout"] == 3.0

    def test_default_timeout_still_bounds_handshake(self, monkeypatch):
        """No config: the handshake must not fall back to an open wait."""
        seen = connect_kwargs(monkeypatch, timeout=10.0)
        assert seen["open_timeout"] == 10.0


def connect_kwargs(monkeypatch, timeout=10.0, base_url="http://localhost:8080"):
    """Run connect() against a stubbed websockets.connect and return the
    keyword arguments the client passed to it."""
    client = GameApiClient(base_url=base_url, token="t", timeout=timeout)
    seen = {}

    class _FakeWS:
        async def close(self):
            pass

    def fake_connect(url, **kwargs):
        seen.update(kwargs)
        seen["url"] = url

        async def _resolve():
            return _FakeWS()

        return _resolve()

    monkeypatch.setattr(websockets, "connect", fake_connect)
    asyncio.run(client.connect())
    client._http_client.close()
    return seen


class TestKeepaliveParity:
    """AGENTS §13.3: all three bindings keep the socket alive with the same
    numbers — Go runs its own 20 s ping ticker with a 10 s pong budget and a
    30 s read deadline (internal/api/ws.go), C# sets
    KeepAliveInterval=20 s plus a per-read deadline
    (Api/WebSocketConnection.cs), Python asks websockets for the same
    20 s/10 s pair. The parity is what detects a half-open connection: the
    missing pong fails recv(), receive_event reports the dead peer and the
    loop runs the §13.2 recovery instead of sitting on a zombie socket
    (audit #198)."""

    def test_ping_pair_matches_the_other_bindings(self, monkeypatch):
        seen = connect_kwargs(monkeypatch)
        assert seen["ping_interval"] == 20
        assert seen["ping_timeout"] == 10

    def test_event_budget_is_the_shared_ten_seconds(self):
        """One wait budget for all three bindings (AGENTS §6.1): Go
        defaultEventTimeout, C# DefaultEventTimeout and the Python default
        of receive_event are the same 10 s, so a silent event stream is
        noticed at the same moment everywhere."""
        assert EVENT_TIMEOUT_SECONDS == 10.0
        default = inspect.signature(GameApiClient.receive_event).parameters["timeout"].default
        assert default == EVENT_TIMEOUT_SECONDS, (
            "receive_event must default to the shared event budget")


class TestCanonicalTransport:
    """AGENTS §6.1: the WebSocket is both the state channel and the action
    path; HTTP carries join, the state slice and the leaderboard only."""

    def test_submit_action_writes_to_the_socket_and_makes_no_http_request(self):
        sent = []

        class _FakeWS:
            @staticmethod
            async def send(data):
                sent.append(data)

        client = GameApiClient(base_url="http://localhost:8080", token="t",
                               player_name="StudentBot")
        client._ws = _FakeWS()
        http_calls = []
        client._http_client.request = lambda *a, **k: http_calls.append(a)
        try:
            ok = asyncio.run(client.submit_action(
                ActionMessage(type="ACTION", turn=3, actions=[Action(type="pass")])))
        finally:
            client._http_client.close()

        assert ok
        assert len(sent) == 1
        payload = json.loads(sent[0])
        assert payload == {"type": "ACTION", "turn": 3, "actions": [{"type": "pass"}]}
        assert not http_calls, "an action was submitted over HTTP (§6.1 allows one action path)"


class TestUndecodableEventFrames:
    """AGENTS §4/§6.1 (audit #210): a frame the models cannot decode is bad
    data, not a reason to end the process. Decoding used to sit outside the
    error handling of receive_event, so one odd payload — a heartbeat written
    by an older server, a truncated frame, a payload without "type" — raised
    out of run() and killed the client."""

    @staticmethod
    def _client(frames):
        """GameApiClient wired to a fake socket replaying `frames`."""
        iterator = iter(frames)
        state = {"reads": 0}

        class _FakeWS:
            @staticmethod
            async def recv():
                state["reads"] += 1
                return next(iterator)

        client = GameApiClient(base_url="http://localhost:8080", token="t")
        client._ws = _FakeWS()
        return client, state

    def test_undecodable_frame_is_skipped_and_the_next_one_is_used(self, caplog):
        client, state = self._client([
            "not json at all",              # json.JSONDecodeError
            '{"turn": 1}',                  # no "type" key -> KeyError
            '{"type":"OBSERVATION","turn":2,"observation":null}',
        ])
        try:
            with caplog.at_level(logging.WARNING):
                event = asyncio.run(client.receive_event(timeout=5))
        finally:
            client._http_client.close()

        assert event is not None and event.type == "OBSERVATION"
        assert state["reads"] == 3, "the two bad frames must be read and skipped"
        assert client._ws is not None, "the socket must survive a bad frame"
        assert "undecodable" in caplog.text

    def test_broken_frames_do_not_extend_the_event_budget(self, caplog):
        """The timeout bounds the whole call, not every frame read: a peer that
        keeps pushing garbage must not postpone the HTTP state slice of §6.1
        forever — and must not be mistaken for a dead socket."""
        caplog.set_level(logging.CRITICAL)  # the warnings are not the point here
        client, state = self._client(repeat("{}"))
        started = time.monotonic()
        try:
            event = asyncio.run(client.receive_event(timeout=0.05))
        finally:
            client._http_client.close()
        elapsed = time.monotonic() - started

        assert event is None, "a window full of garbage is reported as 'no event'"
        assert state["reads"] > 1, "the reader must keep reading inside one window"
        assert elapsed < 1.0, f"receive_event ran {elapsed:.2f}s past its budget"
        assert client._ws is not None, "undecodable frames are not a lost connection"


class TestModelSerialization:
    """Test that models serialize/deserialize correctly for API payloads."""

    def test_action_message_serializes_correctly(self):
        """ActionMessage.to_dict() produces the exact JSON the server expects."""
        msg = ActionMessage(
            type="ACTION",
            turn=5,
            actions=[Action(type="expand", target=Point(x=10, y=20))],
        )
        d = msg.to_dict()
        assert d == {
            "type": "ACTION",
            "turn": 5,
            "actions": [{"type": "expand", "target": {"x": 10, "y": 20}}],
        }

    def test_action_message_json_roundtrip(self):
        """ActionMessage.to_json() → from_dict() roundtrip."""
        msg = ActionMessage(
            type="ACTION",
            turn=3,
            actions=[Action(type="attack", target=Point(x=7, y=12))],
        )
        json_str = msg.to_json()
        parsed = ActionMessage.from_dict(json.loads(json_str))
        assert parsed.type == "ACTION"
        assert parsed.turn == 3
        assert len(parsed.actions) == 1
        assert parsed.actions[0].type == "attack"
        assert parsed.actions[0].target.x == 7
        assert parsed.actions[0].target.y == 12

    def test_observation_serializes_correctly(self):
        """Observation.to_dict() includes all required fields."""
        obs = Observation(
            match_id="m1",
            player_id="p01",
            turn=0,
            game_over=False,
            width=40,
            height=40,
            energy=5,
            score=0,
            cells=[Cell(x=0, y=0, owner="p01", health=5, type="base")],
            players=[],
            available_actions=["expand", "attack", "fortify", "pass"],
        )
        d = obs.to_dict()
        assert d["match_id"] == "m1"
        assert d["player_id"] == "p01"
        assert d["turn"] == 0
        assert d["game_over"] is False
        assert d["width"] == 40
        assert d["height"] == 40
        assert d["energy"] == 5
        assert d["score"] == 0
        assert len(d["cells"]) == 1
        assert d["cells"][0]["owner"] == "p01"
        assert d["available_actions"] == ["expand", "attack", "fortify", "pass"]

    def test_observation_deserializes_server_response(self):
        """Observation.from_dict() handles the server's JSON format."""
        server_response = {
            "match_id": "abc123",
            "player_id": "p01",
            "turn": 1,
            "game_over": False,
            "width": 40,
            "height": 40,
            "energy": 4,
            "score": 1,
            "cells": [
                {"x": 0, "y": 0, "owner": "p01", "health": 5, "type": "base"},
                {"x": 1, "y": 0, "health": 3, "type": "normal"},
            ],
            "players": [
                {"player_id": "p01", "x": 0, "y": 0, "score": 1, "connected": True, "eliminated": False},
                {"player_id": "p02", "x": 39, "y": 39, "score": 0, "connected": True, "eliminated": False},
            ],
            "available_actions": ["expand", "attack", "fortify", "pass"],
        }
        obs = Observation.from_dict(server_response)
        assert obs.match_id == "abc123"
        assert obs.turn == 1
        assert obs.energy == 4
        assert obs.score == 1
        assert len(obs.cells) == 2
        assert len(obs.players) == 2
        assert obs.players[0].player_id == "p01"
        assert obs.players[1].player_id == "p02"

    def test_action_pass_serializes_without_target(self):
        """Pass action should not include a target field."""
        action = Action(type="pass")
        d = action.to_dict()
        assert d == {"type": "pass"}
        assert "target" not in d

    def test_action_with_target_serializes_correctly(self):
        """Action with target should include target as {x, y}."""
        action = Action(type="fortify", target=Point(x=3, y=4))
        d = action.to_dict()
        assert d == {"type": "fortify", "target": {"x": 3, "y": 4}}
