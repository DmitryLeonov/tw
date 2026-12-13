#!/usr/bin/env bash
# Usage: ./run.sh [--name NAME] [--config PATH] [--log-level LEVEL]
#
# Runs the Python client through uv (no build step).
# The option set is deliberately the same as run.cmd: the two launchers
# must accept the same flags (twclients/AGENTS §17.1, audit #193). The
# client itself accepts more flags — run them directly, see README.
set -e
cd "$(dirname "$0")"
echo "=== Starting Territory Wars Python client ==="
NAME=PythonClient
CONFIG=config.json
LOGLEVEL=INFO

while [ $# -gt 0 ]; do
    case "$1" in
        --name) NAME="$2"; shift 2 ;;
        --config) CONFIG="$2"; shift 2 ;;
        --log-level) LOGLEVEL="$2"; shift 2 ;;
        *)
            echo "Unknown option: $1" >&2
            echo "Usage: ./run.sh [--name NAME] [--config PATH] [--log-level LEVEL]" >&2
            exit 1
            ;;
    esac
done

uv run python main.py --name "$NAME" --config "$CONFIG" --log-level "$LOGLEVEL"
