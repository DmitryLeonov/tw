# Territory Wars — External Game Clients

Ready-made clients for connecting to the Territory Wars game server in Python, C#, and Go.

## Purpose

These clients provide students with a working foundation for developing their own game algorithms. Each client:

- Connects to the server via HTTP API and WebSocket
- Registers a player and receives a session token
- Receives game state (Observation) as WebSocket events
- Sends actions (Actions) via WebSocket
- Runs autonomously: after the match ends it waits for the next game

## General Architecture

Each client consists of the same logical components:

| Component | Description |
|-----------|-------------|
| **HTTP Client** | REST API: `join`, state snapshot, `leaderboard` |
| **WebSocket Client** | State channel (server events) and action submission |
| **API Models** | Data structures matching the server contract |
| **Game Agent** | Decision-making algorithm (Strategy) |
| **Game Loop** | Main game loop: observe → decide → submit → repeat |
| **Configuration** | Connection parameters, player name, timeouts |
| **Logging** | Game progress reporting |
| **Error Handling** | Network errors, timeouts, invalid responses |

## How the client talks to the server

All three clients use the same scheme (the specification is `AGENTS.md` §6.1):

| Channel | Purpose |
|---------|---------|
| WebSocket | state (server events) and actions |
| HTTP | `join`, state snapshot, `leaderboard` |

- The server pushes `CONNECTED` + `OBSERVATION` right after the WebSocket
  handshake and `TURN_RESOLVED` + `OBSERVATION` after every resolved turn.
- A turn is played when an `OBSERVATION` with a higher `turn` arrives.
  `STILL_ALIVE`, `ACTION_ACCEPTED`, `TURN_RESOLVED` and `ERROR` are ordinary
  events, not turn signals, and a second action for the same turn is never sent.
- If no event arrives for 10 s, exactly one `GET /api/v1/state` snapshot is
  taken — the fallback, not a polling loop. Every event, `STILL_ALIVE`
  heartbeats included, restarts that clock, so a paused match with a live event
  stream never reads state over HTTP.
- At the natural end of the match the last `OBSERVATION` already carries
  `game_over: true` and the final state; the `GAME_OVER` event itself carries no
  payload, so a client that learns about the end from it reads the final snapshot
  over HTTP. After that the client waits for the next game instead of exiting.

## HTTP Protocol

### Registration
```
POST /api/v1/join
Content-Type: application/json

{"name": "PlayerName"}

Response: {"player_id": "p01", "token": "...", "websocket_url": "/ws"}
```

### Get Game State
```
GET /api/v1/state
Authorization: Bearer TOKEN

Response: Observation JSON
```

Used for the one snapshot taken when the event stream goes silent, the final
snapshot when the end arrives as a payload-less `GAME_OVER`, and the wait for the
next game — not as a per-turn poll.

### Get Leaderboard
```
GET /api/v1/leaderboard

Response: {"status": {...}, "leaderboard": [...], "results": [...]}
```

### Send Actions
Actions are sent via WebSocket:
```
ws://localhost:8080/ws?token=YOUR_TOKEN

Message: {"type": "ACTION", "turn": 0, "actions": [{"type": "expand", "target": {"x": 20, "y": 4}}]}
```

### Observation (Game State)
```json
{
  "match_id": "string",
  "player_id": "string",
  "turn": 0,
  "game_over": false,
  "width": 40,
  "height": 40,
  "energy": 5,
  "score": 0,
  "cells": [{"x": 0, "y": 0, "owner": "p01", "health": 5, "type": "base"}],
  "players": [{"player_id": "p01", "x": 20, "y": 20, "score": 0, "connected": true, "eliminated": false}],
  "available_actions": ["expand", "attack", "fortify", "pass"]
}
```

### Action
```json
{"type": "expand", "target": {"x": 20, "y": 4}}
```

Valid action types:
- **expand** — claim an adjacent neutral cell (costs 1 energy)
- **attack** — attack an adjacent enemy cell (costs 2 energy)
- **fortify** — reinforce your own cell (+2 health, costs 2 energy)
- **pass** — skip your turn (free)

## Installation and Running

### Python Client

**Requirements:** Python 3.12+, [uv](https://github.com/astral-sh/uv)

```bash
cd twclients/python
uv sync
uv run python main.py --name PythonClient --config config.json
```

Or with command-line arguments:
```bash
uv run python main.py --server http://localhost:8080 --name "MyBot"
```

### C# Client

**Requirements:** .NET 10 SDK

```bash
cd twclients/csharp
dotnet restore
dotnet run -- --server http://localhost:8080 --name "MyBot" --strategy Simple
```

Or with a configuration file:
```bash
dotnet run -- --config config.json
```

### Go Client

**Requirements:** Go 1.22+

```bash
cd twclients/golang
go mod tidy
go build -o bin/twclient ./cmd/client/
./bin/twclient --name MyBot --config config.json
```

Or with command-line arguments:
```bash
./bin/twclient --server http://localhost:8080 --name "MyBot" --log-level DEBUG
```

## Running All Clients

### `run.sh` Script

Run it from the repository root (`run.sh` / `run.cmd` live there, not in `twclients/`):

```bash
# Start server + all 15 clients (default)
./run.sh

# Start server + 15 clients (no bots)
./run.sh --no-bots

# Skip a specific language
./run.sh --no-go --no-python
```

When the game starts, the server fills the remaining slots with built-in
bots — one bot per free slot (`max_players − registered_clients`; the bot
count is not a separate config parameter). With the default
`max_players: 30` and 15 clients, that is 15 bots.

### Running 5 Copies of Each Client

```bash
# Go
cd twclients/golang
for i in 1 2 3 4 5; do
  nohup ./bin/twclient --name "GoClient$i" &
done

# Python
cd twclients/python
for i in 1 2 3 4 5; do
  uv run python main.py --name "PythonClient$i" &
done

# C#
cd twclients/csharp
dotnet publish -c Release
for i in 1 2 3 4 5; do
  dotnet exec bin/Release/net10.0/publish/TerritoryWars.Client.dll --name "CSharpClient$i" --strategy simple &
done
```

## Strategies

### Simple — Basic Strategy

All three clients include the `simple` strategy, which:

1. **Analyzes territory** — identifies own cells and adjacent neutral/enemy cells
2. **Evaluates resources** — checks energy level
3. **Chooses action** by priority:
   - **Attack** — if there is energy (≥2) and adjacent enemy cells
   - **Expand** — if there is energy (≥1) and adjacent neutral cells
   - **Fortify** — if there is energy (≥2) and own cells (the weakest
     own cell is reinforced, no health threshold in the normal branch)
   - **Pass** — if no valid actions

   Defensive mode: when the weakest owned cell has health ≤ 3, all three clients
   skip the attack branch and use **fortify → expand → pass** instead.

Note: the Python client also ships `aggressive` — an attack-first variant with no
defensive mode. The Go and C# clients implement `simple` only.

## How to Write Your Own Strategy

### Python

```python
from client.strategy import IGameStrategy
from client.models import Observation, Action, Point

class MyStrategy(IGameStrategy):
    def decide(self, observation: Observation) -> Action:
        # Your algorithm here
        return Action(type="expand", target=Point(x=10, y=10))
```

Register in `build_strategy()`:
```python
def build_strategy(name: str) -> IGameStrategy:
    strategies = {
        "simple": SimpleStrategy,
        "my_strategy": MyStrategy,
    }
    return strategies[name]()
```

### C#

```csharp
using TerritoryWars.Strategy;

public class MyStrategy : IGameStrategy
{
    public Action Decide(Observation observation)
    {
        // Your algorithm here
        return new Action { Type = "expand", Target = new Point { X = 10, Y = 10 } };
    }
}
```

Register in `Program.cs`:
```csharp
IGameStrategy strategy = strategyName.ToLower() switch
{
    "simple" => new SimpleStrategy(),
    "my_strategy" => new MyStrategy(),
    _ => throw new ArgumentException(...)
};
```

### Go

```go
package strategy

import "twclient/internal/models"

type MyStrategy struct{}

func (s *MyStrategy) Decide(observation *models.Observation) *models.Action {
    // Your algorithm here
    return &models.Action{Type: "expand", Target: &models.Point{X: 10, Y: 10}}
}
```

Register in `cmd/client/main.go`:
```go
func createStrategy(strategyName string, logger *slog.Logger) (strategy.Strategy, error) {
    switch strings.ToLower(strategyName) {
    case "simple":
        return strategy.NewSimpleStrategy(logger), nil
    case "my_strategy":
        return &MyStrategy{}, nil
    default:
        return nil, fmt.Errorf("unknown strategy %q (available: \"simple\")", strategyName)
    }
}
```

An unknown strategy name is fatal: `createStrategy` returns an error and the
client exits with code 1. There is no fallback to `simple` — the client must
not play an algorithm the configuration did not ask for.

## Game Mechanics

### Map

- Size: 40 × 40
- **Toroidal** — coordinates wrap-around: `(x + 1) % Width`, `(y + 1) % Height`
- 30 spawn positions
- Cell types: `base` (base), `normal` (normal), `resource` (resource)

### Rules

- Each player starts with 5 energy and one base
- One action per turn
- All actions are resolved simultaneously at the round boundary
- A missing action becomes `pass` on timeout
- Match ends after `MAX_TURNS` (default 200)

### Energy

| Action | Cost |
|--------|------|
| `expand` | 1 |
| `attack` | 2 |
| `fortify` | 2 |
| `pass` | 0 |

### Cell Health

- Normal cells: start 3, max 7
- Bases: start 5, max 7

## Troubleshooting Common Errors

### Connection refused
```
ERROR: Failed to connect to server: Connection refused
```
**Fix:** Make sure the server is running: `./bin/twserver -config config.json`

### Invalid token
```
ERROR: Unauthorized — invalid token
```
**Fix:** Nothing to do — the client notices this itself: it checks the token over
HTTP, re-joins for a new one and reconnects the WebSocket. It only happens after
`POST /api/v1/stop`, which invalidates every token.

### Stale turn
```
ERROR server rejected action message="stale turn: current turn is 5" turn=4
```
**Fix:** The action reached the server after its turn had already resolved, so
the turn is lost. This is a log line, not a failure: the loop keeps waiting for
the next `OBSERVATION` and never resubmits for the same turn.

### Not enough energy
```
ERROR: Action rejected: not enough energy
```
**Fix:** Strategy tries an action without enough energy. Use `pass`.

### Target outside map
```
ERROR: Action rejected: target is outside the map
```
**Fix:** Coordinates outside the map (0..39 for 40x40). Use `% Width` / `% Height` for toroidal wrap-around.

## Integration Testing

To test, start the server and connect all three clients simultaneously:

```bash
# Terminal 1: server
cd twserver
./bin/twserver -config config.json

# Terminal 2: Python client
cd twclients/python
uv run python main.py --server http://localhost:8080 --name "PythonBot"

# Terminal 3: C# client
cd twclients/csharp
dotnet run -- --server http://localhost:8080 --name "CSBot"

# Terminal 4: Go client
cd twclients/golang
./bin/twclient --server http://localhost:8080 --name "GoBot"
```

All three clients should register, receive the game state as WebSocket events,
send actions, print the final snapshot when the match ends and then wait for the
next game.

## Repository Structure

```
twclients/
├── README.md                    # English version
├── README.rus.md                # Russian version
├── AGENTS.md                    # Client-side development rules
├── python/
│   ├── README.md
│   ├── README.rus.md
│   ├── pyproject.toml
│   ├── config.json
│   ├── main.py
│   ├── client/
│   │   ├── __init__.py
│   │   ├── api.py
│   │   ├── models.py
│   │   ├── strategy.py
│   │   └── game_loop.py
│   ├── tests/
│   │   ├── __init__.py
│   │   ├── test_models.py
│   │   ├── test_strategy.py
│   │   ├── test_game_loop.py
│   │   ├── test_api.py
│   │   ├── test_config.py
│   │   └── test_main_interrupt.py
│   └── run.sh / run.cmd
├── csharp/
│   ├── README.md
│   ├── README.rus.md
│   ├── TerritoryWars.Client.csproj
│   ├── config.json
│   ├── Program.cs
│   ├── Logger.cs
│   ├── Config.cs
│   ├── Wire.cs
│   ├── ShutdownSignals.cs
│   ├── Models/
│   │   ├── Observation.cs
│   │   ├── Cell.cs
│   │   ├── PublicPlayer.cs
│   │   ├── Action.cs
│   │   ├── ActionMessage.cs
│   │   ├── JoinResponse.cs
│   │   ├── ServerEvent.cs
│   │   └── Result.cs
│   ├── Api/
│   │   ├── GameApiClient.cs
│   │   └── WebSocketConnection.cs
│   ├── Strategy/
│   │   ├── IGameStrategy.cs
│   │   └── SimpleStrategy.cs
│   ├── Game/
│   │   └── GameLoop.cs
│   ├── build.sh / build.cmd
│   ├── run.sh / run.cmd
│   └── Tests/
│       ├── TerritoryWars.Client.Tests.csproj
│       ├── StrategyTests.cs
│       ├── ConfigTests.cs
│       ├── CliArgumentTests.cs
│       ├── JoinTests.cs
│       ├── GameLoopTests.cs
│       ├── WebSocketLivenessTests.cs
│       ├── WebSocketConnectionTests.cs
│       ├── ActionSerializationTests.cs
│       ├── ModelSerializationTests.cs
│       ├── LoggerTests.cs
│       ├── ClientProcess.cs
│       ├── SignalTests.cs
│       └── ProjectHygieneTests.cs
└── golang/
    ├── README.md
    ├── README.rus.md
    ├── go.mod
    ├── go.sum
    ├── config.json
    ├── build.sh / build.cmd
    ├── run.sh / run.cmd
    ├── cmd/client/main.go
    ├── cmd/client/main_test.go
    └── internal/
        ├── api/
        │   ├── client.go
        │   ├── ws.go
        │   ├── client_test.go
        │   ├── ws_write_test.go
        │   └── ws_liveness_test.go
        ├── models/
        │   ├── models.go
        │   └── models_test.go
        ├── strategy/
        │   ├── strategy.go
        │   ├── simple.go
        │   └── simple_test.go
        ├── game/
        │   ├── loop.go
        │   └── loop_test.go
        └── config/
            ├── config.go
            └── config_test.go
```

## Compatibility

All three clients:
- Use the same HTTP protocol and the same interaction scheme
  (specification — `AGENTS.md` §6.1)
- Have identical JSON fields and data types
- Work with one server without changes
- Support cross-platform launch (Windows, Linux, macOS)
- Do not require server-side modifications
