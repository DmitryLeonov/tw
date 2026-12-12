#!/usr/bin/env bash
# Usage: ./run.sh [--name NAME] [--config PATH] [--strategy STRATEGY]
#
# Launches the published C# client (build it first with ./build.sh).
# The option set is deliberately the same as run.cmd: the two launchers
# must accept the same flags (twclients/AGENTS §17.1, audit #193). The
# client itself accepts more flags — run them directly, see README.
set -e
cd "$(dirname "$0")"
echo "=== Starting Territory Wars C# client ==="
NAME=CSharpClient
CONFIG=config.json
STRATEGY=simple

while [ $# -gt 0 ]; do
    case "$1" in
        --name) NAME="$2"; shift 2 ;;
        --config) CONFIG="$2"; shift 2 ;;
        --strategy) STRATEGY="$2"; shift 2 ;;
        *)
            echo "Unknown option: $1" >&2
            echo "Usage: ./run.sh [--name NAME] [--config PATH] [--strategy STRATEGY]" >&2
            exit 1
            ;;
    esac
done

dotnet exec bin/Release/net10.0/publish/TerritoryWars.Client.dll --name "$NAME" --config "$CONFIG" --strategy "$STRATEGY"
