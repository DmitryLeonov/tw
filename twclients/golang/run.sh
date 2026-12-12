#!/usr/bin/env bash
set -e
cd "$(dirname "$0")"
echo "=== Starting Territory Wars Go client ==="
./bin/twclient --name GoClient --config config.json
