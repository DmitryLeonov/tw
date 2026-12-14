#!/usr/bin/env bash
# Usage: ./run.sh [--name NAME] [--config PATH] [--strategy STRATEGY]
#
# Launches the published C# client (build it first with ./build.sh).
# The option set is deliberately the same as run.cmd: the two launchers
# must accept the same flags (twclients/AGENTS §17.1). The
# client itself accepts more flags — run them directly, see README.
set -e
cd "$(dirname "$0")"
echo "=== Starting Territory Wars C# client ==="
NAME=CSharpClient
CONFIG=config.json
STRATEGY=simple

while [ $# -gt 0 ]; do
    case "$1" in
        # An option needs its value: a bare "shift 2" under set -e dies with
        # bash's "shift count out of range" and never reaches the Usage
        # branch, so "./run.sh --name" gave a raw shell error instead of the
        # advertised message (audit #308). An empty value is refused too —
        # run.cmd already does, the launchers must answer alike (#328).
        --name)
            if [ $# -lt 2 ] || [ -z "$2" ]; then
                echo "Option --name requires a value" >&2
                echo "Usage: ./run.sh [--name NAME] [--config PATH] [--strategy STRATEGY]" >&2
                exit 1
            fi
            NAME="$2"; shift 2 ;;
        --config)
            if [ $# -lt 2 ] || [ -z "$2" ]; then
                echo "Option --config requires a value" >&2
                echo "Usage: ./run.sh [--name NAME] [--config PATH] [--strategy STRATEGY]" >&2
                exit 1
            fi
            CONFIG="$2"; shift 2 ;;
        --strategy)
            if [ $# -lt 2 ] || [ -z "$2" ]; then
                echo "Option --strategy requires a value" >&2
                echo "Usage: ./run.sh [--name NAME] [--config PATH] [--strategy STRATEGY]" >&2
                exit 1
            fi
            STRATEGY="$2"; shift 2 ;;
        *)
            echo "Unknown option: $1" >&2
            echo "Usage: ./run.sh [--name NAME] [--config PATH] [--strategy STRATEGY]" >&2
            exit 1
            ;;
    esac
done

dotnet exec bin/Release/net10.0/publish/TerritoryWars.Client.dll --name "$NAME" --config "$CONFIG" --strategy "$STRATEGY"
