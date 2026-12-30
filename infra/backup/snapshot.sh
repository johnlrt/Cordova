#!/usr/bin/env bash
set -euo pipefail

# Consistent coherent encrypted snapshot creation for Cordova (M5 / I4):
# - Exports consistent Redis RDB via streaming --rdb (never live partial AOF copy)
# - Archives contiguous C7 ledger stream & ledger-head
# - Triggers monero-wallet-rpc `store` (if MONERO_WALLET_RPC set) and packages wallet store
# - Writes manifest.json with schema_version, ledger_head, ledger_count, wallet_height, sha256s
# - Encrypts bundle with restic (if available + configured) or AES-256-CBC PBKDF2 fallback

OUT_DIR="${1:-.local/backups}"

# Optional scheduled daemon loop (used in production Compose; single-shot when unset/0).
if [ -n "${BACKUP_INTERVAL_SECONDS:-}" ] && [ "${BACKUP_INTERVAL_SECONDS}" != "0" ]; then
  if ! [[ "${BACKUP_INTERVAL_SECONDS}" =~ ^[0-9]+$ ]] || [ "${BACKUP_INTERVAL_SECONDS}" -lt 60 ]; then
    echo "FAIL: BACKUP_INTERVAL_SECONDS must be 0 or an integer >= 60" >&2
    exit 1
  fi
  trap 'exit 0' TERM INT
  while true; do
    BACKUP_INTERVAL_SECONDS=0 bash "$0" "$OUT_DIR" || echo "WARN: scheduled backup attempt failed at $(date -u +%Y-%m-%dT%H:%M:%SZ)" >&2
    sleep "${BACKUP_INTERVAL_SECONDS}" &
    wait $! || true
  done
fi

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

record_backup_ok() {
  if ! command -v redis-cli >/dev/null 2>&1; then
    return 0
  fi
  if [ "${#REDIS_CLI_ARGS[@]}" -eq 0 ]; then
    return 0
  fi
  local now_unix
  now_unix="$(date -u +%s)"
  if [ -n "${REDIS_SECRET:-}" ]; then
    export REDISCLI_AUTH="$REDIS_SECRET"
  fi
  if ! redis-cli "${REDIS_CLI_ARGS[@]}" SET "${REDIS_PREFIX}backup:last_ok_unix" "$now_unix" >/dev/null; then
    echo "WARN: failed to update ${REDIS_PREFIX}backup:last_ok_unix in Redis" >&2
  fi
  unset REDISCLI_AUTH
}

# 1. Consistent streaming RDB snapshot
REDIS_SECRET=""
REDIS_CLI_ARGS=()
if command -v redis-cli >/dev/null 2>&1; then
  REDIS_SECRET="${REDIS_PASSWORD:-}"
  if [ -n "${REDIS_PASSWORD_FILE:-}" ] && [ -f "$REDIS_PASSWORD_FILE" ]; then
    REDIS_SECRET="$(tr -d '\r\n' < "$REDIS_PASSWORD_FILE")"
  fi
  if [ -n "$REDIS_SECRET" ]; then
    export REDISCLI_AUTH="$REDIS_SECRET"
  fi
  REDIS_CLI_ARGS=(-h "$REDIS_HOST" -p "$REDIS_PORT" --no-auth-warning)
  if [ -n "${REDIS_USERNAME:-}" ]; then
    REDIS_CLI_ARGS+=(--user "$REDIS_USERNAME")
  fi
  if [ "${REDIS_TLS_ENABLED:-0}" = "1" ] || [ "${REDIS_TLS_ENABLED:-}" = "true" ]; then
    REDIS_CLI_ARGS+=(--tls)
    if [ -n "${REDIS_TLS_CA:-}" ]; then
      REDIS_CLI_ARGS+=(--cacert "$REDIS_TLS_CA")
    fi
    if [ -n "${REDIS_TLS_CERT:-}" ]; then
      REDIS_CLI_ARGS+=(--cert "$REDIS_TLS_CERT")
    fi
    if [ -n "${REDIS_TLS_KEY:-}" ]; then
      REDIS_CLI_ARGS+=(--key "$REDIS_TLS_KEY")
    fi
  fi
  redis-cli "${REDIS_CLI_ARGS[@]}" --rdb "$BUNDLE_DIR/dump.rdb" >/dev/null
  LEDGER_HEAD="$(redis-cli "${REDIS_CLI_ARGS[@]}" GET "${REDIS_PREFIX}ledger-head")"
  LEDGER_COUNT="$(redis-cli "${REDIS_CLI_ARGS[@]}" XLEN "${REDIS_PREFIX}ledger")"
  redis-cli "${REDIS_CLI_ARGS[@]}" --raw XRANGE "${REDIS_PREFIX}ledger" - + > "$BUNDLE_DIR/ledger-stream.raw"
  unset REDISCLI_AUTH
elif command -v docker >/dev/null 2>&1 && [ -n "${REDIS_CONTAINER:-}" ]; then
  MSYS_NO_PATHCONV=1 docker exec "$REDIS_CONTAINER" redis-cli --rdb /tmp/cordova-dump.rdb >/dev/null
  docker cp "${REDIS_CONTAINER}:/tmp/cordova-dump.rdb" "$BUNDLE_DIR/dump.rdb"
  MSYS_NO_PATHCONV=1 docker exec "$REDIS_CONTAINER" rm -f /tmp/cordova-dump.rdb
  LEDGER_HEAD="$(MSYS_NO_PATHCONV=1 docker exec "$REDIS_CONTAINER" redis-cli GET "${REDIS_PREFIX}ledger-head")"
  LEDGER_COUNT="$(MSYS_NO_PATHCONV=1 docker exec "$REDIS_CONTAINER" redis-cli XLEN "${REDIS_PREFIX}ledger")"
  MSYS_NO_PATHCONV=1 docker exec "$REDIS_CONTAINER" redis-cli --raw XRANGE "${REDIS_PREFIX}ledger" - + > "$BUNDLE_DIR/ledger-stream.raw"
else
  echo "FAIL: neither local redis-cli nor REDIS_CONTAINER provided for coherent RDB export" >&2
  exit 1
fi

# 2. Consistent wallet store + tar archive (no prompt or secret files)
WALLET_HEIGHT="0"
if [ -n "${MONERO_WALLET_RPC:-}" ] && command -v curl >/dev/null 2>&1; then
  CURL_CFG_ARGS=()
  RPC_PASS="${MONERO_WALLET_RPC_PASS:-}"
  if [ -n "${MONERO_WALLET_RPC_PASS_FILE:-}" ] && [ -f "$MONERO_WALLET_RPC_PASS_FILE" ]; then
    RPC_PASS="$(tr -d '\r\n' < "$MONERO_WALLET_RPC_PASS_FILE")"
  fi
  if [ -n "${MONERO_WALLET_RPC_USER:-}" ] && [ -n "$RPC_PASS" ]; then
    CURL_CFG="$WORK_DIR/curl-auth.cfg"
    umask 077
    python3 - "$CURL_CFG" "${MONERO_WALLET_RPC_USER}" "$RPC_PASS" <<'PY'
import sys
cfg_path, user, pw = sys.argv[1], sys.argv[2], sys.argv[3]
def esc(s):
    return s.replace("\\", "\\\\").replace('"', '\\"')
with open(cfg_path, "w") as f:
    f.write("digest\n")
    f.write(f'user = "{esc(user)}:{esc(pw)}"\n')
PY
    chmod 600 "$CURL_CFG"
    CURL_CFG_ARGS=(-K "$CURL_CFG")
  fi
  STORE_RESP="$(curl -sf "${CURL_CFG_ARGS[@]}" -X POST "${MONERO_WALLET_RPC}/json_rpc" \
    -H "Content-Type: application/json" \
    -d '{"jsonrpc":"2.0","id":"snap","method":"store","params":{}}')"
  python3 - "$STORE_RESP" <<'PY'
import json, sys
data = json.loads(sys.argv[1])
if data.get("error"):
    sys.stderr.write(f"FAIL: monero-wallet-rpc store error: {data['error']}\n")
    sys.exit(1)
PY
  HEIGHT_RESP="$(curl -sf "${CURL_CFG_ARGS[@]}" -X POST "${MONERO_WALLET_RPC}/json_rpc" \
    -H "Content-Type: application/json" \
    -d '{"jsonrpc":"2.0","id":"h","method":"get_height","params":{}}')"
  WALLET_HEIGHT="$(python3 - "$HEIGHT_RESP" <<'PY'
import json, sys
data = json.loads(sys.argv[1])
if data.get("error"):
    sys.stderr.write(f"FAIL: monero-wallet-rpc get_height error: {data['error']}\n")
    sys.exit(1)
print(data["result"]["height"])
PY
)"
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

RESTIC_IMAGE="${RESTIC_IMAGE:-restic/restic:0.20.0@sha256:93999df80d4ac6cb148e82d2ef1fe6a81996f17ff535e772723538211b31555a}"

resolve_backup_passphrase() {
  local pf="${BACKUP_PASSPHRASE_FILE:-${RESTIC_PASSWORD_FILE:-}}"
  if [ -n "$pf" ] && [ -f "$pf" ]; then
    tr -d '\r\n' < "$pf"
    return 0
  fi
  local p="${BACKUP_ENC_PASSPHRASE:-${RESTIC_PASSWORD:-}}"
  if [ -z "$p" ]; then
    echo "FAIL: BACKUP_ENC_PASSPHRASE, RESTIC_PASSWORD, or *_FILE is required (no hardcoded fallback)" >&2
    exit 1
  fi
  printf '%s' "$p"
}

run_restic_snapshot() {
  if command -v restic >/dev/null 2>&1; then
    restic "$@"
    return
  fi
  local bundle_host="$BUNDLE_DIR"
  if command -v cygpath >/dev/null 2>&1; then
    bundle_host="$(cygpath -m "$bundle_host")"
  fi
  local -a docker_args=(
    run --rm
    --user "$(id -u):$(id -g)"
    -e HOME=/tmp
    -e RESTIC_CACHE_DIR=/tmp/restic-cache
    -v "$bundle_host:/bundle:ro"
  )
  if [[ "$RESTIC_REPOSITORY" != *:* ]]; then
    mkdir -p "$RESTIC_REPOSITORY"
    local repo_abs
    repo_abs="$(cd "$RESTIC_REPOSITORY" && pwd)"
    if command -v cygpath >/dev/null 2>&1; then
      repo_abs="$(cygpath -m "$repo_abs")"
    fi
    docker_args+=(-v "$repo_abs:/repo:rw" -e "RESTIC_REPOSITORY=/repo")
  else
    docker_args+=(-e "RESTIC_REPOSITORY=$RESTIC_REPOSITORY")
  fi
  if [ -n "${RESTIC_PASSWORD_FILE:-}" ] && [ -f "$RESTIC_PASSWORD_FILE" ]; then
    local pass_abs
    pass_abs="$(cd "$(dirname "$RESTIC_PASSWORD_FILE")" && pwd)/$(basename "$RESTIC_PASSWORD_FILE")"
    if command -v cygpath >/dev/null 2>&1; then
      pass_abs="$(cygpath -m "$pass_abs")"
    fi
    docker_args+=(-v "$pass_abs:/run/secrets/restic_password:ro" -e "RESTIC_PASSWORD_FILE=/run/secrets/restic_password")
  else
    local rp pass_host
    rp="$(resolve_backup_passphrase)"
    printf '%s' "$rp" > "$WORK_DIR/restic-pass"
    chmod 600 "$WORK_DIR/restic-pass"
    pass_host="$WORK_DIR/restic-pass"
    if command -v cygpath >/dev/null 2>&1; then
      pass_host="$(cygpath -m "$pass_host")"
    fi
    docker_args+=(-v "$pass_host:/run/secrets/restic_password:ro" -e "RESTIC_PASSWORD_FILE=/run/secrets/restic_password")
  fi
  for env_key in AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_DEFAULT_REGION RESTIC_REST_USERNAME RESTIC_REST_PASSWORD; do
    if [ -n "${!env_key:-}" ]; then
      docker_args+=(-e "$env_key")
    fi
  done
  MSYS_NO_PATHCONV=1 docker "${docker_args[@]}" "$RESTIC_IMAGE" "$@"
}

if [ -n "${RESTIC_REPOSITORY:-}" ] && { command -v restic >/dev/null 2>&1 || command -v docker >/dev/null 2>&1; }; then
  if command -v restic >/dev/null 2>&1; then
    RESTIC_MODE="host"
    BACKUP_SRC="$BUNDLE_DIR"
  else
    RESTIC_MODE="docker:$RESTIC_IMAGE"
    BACKUP_SRC="/bundle"
  fi
  if [ "${RESTIC_AUTO_INIT:-0}" = "1" ]; then
    if ! run_restic_snapshot cat config >/dev/null 2>&1; then
      run_restic_snapshot init >/dev/null
    fi
  fi
  run_restic_snapshot backup "$BACKUP_SRC" --tag "cordova-${TS}" >/dev/null
  run_restic_snapshot check >/dev/null
  record_backup_ok
  echo "PASS: encrypted off-host snapshot stored via restic ($RESTIC_MODE, tag=cordova-${TS}, ledger_entries=${LEDGER_COUNT:-0}, head=${LEDGER_HEAD:-genesis})"
  exit 0
fi

ENC_PASS="$(resolve_backup_passphrase)"
ENC_OUT="$OUT_DIR/cordova-snapshot-${TS}.tar.gz.enc"
printf '%s' "$ENC_PASS" > "$WORK_DIR/pass"
chmod 600 "$WORK_DIR/pass"
PASS_ARG="$WORK_DIR/pass"
if command -v cygpath >/dev/null 2>&1; then
  PASS_ARG="$(cygpath -m "$PASS_ARG")"
fi
openssl enc -aes-256-cbc -pbkdf2 -iter 600000 -salt -pass "file:$PASS_ARG" -in "$ARCHIVE_PLAIN" -out "$ENC_OUT"
python3 - "$WORK_DIR/pass" "$ENC_OUT" "${ENC_OUT}.hmac" <<'PY'
import hashlib, hmac, os, sys
pass_path, ct_path, hmac_path = sys.argv[1], sys.argv[2], sys.argv[3]
with open(pass_path, "rb") as f:
    pw = f.read()
salt = os.urandom(16)
mac_key = hashlib.pbkdf2_hmac("sha256", pw, b"cordova-backup-mac-v2:" + salt, 600000, dklen=32)
with open(ct_path, "rb") as f:
    ct = f.read()
tag = hmac.new(mac_key, ct, hashlib.sha256).hexdigest()
with open(hmac_path, "w") as f:
    f.write(f"{salt.hex()}:{tag}\n")
PY
if command -v sha256sum >/dev/null 2>&1; then
  (cd "$(dirname "$ENC_OUT")" && sha256sum "$(basename "$ENC_OUT")" > "$(basename "$ENC_OUT").sha256")
else
  (cd "$(dirname "$ENC_OUT")" && shasum -a 256 "$(basename "$ENC_OUT")" > "$(basename "$ENC_OUT").sha256")
fi
cp "$BUNDLE_DIR/manifest.json" "$OUT_DIR/cordova-snapshot-${TS}.manifest.json"
record_backup_ok

echo "PASS: encrypted coherent snapshot written to $ENC_OUT (manifest ledger_entries=${LEDGER_COUNT:-0} head=${LEDGER_HEAD:-genesis})"
