#!/usr/bin/env bash
set -euo pipefail

# Verified coherent snapshot restoration for Cordova (M5 / I4).
# Usage: restore.sh <snapshot-bundle.tar.gz.enc|legacy.json> [target-restore-dir]

SNAP_INPUT="${1:?usage: restore.sh <snapshot-bundle> [target-restore-dir]}"
TARGET_DIR="${2:-.local/restore}"

# Legacy JSON path compatibility
if [[ "$SNAP_INPUT" == *.json ]]; then
  DEST="${SNAP_PATH:-.local/state.json}"
  if [ ! -f "${SNAP_INPUT}.sha256" ]; then
    echo "FAIL: missing required checksum file ${SNAP_INPUT}.sha256" >&2
    exit 1
  fi
  if command -v sha256sum >/dev/null 2>&1; then
    (cd "$(dirname "$SNAP_INPUT")" && sha256sum -c "$(basename "$SNAP_INPUT").sha256" >/dev/null)
  else
    (cd "$(dirname "$SNAP_INPUT")" && shasum -a 256 -c "$(basename "$SNAP_INPUT").sha256" >/dev/null)
  fi
  mkdir -p "$(dirname "$DEST")"
  cp "$SNAP_INPUT" "${DEST}.tmp"
  mv "${DEST}.tmp" "$DEST"
  echo "Restored $SNAP_INPUT -> $DEST"
  exit 0
fi

if [[ "$SNAP_INPUT" != restic:* ]]; then
  if [ ! -f "${SNAP_INPUT}.sha256" ]; then
    echo "FAIL: missing required checksum file ${SNAP_INPUT}.sha256" >&2
    exit 1
  fi
  if command -v sha256sum >/dev/null 2>&1; then
    (cd "$(dirname "$SNAP_INPUT")" && sha256sum -c "$(basename "$SNAP_INPUT").sha256" >/dev/null)
  else
    (cd "$(dirname "$SNAP_INPUT")" && shasum -a 256 -c "$(basename "$SNAP_INPUT").sha256" >/dev/null)
  fi
fi

WORK_DIR="$(mktemp -d "${TMPDIR:-/tmp}/cordova-restore-XXXXXX")"
cleanup() { rm -rf "$WORK_DIR"; }
trap cleanup EXIT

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

mkdir -p "$TARGET_DIR"
if command -v cygpath >/dev/null 2>&1; then
  TARGET_DIR="$(cygpath -u "$TARGET_DIR")"
fi

RESTIC_IMAGE="${RESTIC_IMAGE:-restic/restic:0.20.0@sha256:93999df80d4ac6cb148e82d2ef1fe6a81996f17ff535e772723538211b31555a}"

run_restic_restore() {
  local restic_out="$1"
  shift
  if command -v restic >/dev/null 2>&1; then
    restic "$@"
    return
  fi
  local restic_out_host="$restic_out"
  if command -v cygpath >/dev/null 2>&1; then
    restic_out_host="$(cygpath -m "$restic_out_host")"
  fi
  local -a docker_args=(
    run --rm
    --user "$(id -u):$(id -g)"
    -e HOME=/tmp
    -e RESTIC_CACHE_DIR=/tmp/restic-cache
    -v "$restic_out_host:/restore:rw"
  )
  if [[ "$RESTIC_REPOSITORY" != *:* ]]; then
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

if [[ "$SNAP_INPUT" == restic:* ]]; then
  if [ -z "${RESTIC_REPOSITORY:-}" ]; then
    echo "FAIL: RESTIC_REPOSITORY must be set for restic:* restore" >&2
    exit 1
  fi
  if ! command -v restic >/dev/null 2>&1 && ! command -v docker >/dev/null 2>&1; then
    echo "FAIL: neither restic nor docker available for restic:* restore" >&2
    exit 1
  fi
  SNAP_ID="${SNAP_INPUT#restic:}"
  RESTIC_OUT="$WORK_DIR/restic-out"
  mkdir -p "$RESTIC_OUT"
  if command -v restic >/dev/null 2>&1; then
    run_restic_restore "$RESTIC_OUT" restore "$SNAP_ID" --target "$RESTIC_OUT" >/dev/null
  else
    run_restic_restore "$RESTIC_OUT" restore "$SNAP_ID" --target "/restore" >/dev/null
  fi
  MANIFEST_PATH="$(find "$RESTIC_OUT" -type f -name manifest.json | head -n1)"
  if [ -z "$MANIFEST_PATH" ]; then
    echo "FAIL: manifest.json not found in restored restic snapshot ($SNAP_ID)" >&2
    exit 1
  fi
  cp -a "$(dirname "$MANIFEST_PATH")/." "$TARGET_DIR/"
else
  ENC_PASS="$(resolve_backup_passphrase)"
  HMAC_FILE="${SNAP_INPUT}.hmac"
  if [ ! -f "$HMAC_FILE" ]; then
    echo "FAIL: missing required authentication tag $HMAC_FILE" >&2
    exit 1
  fi
  printf '%s' "$ENC_PASS" > "$WORK_DIR/pass"
  chmod 600 "$WORK_DIR/pass"
  python3 - "$WORK_DIR/pass" "$SNAP_INPUT" "$HMAC_FILE" <<'PY'
import hashlib, hmac, sys
pass_path, ct_path, hmac_path = sys.argv[1], sys.argv[2], sys.argv[3]
with open(pass_path, "rb") as f:
    pw = f.read()
with open(ct_path, "rb") as f:
    ct = f.read()
with open(hmac_path, "r") as f:
    raw_hmac = f.read().strip().lower()
if ":" not in raw_hmac:
    print("FAIL: backup HMAC file missing salt prefix (expected <salt_hex>:<hmac_hex>)", file=sys.stderr)
    sys.exit(1)
salt_hex, expected = raw_hmac.split(":", 1)
try:
    salt = bytes.fromhex(salt_hex)
except ValueError:
    print("FAIL: backup HMAC salt is not valid hex", file=sys.stderr)
    sys.exit(1)
mac_key = hashlib.pbkdf2_hmac("sha256", pw, b"cordova-backup-mac-v2:" + salt, 600000, dklen=32)
got = hmac.new(mac_key, ct, hashlib.sha256).hexdigest()
if not hmac.compare_digest(got, expected):
    print("FAIL: backup ciphertext HMAC verification failed", file=sys.stderr)
    sys.exit(1)
PY
  PASS_ARG="$WORK_DIR/pass"
  if command -v cygpath >/dev/null 2>&1; then
    PASS_ARG="$(cygpath -m "$PASS_ARG")"
  fi
  openssl enc -d -aes-256-cbc -pbkdf2 -iter 600000 -pass "file:$PASS_ARG" -in "$SNAP_INPUT" -out "$WORK_DIR/bundle.tar.gz"
  tar -xzf "$WORK_DIR/bundle.tar.gz" -C "$TARGET_DIR"
fi

# Verify every SHA-256 digest declared in manifest.json before accepting restore
python3 - "$TARGET_DIR" <<'PY'
import hashlib, json, os, sys
tdir = sys.argv[1]
mpath = os.path.join(tdir, "manifest.json")
if not os.path.exists(mpath):
    print("FAIL: missing manifest.json in restored bundle", file=sys.stderr)
    sys.exit(1)
with open(mpath) as f:
    manifest = json.load(f)
files = manifest.get("files", {})
if "dump.rdb" not in files:
    print("FAIL: manifest missing dump.rdb", file=sys.stderr)
    sys.exit(1)
tdir_real = os.path.realpath(tdir)
for fname, meta in files.items():
    if os.path.isabs(fname) or fname.startswith(("/", "\\")) or ".." in fname.replace("\\", "/").split("/"):
        print(f"FAIL: unsafe path in manifest: {fname}", file=sys.stderr)
        sys.exit(1)
    p = os.path.realpath(os.path.join(tdir_real, fname))
    if not p.startswith(tdir_real + os.sep):
        print(f"FAIL: manifest path escapes restore directory: {fname}", file=sys.stderr)
        sys.exit(1)
    with open(p, "rb") as fd:
        got = hashlib.sha256(fd.read()).hexdigest()
    if got != meta["sha256"]:
        print(f"FAIL: sha256 mismatch for {fname}: {got} != {meta['sha256']}", file=sys.stderr)
        sys.exit(1)
print(f"PASS: manifest verified (snapshot_id={manifest['snapshot_id']} schema={manifest['schema_version']} ledger_entries={manifest['ledger_entries']} head={manifest['ledger_head']})")
PY

if [ -f "$TARGET_DIR/wallet-store.tar" ] && [ -n "${WALLET_RESTORE_DIR:-}" ]; then
  mkdir -p "$WALLET_RESTORE_DIR"
  tar -C "$WALLET_RESTORE_DIR" -xf "$TARGET_DIR/wallet-store.tar"
fi

echo "NOTE: Do NOT relay restored prepared batches or reopen circuits until VerifyLedgerIntegrity + ReconcileWalletAndLedger succeed."
