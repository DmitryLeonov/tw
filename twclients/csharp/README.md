# Territory Wars C# Client

A C# client for the Territory Wars game server, implementing an AI bot that plays the turn-based territory control game.

## Purpose

This client connects to a Territory Wars game server, receives game state as
WebSocket events, and submits strategic actions over the same socket. It
demonstrates how to build an AI agent for the game using C# and .NET 10.

## Architecture

```
┌─────────────────────────────────────────────────┐
│                   Program.cs                    │
│  Entry point: CLI args, config, join, Ctrl+C    │
├─────────────────────────────────────────────────┤
│                   GameLoop.cs                   │
│  observe → decide → submit → wait for the next  │
│  OBSERVATION; one HTTP slice when events stall  │
├───────────────┬─────────────────────────────────┤
│ Api/          │ Strategy/                       │
│ GameApiClient │ IGameStrategy (interface)       │
│  (HTTP)       │ SimpleStrategy (default impl)   │
│ WebSocket     │                                 │
│ Connection    │                                 │
├───────────────┴─────────────────────────────────┤
│                     Models/                     │
│  Observation, Cell, PublicPlayer, Action,       │
│  ActionMessage, JoinResponse, ServerEvent       │
├─────────────────────────────────────────────────┤
│                     Tests/                      │
│  xUnit project — dotnet test Tests/             │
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
   `conn.SubmitActionAsync(message)` over the same socket.
4. The next turn is playable when an `OBSERVATION` with a higher `turn`
   arrives. `STILL_ALIVE`, `ACTION_ACCEPTED`, `TURN_RESOLVED` and `ERROR` are
   ordinary events, not turn signals, and an `OBSERVATION` of a turn that was
   already played is ignored — the client never sends a second action for the
   same turn.
5. If the event stream stays silent for 10 s, the client takes exactly one
   `GET /api/v1/state` snapshot: a newer turn means the wait is over, the same
   turn means the match is paused (keep waiting), a failed request means the
   connection is half-open and the recovery path runs.
6. At the natural end of the match the last `OBSERVATION` already carries
   `game_over: true` and the final state. The `GAME_OVER` event itself carries no
   payload, so if the client learns about the end from it, the final snapshot is
   read over HTTP. After that the client waits for the next game, not exits.

The same scheme is implemented by the Go and Python reference clients
(`twclients/AGENTS.md` §6.1).

### Key Components

- **Program.cs** — Entry point. Parses CLI arguments, loads config, registers the player and starts the game loop with Ctrl+C handling; the loop owns the WebSocket.
- **GameLoop.cs** — Core game loop. Waits for the `OBSERVATION` of a new turn, delegates to the strategy, submits the action over the WebSocket, reconnects on a lost connection and waits for the next game after game over.
- **GameApiClient.cs** — HTTP client: registration (`join`), state snapshot, leaderboard. Actions are not sent over HTTP.
- **WebSocketConnection.cs** — WebSocket connection: a read pump decodes server events into a bounded channel (64 events, oldest dropped) and a per-read deadline detects a silent peer; `SubmitActionAsync` writes actions to the same socket.
- **Logger.cs** — Dual writer: every log line goes to the console and, when `LogsDir` is set, to `logs_dir/player_name.log`.
- **IGameStrategy.cs** — Strategy interface. Defines how a bot decides its action each turn.
- **SimpleStrategy.cs** — Default strategy: defensive mode when the weakest owned cell has health ≤ 3 (fortify → expand → pass), otherwise attack → expand → fortify → pass.
- **Models/** — Data classes matching the server's JSON API contract.
- **Tests/** — Unit tests for strategy logic. Separate xUnit project
  (`Tests/TerritoryWars.Client.Tests.csproj`, ProjectReference to the main project);
  run with `dotnet test Tests/`. The main project excludes `Tests/**` from its own build.

## Installation

### Prerequisites

- [.NET 10 SDK](https://dotnet.microsoft.com/download/dotnet/10.0) (10.0.0 or later)
- `dotnet` on PATH (e.g. `/opt/dotnet`)

### Build

```bash
cd twclients/csharp
dotnet restore
dotnet publish --configuration Release
```

Output: `bin/Release/net10.0/publish/TerritoryWars.Client.dll`

### Run

```bash
# Using default config (StudentBot on 127.0.0.1:8080)
dotnet run

# Override server URL and player name
dotnet run -- --server http://127.0.0.1:8080 --name MyBot

# Use a specific config file
dotnet run -- --config config.json

# Specify strategy
dotnet run -- --strategy Simple
```

`run.sh` / `run.cmd` launch the published DLL (build it with `build.sh` /
`build.cmd`) and accept the same option set: `--name`, `--config`, `--strategy`;
an unknown option is an error with the Usage line.

### Run All Clients (Go + Python + C#)

```bash
# Paths are relative to the repository root. If uv/dotnet are not on
# PATH, add them first (location is environment-specific).

# Go clients
cd twclients/golang
for i in 1 2 3 4 5; do
  nohup ./bin/twclient --name "GoClient$i" &
done

# Python clients
cd ../python
for i in 1 2 3 4 5; do
  nohup uv run python main.py --name "PythonClient$i" &
done

# C# clients
cd ../csharp
for i in 1 2 3 4 5; do
  nohup dotnet exec bin/Release/net10.0/publish/TerritoryWars.Client.dll --name "CSharpClient$i" --strategy simple &
done
```

## Usage Examples

### Basic Usage

```bash
dotnet run -- --server http://127.0.0.1:8080 --name TerritoryBot
```

### With Configuration File

1. Edit `config.json`:

```json
{
  "ServerUrl": "http://game-server.example.com:8080",
  "PlayerName": "MyAwesomeBot",
  "HttpTimeoutSeconds": 15,
  "MaxRetries": 10,
  "LogsDir": "logs",
  "Strategy": "Simple"
}
```

2. Run:

```bash
dotnet run -- --config config.json
```

### Command-Line Arguments

| Argument     | Description                        | Default           |
|-------------|------------------------------------|-------------------|
| `--server`  | Game server HTTP URL               | `http://127.0.0.1:8080` |
| `--name`    | Player name for registration       | `StudentBot`      |
| `--config`  | Path to JSON config file           | `config.json`     |
| `--strategy`| Strategy implementation to use     | `Simple`          |

## Configuration

### config.json

| Key                  | Type    | Description                          | Default             |
|----------------------|---------|--------------------------------------|---------------------|
| `ServerUrl`          | string  | Game server base URL                 | `http://127.0.0.1:8080` |
| `PlayerName`         | string  | Display name for your bot            | `StudentBot`        |
| `HttpTimeoutSeconds` | int     | HTTP request timeout in seconds      | `10`                |
| `MaxRetries`         | int     | Maximum WebSocket reconnects before the client exits | `10` |
| `LogsDir`            | string  | Directory for `LogsDir/PlayerName.log`; empty means console only | `""` |
| `Strategy`           | string  | Strategy to use (`Simple`)           | `Simple`            |

The `ServerUrl` in the bundled `config.json` is `http://127.0.0.1:8080`, not
`http://localhost:8080`: on some setups (e.g. WSL2 localhost forwarding)
`localhost` resolves to `::1` first and the connection attempt hangs instead
of falling back to IPv4. The built-in default is also `http://127.0.0.1:8080`.

Note: the C# client has no log level setting — every message is written to the console and to the log file.

The config file is optional: if the path given by `--config` does not exist, the
client keeps the defaults above and writes a `[CONFIG] Warning` line to the log.
A file that is not valid JSON is a startup error: `[CONFIG] Error loading
config: ...` goes to stderr and the client exits with code 1, as in the Go client.

A key whose value cannot be used is not fatal: that key keeps its default, the
other keys are still read, and the client writes a `[CONFIG] Warning` line
naming the key. This covers non-positive (`0`, `-1`) and fractional (`2.5`,
`10.0`) numbers, while empty or whitespace-only string values (`ServerUrl`,
`PlayerName`, `Strategy`) fall back to their defaults. A number written as a
string (`"HttpTimeoutSeconds": "10"`) is read fine by C# — unlike Go, where
such a key keeps its default: the .NET configuration stack stores values as
strings, so it cannot tell `10` from `"10"`.

A relative `--config` path is resolved against the current directory — the same
anchor the Go and Python clients use. The path is resolved once, so the settings
and the warning about a missing file always describe the same file: previously
the JSON provider looked next to the executable (where the project keeps a copy
of `config.json`) while the warning looked in the current directory, and a
relative path was applied silently.

### Environment Variables

The client reads no environment variables (AGENTS §11.4, user decision of
14.12.2026). The env-override scenario (containers, systemd, PaaS `PORT`)
applies to the server, not to student-run client processes, and the Go and
Python clients never read env — `config.json` and the CLI flags above are
the only configuration channels. (The server does read `PORT`, `MAX_PLAYERS`,
`MAX_TURNS` and `TURN_DELAY_SECONDS`; see the root README and
docs/architecture.md §6.)

## How to Write Custom Strategies

### Step 1: Implement IGameStrategy

Create a new class in the `Strategy/` folder that implements `IGameStrategy`:

```csharp
using TerritoryWars.Models;
using TerritoryWars.Strategy;

namespace TerritoryWars.Strategy;

public class MyStrategy : IGameStrategy
{
    public Action Decide(Observation observation)
    {
        var owned = observation.Cells
            .Where(c => c.Owner == observation.PlayerId)
            .ToList();
        if (owned.Count == 0)
            return new Action { Type = "pass" };

        // Expand into neutral territory, then attack, then fortify
        foreach (var cell in owned)
        {
            foreach (var neighbor in GetNeighbors(cell, observation.Width, observation.Height))
            {
                var target = observation.Cells.FirstOrDefault(c => c.X == neighbor.X && c.Y == neighbor.Y);
                if (target != null && target.Owner == "" && observation.Energy >= 1)
                {
                    return new Action
                    {
                        Type = "expand",
                        Target = new Point { X = neighbor.X, Y = neighbor.Y }
                    };
                }
            }
        }

        return new Action { Type = "pass" };
    }

    private static IEnumerable<Point> GetNeighbors(Cell cell, int width, int height)
    {
        yield return new Point { X = (cell.X - 1 + width) % width, Y = cell.Y };
        yield return new Point { X = (cell.X + 1 + width) % width, Y = cell.Y };
        yield return new Point { X = cell.X, Y = (cell.Y - 1 + height) % height };
        yield return new Point { X = cell.X, Y = (cell.Y + 1 + height) % height };
    }
}
```

### Step 2: Register Your Strategy

In `Program.cs`, add your strategy to the switch expression:

```csharp
IGameStrategy strategy = strategyName.ToLower() switch
{
    "simple" => new SimpleStrategy(),
    "my_strategy" => new MyStrategy(),
    _ => throw new ArgumentException($"Unknown strategy: {strategyName}. Supported: Simple")
};
```

### Step 3: Run with Your Strategy

The switch key is matched case-insensitively, so use the registration key:

```bash
dotnet run -- --strategy my_strategy
```

## Game Mechanics Reference

### Action Types

| Action    | Description                              | Energy Cost |
|-----------|------------------------------------------|-------------|
| `expand`  | Claim a neutral cell adjacent to yours   | 1           |
| `attack`  | Attack an enemy cell adjacent to yours   | 2           |
| `fortify` | Reinforce one of your own cells          | 2           |
| `pass`    | Skip your turn                           | 0           |

### Cell Types

| Type   | Description                          |
|--------|--------------------------------------|
| `base` | Starting position, high health       |
| `normal` | Regular territory cell             |
| `resource` | Resource cell (marked visually)   |

### Movement Rules

- Actions can only target cells **adjacent** (Manhattan distance = 1) to your owned cells.
- The map is **toroidal** — coordinates wrap around using `% Width` and `% Height`.
- You need sufficient **energy** to perform actions.
- Each turn you submit **one action**.

## Troubleshooting

### Connection Refused

```
[AUTH] Registration failed: Connection refused (localhost:8080)
```

The client registers over HTTP before it opens the WebSocket, so a server that
is not running fails at `join`.

- Verify the server is running: `curl http://127.0.0.1:8080/health`
- Check the `ServerUrl` in your config matches the server address.
- Ensure no firewall is blocking the port.

### Authentication Errors

```
HTTP 401 Unauthorized
```

- Your token was invalidated (the server does that on `StopGame`). The client
  handles this itself: it checks the token over HTTP, re-joins for a new one and
  reconnects the WebSocket.
- Verify the server is accepting new players — `match is full` and
  `already registered` are fatal, and the client exits.

### Strategy Errors

```
NullReferenceException in Decide()
```

- Ensure your strategy handles edge cases: empty cell lists, eliminated players, zero energy.
- Check that returned actions have valid `Target` coordinates within map bounds.

### WebSocket Disconnections

```
WebSocket closed unexpectedly
```

- The client reconnects by itself: check the token over HTTP, reuse it or re-join
  for a new one, then dial the WebSocket again, with a 2 s back-off between
  failed attempts and at most `MaxRetries` attempts without turn progress.
- The client also sends its own ping every 20 s and puts a deadline on every
  read, so a half-open connection (TCP alive, no frames) is noticed instead of
  being waited out.
- After the match ends the client does not exit: it prints the final snapshot
  and waits for the next game.

### Build Errors

```
error NETSDK1004: File not found
```

- Ensure .NET 10 SDK is installed: `dotnet --version`
- Run `dotnet restore` to download packages.

## Project Structure

```
twclients/csharp/
├── TerritoryWars.Client.csproj
├── README.md
├── README.rus.md
├── config.json
├── Program.cs                    # Entry point
├── Logger.cs                     # Dual writer: console + log file
├── Config.cs                     # Settings resolution (CLI > config.json > defaults)
├── Wire.cs                       # Two shared JsonSerializerOptions: send and receive
├── ShutdownSignals.cs            # SIGTERM routes to the same cancellation as Ctrl+C
├── Api/
│   ├── GameApiClient.cs          # HTTP client: join / state / leaderboard
│   └── WebSocketConnection.cs    # WS event read pump + action writes
├── Game/
│   └── GameLoop.cs               # Main game loop
├── Models/
│   ├── Observation.cs            # Game state model
│   ├── Cell.cs                   # Cell model
│   ├── PublicPlayer.cs           # Player info model
│   ├── Action.cs                 # Action model
│   ├── ActionMessage.cs          # WebSocket message model
│   ├── JoinResponse.cs           # Registration response model
│   ├── ServerEvent.cs            # Server event model
│   └── Result.cs                 # API result model
├── Strategy/
│   ├── IGameStrategy.cs          # Strategy interface
│   └── SimpleStrategy.cs         # Default strategy
├── build.sh / build.cmd          # Build scripts
├── run.sh / run.cmd              # Run scripts
└── Tests/
    ├── StrategyTests.cs          # Unit tests (xUnit)
    ├── ConfigTests.cs            # ConfigLoader tests (xUnit)
    ├── JoinTests.cs              # Join response/fatal-error tests (xUnit)
    ├── GameLoopTests.cs          # Game loop tests on a mock API (xUnit)
    ├── WebSocketLivenessTests.cs # Event channel liveness, mock WS (xUnit)
    ├── WebSocketConnectionTests.cs # WS handshake deadline, endpoint (xUnit)
    ├── ActionSerializationTests.cs  # ACTION wire format (xUnit)
    ├── ModelSerializationTests.cs   # Server payloads decode into models (xUnit)
    ├── CliArgumentTests.cs          # Unknown/missing CLI option: usage + exit 1 (xUnit)
    ├── LoggerTests.cs               # Logger, unwritable logs_dir degradation (xUnit)
    ├── ClientProcess.cs             # Helper that runs the client binary as a process
    ├── SignalTests.cs            # SIGTERM graceful shutdown (xUnit)
    ├── ProjectHygieneTests.cs    # csproj carries no unused package references (xUnit)
    └── TerritoryWars.Client.Tests.csproj  # Test project
```
