"""HTTP and WebSocket API client for the Territory Wars server."""

from __future__ import annotations

import json
import logging
import re
from typing import Any, Dict, Optional

import asyncio
import httpx
import websockets
from websockets.asyncio.client import ClientConnection

from .models import (
    ActionMessage,
    Event,
    JoinResponse,
    Observation,
)

logger = logging.getLogger(__name__)

# Budget of one receive_event() call — how long the client waits for the
# next event before treating the stream as silent. The server broadcasts
# STILL_ALIVE every 3 s in every wait state (registration window, pause,
# live match — twserver/internal/server/round_manager.go), so a healthy
# connection always has traffic: silence for longer than this means the
# event channel stopped delivering even though the TCP socket may still
# look alive, and the game loop switches to the HTTP state slice
# (twclients/AGENTS §6.1, audit #198). The same 10 s is the budget the Go
# (defaultEventTimeout) and C# (DefaultEventTimeout) bindings use.
EVENT_TIMEOUT_SECONDS = 10.0


def redact_ws_url(ws_url: str) -> str:
    """Hide the token value in a WebSocket URL so it is safe to log.

    The connect URL carries the player token as a query parameter; logging
    it verbatim writes the credential to every log file (audit #46).
    """
    return re.sub(r"([?&]token=)[^&]*", r"\1***", ws_url)


class GameApiClient:
    """Client for the Territory Wars HTTP + WebSocket API.

    Usage::

        client = GameApiClient(base_url="http://localhost:8080", token="abc...")
        try:
            obs = await client.get_observation()
            print(f"Turn {obs.turn}, Score {obs.score}")
        finally:
            await client.close()
    """

    def __init__(self, base_url: str, token: str, timeout: float = 10.0,
                 player_name: str = "", websocket_url: str = "/ws") -> None:
        self.base_url = base_url.rstrip("/")
        self.token = token
        self.timeout = timeout
        # Player name is kept for re-joining with a fresh token after the
        # server invalidated the old one (StopGame, elimination).
        self.player_name = player_name
        # WebSocket path comes from the join response; hardcoding "/ws"
        # ignored a server-provided path (audit #88, parity with Go).
        self.websocket_url = websocket_url or "/ws"
        self._http_client = httpx.Client(timeout=timeout)
        self._ws = None

    # ------------------------------------------------------------------
    # Class methods
    # ------------------------------------------------------------------

    @staticmethod
    def register(base_url: str, name: str, timeout: float = 10.0) -> JoinResponse:
        """Register a new player and return the join response (class method)."""
        client = GameApiClient(base_url=base_url, token="", timeout=timeout)
        try:
            return client.join(name)
        finally:
            client._http_client.close()

    # ------------------------------------------------------------------
    # HTTP API
    # ------------------------------------------------------------------

    def join(self, name: str) -> JoinResponse:
        """Register a new player and return the join response."""
        payload = {"name": name}
        logger.info("Registering player: %s", name)
        resp = self._http_client.post(f"{self.base_url}/api/v1/join", json=payload)
        if resp.status_code in (200, 201):
            data = resp.json()
            result = JoinResponse(
                player_id=data["player_id"],
                token=data["token"],
                websocket_url=data.get("websocket_url", "/ws"),
            )
            # Keep the client usable with the fresh token straight away
            # (re-join after StopGame invalidates the old one).
            self.token = result.token
            self.websocket_url = result.websocket_url or "/ws"
            return result
        raise RuntimeError(f"join failed with status {resp.status_code}: {resp.text}")

    def get_observation(self) -> Observation:
        """Fetch the latest observation for the current player."""
        headers = {"Authorization": f"Bearer {self.token}"}
        resp = self._http_client.get(f"{self.base_url}/api/v1/state", headers=headers)
        if resp.status_code == 200:
            data = resp.json()
            return Observation.from_dict(data)
        raise RuntimeError(f"observation failed with status {resp.status_code}: {resp.text}")

    def get_leaderboard(self) -> Dict[str, Any]:
        """Fetch the current leaderboard."""
        resp = self._http_client.get(f"{self.base_url}/api/v1/leaderboard")
        if resp.status_code == 200:
            return resp.json()
        raise RuntimeError(f"leaderboard failed with status {resp.status_code}: {resp.text}")

    # ------------------------------------------------------------------
    # WebSocket
    # ------------------------------------------------------------------

    async def connect(self) -> ClientConnection:
        """Open a WebSocket connection to the server.

        The connection URL is built from the base_url and the websocket_url
        returned during registration.
        """
        # Close any existing WebSocket before connecting (prevents stale connections).
        if self._ws is not None:
            try:
                await self._ws.close()
            except Exception:
                pass
            self._ws = None
        
        ws_url = self._build_ws_url()
        # The token must never reach the logs (twclients §12) — the
        # connection uses the full URL, the log line gets a redacted one.
        logger.info("Connecting to WebSocket %s", redact_ws_url(ws_url))
        ws = await websockets.connect(
            ws_url,
            # Handshake budget comes from the same http_timeout as every
            # other request (§13.1.8). Without it websockets uses its own
            # default of 10s: a client configured with http_timeout=30 gave
            # up on the handshake after 10s, one configured with 3 waited
            # 10s (audit #185).
            open_timeout=self.timeout,
            # Keepalive parity of all three bindings: ping every 20 s and
            # treat a missing pong after 10 s as a lost peer (§13.3). This
            # is what detects a half-open connection — a socket that looks
            # alive but never delivers another frame — because websockets
            # then fails recv() and receive_event reports the dead
            # connection. Go (own ping ticker + read deadline) and C#
            # (KeepAliveInterval + per-read deadline) use the same numbers.
            ping_interval=20,
            ping_timeout=10,
            close_timeout=5,
        )
        self._ws = ws
        return ws

    async def submit_action(self, action_message: ActionMessage) -> bool:
        """Send an ActionMessage over the WebSocket.

        Returns True if the message was sent successfully.
        """
        if self._ws is None:
            logger.error("WebSocket not connected — call connect() first")
            return False
        payload = action_message.to_json()
        logger.debug("Sending action: %s", payload)
        try:
            await self._ws.send(payload)
            return True
        except websockets.exceptions.ConnectionClosed as exc:
            logger.error("WebSocket closed while sending: %s", exc)
            self._ws = None
            return False

    async def receive_event(self, timeout: float = EVENT_TIMEOUT_SECONDS) -> Optional[Event]:
        """Receive a single WebSocket event.

        The timeout is mandatory in effect: an unbounded wait would keep the
        loop parked on a connection that stopped delivering events (§6.1).
        It bounds the whole call, not each frame read — a peer that keeps
        sending undecodable frames must not postpone the HTTP state slice of
        §6.1 forever.

        Returns an Event dataclass, or None on timeout. A None return after
        the connection itself died also clears self._ws, which is how the
        game loop tells "no event this window" from "the peer is gone".
        A frame the models cannot decode is logged and skipped: one broken
        frame is not a reason to kill the client, and the socket stays
        usable (audit #210 — an unhandled ValueError/KeyError here escaped
        run() and ended the process on the server's first odd payload).
        """
        deadline = asyncio.get_running_loop().time() + timeout
        while True:
            if self._ws is None:
                logger.error("WebSocket not connected")
                return None
            remaining = deadline - asyncio.get_running_loop().time()
            if remaining <= 0:
                return None
            try:
                raw = await asyncio.wait_for(self._ws.recv(), timeout=remaining)
            except asyncio.TimeoutError:
                return None
            except websockets.exceptions.ConnectionClosed as exc:
                logger.warning("WebSocket closed: %s", exc)
                self._ws = None
                return None
            try:
                return Event.from_json(raw)
            except (ValueError, KeyError, TypeError) as exc:
                # json.JSONDecodeError is a ValueError; a payload shaped
                # like [] or {"turn": 1} raises KeyError/TypeError.
                logger.warning("Ignoring undecodable WebSocket frame (%s): %.200s",
                               exc, raw)

    async def close(self) -> None:
        """Close the HTTP client and WebSocket connection."""
        if self._ws is not None:
            try:
                await self._ws.close()
            except Exception:
                pass
            self._ws = None
        self._http_client.close()
        logger.debug("API client closed")

    # ------------------------------------------------------------------
    # Helpers
    # ------------------------------------------------------------------

    def _build_ws_url(self) -> str:
        """Convert http://host:port to ws://host:port and append the
        websocket path reported by the server at join time."""
        scheme = self.base_url.split("://")[0]
        ws_scheme = "ws" if scheme == "http" else "wss"
        host_port = self.base_url.split("://", 1)[1]
        ws_path = self.websocket_url or "/ws"
        if not ws_path.startswith("/"):
            ws_path = "/" + ws_path
        return f"{ws_scheme}://{host_port}{ws_path}?token={self.token}"
