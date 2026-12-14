#!/usr/bin/env bash
# Launch server + 5 Go + 5 Python + 5 C# clients. The server fills the
# remaining player slots with built-in bots (max_players - registered clients).
#
# Usage:
#   ./run.sh              # server + all 15 clients (+ bots fill the rest)
#   ./run.sh --no-go      # skip Go clients
#   ./run.sh --no-python  # skip Python clients
#   ./run.sh --no-csharp  # skip C# clients
#   ./run.sh --no-bots    # server without bots (clients play)
#   ./run.sh --force-start # start the game after clients register
#   ./run.sh --no-browser # do not open the viewer in the default browser

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
SERVER_DIR="$SCRIPT_DIR/twserver"
SERVER_BIN="$SERVER_DIR/bin/twserver"
CLIENTS_DIR="$SCRIPT_DIR/twclients"

NUM_GO=5
NUM_PYTHON=5
NUM_CSHARP=5

# Find dotnet executable (Linux / macOS compatible)
DOTNET_BIN=""
if command -v dotnet > /dev/null 2>&1; then
  DOTNET_BIN="$(command -v dotnet)"
elif [ -f /opt/dotnet/dotnet ]; then
  DOTNET_BIN="/opt/dotnet/dotnet"
elif [ -f /usr/local/share/dotnet/dotnet ]; then
  DOTNET_BIN="/usr/local/share/dotnet/dotnet"
elif [ -f "$HOME/.dotnet/dotnet" ]; then
  DOTNET_BIN="$HOME/.dotnet/dotnet"
fi
if [ -n "$DOTNET_BIN" ]; then
  export PATH="$(dirname "$DOTNET_BIN"):$PATH"
fi

# Add uv to PATH if installed
UV_BIN=""
if command -v uv > /dev/null 2>&1; then
  UV_BIN="uv"
elif [ -d "$HOME/.local/bin" ] && command -v "$HOME/.local/bin/uv" > /dev/null 2>&1; then
  export PATH="$HOME/.local/bin:$PATH"
  UV_BIN="uv"
fi

# Defaults
RUN_BOTS=true
RUN_GO=true
RUN_PYTHON=true
RUN_CSHARP=true
RUN_FORCE_START=false
RUN_BROWSER=true

# Arrays for PIDs
declare -a SERVER_PIDS=()
declare -a GO_PIDS=()
declare -a PYTHON_PIDS=()
declare -a CSHARP_PIDS=()
SERVER_IDX=0
GO_IDX=0
PYTHON_IDX=0
CSHARP_IDX=0

# Parse flags
for arg in "$@"; do
  case "$arg" in
    --no-go)       RUN_GO=false ;;
    --no-python)   RUN_PYTHON=false ;;
    --no-csharp)   RUN_CSHARP=false ;;
    --no-bots)     RUN_BOTS=false ;;
    --force-start) RUN_FORCE_START=true ;;
    --no-browser)  RUN_BROWSER=false ;;
    *)             echo "Unknown: $arg"
                   echo "Usage: ./run.sh [--no-go] [--no-python] [--no-csharp] [--no-bots] [--force-start] [--no-browser]"
                   exit 1 ;;
  esac
done

# Refuse to run if a server from a previous session is still listening:
# a second instance would silently fail to bind while run.sh drives the old
# one. A server started here is headless (nohup takes stdin from an
# unreadable file), so SIGINT/SIGTERM run its graceful quit sequence —
# a plain kill stops it. Only a server with an interactive console ignores
# those signals (twserver/AGENTS §5.5).
if curl -s -m 2 http://localhost:8080/health > /dev/null 2>&1; then
  echo "ERROR: a server is already listening on :8080 (likely from a previous run)."
  echo "Stop it first:   kill \$(pgrep -f 'twserver/bin/twserver')"
  exit 1
fi

# Build Go binaries so we never launch a stale server/client.
if ! command -v go > /dev/null 2>&1; then
  echo "ERROR: 'go' not found in PATH."
  exit 1
fi
echo "=== Building server ==="
cd "$SERVER_DIR" && go build -o bin/twserver ./cmd/server || { echo "ERROR: server build failed"; exit 1; }
if [ "$RUN_GO" = true ]; then
  echo "=== Building Go client ==="
  cd "$CLIENTS_DIR/golang" && go build -o bin/twclient ./cmd/client || { echo "ERROR: Go client build failed"; exit 1; }
fi

# Build the C# client if dotnet is available (run.sh launches the published DLL).
# Output must NOT be suppressed: a failed build used to be indistinguishable
# from success, and the launch below would then run a STALE DLL (publish
# keeps old artifacts). On failure, skip C# clients entirely.
if [ "$RUN_CSHARP" = true ] && [ -n "$DOTNET_BIN" ]; then
  echo "=== Building C# client ==="
  cd "$CLIENTS_DIR/csharp"
  if ! "$DOTNET_BIN" publish -c Release; then
    echo "ERROR: C# build failed — C# clients will be skipped (stale DLL is NOT launched)." >&2
    RUN_CSHARP=false
  fi
elif [ "$RUN_CSHARP" = true ]; then
  echo "=== Skipping C# clients (dotnet not found) ==="
  RUN_CSHARP=false
fi

# Start server
echo "=== Starting server ==="
cd "$SERVER_DIR"
if [ "$RUN_BOTS" = true ]; then
  nohup "$SERVER_BIN" -config config.json >/dev/null 2>&1 &
  SERVER_PIDS[$SERVER_IDX]=$!
  disown $!
  echo "Server PID: ${SERVER_PIDS[$SERVER_IDX]} (bots enabled)"
  SERVER_IDX=$((SERVER_IDX + 1))
else
  # No bots: start server without bots so external clients can join first.
  # The generated config lives next to the server's own config.json: relative
  # paths inside it (results_dir, default "results"; logs_dir) resolve against
  # the config file's directory, so match records land in twserver/results for
  # both launcher paths instead of the temp directory. logs_dir is required:
  # without it the server logs only to stdout, which nohup sends to /dev/null,
  # and the startup-fail hint below would point at a log that never exists.
  cat > "$SERVER_DIR/server_nobots.json" <<EOF
{
  "port": 8080,
  "max_players": 30,
  "max_turns": 200,
  "width": 40,
  "height": 40,
  "turn_delay": "1s",
  "logs_dir": "logs",
  "bots_enabled": false
}
EOF
  nohup "$SERVER_BIN" -config "$SERVER_DIR/server_nobots.json" >/dev/null 2>&1 &
  SERVER_PIDS[$SERVER_IDX]=$!
  disown $!
  echo "Server PID: ${SERVER_PIDS[$SERVER_IDX]} (no bots — clients play)"
  SERVER_IDX=$((SERVER_IDX + 1))
fi

# The nohup'd processes are fully redirected: every one of them writes its own
# log file (twserver/logs/server.log, twclients/*/logs/<name>.log), and without
# an explicit redirect nohup prints "ignoring input and appending output to
# 'nohup.out'" — asynchronously, so those notices landed in the console AFTER
# the menu. The redirect hides an immediate startup failure too,
# so verify the server is actually alive before going on.
sleep 1
for pid in "${SERVER_PIDS[@]}"; do
  if ! kill -0 "$pid" 2>/dev/null; then
    echo "ERROR: server (PID $pid) exited immediately — see twserver/logs/server.log" >&2
    exit 1
  fi
done

# Wait for server to be ready
echo "Waiting for server to be ready..."
READY=false
for i in $(seq 1 20); do
  if curl -s -m 2 http://localhost:8080/health > /dev/null 2>&1; then
    echo "Server is ready"
    READY=true
    break
  fi
  sleep 0.5
done
if [ "$READY" != true ]; then
  echo "WARNING: server did not answer /health within 10s — it may have failed to start or bind the port."
fi

# Open the viewer in the default browser (best effort, once the server answers).
if [ "$RUN_BROWSER" = true ] && [ "$READY" = true ]; then
  if command -v xdg-open > /dev/null 2>&1; then
    xdg-open http://localhost:8080 > /dev/null 2>&1 &
  elif command -v open > /dev/null 2>&1; then
    open http://localhost:8080
  else
    echo "NOTE: no xdg-open/open found — open http://localhost:8080 in a browser manually."
  fi
fi

# Start external clients
if [ "$RUN_GO" = true ]; then
  echo "=== Starting $NUM_GO Go clients ==="
  cd "$CLIENTS_DIR/golang"
  for i in $(seq 1 $NUM_GO); do
    nohup ./bin/twclient --name "GoClient$i" --config config.json >/dev/null 2>&1 &
    GO_PIDS[$GO_IDX]=$!
    disown $!
    echo "  GoClient$i PID: ${GO_PIDS[$GO_IDX]}"
    GO_IDX=$((GO_IDX + 1))
  done
fi

# Start Python clients (5 copies)
if [ "$RUN_PYTHON" = true ]; then
  echo "=== Starting $NUM_PYTHON Python clients ==="
  cd "$CLIENTS_DIR/python"
  if [ -n "$UV_BIN" ]; then
    for i in $(seq 1 $NUM_PYTHON); do
      PATH="$HOME/.local/bin:$PATH" nohup "$UV_BIN" run python main.py --name "PythonClient$i" --config config.json >/dev/null 2>&1 &
      PYTHON_PIDS[$PYTHON_IDX]=$!
      disown $!
      echo "  PythonClient$i PID: ${PYTHON_PIDS[$PYTHON_IDX]}"
      PYTHON_IDX=$((PYTHON_IDX + 1))
    done
  else
    echo "=== Skipping Python clients (uv not found) ==="
  fi
fi

# Start C# clients (5 copies) — delayed because dotnet takes time to load
if [ "$RUN_CSHARP" = true ]; then
  if [ -f "$CLIENTS_DIR/csharp/bin/Release/net10.0/publish/TerritoryWars.Client.dll" ]; then
    echo "=== Starting $NUM_CSHARP C# clients (delayed 15s for dotnet startup) ==="
    sleep 15
    cd "$CLIENTS_DIR/csharp"
    for i in $(seq 1 $NUM_CSHARP); do
      nohup "$DOTNET_BIN" exec bin/Release/net10.0/publish/TerritoryWars.Client.dll \
        --config config.json \
        --name "CSharpClient$i" \
        --strategy simple \
        >/dev/null 2>&1 &
      CSHARP_PIDS[$CSHARP_IDX]=$!
      disown $!
      echo "  CSharpClient$i PID: ${CSHARP_PIDS[$CSHARP_IDX]}"
      CSHARP_IDX=$((CSHARP_IDX + 1))
    done
  else
    echo "=== Skipping C# clients (binary not found) ==="
  fi
fi

# If --force-start, wait for clients to register then start the game
if [ "$RUN_FORCE_START" = true ]; then
  echo "=== Waiting for clients to register (15s) ==="
  sleep 15
  echo "=== Starting game manually ==="
  curl -s -m 5 -X POST http://localhost:8080/api/v1/start && echo "" || true
fi

echo ""
echo "=== All processes started ==="
echo "Server:        PID ${SERVER_PIDS[0]}"
[ ${#GO_PIDS[@]} -gt 0 ]      && echo "Go clients:    ${#GO_PIDS[@]} instances (PIDs: ${GO_PIDS[*]})"
[ ${#PYTHON_PIDS[@]} -gt 0 ]  && echo "Python clients: ${#PYTHON_PIDS[@]} instances (PIDs: ${PYTHON_PIDS[*]})"
[ ${#CSHARP_PIDS[@]} -gt 0 ]  && echo "C# clients:    ${#CSHARP_PIDS[@]} instances (PIDs: ${CSHARP_PIDS[*]})"
if [ "$RUN_BOTS" = true ]; then
  echo "Bots:          server fills the remaining slots (max_players - registered clients)"
else
  echo "Bots:          disabled (--no-bots)"
fi
echo ""
echo "Viewer: http://localhost:8080/viewer"
echo "Logs:   twserver/logs/server.log, twclients/{golang,python,csharp}/logs/<client_name>.log"

# Interactive console — sends commands to the server via REST API.
# Mirrors the built-in console commands: start, stop, pause, resume.
SERVER_URL="http://localhost:8080"

# Menu POST helper: report by HTTP status, not by curl's exit code — curl
# exits 0 on 4xx/5xx as well, so `curl ... && echo " OK"` printed "OK"
# right after the error body: a 409 "game already started" looked like
# success. The body stays visible, it carries the server's reason.
api_post() {
  local resp code body
  resp=$(curl -s -m 10 -X POST -w $'\n%{http_code}' "$1" 2>/dev/null)
  code=${resp##*$'\n'}
  body=${resp%$'\n'*}
  [ -n "$body" ] && printf '%s\n' "$body"
  if [ -z "$code" ]; then
    echo " FAIL - server did not answer"
  elif [ "${code:0:1}" = "2" ]; then
    echo " OK"
  else
    echo " FAIL - HTTP $code"
  fi
}

while true; do
  echo ""
  echo "=== Server Console ==="
  echo "  1) start  — start the game"
  echo "  2) stop   — stop the game"
  echo "  3) pause  — pause the game"
  echo "  4) resume — resume the game"
  echo "  5) state  — show game state (viewer snapshot)"
  echo "  6) leaderboard — show leaderboard"
  echo "  q) quit   — stop all processes"
  echo ""
  # The guard is not cosmetic: on EOF (redirected stdin, CI, background
  # run) read returns non-zero and leaves cmd empty, so the case below
  # falls to "Unknown command" and the loop spins at full CPU forever.
  # Exiting the console leaves the already-started
  # processes running — they were started with nohup+disown, and only
  # "q" stops them on purpose.
  read -r -p "Command [1-6/q]: " cmd || {
    echo
    echo "stdin closed — console exiting; server and clients keep running."
    echo "Use 'q' interactively, or POST /api/v1/stop, to stop them."
    break
  }

  case "$cmd" in
    1)
      echo -n "Starting game... "
      api_post "$SERVER_URL/api/v1/start"
      ;;
    2)
      echo -n "Stopping game... "
      api_post "$SERVER_URL/api/v1/stop"
      ;;
    3)
      echo -n "Pausing game... "
      api_post "$SERVER_URL/api/v1/pause"
      ;;
    4)
      echo -n "Resuming game... "
      api_post "$SERVER_URL/api/v1/resume"
      ;;
    5)
      # /api/v1/state needs a player Bearer token; the viewer snapshot is
      # the auth-free read-only view of the same board.
      curl -s -m 10 "$SERVER_URL/api/v1/viewer/state" 2>/dev/null | python3 -m json.tool 2>/dev/null || curl -s -m 10 "$SERVER_URL/api/v1/viewer/state"
      ;;
    6)
      curl -s -m 10 "$SERVER_URL/api/v1/leaderboard" 2>/dev/null | python3 -m json.tool 2>/dev/null || curl -s -m 10 "$SERVER_URL/api/v1/leaderboard"
      ;;
    q|quit|Q|QUIT)
      echo "Stopping all processes..."
      # Stop server
      curl -s -m 5 -X POST "$SERVER_URL/api/v1/stop" > /dev/null 2>&1
      # Kill all client PIDs
      for pid in "${GO_PIDS[@]}" "${PYTHON_PIDS[@]}" "${CSHARP_PIDS[@]}"; do
        kill "$pid" 2>/dev/null
      done
      for pid in "${SERVER_PIDS[@]}"; do
        kill "$pid" 2>/dev/null
      done
      # A headless server stops on SIGTERM (the quit sequence); the -9 pass
      # is only a backstop for a wedged process or one with an interactive
      # console, where signals are ignored by design.
      sleep 1
      for pid in "${SERVER_PIDS[@]}"; do
        kill -0 "$pid" 2>/dev/null && kill -9 "$pid" 2>/dev/null
      done
      echo "All processes stopped."
      exit 0
      ;;
    *)
      echo "Unknown command: $cmd"
      ;;
  esac
done
