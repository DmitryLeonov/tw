# Territory Wars Python Client

A Python client for the [Territory Wars](../../README.md) game server. Register, observe the game state, and submit actions via WebSocket.

## Purpose

This client connects to a Territory Wars game server, registers a player, and plays the game using a configurable strategy. It demonstrates:

- HTTP API interaction (`join`, re-join on reconnect, state snapshot, leaderboard)
- WebSocket communication — the state channel (`OBSERVATION` events) and the
  action path
- Strategy pattern for game AI
- Robust error handling with retry logic

## Architecture

```
main.py
  │
  ├── client/api.py      GameApiClient — HTTP (join/state/leaderboard) + WebSocket
  │       ├── register()     POST /api/v1/join
  │       ├── get_observation()  GET /api/v1/state
  │       ├── get_leaderboard()  GET /api/v1/leaderboard
  │       ├── connect()      WebSocket connect
  │       ├── submit_action()  Send ActionMessage via WS
  │       └── receive_event()  Receive Event from WS
  │
  ├── client/models.py   Dataclasses: Cell, PublicPlayer, Observation,
  │                       Action, ActionMessage, JoinResponse, Event
  │
  ├── client/strategy.py IGameStrategy (ABC), SimpleStrategy,
  │                       AggressiveStrategy, build_strategy()
  │
  └── client/game_loop.py GameLoop — main game loop orchestrator
```

### Data Flow

```
1. Register → JoinResponse(player_id, token, websocket_url)
2. Create GameApiClient(token)
3. GameLoop.run():
   a. Connect WebSocket → the server sends CONNECTED + OBSERVATION
   b. Loop:
      - strategy.decide(observation) → Action
      - submit_action(ActionMessage) over the same WebSocket
      - wait for an OBSERVATION with a turn greater than the one just played;
        STILL_ALIVE / ACTION_ACCEPTED / TURN_RESOLVED / ERROR are ordinary
        events, not turn signals
      - if the event stream is silent for 10 s, take exactly one
        GET /api/v1/state snapshot: a newer turn ends the wait, the same turn
        means the match is paused, a failed request means a half-open
        connection and the recovery path runs
   c. game over: the last OBSERVATION carries game_over=true; if the end came
      as a payload-less GAME_OVER, read the final snapshot over HTTP. Print it,
      then wait for the next game instead of exiting
```

The same scheme is implemented by the Go and C# reference clients
(`twclients/AGENTS.md` §6.1).

## Installation

### Prerequisites

- Python 3.12+
- [uv](https://github.com/astral-sh/uv) — fast Python package installer
- A running Territory Wars server (default: `http://127.0.0.1:8080`)

### Install Dependencies

```bash
uv sync
```

This installs:
- **httpx** — HTTP client (the client uses the synchronous `httpx.Client`; HTTP calls block the event loop)
- **websockets** — WebSocket client: receives the state events, sends actions
  and keeps the connection alive itself (`ping_interval=20`, `ping_timeout=10`)
- **pytest** (dev group) — runs the unit tests in `tests/`

### Running the Tests

```bash
uv run pytest tests/ -v
```

## Usage

### Quick Start

```bash
# Register and play with default settings
uv run python main.py --server http://127.0.0.1:8080 --name MyBot

# Use a config file
uv run python main.py --config config.json

# Debug mode
uv run python main.py --config config.json --log-level DEBUG
```

### Command-Line Arguments

| Argument    | Description                        | Default              |
|-------------|------------------------------------|----------------------|
| `--server`  | Server URL (e.g. `http://localhost:8080`) | `http://127.0.0.1:8080` |
| `--name`    | Player name                       | `StudentBot`         |
| `--config`  | Path to JSON config file          | `config.json`        |
| `--log-level` | Logging level: DEBUG, INFO, WARN, WARNING, ERROR (case-insensitive; an unknown value falls back to `INFO` with a warning) | `INFO` |

`run.sh` / `run.cmd` run the client through `uv` and accept the same option
set: `--name`, `--config`, `--log-level`; an unknown option is an error with
the Usage line.

### Configuration File

The `config.json` file already contains an example configuration:

```json
{
  "server": "http://127.0.0.1:8080",
  "player_name": "StudentBot",
  "http_timeout": 10,
  "log_level": "INFO",
  "strategy": "simple",
  "max_retries": 10,
  "logs_dir": "logs"
}
```

The bundled `config.json` uses the explicit `127.0.0.1` instead of `localhost`:
on some setups (e.g. WSL2 localhost forwarding) `localhost` resolves to `::1`
first and the connection attempt hangs instead of falling back to IPv4. The
built-in default is also `http://127.0.0.1:8080`.

| Key | Default | Description |
|-----|---------|-------------|
| `server` | `http://127.0.0.1:8080` | Server base URL |
| `player_name` | `StudentBot` | Player name for registration |
| `http_timeout` | `10` | HTTP request and WebSocket handshake timeout in seconds |
| `log_level` | `INFO` | DEBUG, INFO, WARN, WARNING, ERROR (`WARN` = `WARNING`; unknown → INFO with a warning in the log) |
| `strategy` | `simple` | Strategy name (see below) |
| `max_retries` | `10` | Maximum WebSocket reconnects before the client exits |
| `logs_dir` | `""` (no file) | Directory for `logs_dir/player_name.log` |

A missing config file (for example a mistyped `--config` path) is not an
error: the client keeps the defaults above and logs a warning naming the file.
A file that is not valid JSON is handled the same way — warning and defaults.
This differs from the Go and C# clients on purpose: there a broken config is a
startup error with exit code 1.

A key whose value cannot be used is not fatal either: that key keeps its
default, the other keys are still read, and the client logs a warning naming
the key (once the logger is set up). This covers non-positive (`0`, `-1`) and
any fractional (`2.5`, `10.0`) values of integer keys, while empty or
whitespace-only string values (`server`, `player_name`, `strategy`) fall back
to their defaults. A number written as a string (`"http_timeout": "10"`) is
read fine — as in C#, and unlike Go, where such a key keeps its default.

Output goes to stdout and, when `logs_dir` is set, to `logs_dir/<player_name>.log`.

Available strategies:
- **`simple`** — defensive mode when the weakest owned cell has health ≤ 3 (fortify → expand → pass); otherwise attack (cost 2) → expand (cost 1) → fortify (cost 2) → pass
- **`aggressive`** — always attack (cost 2) when an adjacent enemy exists, then expand, then fortify only damaged cells (health ≤ 3), then pass; no defensive mode

Note: Python has both `simple` and `aggressive`; the Go and C# clients implement `simple` only.

## How to Write Custom Strategies

Subclass `IGameStrategy` and implement the `decide` method:

```python
from client.strategy import IGameStrategy
from client.models import Action, Observation, Point

class MyStrategy(IGameStrategy):
    def decide(self, observation: Observation) -> Action:
        # Example: expand into the first adjacent neutral cell
        owned = observation.get_owned_cells()
        for cell in owned:
            for dx, dy in [(-1, 0), (1, 0), (0, -1), (0, 1)]:
                # The map is toroidal — wrap coordinates around.
                nx = (cell.x + dx) % observation.width
                ny = (cell.y + dy) % observation.height
                target_cell = next(
                    (c for c in observation.cells if c.x == nx and c.y == ny),
                    None,
                )
                if target_cell and target_cell.owner == "" and observation.energy >= 1:
                    return Action(type="expand", target=Point(x=nx, y=ny))
        return Action(type="pass")
```

Then register it in `build_strategy()`:

```python
# In strategy.py
def build_strategy(name: str) -> IGameStrategy:
    strategies = {
        "simple": SimpleStrategy,
        "aggressive": AggressiveStrategy,
        "my_strategy": MyStrategy,
    }
    cls = strategies.get(name.lower())
    if cls is None:
        raise ValueError(f"Unknown strategy: {name}. Available: {list(strategies.keys())}")
    return cls()
```

Or use it directly in code (`GameLoop.run()` is a coroutine, so it must be awaited):

```python
import asyncio

from client.api import GameApiClient
from client.game_loop import GameLoop
from client.strategy import IGameStrategy
from client.models import Action, Observation

class MyStrategy(IGameStrategy):
    def decide(self, observation: Observation) -> Action:
        return Action(type="pass")  # placeholder

async def main() -> None:
    join = GameApiClient.register("http://127.0.0.1:8080", "MyBot")
    api = GameApiClient(base_url="http://127.0.0.1:8080", token=join.token)
    loop = GameLoop(api_client=api, strategy=MyStrategy(), max_retries=10)
    try:
        await loop.run()
    finally:
        await api.close()

asyncio.run(main())
```

## API Reference

### GameApiClient

```python
# Registration (static method, synchronous HTTP)
join = GameApiClient.register("http://127.0.0.1:8080", "MyBot")

# Instance construction
client = GameApiClient(base_url="http://127.0.0.1:8080", token=join.token)

# Synchronous HTTP methods (httpx.Client)
obs = client.get_observation()             # GET /api/v1/state
data = client.get_leaderboard()            # GET /api/v1/leaderboard

# Coroutines (WebSocket) — must be awaited
await client.connect()                     # open the WebSocket
await client.submit_action(action_message) # send an ActionMessage
event = await client.receive_event()       # one event (default 10 s timeout)
await client.close()                       # close WebSocket + HTTP client
```

### Observation Model

```python
obs = client.get_observation()
print(f"Turn: {obs.turn}")
print(f"Score: {obs.score}")
print(f"Energy: {obs.energy}")
print(f"Cells: {len(obs.cells)}")
print(f"Owned: {len(obs.get_owned_cells())}")
print(f"Valid coord (5,5): {obs.is_valid_coord(5, 5)}")
```

### ActionMessage

```python
from client.models import Action, ActionMessage

msg = ActionMessage(
    type="ACTION",
    turn=obs.turn,
    actions=[Action(type="expand", target=Point(x=10, y=20))],
)
await client.submit_action(msg)
```

## Troubleshooting

### Connection Refused

```
22:34:39 [INFO] client.api: Registering player: Tester
22:34:39 [ERROR] territory_wars: Registration failed: [Errno 111] Connection refused
```

Every line the client writes goes through `logging` in the format
`HH:MM:SS [LEVEL] logger: message`, so the samples below carry that prefix.
At the default `INFO` level `httpx` also logs each HTTP request it makes.
The client exits with code 1.

**Fix**: Ensure the server is running:
```bash
cd twserver
go build -o bin/twserver ./cmd/server/
./bin/twserver -config config.json
```

### Token Unauthorized

```
22:35:00 [WARNING] client.game_loop: Connection lost — attempting recovery
22:35:00 [INFO] client.game_loop: State check failed (token invalidated?) observation failed with status 401: unauthorized
22:35:00 [INFO] client.api: Registering player: PyTester
22:35:00 [INFO] client.game_loop: Re-joined and reconnected to WebSocket
```

**Fix**: Re-register with `POST /api/v1/join` to get a new token — the client
does this itself. A token stays valid across WebSocket reconnects, but
`POST /api/v1/stop` invalidates every token, so all clients must join again
afterwards. The client checks its token over HTTP before reconnecting: a token
that still works is reused, a rejected one triggers a re-join.

### Action Rejected

The client logs the server verdict on the `ERROR` event:

```
22:35:01 [ERROR] client.game_loop: Server error: not enough energy
```

Rejection reasons come from the server:
- `"target must be adjacent to your territory"` — expand/attack target must be next to your cell
- `"not enough energy"` — expand costs 1, attack/fortify costs 2
- `"target is outside the map"` — coordinates must be within [0, width) × [0, height)
- `"stale turn: current turn is N"` — the action arrived after its turn resolved
- `"action already submitted for this turn"` — the loop never does this by itself;
  if it appears, a custom strategy is submitting more than once per turn

A rejected action costs the turn; the loop does not resubmit it.

### Event Stream Goes Silent

```
22:35:04 [INFO] client.game_loop: Event stream silent, state unchanged — game may be paused or waiting to start, continuing to wait (turn 7)
```

**Fix**: Nothing — this is the fallback of the protocol, not an error. After 10 s
without events the client takes exactly one `GET /api/v1/state` snapshot. If the
turn in it is newer, the wait is over and that turn is played; if it is the same
turn, the match is paused or has not started yet, so the client keeps waiting
without reconnecting and without sending a second action for the same turn.

If the snapshot request itself fails, the connection is half-open (the TCP
socket looks alive but brings nothing):

```
22:35:06 [WARNING] client.game_loop: Event stream silent and state check failed: timed out
```

**Fix**: Also nothing — the client treats it as a lost connection and runs the
recovery path: check the token over HTTP, reconnect with it or re-join for a new
one, then reconnect.

### Strategy Not Found

```
22:35:28 [ERROR] territory_wars: Unknown strategy: foo. Available: ['simple', 'aggressive']
```

**Fix**: Use `simple` or `aggressive`, or add your strategy to `build_strategy()`.

## File Structure

```
twclients/python/
├── README.md
├── README.rus.md
├── pyproject.toml
├── config.json
├── main.py
├── client/
│   ├── __init__.py
│   ├── api.py
│   ├── game_loop.py
│   ├── models.py
│   └── strategy.py
├── run.sh / run.cmd              # Run scripts
└── tests/
    ├── __init__.py
    ├── test_models.py
    ├── test_strategy.py
    ├── test_game_loop.py
    ├── test_config.py
    ├── test_api.py
    └── test_main_interrupt.py
```

## License

This client is provided as-is for educational purposes.
