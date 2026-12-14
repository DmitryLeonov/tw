# Territory Wars server (MVP)

A small Go server for a turn-based, simultaneous-action territory game. Students run their own Python/C#/Go bots and connect to the teacher's server over WebSocket.

## Requirements

- Go 1.22+
- Network access from student machines to the server

## Run

```bash
go mod tidy
go build -o bin/twserver ./cmd/server/
./bin/twserver -config config.json
```

Environment variables override config.json values:

| Variable | Default | Description |
|----------|---------|-------------|
| `PORT` | `8080` | HTTP listen port |
| `MAX_PLAYERS` | `30` | Maximum registered players |
| `MAX_TURNS` | `200` | Maximum turns per game |

`TURN_DELAY_SECONDS` overrides `turn_delay` from `config.json` (it is an integer
number of seconds; values ≤ 0 or unparsable fall back to the 15 s default). The
variable used to be called `TURN_TIMEOUT_SECONDS` and that name is not read any
more — `turn_delay` is the turn period, not a wait ceiling. Without
a config file the default is 15 seconds. A turn lasts exactly `turn_delay`: the
server resolves it when that window expires, not when the last player submits an
action, so a match lasts `max_turns × turn_delay` whatever the clients do.

## Game Lifecycle

The game **does not start automatically**. It must be started explicitly:

```bash
# Start the game
curl -X POST http://localhost:8080/api/v1/start

# Stop the game (resets everything)
curl -X POST http://localhost:8080/api/v1/stop
```

Or via the **interactive console** (running on stdin):

```
Commands: start, stop, pause, resume, results, quit
```

## Register a player

```bash
curl -X POST http://localhost:8080/api/v1/join \
  -H "Content-Type: application/json" \
  -d '{"name":"Alice"}'
```

The response contains `player_id`, `token`, and `websocket_url`. Keep the token private.

Connect:

```text
ws://localhost:8080/ws?token=YOUR_TOKEN
```

The server sends `CONNECTED`, then one `OBSERVATION` for the current turn. Submit one action per turn:

```json
{
  "type": "ACTION",
  "turn": 0,
  "actions": [
    {"type": "expand", "target": {"x": 20, "y": 4}}
  ]
}
```

After submitting an action, the server replies with `ACTION_ACCEPTED`. When the round
resolves, every connected client receives `TURN_RESOLVED` (including the round results),
followed by exactly one `OBSERVATION` for the next turn. A missing action becomes `pass`
when the turn window (`turn_delay`) closes. Reconnecting clients receive the current observation.

Supported actions:

- `expand`: claim an adjacent neutral cell, costs 1 energy
- `attack`: damage an adjacent enemy cell, costs 2 energy
- `fortify`: add 2 health to one of your cells, costs 2 energy
- `pass`: do nothing

## HTTP endpoints

| Method | Path | Description |
|--------|------|-------------|
| `GET` | `/health` | Health check |
| `POST` | `/api/v1/join` | Register a player (`{"name":"..."}`) |
| `GET` | `/api/v1/state` | Get current observation (`Authorization: Bearer TOKEN`) |
| `GET` | `/api/v1/leaderboard` | Get leaderboard and game status |
| `GET` | `/api/v1/results` | Get final results (after game over) |
| `POST` | `/api/v1/start` | Start the game (no body) |
| `POST` | `/api/v1/stop` | Stop the game, reset state, disconnect all clients |
| `POST` | `/api/v1/pause` | Pause the game (stop turn processing) |
| `POST` | `/api/v1/resume` | Resume the game (restart turn processing) |
| `POST` | `/api/v1/remove` | Disconnect a registered client and undo its registration (`{"player_id":"pNN"}`, only while the game has not started; `409` afterwards; its name stays reserved until `stop`) |

The control endpoints (`start`/`stop`/`pause`/`resume`/`remove`) are restricted
to localhost: requests from any other host get `403 forbidden — console
commands allowed from localhost only` (details — api-spec §1, 403 responses
in §7–§10 and §17).

## Viewer

A real-time map viewer is available at:

```
http://localhost:8080/viewer
```

It uses Server-Sent Events (SSE) at `/api/v1/viewer/events` to stream game state updates.

The `Status` field shows the match phase supplied by the server:
`Waiting` (registration window, match not started), `Playing`, `Paused`
(operator paused the running match) and `Stopped` (the match reached its end
but the operator has not stopped it yet; after `stop` the phase is `Waiting`
again).

When the page is opened from `localhost`, `127.0.0.1` or `[::1]`, it also
shows match-control buttons: one action button — `▶` (start), `⏸` (pause) or
`⏯` (resume), depending on the current match phase — and a stop button, `⏹`
while the match runs and `↻` once the match has finished but the operator has
not closed it yet (pressing it returns the server to the waiting state).
They send `POST` requests to the existing console endpoints `/api/v1/start`,
`/api/v1/pause`, `/api/v1/resume` and `/api/v1/stop`, which accept requests
from localhost only; the server's refusal is printed next to the buttons. In
the saved match record (`results.YYMMDD.HHMMSS.html`) the buttons are hidden.
While the match waits to start, each registered human client in the player
legend also gets a `✕` button — `POST /api/v1/remove` for that client: the
server closes its connection and undoes the registration (the same policy as
a disconnect before the start). After the match has started the server
refuses removal with `409`. The removal reserves the client's name until the
match is fully restarted (`stop`): re-registering under it gets a fatal `409`.

## Game rules in this prototype

- Map: 40 × 40, toroidal (coordinates wrap around)
- 30 spawn positions (up to max_players)
- Each player starts with 5 energy and a base
- One action per player per turn
- All submitted actions are resolved together at the round boundary
- A missing action becomes `pass` when the turn window (`turn_delay`) closes
- A match ends after `MAX_TURNS`

## Bots

When `bots_enabled` is true, `POST /api/v1/start` registers bots to fill the free
slots (`max_players − registered clients`). Bots are created with rotating
strategies and unique seeds (base=42). Bots never start on server startup —
the agent list is rebuilt on every match start, so each match begins with
fresh RNG streams. Board size is clamped by the engine: `width`/`height`
outside 10…100 are corrected to the bound (the full board travels over
WebSocket as one frame, and 100×100 keeps that frame inside every client's
read limit).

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

Supported bot strategies: `simple`, `aggressive`, `defensive`, `expansion`, `random`.

## Architecture

### Round Manager

A single `RoundManager` instance coordinates all rounds. It is the sole bridge between
WebSocket handlers and the game engine.

```
WebSocket handler ──► SubmitAction(actionCh) ──► run() event loop
                                                         │
                                           engine.Submit()
                                           engine.TurnSignal()
                                                         │
                                           enqueue(TURN_RESOLVED)
                                           enqueue(OBSERVATION)
                                                         ▼
                                               all connected clients
```

**Event-loop architecture:** One `run()` goroutine serialises all action processing and
round resolution. All WS handlers write actions into one bounded inbound queue
(capacity at least 256, sized to the roster: maxPending × max_players) instead
of calling the engine directly; every action is stamped with
the player's connection generation and stale-generation actions are dropped. A
per-player cap on unprocessed actions keeps one flooding client from delaying
everyone else. This prevents data races and eliminates double-resolution bugs.

### Event lifecycle

Every turn follows a strict ordering:

1. **ACTION_ACCEPTED** — sent to the player who submitted, immediately after acceptance.
2. **TURN_RESOLVED** — broadcast to all connected clients when the turn window
   (`turn_delay`) closes. Includes per-player results.
3. **OBSERVATION** — sent to each client after TURN_RESOLVED, showing the board state for
   the next turn.

The invariant `ACTION_ACCEPTED → TURN_RESOLVED → OBSERVATION` is guaranteed by the
single-threaded event loop.

### Reconnect safety

Each player's connection has a monotonically increasing `generation` counter. When a
player reconnects:

1. The old connection is marked with the current generation.
2. The new connection gets `generation + 1`.
3. The event loop validates the generation before processing actions from a connection.
4. Stale actions from the old connection are silently dropped.

This prevents a reconnecting player from submitting actions that were already processed
by their previous connection.

### Bounded outbound queues

Each player has a bounded outbound channel (capacity 256). If the queue fills (the client
is slow to consume events), the connection is gracefully disconnected. The client can
reconnect and receive the current observation.

### Graceful shutdown

While the console is interactive, the server ignores `SIGINT` and `SIGTERM`
to survive harness process-group kills. Once the console has seen stdin EOF
(a headless start: `nohup`, stdin from `/dev/null`), the same two signals
run the console `quit` sequence — stop the game and record the results,
drain HTTP, close the log file, exit. `SIGQUIT`/`SIGKILL` remain hard kills.

## Testing

Run all tests with the race detector:

```bash
go test -race -v ./...
```

Test categories:

| Package | Tests |
|---------|-------|
| `internal/game` | Engine unit tests — join, authenticate, submit, resolve, timeout, observation, leaderboard, game-over |
| `internal/server` | Round Manager tests — connect, disconnect, generation tracking, action submission, event ordering, shutdown, bounded queues, concurrent submits |
| `internal/server` | Integration tests — real WebSocket clients via `httptest.Server`, action flow, timeout resolution, reconnect, event ordering |

## Known MVP limitations

This is a starter implementation, not a production exam system:

1. Registration is still open and returns tokens publicly. For an exam, pre-create the roster or protect registration with an admin key.
2. `CheckOrigin` and CORS are permissive for local development. Restrict allowed origins before exposing the server.
3. There is no persistence, TLS termination, rate limiting, replay storage, or admin authentication yet.
4. The current map observation exposes all cells. Add fog-of-war filtering if hidden information is part of the game.
5. This first ruleset is deliberately small. Balance and scoring need playtesting.
6. The round coordinator uses a bounded outbound queue per connected client. A client that stops consuming events is disconnected; it can reconnect and receive the current observation.

The WebSocket coordination layer is now centralized: handlers no longer poll the engine or independently send observations. The engine signals round transitions, and the manager broadcasts `TURN_RESOLVED` plus one next-turn observation to each connected client.
