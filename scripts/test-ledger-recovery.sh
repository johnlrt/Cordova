#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

REDIS_IMAGE="${REDIS_IMAGE:-redis:7.4.2-alpine@sha256:02419de7eddf55aa5bcf49efb74e88fa8d931b4d77c07eff8a6b2144472b6952}"
CONTAINER_NAME="cordova-m3-redis-$$"
PORT="${REDIS_TEST_PORT:-16389}"

cleanup() {
  docker rm -f "$CONTAINER_NAME" >/dev/null 2>&1 || true
}
trap cleanup EXIT

echo "==> Starting ephemeral Redis ($REDIS_IMAGE) on 127.0.0.1:$PORT with AOF enabled"
docker run -d --rm \
  --name "$CONTAINER_NAME" \
  -p "127.0.0.1:${PORT}:6379" \
  "$REDIS_IMAGE" \
  redis-server --appendonly yes --appendfsync everysec >/dev/null

for _ in $(seq 1 40); do
  if docker exec "$CONTAINER_NAME" redis-cli ping 2>/dev/null | grep -q PONG; then
    break
  fi
  sleep 0.25
done
docker exec "$CONTAINER_NAME" redis-cli ping | grep -q PONG

echo "==> Running M3 store, ledger, limits, and startup recovery race tests against real Redis"
REDIS_ADDR="127.0.0.1:${PORT}" go test -C server -count=1 -race -v \
  ./internal/store/... \
  ./internal/ledger/... \
  ./internal/limits/... \
  ./internal/recovery/...

echo "==> Running M3 full-server race tests"
go test -C server -count=1 -race ./...

echo "==> test-ledger-recovery PASSED"
