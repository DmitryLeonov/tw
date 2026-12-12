# Territory Wars Go Client

A Go client for the Territory Wars game server. This client connects to the server, registers a player, and plays the game using a configurable strategy.

## Purpose

This client demonstrates how to interact with the Territory Wars game server API using Go. It handles:

- **Player registration** via HTTP POST to `/api/v1/join`
- **State polling** via HTTP GET to `/api/v1/state`
- **Action submission** via WebSocket to `/ws`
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
│  PublicPlayer, ActionMessage, JoinResponse      │
├─────────────────────────────────────────────────┤
│                internal/api                     │
│  HTTP client for state/leaderboard,             │
│  WebSocket client for action submission         │
├─────────────────────────────────────────────────┤
│             internal/strategy                   │
│  Strategy interface + SimpleStrategy            │
│  (expand, attack, fortify, pass heuristics)     │
├─────────────────────────────────────────────────┤
│               internal/game                     │
│  Game loop: connect → observe → decide →        │
│  submit → poll → repeat until game over         │
└─────────────────────────────────────────────────┘
```

### Component Responsibilities

| Package | Responsibility |
|---------|---------------|
| `cmd/client` | CLI entry point, config loading, signal handling |
| `config` | JSON config parsing with defaults |
| `models` | JSON-serializable game data types |
| `api` | HTTP requests and WebSocket connections |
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
./bin/twclient --server http://localhost:8080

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

Flags:
  --config string    Path to config JSON file (default "config.json")
  --log-level string Log level: DEBUG, INFO, WARN, WARNING, ERROR
  --name string      Player name
  --server string    Game server URL (e.g. http://localhost:8080)
```

### Using the Config File

Edit `config.json`:

```json
{
  "server": "http://localhost:8080",
  "player_name": "MyAwesomeBot",
  "http_timeout": 10,
  "log_level": "INFO",
  "logs_dir": "logs",
  "strategy": "simple",
  "max_retries": 10
}
```

## Configuration

### config.json Options

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `server` | string | `http://localhost:8080` | Game server URL |
| `player_name` | string | `StudentBot` | Display name for your player |
| `http_timeout` | int | `10` | HTTP request and WebSocket handshake timeout, in seconds |
| `log_level` | string | `INFO` | Log level: DEBUG, INFO, WARN, WARNING, ERROR (`WARN` = `WARNING`; unknown → INFO with a warning in the log) |
| `logs_dir` | string | `""` (no file) | Directory for `logs_dir/player_name.log` |
| `strategy` | string | `simple` | Strategy to use (currently: `simple`) |
| `max_retries` | int | `10` | Maximum WebSocket reconnects before the client exits |

A missing config file is not an error: the client starts with the defaults
above and logs a warning naming the path (audit #187).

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

    // Find neutral cells adjacent to your territory
    for _, cell := range obs.Cells {
        if cell.Owner == "" && obs.Energy >= 1 {
            return &models.Action{
                Type:   "expand",
                Target: &models.Point{X: cell.X, Y: cell.Y},
            }
        }
    }

    // Find enemy cells adjacent to your territory
    for _, cell := range obs.Cells {
        if cell.Owner != "" && cell.Owner != playerID {
            // This is an enemy cell - consider attacking
            if cell.Health <= 2 && obs.Energy >= 2 {
                return &models.Action{
                    Type:   "attack",
                    Target: &models.Point{X: cell.X, Y: cell.Y},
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
Error: join request failed: Post "http://localhost:8080/api/v1/join": dial tcp 127.0.0.1:8080: connect: connection refused
```

**Fix**: Make sure the game server is running:

```bash
cd twserver
go build -o bin/twserver ./cmd/server/
./bin/twserver -config config.json
```

### Unauthorized Error

```
Error: observation failed with status 401: unauthorized
```

**Fix**: Your token may have expired or been invalidated. Restart the client.

### Stale Turn Error

```
stale turn: current turn is 5
```

**Fix**: The server rejected your action because the turn has already advanced.
Actions are submitted over WebSocket, so this is reported as a WebSocket `ERROR`
event, not an HTTP status code. The Go client does not act on `ERROR` events — it
re-reads the state with `GET /api/v1/state` and submits a fresh action for the
current turn. This is normal under high latency.

### Strategy Not Found

```
level=ERROR msg="invalid configuration" error="unknown strategy \"my-strat\" (available: \"simple\")"
```

**Fix**: Check the `strategy` field of `config.json`. Currently supported: `simple`
only. The client does not fall back to another strategy — it logs the error and
exits with code 1, because silently playing an algorithm the student did not
write hides the mistake (audit #94). Register the strategy in `createStrategy`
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
