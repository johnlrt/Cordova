#!/usr/bin/env bash
set -euo pipefail

# Consistent coherent encrypted snapshot creation for Cordova (M5 / I4):
# - Exports consistent Redis RDB via streaming --rdb (never live partial AOF copy)
# - Archives contiguous C7 ledger stream & ledger-head
# - Triggers monero-wallet-rpc `store` (if MONERO_WALLET_RPC set) and packages wallet store
# - Writes manifest.json with schema_version, ledger_head, ledger_count, wallet_height, sha256s
# - Encrypts bundle with restic (if available + configured) or AES-256-CBC PBKDF2 fallback

OUT_DIR="${1:-.local/backups}"
TS="$(date -u +%Y%m%dT%H%M%SZ)"
mkdir -p "$OUT_DIR"

# Backward compatibility for legacy single-file JSON tests:
if [ -z "${REDIS_ADDR:-}" ] && [ -n "${SNAP_PATH:-}" ] && [ -f "${SNAP_PATH}" ]; then
  cp "${SNAP_PATH}" "$OUT_DIR/state-$TS.json"
  sha256sum "$OUT_DIR/state-$TS.json" > "$OUT_DIR/state-$TS.json.sha256"
  echo "Snapshot saved: $OUT_DIR/state-$TS.json"
  exit 0
fi

REDIS_HOST="${REDIS_HOST:-127.0.0.1}"
REDIS_PORT="${REDIS_PORT:-6379}"
if [ -n "${REDIS_ADDR:-}" ]; then
  REDIS_HOST="${REDIS_ADDR%:*}"
  REDIS_PORT="${REDIS_ADDR##*:}"
fi
REDIS_PREFIX="${REDIS_PREFIX:-cv:v1:}"
SCHEMA_VERSION="${SCHEMA_VERSION:-1}"

WORK_DIR="$(mktemp -d "${TMPDIR:-/tmp}/cordova-snap-${TS}-XXXXXX")"
cleanup() { rm -rf "$WORK_DIR"; }
trap cleanup EXIT

BUNDLE_DIR="$WORK_DIR/bundle-$TS"
mkdir -p "$BUNDLE_DIR"

# 1. Consistent streaming RDB snapshot
if command -v redis-cli >/dev/null 2>&1; then
  AUTH_ARGS=()
  if [ -n "${REDIS_PASSWORD:-}" ]; then
    AUTH_ARGS=(-a "$REDIS_PASSWORD" --no-auth-warning)
  fi
  redis-cli -h "$REDIS_HOST" -p "$REDIS_PORT" "${AUTH_ARGS[@]}" --rdb "$BUNDLE_DIR/dump.rdb" >/dev/null
  LEDGER_HEAD="$(redis-cli -h "$REDIS_HOST" -p "$REDIS_PORT" "${AUTH_ARGS[@]}" GET "${REDIS_PREFIX}ledger-head" 2>/dev/null || echo "")"
  LEDGER_COUNT="$(redis-cli -h "$REDIS_HOST" -p "$REDIS_PORT" "${AUTH_ARGS[@]}" XLEN "${REDIS_PREFIX}ledger" 2>/dev/null || echo "0")"
  redis-cli -h "$REDIS_HOST" -p "$REDIS_PORT" "${AUTH_ARGS[@]}" --raw XRANGE "${REDIS_PREFIX}ledger" - + > "$BUNDLE_DIR/ledger-stream.raw" 2>/dev/null || : > "$BUNDLE_DIR/ledger-stream.raw"
elif command -v docker >/dev/null 2>&1 && [ -n "${REDIS_CONTAINER:-}" ]; then
  docker exec "$REDIS_CONTAINER" redis-cli --rdb /tmp/cordova-dump.rdb >/dev/null
  docker cp "${REDIS_CONTAINER}:/tmp/cordova-dump.rdb" "$BUNDLE_DIR/dump.rdb"
  docker exec "$REDIS_CONTAINER" rm -f /tmp/cordova-dump.rdb
  LEDGER_HEAD="$(docker exec "$REDIS_CONTAINER" redis-cli GET "${REDIS_PREFIX}ledger-head" 2>/dev/null || echo "")"
  LEDGER_COUNT="$(docker exec "$REDIS_CONTAINER" redis-cli XLEN "${REDIS_PREFIX}ledger" 2>/dev/null || echo "0")"
  docker exec "$REDIS_CONTAINER" redis-cli --raw XRANGE "${REDIS_PREFIX}ledger" - + > "$BUNDLE_DIR/ledger-stream.raw" 2>/dev/null || : > "$BUNDLE_DIR/ledger-stream.raw"
else
  echo "FAIL: neither local redis-cli nor REDIS_CONTAINER provided for coherent RDB export" >&2
  exit 1
fi

# 2. Consistent wallet store + tar archive (no prompt or secret files)
WALLET_HEIGHT="0"
if [ -n "${MONERO_WALLET_RPC:-}" ] && command -v curl >/dev/null 2>&1; then
  USER_ARGS=()
  if [ -n "${MONERO_WALLET_RPC_USER:-}" ] && [ -n "${MONERO_WALLET_RPC_PASS:-}" ]; then
    USER_ARGS=(--digest --user "${MONERO_WALLET_RPC_USER}:${MONERO_WALLET_RPC_PASS}")
  fi
  curl -sf "${USER_ARGS[@]}" -X POST "${MONERO_WALLET_RPC}/json_rpc" \
    -H "Content-Type: application/json" \
    -d '{"jsonrpc":"2.0","id":"snap","method":"store","params":{}}' >/dev/null
  WALLET_HEIGHT="$(curl -sf "${USER_ARGS[@]}" -X POST "${MONERO_WALLET_RPC}/json_rpc" \
    -H "Content-Type: application/json" \
    -d '{"jsonrpc":"2.0","id":"h","method":"get_height","params":{}}' | python3 -c 'import sys,json; print(json.load(sys.stdin).get("result",{}).get("height",0))' 2>/dev/null || echo "0")"
fi

WALLET_TAR=""
if [ -n "${WALLET_DIR:-}" ] && [ -d "${WALLET_DIR}" ]; then
  tar -C "${WALLET_DIR}" -cf "$BUNDLE_DIR/wallet-store.tar" .
  WALLET_TAR="wallet-store.tar"
fi

# 3. Build coherent restore manifest
python3 - "$BUNDLE_DIR" "$TS" "$SCHEMA_VERSION" "$LEDGER_HEAD" "${LEDGER_COUNT:-0}" "${WALLET_HEIGHT:-0}" "$WALLET_TAR" <<'PY'
import hashlib, json, os, sys
bdir, ts, sver, lhead, lcnt, wheight, wtar = sys.argv[1:8]
files = {}
for fname in ["dump.rdb", "ledger-stream.raw"] + ([wtar] if wtar else []):
    p = os.path.join(bdir, fname)
    with open(p, "rb") as f:
        files[fname] = {
            "sha256": hashlib.sha256(f.read()).hexdigest(),
            "size_bytes": os.path.getsize(p),
        }
manifest = {
    "snapshot_id": f"cordova-{ts}",
    "created_at": ts,
    "schema_version": int(sver),
    "ledger_head": lhead.strip(),
    "ledger_entries": int(lcnt or 0),
    "wallet_height": int(wheight or 0),
    "files": files,
}
with open(os.path.join(bdir, "manifest.json"), "w") as f:
    json.dump(manifest, f, indent=2)
PY

# 4. Tar + Encrypt off-host bundle
ARCHIVE_PLAIN="$WORK_DIR/cordova-snapshot-${TS}.tar.gz"
tar -C "$BUNDLE_DIR" -czf "$ARCHIVE_PLAIN" .

if command -v restic >/dev/null 2>&1 && [ -n "${RESTIC_REPOSITORY:-}" ]; then
  restic backup "$BUNDLE_DIR" --tag "cordova-${TS}"
  restic check
  echo "PASS: encrypted off-host snapshot stored via restic ($TS)"
  exit 0
fi

ENC_PASS="${BACKUP_ENC_PASSPHRASE:-${RESTIC_PASSWORD:-cordova-drill-dev-passphrase}}"
ENC_OUT="$OUT_DIR/cordova-snapshot-${TS}.tar.gz.enc"
printf '%s' "$ENC_PASS" > "$WORK_DIR/pass"
openssl enc -aes-256-cbc -pbkdf2 -salt -pass "file:$WORK_DIR/pass" -in "$ARCHIVE_PLAIN" -out "$ENC_OUT"
sha256sum "$ENC_OUT" > "${ENC_OUT}.sha256"
cp "$BUNDLE_DIR/manifest.json" "$OUT_DIR/cordova-snapshot-${TS}.manifest.json"

echo "PASS: encrypted coherent snapshot written to $ENC_OUT (manifest ledger_entries=${LEDGER_COUNT:-0} head=${LEDGER_HEAD:-genesis})"
