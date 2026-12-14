#!/usr/bin/env bash
# Usage: ./run.sh [--name NAME] [--config PATH] [--log-level LEVEL]
#
# Runs the Python client through uv (no build step).
# The option set is deliberately the same as run.cmd: the two launchers
# must accept the same flags (twclients/AGENTS §17.1). The
# client itself accepts more flags — run them directly, see README.
set -e
cd "$(dirname "$0")"
echo "=== Starting Territory Wars Python client ==="
NAME=PythonClient
CONFIG=config.json
# Empty by design: the launcher appends --log-level only when the operator
# passed it. A seeded default was a CLI flag the operator never asked for,
# and CLI beats config.json (§11.4) — log_level in the file was silently
# overridden, unlike the root run.sh which passes only --name/--config.
LOGLEVEL=

while [ $# -gt 0 ]; do
    case "$1" in
        # An option needs its value: a bare "shift 2" under set -e dies with
        # bash's "shift count out of range" and never reaches the Usage
        # branch, so "./run.sh --name" gave a raw shell error instead of the
        # advertised message. An empty value is refused too —
        # run.cmd already does, the launchers must answer alike.
        --name)
            if [ $# -lt 2 ] || [ -z "$2" ]; then
                echo "Option --name requires a value" >&2
                echo "Usage: ./run.sh [--name NAME] [--config PATH] [--log-level LEVEL]" >&2
                exit 1
            fi
            NAME="$2"; shift 2 ;;
        --config)
            if [ $# -lt 2 ] || [ -z "$2" ]; then
                echo "Option --config requires a value" >&2
                echo "Usage: ./run.sh [--name NAME] [--config PATH] [--log-level LEVEL]" >&2
                exit 1
            fi
            CONFIG="$2"; shift 2 ;;
        --log-level)
            if [ $# -lt 2 ] || [ -z "$2" ]; then
                echo "Option --log-level requires a value" >&2
                echo "Usage: ./run.sh [--name NAME] [--config PATH] [--log-level LEVEL]" >&2
                exit 1
            fi
            LOGLEVEL="$2"; shift 2 ;;
        *)
            echo "Unknown option: $1" >&2
            echo "Usage: ./run.sh [--name NAME] [--config PATH] [--log-level LEVEL]" >&2
            exit 1
            ;;
    esac
done

ARGS=(--name "$NAME" --config "$CONFIG")
if [ -n "$LOGLEVEL" ]; then
    ARGS+=(--log-level "$LOGLEVEL")
fi
uv run python main.py "${ARGS[@]}"
