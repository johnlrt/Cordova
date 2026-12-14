#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

REDIS_IMAGE="redis:7.4.2-alpine@sha256:02419de7eddf55aa5bcf49efb74e88fa8d931b4d77c07eff8a6b2144472b6952"
CNAME="cordova-test-routing-redis-$$"

cleanup() {
  docker rm -f "$CNAME" >/dev/null 2>&1 || true
}
trap cleanup EXIT

docker run -d --rm --name "$CNAME" -p 127.0.0.1:0:6379 "$REDIS_IMAGE" redis-server --appendonly yes >/dev/null
HOST_PORT="$(docker port "$CNAME" 6379/tcp | head -n1 | awk -F: '{print $NF}')"
if [[ -z "$HOST_PORT" ]]; then
  echo "ERROR: failed to determine ephemeral Redis port" >&2
  exit 1
fi

for _ in $(seq 1 30); do
  if docker exec "$CNAME" redis-cli ping 2>/dev/null | grep -q PONG; then
    break
  fi
  sleep 0.2
done

echo "=== Running router + Redis Lua lease tests against redis:7.4.2-alpine on 127.0.0.1:${HOST_PORT} ==="
(cd server && REDIS_ADDR="127.0.0.1:${HOST_PORT}" go test -v -race ./internal/router/... ./internal/storage/redis/lua/...)
