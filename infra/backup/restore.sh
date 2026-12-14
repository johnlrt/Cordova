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

if [[ "$SNAP_INPUT" == restic:* ]] && command -v restic >/dev/null 2>&1; then
  SNAP_ID="${SNAP_INPUT#restic:}"
  restic restore "$SNAP_ID" --target "$TARGET_DIR"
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
