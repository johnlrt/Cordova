#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

for cmd in docker go openssl; do
  if ! command -v "$cmd" >/dev/null 2>&1; then
    echo "FAIL: $cmd is required for test-privacy" >&2
    exit 1
  fi
done

REDIS_IMAGE="redis:7.4.2-alpine@sha256:02419de7eddf55aa5bcf49efb74e88fa8d931b4d77c07eff8a6b2144472b6952"
KAFKA_IMAGE="apache/kafka:4.0.0@sha256:3f7b939115cd4872e9cee9369d80bd69712fde55f9902f46d793f64848dedc75"
REDIS_PORT="${PRIV_REDIS_PORT:-16397}"
KAFKA_PORT="${PRIV_KAFKA_PORT:-19097}"
REDIS_NAME="cordova-priv-redis-$$"
KAFKA_NAME="cordova-priv-kafka-$$"

cleanup() {
  local rc=$?
  docker rm -f "$REDIS_NAME" "$KAFKA_NAME" >/dev/null 2>&1 || true
  exit "$rc"
}
trap cleanup EXIT

(cd "$ROOT/server" && make build >/dev/null)

echo "==> Starting ephemeral Redis ($REDIS_IMAGE) & Kafka ($KAFKA_IMAGE) for privacy sentinel audit"
docker run -d --name "$REDIS_NAME" \
  -p "127.0.0.1:${REDIS_PORT}:6379" \
  "$REDIS_IMAGE" redis-server --appendonly yes --appendfsync everysec >/dev/null

docker run -d --name "$KAFKA_NAME" \
  -p "127.0.0.1:${KAFKA_PORT}:${KAFKA_PORT}" \
  -e KAFKA_NODE_ID=1 \
  -e KAFKA_PROCESS_ROLES=broker,controller \
  -e "KAFKA_LISTENERS=PLAINTEXT://:${KAFKA_PORT},CONTROLLER://:9093" \
  -e "KAFKA_ADVERTISED_LISTENERS=PLAINTEXT://127.0.0.1:${KAFKA_PORT}" \
  -e KAFKA_CONTROLLER_LISTENER_NAMES=CONTROLLER \
  -e KAFKA_CONTROLLER_QUORUM_VOTERS=1@localhost:9093 \
  -e KAFKA_OFFSETS_TOPIC_REPLICATION_FACTOR=1 \
  -e KAFKA_TRANSACTION_STATE_LOG_REPLICATION_FACTOR=1 \
  -e KAFKA_TRANSACTION_STATE_LOG_MIN_ISR=1 \
  -e KAFKA_AUTO_CREATE_TOPICS_ENABLE=false \
  "$KAFKA_IMAGE" >/dev/null

for _ in $(seq 1 30); do
  if docker exec "$REDIS_NAME" redis-cli ping 2>/dev/null | grep -q PONG; then break; fi
  sleep 0.2
done

for _ in $(seq 1 60); do
  if docker exec "$KAFKA_NAME" /opt/kafka/bin/kafka-topics.sh --bootstrap-server "127.0.0.1:${KAFKA_PORT}" --list >/dev/null 2>&1; then break; fi
  sleep 0.5
done

for tp in cordova.node.events.v1 cordova.node.rank.v1 cordova.account.usage.v1 cordova.events.dlq.v1; do
  docker exec "$KAFKA_NAME" /opt/kafka/bin/kafka-topics.sh \
    --bootstrap-server "127.0.0.1:${KAFKA_PORT}" --create --if-not-exists --topic "$tp" \
    --partitions 3 --replication-factor 1 >/dev/null 2>&1 || true
done

echo "==> Running end-to-end UTF-8 privacy sentinel test across gateway, Redis, Kafka, metrics, disk, and encrypted backups"
(cd "$ROOT/tests/system" && go mod tidy && REDIS_CONTAINER="$REDIS_NAME" REDIS_ADDR="127.0.0.1:${REDIS_PORT}" KAFKA_BROKERS="127.0.0.1:${KAFKA_PORT}" \
  go test -count=1 -v -run TestEndToEndPrivacySentinel ./...)

echo "==> test-privacy PASSED"
