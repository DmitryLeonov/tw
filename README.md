# Territory Wars

Turn-based simultaneous-action territory control game server with Python, C#, and Go clients.

## Overview

Territory Wars is a multiplayer game where players expand their territory on a toroidal 40x40 grid. The server is written in Go; clients are available in Python, C#, and Go. Students develop AI strategies to compete against each other and built-in bots.

![Game sample](docs/preview.png)

## Quick Start

### Prerequisites

- **Go 1.22+** — server
- **Python 3.12+** with [uv](https://github.com/astral-sh/uv) — Python client
- **.NET 10 SDK** — C# client
- **curl** — for API calls

### One-command launch

```bash
# Server + all 15 clients, bots fill the remaining slots (default)
./run.sh

# Server + all 15 clients, no bots
./run.sh --no-bots

# Server + bots, skip Go clients
./run.sh --no-go

# Server + bots + clients, start game after registration
./run.sh --force-start

# Same, but keep the browser closed
./run.sh --no-browser
```

The script builds the Go server and Go client before starting (plus the C#
client via `dotnet publish` when `dotnet` is available), so it never launches
stale binaries. Once the server answers `/health`, the viewer is opened in the
default browser (`http://localhost:8080`); disable this with `--no-browser`.
If a server from a previous session is still listening on
:8080, the script exits with an error — stop the old one first
(`kill $(pgrep -f 'twserver/bin/twserver')`): a launcher-started server has
no interactive console, and SIGINT/SIGTERM run its graceful shutdown there
(while the console is interactive — e.g. the run.cmd server tab — those
signals are ignored by design, and console `quit` is the way to exit).

On Windows, `run.cmd` does the same and offers the identical numbered menu.
If Windows Terminal (`wt`) is installed, `run.cmd` reopens itself in a new
Windows Terminal window: the server and every client open in tabs of the
same window, and the **server tab is made active** right after startup —
the server console (game-over prompt, `> ` prompt) stays in
front. Without `wt`, each process gets its own console window.

### Manual start

```bash
# Build and start server
cd twserver
go build -o bin/twserver ./cmd/server/
./bin/twserver -config config.json

# Start clients in separate terminals
cd ../twclients/golang && go build -o bin/twclient ./cmd/client/ && ./bin/twclient --name GoClient --config config.json
cd ../twclients/python && uv run python main.py --name PythonClient --config config.json
cd ../twclients/csharp && dotnet publish -c Release && dotnet exec bin/Release/net10.0/publish/TerritoryWars.Client.dll --name CSharpClient --config config.json --strategy simple
```

## Architecture

```
tw/
├── run.sh                    # Cross-platform launch script (Linux/macOS)
├── run.cmd                   # Windows launch script
├── README.md                 # This file
├── README.rus.md             # Русская версия
├── twserver/                 # Go game server
│   ├── README.md
│   ├── README.rus.md
│   ├── build.sh / build.cmd      # Build scripts
│   ├── run.sh / run.cmd          # Run the server standalone
│   ├── config.json           # Server config (bots, limits, map size)
│   ├── cmd/server/main.go    # Entry point
│   ├── internal/
│   │   ├── server/           # HTTP handlers, WebSocket, Round Manager, config loading
│   │   └── game/             # Game engine (state, actions, resolution)
│   └── bin/twserver            # Built binary
└── twclients/                # External game clients
    ├── README.md
    ├── README.rus.md
    ├── golang/               # Go client
    │   ├── README.md
    │   ├── README.rus.md
    │   ├── build.sh / build.cmd  # Build scripts
    │   ├── run.sh / run.cmd      # Client launcher scripts
    │   ├── cmd/client/main.go
    │   ├── internal/
    │   └── config.json
    ├── python/               # Python client
    │   ├── README.md
    │   ├── README.rus.md
    │   ├── run.sh / run.cmd      # Client launcher scripts
    │   ├── main.py
    │   ├── client/
    │   │   ├── api.py
    │   │   ├── models.py
    │   │   ├── strategy.py
    │   │   └── game_loop.py
    │   ├── pyproject.toml
    │   └── config.json
    └── csharp/               # C# client
        ├── README.md
        ├── README.rus.md
        ├── build.sh / build.cmd  # Build scripts
        ├── run.sh / run.cmd      # Client launcher scripts
        ├── Program.cs
        ├── TerritoryWars.Client.csproj
        ├── Api/
        ├── Game/
        ├── Models/
        ├── Strategy/
        └── config.json
```

## Game Mechanics

### Map

- **Size:** 40 × 40
- **Toroidal:** coordinates wrap-around via `% Width` and `% Height`
- **30 spawn positions** (up to max_players)
- **Cell types:** `base` (start), `normal`, `resource`

### Actions

| Action | Cost | Target | Description |
|--------|------|--------|-------------|
| `expand` | 1 energy | Neutral cell | Claim an adjacent neutral cell |
| `attack` | 2 energy | Enemy cell | Attack an adjacent enemy cell |
| `fortify` | 2 energy | Own cell | Reinforce your cell (+2 health, max 7) |
| `pass` | 0 | — | Skip your turn |

### Rules

- Each player starts with **5 energy** and one **base**
- **One action per turn**
- All actions resolve at the **same round boundary**, applied in a rotating player order
- Missing action becomes `pass` on timeout
- Match ends after **MAX_TURNS** (default 200)

### Energy & Health

- Energy: starts at 5, +1 per turn (more with resource cells), max 20
- Cell health: normal cells start at 3, bases at 5, max 7

## API

### Endpoints

| Method | Path | Description |
|--------|------|-------------|
| `GET` | `/health` | Health check |
| `POST` | `/api/v1/join` | Register player (`{"name":"..."}`) |
| `GET` | `/api/v1/state` | Get observation (`Authorization: Bearer TOKEN`) |
| `GET` | `/api/v1/leaderboard` | Get leaderboard and game status |
| `GET` | `/api/v1/results` | Get final results (after game over) |
| `POST` | `/api/v1/start` | Start the game |
| `POST` | `/api/v1/stop` | Stop the game, reset state, disconnect all clients |
| `POST` | `/api/v1/pause` | Pause the game (stop turn processing) |
| `POST` | `/api/v1/resume` | Resume the game (restart turn processing) |
| `POST` | `/api/v1/remove` | Disconnect a registered client and undo its registration (`{"player_id":"pNN"}`, only before the game starts; its name stays reserved until `stop`) |

Control endpoints (`start`/`stop`/`pause`/`resume`/`remove`) are restricted to
localhost: requests from any other host get `403 forbidden — console commands
allowed from localhost only`.

### WebSocket

```
ws://localhost:8080/ws?token=YOUR_TOKEN
```

Events: `CONNECTED`, `OBSERVATION`, `ACTION_ACCEPTED`, `TURN_RESOLVED`, `GAME_OVER`, `ERROR`, `STILL_ALIVE`

Action format:
```json
{
  "type": "ACTION",
  "turn": 0,
  "actions": [{"type": "expand", "target": {"x": 20, "y": 4}}]
}
```

## Running Multiple Clients

### Using `run.sh`

```bash
./run.sh              # Server + all 15 clients (+ bots fill the rest)
./run.sh --no-bots    # Server + 15 clients (no bots)
./run.sh --no-go      # Skip Go clients
./run.sh --no-python  # Skip Python clients
./run.sh --no-csharp  # Skip C# clients
./run.sh --force-start # Start game after clients register
./run.sh --no-browser  # Do not open the viewer in the default browser
```

At game start the server fills the remaining player slots with built-in
bots — one bot per free slot (`max_players − registered_clients`; the bot
count is not a separate config parameter). With the default
`max_players: 30` and 15 clients, that is 15 bots.

### Manual (5 copies each)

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

## Interactive Console

`run.sh` (and `run.cmd` on Windows — the menu is identical) provides an
interactive console after starting all processes:

```
=== Server Console ===
  1) start  — start the game
  2) stop   — stop the game
  3) pause  — pause the game
  4) resume — resume the game
  5) state  — show game state (viewer snapshot)
  6) leaderboard — show leaderboard
  q) quit   — stop all processes
```

Commands are sent via REST API to the server.

## Viewer

Real-time map viewer: `http://localhost:8080/viewer`

Uses Server-Sent Events (SSE) at `/api/v1/viewer/events`.

The `Status` field of the page shows the match phase from the server:
`Waiting`, `Playing`, `Paused`, `Stopped`.

Opened from `localhost` / `127.0.0.1` / `[::1]`, the page also shows match
control buttons: one action button (`▶` start, `⏸` pause, `⏯` resume — the
command follows the match phase) and a stop button (`⏹`, shown as `↻` once the
match has finished but has not been closed yet — pressing it returns the server
to the waiting state). They call the localhost-only console endpoints
`/api/v1/start`, `/api/v1/pause`, `/api/v1/resume`, `/api/v1/stop`. In the
waiting phase each registered human client in the player legend also gets a
`✕` button that sends `POST /api/v1/remove` for that client — it disconnects
the client and undoes its registration; once the match has started the server
refuses removal (`409`). The removal also reserves the client's name until the
match is fully restarted (`stop`), so a dropped client cannot re-register
under it (`/join` answers a fatal `409`).

## Bots

The server auto-generates bots when `bots_enabled` is true in `twserver/config.json`. Bots are created with rotating strategies and unique seeds (base=42). The agent list is rebuilt on every match start, so each match begins with fresh RNG streams. Board size is clamped by the engine: `width`/`height` outside 10…100 are corrected to the bound (the full board travels over WebSocket as one frame).

```json
{
  "port": 8080,
  "max_players": 30,
  "max_turns": 200,
  "width": 40,
  "height": 40,
  "turn_delay": "1s",
  "results_dir": "results",
  "logs_dir": "logs",
  "mark_rate": 10,
  "mark_threshold": 5,
  "bots_enabled": true,
  "bot_decision_timeout": "5s",
  "bot_seed": 42,
  "viewer_update_interval": "5s"
}
```

Supported strategies: `simple`, `aggressive`, `defensive`, `expansion`, `random`.

## Writing Your Own Strategy

### Python

```python
from client.strategy import IGameStrategy
from client.models import Action, Observation

class MyStrategy(IGameStrategy):
    def decide(self, observation: Observation) -> Action:
        # Your algorithm here
        return Action(type="expand", target=...)
```

### C#

```csharp
using TerritoryWars.Models;
using TerritoryWars.Strategy;

public class MyStrategy : IGameStrategy
{
    public Action Decide(Observation observation)
    {
        return new Action { Type = "expand", Target = new Point { X = 10, Y = 10 } };
    }
}
```

### Go

```go
package strategy

import "twclient/internal/models"

type MyStrategy struct{}

func (s *MyStrategy) Decide(obs *models.Observation) *models.Action {
    return &models.Action{Type: "expand", Target: &models.Point{X: 10, Y: 10}}
}
```

## Troubleshooting

| Error | Fix |
|-------|-----|
| `Connection refused` | Server not running: `./bin/twserver -config config.json` |
| `401 Unauthorized` | Token expired — nothing to do: the client notices this itself, re-joins for a fresh token and reconnects the WebSocket (twclients/README.md). |
| `Stale turn` | Client too slow. Normal under load. |
| `Not enough energy` | Strategy tries action without energy. Use `pass`. |
| `Target outside map` | Coordinates out of bounds. Use `% Width` / `% Height` for wrap-around. |

## Logs

- Server: `logs/server.log` (controlled by `logs_dir` in `config.json`;
  a relative `logs_dir` resolves against the config file's directory —
  api-spec §15 — so with the stock `twserver/config.json` the file is
  `twserver/logs/server.log`)
- Clients: stdout + log file (`logs_dir/player_name.log`)

To change log directory, set `logs_dir` in `config.json`:
```json
{ "logs_dir": "logs" }
```

## Compatibility

- All clients use the same HTTP protocol and JSON contract
- Cross-platform: Windows, Linux, macOS
- No server-side modifications required for new clients
