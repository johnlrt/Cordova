#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

(cd "$ROOT/server" && make build >/dev/null)
echo "==> Running 100-socket / 20-stream pilot load & churn harness (LOAD_DURATION=${LOAD_DURATION:-15s})"
(cd "$ROOT/tests/system" && go mod tidy && RUN_LOAD_PILOT=1 LOAD_DURATION="${LOAD_DURATION:-15s}" \
  go test -count=1 -v -timeout 70m -run TestLoadPilot100SocketsAnd20Streams ./...)
echo "==> load-pilot PASSED"
