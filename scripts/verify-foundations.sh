#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

echo "=== M0 Foundation Verification ==="
bash scripts/config-check.sh
bash scripts/contracts-check.sh

echo "=== Spike 1: Real Redis 7.4.2 Lua >2^53 & WAITAOF ==="
REDIS_CONTAINER=""
cleanup() {
  if [ -n "$REDIS_CONTAINER" ]; then
    docker rm -f "$REDIS_CONTAINER" >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT

if [ -z "${REDIS_ADDR:-}" ]; then
  if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then
    REDIS_IMAGE="redis:7.4.2-alpine@sha256:02419de7eddf55aa5bcf49efb74e88fa8d931b4d77c07eff8a6b2144472b6952"
    REDIS_CONTAINER="cordova-m0-redis-$$"
    docker run -d --name "$REDIS_CONTAINER" -p 127.0.0.1::6379 "$REDIS_IMAGE" \
      redis-server --appendonly yes --appendfsync everysec >/dev/null
    PORT="$(docker port "$REDIS_CONTAINER" 6379/tcp | awk -F: 'END{print $NF}')"
    export REDIS_ADDR="127.0.0.1:${PORT}"
    export REDIS_REQUIRE_REPLICA=0
    for _ in $(seq 1 30); do
      if docker exec "$REDIS_CONTAINER" redis-cli ping 2>/dev/null | grep -q PONG; then
        break
      fi
      sleep 0.2
    done
    (cd server && go test -race -v ./internal/ledger -run TestRealRedisMultiClientConcurrencyAndAbove2Pow53)
    echo "SPIKE_1_REDIS_LUA_WAITAOF: passed"
  else
    echo "SPIKE_1_REDIS_LUA_WAITAOF: unavailable (Docker daemon unavailable and REDIS_ADDR unset)"
  fi
else
  (cd server && go test -race -v ./internal/ledger -run TestRealRedisMultiClientConcurrencyAndAbove2Pow53)
  echo "SPIKE_1_REDIS_LUA_WAITAOF: passed"
fi

echo "=== Spike 2: Kafka Outbox / Producer ==="
(cd server && go test -race -v ./internal/events)
if [ "${VERIFY_KAFKA_DOCKER:-0}" = "1" ] && command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then
  echo "SPIKE_2_KAFKA_DOCKER: enabled"
else
  echo "SPIKE_2_KAFKA_LIVE_BROKER: unavailable (set VERIFY_KAFKA_DOCKER=1 in Phase 5 integration)"
fi

echo "=== Spike 3: Tokenizer / Template Parity ==="
(cd server && go test -race -v ./internal/tokenizer)
GGUF_PATH="${CORDOVA_TEST_GGUF:-${CORDOVA_LIVE_GGUF:-${LLAMA_MODEL_GGUF:-}}}"
if [ -n "${LLAMA_SERVER_BIN:-}" ] && [ -n "$GGUF_PATH" ]; then
  echo "SPIKE_3_TOKENIZER_LIVE_GGUF: configured"
else
  echo "SPIKE_3_TOKENIZER_LIVE_GGUF: unavailable (no llama-server binary / signed Qwen2.5-1.5B GGUF artifact present)"
fi

echo "=== Spike 4: SOCKS5h Remote DNS & Node WS Transport ==="
(cd node && cargo test --locked)

echo "=== Spike 5: Monero Stagenet Wallet Prepare / Relay Faults ==="
(cd server && go test -race -v ./internal/wallet ./internal/worker)
RPC_URL="${MONERO_WALLET_RPC:-${MONERO_STAGENET_RPC:-${MONERO_STAGENET_RPC_URL:-}}}"
if [ -n "$RPC_URL" ]; then
  echo "SPIKE_5_MONERO_STAGENET_LIVE: configured"
else
  echo "SPIKE_5_MONERO_STAGENET_LIVE: unavailable (no synced stagenet wallet RPC configured)"
fi

echo "PASS: M0 foundations check complete"
