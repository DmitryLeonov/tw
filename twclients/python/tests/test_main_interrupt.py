"""Ctrl+C must be the documented graceful stop path (audit #137).

twclients/AGENTS §13.1.7 pins «Interrupted by user» + exit code 0 as the
Python reference behaviour. Before the fix that path was unreachable for
the common case: when SIGINT lands on an await, asyncio.run cancels the
coroutine (the loop body sees CancelledError, not KeyboardInterrupt) and
asyncio/runners.py re-raises KeyboardInterrupt itself. main() did not
catch it, so the process died with a traceback and a non-zero status —
the handler inside run_game never fired.
"""

import asyncio
import os
import signal
import sys

import main as client_main
from client.api import GameApiClient
from client.game_loop import GameLoop
from client.models import JoinResponse


def test_ctrl_c_on_await_exits_zero(monkeypatch, caplog):
    """The signal path asyncio.run produces: KeyboardInterrupt re-raised
    out of asyncio.run after the task was cancelled.

    On the old code main() propagated the exception (process killed by
    the signal, exit != 0); with the fix it is the exit-0 path.
    """

    def fake_run(coro, *args, **kwargs):
        # Stand in for asyncio.run: cancel semantics end with runners.py
        # raising KeyboardInterrupt (asyncio/runners.py:205).
        coro.close()
        raise KeyboardInterrupt

    monkeypatch.setattr(client_main.asyncio, "run", fake_run)
    monkeypatch.setattr(
        sys, "argv", ["main.py", "--server", "http://127.0.0.1:1", "--name", "bot"]
    )

    with caplog.at_level("INFO"):
        assert client_main.main() == 0
    assert "Interrupted by user" in caplog.text


def test_ctrl_c_during_sync_call_exits_zero(monkeypatch):
    """The other half: a KeyboardInterrupt raised inside the coroutine —
    reachable while the synchronous httpx call runs (§19.9) — is handled
    by run_game and still returns 0."""

    monkeypatch.setattr(
        GameApiClient,
        "register",
        staticmethod(
            lambda base_url, name, timeout: JoinResponse(
                player_id="p1", token="t", websocket_url="/ws"
            )
        ),
    )

    async def interrupted_run(self):
        raise KeyboardInterrupt

    monkeypatch.setattr(GameLoop, "run", interrupted_run)

    rc = asyncio.run(
        client_main.run_game("http://127.0.0.1:1", "bot", 1, "simple", 10)
    )
    assert rc == 0


def test_sigterm_exits_zero(monkeypatch):
    """SIGTERM (the launcher's `kill`) must take the same exit-0 path as
    Ctrl+C (AGENTS §13.1.7, audit #139). main() registers a handler that
    raises KeyboardInterrupt; the fake asyncio.run delivers the signal
    while the loop is running, and the handler unwinds through it.

    On the old code no SIGTERM handler existed: the default disposition
    killed the process (exit 143) — pytest itself died mid-run.
    """

    def fake_run(coro, *args, **kwargs):
        coro.close()
        # The handler installed by main() raises KeyboardInterrupt right
        # here, between bytecodes.
        os.kill(os.getpid(), signal.SIGTERM)
        raise AssertionError("SIGTERM handler did not fire")

    monkeypatch.setattr(client_main.asyncio, "run", fake_run)
    monkeypatch.setattr(
        sys, "argv", ["main.py", "--server", "http://127.0.0.1:1", "--name", "bot"]
    )

    assert client_main.main() == 0
