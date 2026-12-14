#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

for cmd in docker go; do
  if ! command -v "$cmd" >/dev/null 2>&1; then
    echo "FAIL: $cmd is required for test-payment-faults" >&2
    exit 1
  fi
done

REDIS_IMAGE="redis:7.4.2-alpine@sha256:02419de7eddf55aa5bcf49efb74e88fa8d931b4d77c07eff8a6b2144472b6952"
REDIS_PORT="${TEST_REDIS_PORT:-16392}"
REDIS_NAME="cordova-redis-pay-faults-$$"

cleanup() {
  local rc=$?
  docker rm -f "$REDIS_NAME" >/dev/null 2>&1 || true
  exit "$rc"
}
trap cleanup EXIT

echo "==> Starting ephemeral Redis ($REDIS_IMAGE) with AOF enabled on 127.0.0.1:$REDIS_PORT"
docker run -d --name "$REDIS_NAME" \
  -p "127.0.0.1:${REDIS_PORT}:6379" \
  "$REDIS_IMAGE" redis-server --appendonly yes --appendfsync everysec >/dev/null

for _ in $(seq 1 30); do
  if docker exec "$REDIS_NAME" redis-cli ping 2>/dev/null | grep -q PONG; then
    break
  fi
  sleep 0.2
done

echo "==> Running M4B wallet Digest + flock + reorg + split crash + 1-piconero reconciliation race tests"
cd "$ROOT/server"
REDIS_ADDR="127.0.0.1:${REDIS_PORT}" \
  go test -count=1 -race -v ./internal/wallet/... ./internal/worker/...

echo "==> test-payment-faults PASSED"
