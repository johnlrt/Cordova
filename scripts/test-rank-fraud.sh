#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

REDIS_IMAGE="${REDIS_IMAGE:-redis:7.4.2-alpine@sha256:02419de7eddf55aa5bcf49efb74e88fa8d931b4d77c07eff8a6b2144472b6952}"
KAFKA_IMAGE="${KAFKA_IMAGE:-apache/kafka:4.0.0@sha256:3f7b939115cd4872e9cee9369d80bd69712fde55f9902f46d793f64848dedc75}"

REDIS_NAME="cordova-m4a-redis-$$"
KAFKA_NAME="cordova-m4a-kafka-$$"
REDIS_PORT="${REDIS_M4_PORT:-16391}"
KAFKA_PORT="${KAFKA_M4_PORT:-19092}"

cleanup() {
  docker rm -f "$REDIS_NAME" "$KAFKA_NAME" >/dev/null 2>&1 || true
}
trap cleanup EXIT

echo "==> Starting ephemeral Redis ($REDIS_IMAGE) on 127.0.0.1:$REDIS_PORT"
docker run -d --rm \
  --name "$REDIS_NAME" \
  -p "127.0.0.1:${REDIS_PORT}:6379" \
  "$REDIS_IMAGE" \
  redis-server --appendonly yes --appendfsync everysec >/dev/null

echo "==> Starting ephemeral Apache Kafka 4.0.0 KRaft ($KAFKA_IMAGE) on 127.0.0.1:$KAFKA_PORT"
docker run -d --rm \
  --name "$KAFKA_NAME" \
  -p "127.0.0.1:${KAFKA_PORT}:${KAFKA_PORT}" \
  -e KAFKA_NODE_ID=1 \
  -e KAFKA_PROCESS_ROLES=broker,controller \
  -e "KAFKA_LISTENERS=PLAINTEXT://:${KAFKA_PORT},CONTROLLER://:9093" \
  -e "KAFKA_ADVERTISED_LISTENERS=PLAINTEXT://127.0.0.1:${KAFKA_PORT}" \
  -e KAFKA_CONTROLLER_LISTENER_NAMES=CONTROLLER \
  -e KAFKA_LISTENER_SECURITY_PROTOCOL_MAP=CONTROLLER:PLAINTEXT,PLAINTEXT:PLAINTEXT \
  -e KAFKA_CONTROLLER_QUORUM_VOTERS=1@localhost:9093 \
  -e KAFKA_OFFSETS_TOPIC_REPLICATION_FACTOR=1 \
  -e KAFKA_TRANSACTION_STATE_LOG_REPLICATION_FACTOR=1 \
  -e KAFKA_TRANSACTION_STATE_LOG_MIN_ISR=1 \
  -e KAFKA_GROUP_INITIAL_REBALANCE_DELAY_MS=0 \
  -e KAFKA_AUTO_CREATE_TOPICS_ENABLE=false \
  "$KAFKA_IMAGE" >/dev/null

for _ in $(seq 1 40); do
  if docker exec "$REDIS_NAME" redis-cli ping 2>/dev/null | grep -q PONG; then
    break
  fi
  sleep 0.25
done
docker exec "$REDIS_NAME" redis-cli ping | grep -q PONG

echo "==> Waiting for Kafka 4.0.0 broker metadata readiness"
kafka_ready=0
for _ in $(seq 1 60); do
  if docker exec "$KAFKA_NAME" /opt/kafka/bin/kafka-topics.sh --bootstrap-server "127.0.0.1:${KAFKA_PORT}" --list >/dev/null 2>&1; then
    kafka_ready=1
    break
  fi
  sleep 0.5
done
if [ "$kafka_ready" -ne 1 ]; then
  echo "FAIL: Kafka 4.0.0 broker did not become ready in time" >&2
  docker logs "$KAFKA_NAME" >&2 || true
  exit 1
fi

echo "==> Running M4A events, ranking, projections, and antifraud race tests against live Redis 7.4.2 + Kafka 4.0.0"
REDIS_ADDR="127.0.0.1:${REDIS_PORT}" \
KAFKA_BROKERS="127.0.0.1:${KAFKA_PORT}" \
  go test -C server -count=1 -race -v \
  ./internal/events/... \
  ./internal/ranking/... \
  ./internal/projections/... \
  ./internal/antifraud/...

echo "==> test-rank-fraud PASSED"
