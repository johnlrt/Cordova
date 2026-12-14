#!/usr/bin/env bash
set -euo pipefail

# Verified coherent snapshot restoration for Cordova (M5 / I4).
# Usage: restore.sh <snapshot-bundle.tar.gz.enc|legacy.json> [target-restore-dir]

SNAP_INPUT="${1:?usage: restore.sh <snapshot-bundle> [target-restore-dir]}"
TARGET_DIR="${2:-.local/restore}"

# Legacy JSON path compatibility
if [[ "$SNAP_INPUT" == *.json ]]; then
  DEST="${SNAP_PATH:-.local/state.json}"
  if [ -f "${SNAP_INPUT}.sha256" ]; then
    sha256sum -c "${SNAP_INPUT}.sha256"
  fi
  mkdir -p "$(dirname "$DEST")"
  cp "$SNAP_INPUT" "${DEST}.tmp"
  mv "${DEST}.tmp" "$DEST"
  echo "Restored $SNAP_INPUT -> $DEST"
  exit 0
fi

if [ -f "${SNAP_INPUT}.sha256" ]; then
  sha256sum -c "${SNAP_INPUT}.sha256" >/dev/null
fi

WORK_DIR="$(mktemp -d "${TMPDIR:-/tmp}/cordova-restore-XXXXXX")"
cleanup() { rm -rf "$WORK_DIR"; }
trap cleanup EXIT

mkdir -p "$TARGET_DIR"

RESTIC_IMAGE="${RESTIC_IMAGE:-restic/restic:0.17.3@sha256:8f5a62b422a2cb1277ea0dd6e826fe1acf649e5b9f02d60e5268d5fd1976255a}"

run_restic_restore() {
  local restic_out="$1"
  shift
  if command -v restic >/dev/null 2>&1; then
    restic "$@"
    return
  fi
  local -a docker_args=(
    run --rm
    --user "$(id -u):$(id -g)"
    -e HOME=/tmp
    -e RESTIC_CACHE_DIR=/tmp/restic-cache
    -v "$restic_out:/restore:rw"
  )
  if [[ "$RESTIC_REPOSITORY" != *:* ]]; then
    local repo_abs
    repo_abs="$(cd "$RESTIC_REPOSITORY" && pwd)"
    docker_args+=(-v "$repo_abs:/repo:rw" -e "RESTIC_REPOSITORY=/repo")
  else
    docker_args+=(-e "RESTIC_REPOSITORY=$RESTIC_REPOSITORY")
  fi
  if [ -n "${RESTIC_PASSWORD_FILE:-}" ] && [ -f "$RESTIC_PASSWORD_FILE" ]; then
    local pass_abs
    pass_abs="$(cd "$(dirname "$RESTIC_PASSWORD_FILE")" && pwd)/$(basename "$RESTIC_PASSWORD_FILE")"
    docker_args+=(-v "$pass_abs:/run/secrets/restic_password:ro" -e "RESTIC_PASSWORD_FILE=/run/secrets/restic_password")
  else
    docker_args+=(-e "RESTIC_PASSWORD=${RESTIC_PASSWORD:-${BACKUP_ENC_PASSPHRASE:-cordova-drill-dev-passphrase}}")
  fi
  for env_key in AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_DEFAULT_REGION RESTIC_REST_USERNAME RESTIC_REST_PASSWORD; do
    if [ -n "${!env_key:-}" ]; then
      docker_args+=(-e "$env_key=${!env_key}")
    fi
  done
  docker "${docker_args[@]}" "$RESTIC_IMAGE" "$@"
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
  ENC_PASS="${BACKUP_ENC_PASSPHRASE:-${RESTIC_PASSWORD:-cordova-drill-dev-passphrase}}"
  printf '%s' "$ENC_PASS" > "$WORK_DIR/pass"
  openssl enc -d -aes-256-cbc -pbkdf2 -pass "file:$WORK_DIR/pass" -in "$SNAP_INPUT" -out "$WORK_DIR/bundle.tar.gz"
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
for fname, meta in files.items():
    p = os.path.join(tdir, fname)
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
