# Territory Wars Go Client

A Go client for the Territory Wars game server. This client connects to the server, registers a player, and plays the game using a configurable strategy.

## Purpose

This client demonstrates how to interact with the Territory Wars game server API using Go. It handles:

- **Player registration** via HTTP POST to `/api/v1/join`
- **Game state and actions** over the WebSocket (`websocket_url` from the join
  response): the server pushes `OBSERVATION` events, the client writes actions
  back to the same socket
- **State snapshots** via HTTP GET to `/api/v1/state` — only for recovery, a
  silent event stream and the final snapshot of a finished match
- **Leaderboard queries** via HTTP GET to `/api/v1/leaderboard`
- **Graceful shutdown** on SIGINT/SIGTERM (exit code 0; real errors exit 1)

## Architecture

```
┌─────────────────────────────────────────────────┐
│                  cmd/client                     │
│  Entry point: flag parsing, config loading,     │
│  signal handling, game loop orchestration        │
├─────────────────────────────────────────────────┤
│              internal/config                    │
│  JSON config loading with defaults and          │
│  CLI flag overrides                              │
├─────────────────────────────────────────────────┤
│               internal/models                   │
│  Data types: Observation, Action, Cell,         │
│  PublicPlayer, ActionMessage, JoinResponse,     │
│  Event                                          │
├─────────────────────────────────────────────────┤
│                internal/api                     │
│  HTTP client (join / state / leaderboard) and   │
│  the WebSocket connection: event read pump +    │
│  action writes                                  │
├─────────────────────────────────────────────────┤
│             internal/strategy                   │
│  Strategy interface + SimpleStrategy            │
│  (expand, attack, fortify, pass heuristics)     │
├─────────────────────────────────────────────────┤
│               internal/game                     │
│  Game loop: connect → observe → decide →        │
│  submit → repeat until game over                │
└─────────────────────────────────────────────────┘
```

### How the client talks to the server

The WebSocket is the state channel and the action path; HTTP is used for
`join`, the state snapshot and the leaderboard.

1. `POST /api/v1/join` → player id, token, `websocket_url`.
2. WebSocket connect (`/ws?token=…`) → the server immediately sends
   `CONNECTED` + `OBSERVATION`, and `TURN_RESOLVED` + `OBSERVATION` after every
   resolved turn.
3. The loop plays the turn it has just seen: `strategy.Decide(obs)` →
   `conn.SubmitAction(msg)` over the same socket.
4. The next turn is playable when an `OBSERVATION` with a higher `turn`
   arrives. `STILL_ALIVE`, `ACTION_ACCEPTED`, `TURN_RESOLVED` and `ERROR` are
   ordinary events, not turn signals, and an `OBSERVATION` of a turn that was
   already played is ignored — the client never sends a second action for the
   same turn.
5. If the event stream stays silent for 10 s, the client takes exactly one
   `GET /api/v1/state` snapshot: a newer turn means the wait is over, the same
   turn means the match is paused (keep waiting), a failed request means the
   connection is half-open and the recovery path runs. That 10 s clock is
   restarted by every event, `STILL_ALIVE` heartbeats included, so a paused
   match with a live stream takes no snapshot at all.
6. At the natural end of the match the last `OBSERVATION` already carries
   `game_over: true` and the final state. The `GAME_OVER` event itself carries no
   payload, so if the client learns about the end from it, the final snapshot is
   read over HTTP. After that the client waits for the next game, not exits.

The same scheme is implemented by the Python and C# reference clients
(`twclients/AGENTS.md` §6.1).

### Component Responsibilities

| Package | Responsibility |
|---------|---------------|
| `cmd/client` | CLI entry point, config loading, signal handling |
| `config` | JSON config parsing with defaults |
| `models` | JSON-serializable game data types |
| `api` | HTTP requests (join / state / leaderboard) and the WebSocket event channel |
| `strategy` | Decision logic (pluggable) |
| `game` | Main game loop orchestration |

## Installation

### Prerequisites

- **Go 1.22+** ([download](https://go.dev/dl/))
- A running Territory Wars game server

### Setup

```bash
# Clone or copy the client to your workspace
cd twclients/golang

# Download dependencies
go mod tidy

# Build the client
go build -o bin/twclient ./cmd/client/

# Run it
./bin/twclient
```

## Usage

### Basic Usage

```bash
# Use default config (config.json)
./bin/twclient

# Specify server URL
./bin/twclient --server http://127.0.0.1:8080

# Specify player name
./bin/twclient --name MyBot

# Specify config file
./bin/twclient --config my-config.json

# Set log level
./bin/twclient --log-level DEBUG
```

### All Flags

```
./bin/twclient --help

Usage of client:
  -config string
    	Path to config JSON file (default "config.json")
  -log-level string
    	Log level: DEBUG, INFO, WARN, WARNING, ERROR
  -name string
    	Player name
  -server string
    	Game server URL (e.g. http://localhost:8080)
```

The usage text comes from the standard `flag` package, so it lists the
single-dash form; the package accepts `-name` and `--name` alike, and the
examples above use the double-dash form.

`run.sh` / `run.cmd` launch the built binary (build it with `build.sh` /
`build.cmd`) and accept the same option set: `--name`, `--config`, `--log-level`;
an unknown option is an error with the Usage line.

### Using the Config File

Edit `config.json`:

```json
{
  "server": "http://127.0.0.1:8080",
  "player_name": "MyAwesomeBot",
  "http_timeout": 10,
  "log_level": "INFO",
  "logs_dir": "logs",
  "strategy": "simple",
  "max_retries": 10
}
```

The bundled `config.json` uses the explicit `127.0.0.1` instead of `localhost`:
on some setups (e.g. WSL2 localhost forwarding) `localhost` resolves to `::1`
first and the connection attempt hangs instead of falling back to IPv4. The
built-in default is also `http://127.0.0.1:8080`.

## Configuration

### config.json Options

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `server` | string | `http://127.0.0.1:8080` | Game server URL |
| `player_name` | string | `StudentBot` | Display name for your player |
| `http_timeout` | int | `10` | HTTP request and WebSocket handshake timeout, in seconds |
| `log_level` | string | `INFO` | Log level: DEBUG, INFO, WARN, WARNING, ERROR (`WARN` = `WARNING`; unknown → INFO with a warning in the log) |
| `logs_dir` | string | `""` (no file) | Directory for `logs_dir/player_name.log` |
| `strategy` | string | `simple` | Strategy to use (currently: `simple`) |
| `max_retries` | int | `10` | Maximum WebSocket reconnects before the client exits |

A missing config file is not an error: the client starts with the defaults
above and logs a warning naming the path. A file that is not valid JSON is a
startup error: `Error loading config: ...` goes to stderr and the client exits
with code 1. A key whose value has the wrong type (a number written as a
string, like `"http_timeout": "10"`) is not fatal: that key keeps its default,
the other keys are still read, and the client logs a warning naming the key.

### CLI Flag Precedence

Command-line flags override config file values:

```bash
# This overrides player_name from config.json
./bin/twclient --name OverrideName --log-level DEBUG
```

## How to Write Custom Strategies

### The Strategy Interface

All strategies implement this interface:

```go
package strategy

import "twclient/internal/models"

type Strategy interface {
    Decide(observation *models.Observation) *models.Action
}
```

### Step-by-Step: Creating a New Strategy

1. **Create a new file** in `internal/strategy/`:

```go
// internal/strategy/my_strategy.go
package strategy

import (
    "log/slog"

    "twclient/internal/models"
)

type MyStrategy struct{}

func NewMyStrategy(logger *slog.Logger) *MyStrategy {
    return &MyStrategy{}
}

func (s *MyStrategy) Decide(obs *models.Observation) *models.Action {
    // Your logic here
    return nil // nil means "pass"
}
```

2. **Analyze the observation**:

```go
func (s *MyStrategy) Decide(obs *models.Observation) *models.Action {
    playerID := obs.PlayerID

    // Index the board by coordinate so a neighbour lookup is O(1).
    cellsByCoord := make(map[[2]int]*models.Cell, len(obs.Cells))
    for i := range obs.Cells {
        c := &obs.Cells[i]
        cellsByCoord[[2]int{c.X, c.Y}] = c
    }

    // The engine rejects expand/attack targets that are not orthogonally
    // adjacent to your territory ("target must be adjacent to your
    // territory"), so scan the neighbours of your own cells — not the
    // whole board. The map is toroidal: coordinates wrap around, hence
    // % Width and % Height.
    deltas := [4][2]int{{-1, 0}, {1, 0}, {0, -1}, {0, 1}}

    // Expand into the first neutral cell adjacent to your territory.
    for _, cell := range obs.Cells {
        if cell.Owner != playerID {
            continue
        }
        for _, d := range deltas {
            nx := (cell.X + d[0] + obs.Width) % obs.Width
            ny := (cell.Y + d[1] + obs.Height) % obs.Height
            target := cellsByCoord[[2]int{nx, ny}]
            if target != nil && target.Owner == "" && obs.Energy >= 1 {
                return &models.Action{
                    Type:   "expand",
                    Target: &models.Point{X: nx, Y: ny},
                }
            }
        }
    }

    // Attack the first weak enemy cell adjacent to your territory.
    for _, cell := range obs.Cells {
        if cell.Owner != playerID {
            continue
        }
        for _, d := range deltas {
            nx := (cell.X + d[0] + obs.Width) % obs.Width
            ny := (cell.Y + d[1] + obs.Height) % obs.Height
            target := cellsByCoord[[2]int{nx, ny}]
            if target != nil && target.Owner != "" && target.Owner != playerID &&
                target.Health <= 2 && obs.Energy >= 2 {
                return &models.Action{
                    Type:   "attack",
                    Target: &models.Point{X: nx, Y: ny},
                }
            }
        }
    }

    // Nothing to do
    return nil
}
```

3. **Register your strategy** in `cmd/client/main.go`:

```go
func createStrategy(strategyName string, logger *slog.Logger) (strategy.Strategy, error) {
    switch strings.ToLower(strategyName) {
    case "simple":
        return strategy.NewSimpleStrategy(logger), nil
    case "my_strategy":
        return NewMyStrategy(logger), nil
    default:
        return nil, fmt.Errorf("unknown strategy %q (available: \"simple\")", strategyName)
    }
}
```

An unknown strategy name is fatal: `createStrategy` returns an error and the
client exits with code 1. There is no fallback to `simple` — the client must
not play an algorithm the configuration did not ask for.

4. **Update config**:

```json
{
  "strategy": "my_strategy"
}
```

### Action Types Reference

| Action | Energy Cost | Target Required | Description |
|--------|------------|-----------------|-------------|
| `expand` | 1 | Yes (neutral cell) | Claim a neutral cell adjacent to your territory |
| `attack` | 2 | Yes (enemy cell) | Attack an enemy cell adjacent to your territory |
| `fortify` | 2 | Yes (your cell) | Increase health of your cell (max 7) |
| `pass` | 0 | No | Skip your turn |

### Key Game Mechanics

- **Energy**: Starts at 5, increases by 1 per turn (more with resource cells), max 20
- **Cell Health**: Starts at 3 for normal cells, 5 for bases, max 7
- **Adjacency**: Actions require the target to be adjacent (up/down/left/right) to your territory
- **Turn Limit**: Default 200 turns
- **Scoring**: +1 for expand, +3 for attack (conquest), -2 for attacked cell owner (the victim's score is clamped at 0 and never goes negative)
- **Toroidal Map**: Coordinates wrap around using `% Width` and `% Height`

## Troubleshooting

### Connection Refused

```
level=INFO  msg="registering player" name=Tester http_timeout=10s
level=ERROR msg="failed to join game" error="join request failed: Post \"http://localhost:8080/api/v1/join\": dial tcp 127.0.0.1:8080: connect: connection refused"
```

Every line the client writes is a `log/slog` text record, so in a real log each
one also carries a leading `time=…` stamp; the samples below leave it out. The
client exits with code 1.

**Fix**: Make sure the game server is running:

```bash
cd twserver
go build -o bin/twserver ./cmd/server/
./bin/twserver -config config.json
```

### Unauthorized Error

```
level=WARN msg="connection lost, will reconnect" error="websocket: close 1005 (no status)"
level=INFO msg="state check failed, re-joining game with fresh token" error="unauthorized: check your token"
level=INFO msg="re-joined game" player_id=p02
```

**Fix**: Your token was invalidated (the server does that on `StopGame`). The
client handles this itself: a failed state read is treated as a lost
connection, so it re-joins for a fresh token and reconnects the WebSocket.
Restarting is only needed if the join itself is rejected — `match is full`,
`already registered`, `game already started` — which the client treats as
fatal and exits with code 1. Ctrl+C and an exhausted reconnect budget are the
opposite case: a designed stop with code 0.

### Stale Turn Error

```
level=ERROR msg="server rejected action" message="stale turn: current turn is 5" turn=4
```

**Fix**: The server rejected your action because the turn had already advanced.
Actions are submitted over the WebSocket, so the rejection arrives as a WS
`ERROR` event; the client logs it and waits for the `OBSERVATION` of the next
turn — it never sends a second action for a turn it has already played, which
the engine would reject with `action already submitted for this turn`. This is
normal under high latency.

### Strategy Not Found

```
level=ERROR msg="invalid configuration" error="unknown strategy \"my-strat\" (available: \"simple\")"
```

**Fix**: Check the `strategy` field of `config.json`. Currently supported: `simple`
only. The client does not fall back to another strategy — it logs the error and
exits with code 1, because silently playing an algorithm the student did not
write hides the mistake. Register the strategy in `createStrategy`
(see “Adding a Custom Strategy”).

### High Memory Usage

The client loads the entire game state (all cells) into memory each turn. For a 40x40 map, this is 1600 cells per observation, which is negligible. If you're seeing issues, check for goroutine leaks in custom strategies.

### Debugging

Run with `--log-level DEBUG` for verbose output:

```bash
./bin/twclient --log-level DEBUG
```

This shows every decision, action submission, and turn resolution.

## License

This client is part of the Territory Wars project.
