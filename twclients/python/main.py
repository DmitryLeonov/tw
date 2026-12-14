#!/usr/bin/env python3
"""Territory Wars Python client — entry point.

Usage::

    python main.py --server http://localhost:8080 --name MyBot
    python main.py --config config.json
    python main.py --config config.json --log-level DEBUG
"""

from __future__ import annotations

import argparse
import asyncio
import json
import logging
import signal
import sys
from pathlib import Path
from typing import Any, Dict, List, Sequence

from client.api import GameApiClient
from client.game_loop import FatalRejoinError, GameLoop
from client.models import JoinResponse
from client.strategy import build_strategy

logger = logging.getLogger("territory_wars")


def _sigterm_as_keyboard_interrupt(signum, frame):
    """Turn SIGTERM into the Ctrl+C path.

    twclients/AGENTS §13.1.7 pins SIGTERM as a documented stop with exit
    code 0 (run.sh stops clients with `kill` = SIGTERM). The default
    disposition killed the process with status 143 and no cleanup
    Raising KeyboardInterrupt here unwinds the running
    coroutine; main() catches it and exits 0 like for Ctrl+C.
    """
    raise KeyboardInterrupt


def load_config(path: str, warnings: List[str]) -> Dict[str, Any]:
    """Load a JSON config file, falling back to the defaults.

    A missing file is not an error: the resolution order is
    CLI > config file > defaults (§11.4), the Go client returns
    DefaultConfig() and C# adds the JSON source with optional: true.
    Python raised FileNotFoundError, so a mistyped --config path killed the
    process with a traceback before the log file was even opened

    Every fallback reports itself through the warnings collector instead of
    logging directly: build_config runs before setup_logging, so a direct
    logger.warning here reached only the stderr last-resort handler, while
    Go collects Config.Warnings and logs them once the dual writer exists
    (§12). main() flushes the collected list after setup_logging.
    """
    config_path = Path(path)
    # is_file(), not exists(): Path("") == Path(".") exists as a directory,
    # so an explicit `--config ""` (or a directory path) passed the old
    # exists() check and was read as an empty config silently. A path that
    # is not a regular file is the "missing file" case §11.4 requires to
    # warn — the same notice Go (os.Stat("")) and C# (File.Exists) print.
    if not config_path.is_file():
        warnings.append(f"config file {path} not found — using defaults")
        return {}
    # Битый или не-объектный JSON ронял процесс с трейсбеком
    # (JSONDecodeError у обрезанного файла, TypeError у `[1, 2, 3]` в
    # config.update). Go при ошибке разбора печатает «Error loading config»
    # и выходит с кодом 1, C# делает то же; Python осознанно продолжает на
    # значениях по умолчанию с предупреждением — ниже этот фолбэк.
    try:
        with open(config_path, "r") as f:
            file_config = json.load(f)
    except (OSError, ValueError, TypeError):
        warnings.append(f"config file {path} is not valid JSON — using defaults")
        return {}
    if not isinstance(file_config, dict):
        warnings.append(f"config file {path} must contain a JSON object — using defaults")
        return {}
    return file_config or {}


class _UsageExitOneParser(argparse.ArgumentParser):
    """argparse ends usage errors (unknown option, option without a value)
    with code 2, while the Go client (flag.ContinueOnError) and the C#
    client (UsageError) exit 1 — §13.1.7 forbids different exit codes for
    the same scenario across the three clients. Usage and the message stay
    on stderr, only the code is normalised."""

    def error(self, message: str) -> None:  # pragma: no cover - argparse hook
        self.print_usage(sys.stderr)
        self.exit(1, f"{self.prog}: error: {message}\n")


def parse_args(argv: Sequence[str] | None = None) -> argparse.Namespace:
    """Parse command-line arguments."""
    parser = _UsageExitOneParser(
        description="Territory Wars Python Client",
        formatter_class=argparse.RawDescriptionHelpFormatter,
        epilog="""\
examples:
  python main.py --server http://localhost:8080 --name MyBot
  python main.py --config config.json
  python main.py --config config.json --log-level DEBUG
        """,
    )
    parser.add_argument(
        "--server",
        type=str,
        default=None,
        help="Server URL (e.g. http://localhost:8080). Overrides config.",
    )
    parser.add_argument(
        "--name",
        type=str,
        default=None,
        help="Player name. Overrides config.",
    )
    parser.add_argument(
        "--config",
        type=str,
        # Go и C# без флага читают ./config.json (дефолт флага
        # `--config` у Go, optional-источник JSON у C#). У Python дефолта не
        # было, и тот же каталог с config.json давал в двух клиентах настройки
        # из файла, а в третьем — значения по умолчанию (§11.4).
        default="config.json",
        help="Path to JSON config file (default: config.json).",
    )
    parser.add_argument(
        "--log-level",
        type=str,
        default=None,
        # Ключ `choices=` отклонял «debug» с кодом выхода 2 ещё до
        # setup_logging, тогда как Go принимает любой регистр, а §11 для
        # недопустимого значения закрепляет откат на INFO с предупреждением —
        # именно его и реализует setup_logging. Ограничение остаётся только
        # в help.
        help="Logging level: DEBUG, INFO, WARN, WARNING, ERROR. Overrides config.",
    )
    return parser.parse_args(argv)


def _positive_number(key: str, value: Any, default: float, warnings: List[str],
                     integer: bool = False) -> float:
    """Keep only usable numbers from the config file (§11.4).

    Go's config.Load decodes the file key by key and keeps the default for a
    value it cannot use, C#'s ConfigLoader reads numbers through
    ParsePositiveInt, so a malformed or non-positive number falls back to the
    default in all three clients. Python used to pass the raw JSON value
    straight to httpx/websockets and the comparison in _recover, so
    `"http_timeout": "10"` died deep inside a request with a TypeError instead
    of starting on the defaults.

    Numeric keys are integers in every binding: Go decodes them into int
    (encoding/json rejects both 2.5 and 10.0), C# reads them through
    int.TryParse (which rejects "2.5" and "10.0" too). So any float form —
    fractional or integral — keeps the default and warns; truncating it
    would give Python a 2.5 s deadline while Go and C# ran the same file
    on the 10 s default (§15). An integer-valued string ("10") stays
    usable, as it does through C#'s string-typed configuration stack.
    """
    try:
        if isinstance(value, bool):
            # bool is a subclass of int: int(True) == 1 would silently turn
            # {"http_timeout": true} into a 1 s timeout with no warning,
            # while Go's decoder and C#'s int.TryParse both reject it to the
            # default with a warning (§11.4).
            raise ValueError("bool value for a numeric key")
        if integer and isinstance(value, float):
            # A JSON float never reaches int() as a usable integer here:
            # 2.5 would truncate and 10.0 would smuggle a non-int literal
            # past a rule Go applies to the same file.
            raise ValueError("float value for an integer key")
        parsed = int(value) if integer else float(value)
    except (TypeError, ValueError):
        parsed = None
    if parsed is None or parsed <= 0:
        warnings.append(f"config {key} = {value!r} is not a positive number — using default {default!r}")
        return default
    return parsed


def _string_value(key: str, value: Any, default: str, warnings: List[str]) -> str:
    """Keep only usable strings from the config file (§11.4).

    Go decodes each key into a string and reports a wrong type through
    Config.Warnings; a raw JSON number under "server" here reached the URL
    handling and killed the process with a TypeError (exit 1) — one file,
    two different exit codes (§13.1.7). Empty and whitespace-only values
    fall back to the default silently: C# matches them through
    IsNullOrWhiteSpace and Go trims since the same parity fix — " " would
    otherwise register an empty name (409) or break the request URL.
    A JSON null keeps the default silently too: Go's decoder and C#'s
    provider both treat null as "key not carried".
    """
    if value is None:
        return default
    if not isinstance(value, str):
        warnings.append(f"config {key} = {value!r} is not a string — using default {default!r}")
        return default
    if value.strip() == "":
        return default
    return value


def build_config(args: argparse.Namespace) -> Dict[str, Any]:
    """Merge CLI args with config file defaults."""
    defaults: Dict[str, Any] = {
        "server": "http://127.0.0.1:8080",
        "player_name": "StudentBot",
        "http_timeout": 10,
        "log_level": "INFO",
        "logs_dir": "",
        "strategy": "simple",
        "max_retries": 10,
    }
    config: Dict[str, Any] = dict(defaults)
    warnings: List[str] = []

    # No guard on args.config: an explicit `--config ""` used to be
    # "falsy" and skipped the read entirely — no warning, no trace, while
    # Go (os.Stat("")) and C# (File.Exists) report the missing file and
    # Python's own whitespace path warns through load_config. §11.4:
    # missing config file = defaults + warning, so load_config always runs.
    file_config = load_config(args.config, warnings)
    config.update(file_config)

    # A whitespace-only CLI value counts as "flag not given" before the
    # merge: C# routes CLI values through WithFallback/IsNullOrWhiteSpace
    # (pinned by Load_EmptyCliArgsFallBackToFileThenDefaults) and Go trims
    # the flag emptiness test, so both fall back to the config FILE value;
    # merging "   " here then let _string_value drop the whole chain to the
    # default, silently discarding a valid file value (§11.4).
    if args.server and args.server.strip():
        config["server"] = args.server
    if args.name and args.name.strip():
        config["player_name"] = args.name
    if args.log_level and args.log_level.strip():
        config["log_level"] = args.log_level

    # String keys are validated after the merge so the CLI cannot smuggle a
    # bad value in either. Empty strings from the file fall back to the
    # defaults: Go's config.Load "applies defaults for empty fields" and C#
    # matches since the same fix — a bare "strategy": "" used to exit 1 and
    # a bare "player_name": "" registered an empty name (409), while Go just
    # played simple.
    for key, default_value in defaults.items():
        if isinstance(default_value, str):
            config[key] = _string_value(key, config.get(key), default_value, warnings)

    # Numbers are validated after the merge so the CLI cannot smuggle a bad
    # value in either (§11.4). Both numeric keys are integers: Go decodes
    # them into int, C# through int.TryParse, so fractional values are not
    # usable in any client.
    config["http_timeout"] = int(_positive_number("http_timeout", config["http_timeout"],
                                                  defaults["http_timeout"], warnings,
                                                  integer=True))
    config["max_retries"] = int(_positive_number("max_retries", config["max_retries"],
                                                 defaults["max_retries"], warnings,
                                                 integer=True))

    # main() flushes these through the logger once setup_logging has run;
    # they cannot be logged here because build_config runs first (§12).
    config["warnings"] = warnings
    return config


# Accepted log_level values — the shared log_level key must mean the same
# thing in the Go and Python clients (twclients/AGENTS §11).
# WARN is accepted as an alias of WARNING (the Go/slog name); anything
# else falls back to INFO with a warning instead of the old getattr()
# lookup that silently accepted CRITICAL/NOTSET and silently swallowed
# typos.
_LOG_LEVELS = {
    "DEBUG": logging.DEBUG,
    "INFO": logging.INFO,
    "WARN": logging.WARNING,
    "WARNING": logging.WARNING,
    "ERROR": logging.ERROR,
}


def setup_logging(level: str, log_file: str = "") -> None:
    """Configure the logging system with optional file output."""
    normalized = str(level).upper()
    numeric_level = _LOG_LEVELS.get(normalized, logging.INFO)

    # basicConfig must run BEFORE adding the file handler: it is a no-op
    # when the root logger already has handlers, so calling it afterwards
    # left stdout logging unconfigured (no console output at all).
    # stream=sys.stdout: the default stream is stderr, while AGENTS §12
    # requires all three clients to duplicate their output to stdout plus
    # the log file — Go writes through io.MultiWriter(os.Stdout, file), C#
    # through Console.WriteLine.
    logging.basicConfig(
        level=numeric_level,
        format="%(asctime)s [%(levelname)s] %(name)s: %(message)s",
        datefmt="%H:%M:%S",
        stream=sys.stdout,
    )

    if normalized not in _LOG_LEVELS:
        logging.getLogger("main").warning(
            "unknown log_level %r — using INFO (accepted: %s)",
            level, ", ".join(_LOG_LEVELS))

    if log_file:
        from pathlib import Path
        # An unreachable log path must not kill the client: the Go client
        # warns and keeps running console-only (AGENTS §12.1). mkdir and
        # FileHandler used to raise before the first log line — a traceback
        # for what is really a degraded logging setup.
        # Written straight to stderr rather than through the logger: the
        # logger now writes to stdout (§12), and these warnings are the
        # documented exception — Go prints them with
        # fmt.Fprintf(os.Stderr, "Warning: cannot ...").
        def warn(message: str, *args: object) -> None:
            print(f"Warning: {message % args}", file=sys.stderr)

        try:
            Path(log_file).parent.mkdir(parents=True, exist_ok=True)
        except OSError as exc:
            warn("cannot create log directory %s: %s", Path(log_file).parent, exc)
        try:
            file_handler = logging.FileHandler(log_file)
        except OSError as exc:
            warn("cannot open log file %s: %s", log_file, exc)
        else:
            file_handler.setLevel(numeric_level)
            file_handler.setFormatter(logging.Formatter(
                "%(asctime)s [%(levelname)s] %(name)s: %(message)s",
                datefmt="%H:%M:%S",
            ))
            # Also add file handler to root logger
            logging.getLogger().addHandler(file_handler)


async def run_game(server_url: str, player_name: str, http_timeout: float, strategy_name: str, max_retries: int = 10) -> int:
    """Register and run the async game loop."""
    # Build strategy BEFORE registering. An unknown name is a configuration
    # error — exit 1 — and it must be caught before the join: registration
    # cannot be rolled back, so joining first would burn the player name
    # and every later run would hit a fatal 409 "already registered" until
    # the match is restarted (C# validates first too).
    try:
        strategy = build_strategy(strategy_name)
    except ValueError as exc:
        logger.error("%s", exc)
        return 1

    # Register
    try:
        join: JoinResponse = GameApiClient.register(
            base_url=server_url,
            name=player_name,
            timeout=http_timeout,
        )
    except Exception as exc:
        logger.error("Registration failed: %s", exc)
        return 1

    # Create API client (the join response carries the WebSocket path —
    # the client must use it, not a hardcoded one).
    api_client = GameApiClient(
        base_url=server_url,
        token=join.token,
        timeout=http_timeout,
        player_name=player_name,
        websocket_url=join.websocket_url,
    )

    # Run game loop. The KeyboardInterrupt branch only fires when the
    # signal lands while a synchronous call is running (the HTTP client is
    # sync — §19.6); when it lands during an await, asyncio.run cancels the
    # task instead and re-raises the signal itself — main() catches that
    # half.
    loop = GameLoop(api_client=api_client, strategy=strategy, max_retries=max_retries)
    try:
        await loop.run()
    except KeyboardInterrupt:
        logger.info("Interrupted by user")
    except FatalRejoinError as exc:
        # §13.2: the server refused a re-join with a verdict it will not lift.
        # Exit code 1, like the Go client's errFatalJoin and the C#
        # GameOutcome.Fatal (§13.1.7). Logged without a traceback:
        # the server's own message is the diagnosis.
        logger.error("Join rejected by the server, stopping: %s", exc)
        return 1
    except Exception as exc:
        logger.error("Game loop error: %s", exc, exc_info=True)
        return 1

    return 0


def main() -> int:
    """Entry point."""
    args = parse_args()
    config = build_config(args)

    server_url = config["server"]
    player_name = config["player_name"]

    log_file = ""
    logs_dir = config.get("logs_dir", "")
    if logs_dir:
        log_file = str(Path(logs_dir) / f"{player_name}.log")

    setup_logging(config.get("log_level", "INFO"), log_file)

    # Flush the config warnings collected before the logging system existed
    # (build_config runs first) so they reach stdout and the log file like
    # Go's Config.Warnings and C#'s [CONFIG] Warning lines. Popped first so
    # the "Config:" line below does not echo them a second time.
    for warning in config.pop("warnings", []):
        logger.warning(warning)

    logger.info("Territory Wars Python Client v1.0.0")
    logger.info("Config: %s", config)
    http_timeout = config.get("http_timeout", 10)
    strategy_name = config.get("strategy", "simple")
    max_retries = config.get("max_retries", 10)

    # SIGTERM parity (twclients/AGENTS §13.1.7): see
    # _sigterm_as_keyboard_interrupt.
    signal.signal(signal.SIGTERM, _sigterm_as_keyboard_interrupt)

    # Ctrl+C parity (twclients/AGENTS §13.1.7): when the signal
    # lands during an await, asyncio.run cancels the coroutine — the loop
    # body sees CancelledError, not KeyboardInterrupt — and runners.py then
    # re-raises KeyboardInterrupt itself. Without this handler the process
    # died from the signal with a traceback (exit != 0) and the exit-0 path
    # documented for Python was unreachable.
    try:
        return asyncio.run(run_game(server_url, player_name, http_timeout, strategy_name, max_retries))
    except KeyboardInterrupt:
        logger.info("Interrupted by user")
        return 0


if __name__ == "__main__":
    sys.exit(main())
