#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

for cmd in docker go openssl; do
  if ! command -v "$cmd" >/dev/null 2>&1; then
    echo "FAIL: $cmd is required for restore-drill" >&2
    exit 1
  fi
done

REDIS_IMAGE="redis:7.4.2-alpine@sha256:02419de7eddf55aa5bcf49efb74e88fa8d931b4d77c07eff8a6b2144472b6952"
SRC_PORT="${TEST_REDIS_SRC_PORT:-16395}"
DST_PORT="${TEST_REDIS_DST_PORT:-16396}"
SRC_NAME="cordova-redis-drill-src-$$"
DST_NAME="cordova-redis-drill-dst-$$"
TMP="$(mktemp -d)"

cleanup() {
  local rc=$?
  docker rm -f "$SRC_NAME" "$DST_NAME" >/dev/null 2>&1 || true
  rm -rf "$TMP"
  exit "$rc"
}
trap cleanup EXIT

echo "==> [1/5] Starting source Redis ($REDIS_IMAGE)"
docker run -d --name "$SRC_NAME" \
  -p "127.0.0.1:${SRC_PORT}:6379" \
  "$REDIS_IMAGE" redis-server --appendonly yes --appendfsync everysec >/dev/null

for _ in $(seq 1 30); do
  if docker exec "$SRC_NAME" redis-cli ping 2>/dev/null | grep -q PONG; then break; fi
  sleep 0.2
done

echo "==> [2/5] Seeding coherent C7 financial ledger state on source Redis"
(cd "$ROOT/server" && RESTORE_DRILL_SEED_ADDR="127.0.0.1:${SRC_PORT}" go test -count=1 -v ./internal/recovery -run TestRestoreDrillSeedAndVerify)

echo "==> [3/5] Running encrypted coherent backup via real restic (infra/backup/snapshot.sh)"
if command -v restic >/dev/null 2>&1; then
  RESTIC_TOOL="restic (host)"
else
  RESTIC_TOOL="restic (docker: restic/restic:0.20.0)"
fi
RESTIC_REPO="$TMP/restic-repo"
mkdir -p "$RESTIC_REPO"
T_SNAP_START="$(date +%s)"
REDIS_CONTAINER="$SRC_NAME" RESTIC_REPOSITORY="$RESTIC_REPO" RESTIC_PASSWORD="drill-secret-passphrase" RESTIC_AUTO_INIT=1 \
  bash "$ROOT/infra/backup/snapshot.sh" "$TMP/backups"

echo "==> [4/5] Destroying source Redis & staging verified restore via real restic into fresh container"
docker rm -f "$SRC_NAME" >/dev/null
T_RESTORE_START="$(date +%s)"
SNAP_SEC="$((T_RESTORE_START - T_SNAP_START))"
mkdir -p "$TMP/restored" "$TMP/redis-dst-data"
chmod 755 "$TMP/redis-dst-data"
RESTIC_REPOSITORY="$RESTIC_REPO" RESTIC_PASSWORD="drill-secret-passphrase" \
  bash "$ROOT/infra/backup/restore.sh" "restic:latest" "$TMP/restored"
cp "$TMP/restored/dump.rdb" "$TMP/redis-dst-data/dump.rdb"
chmod 644 "$TMP/redis-dst-data/dump.rdb"

docker run -d --name "$DST_NAME" \
  --user "$(id -u):$(id -g)" \
  -p "127.0.0.1:${DST_PORT}:6379" \
  -v "$TMP/redis-dst-data:/data" \
  "$REDIS_IMAGE" redis-server --dir /data --dbfilename dump.rdb --appendonly no >/dev/null

for _ in $(seq 1 30); do
  if docker exec "$DST_NAME" redis-cli ping 2>/dev/null | grep -q PONG; then break; fi
  sleep 0.2
done

# Enable AOF durability dynamically after RDB load per Redis RDB restore runbook
docker exec "$DST_NAME" redis-cli CONFIG SET appendonly yes >/dev/null
docker exec "$DST_NAME" redis-cli BGREWRITEAOF >/dev/null || true
sleep 0.3

echo "==> [5/5] Verifying schema version, ledger hash chain & exact money conservation on restored Redis"
(cd "$ROOT/server" && RESTORE_DRILL_VERIFY_ADDR="127.0.0.1:${DST_PORT}" go test -count=1 -v ./internal/recovery -run TestRestoreDrillSeedAndVerify)
T_DONE="$(date +%s)"

RTO="$((T_DONE - T_RESTORE_START))"
echo "PASS: restore-drill complete (encryption=$RESTIC_TOOL, snap_time=${SNAP_SEC}s, observed_rto=${RTO}s, rpo=0_ops_from_coherent_snapshot)"
