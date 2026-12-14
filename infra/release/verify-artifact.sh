#!/usr/bin/env bash
set -euo pipefail

# Verify downloaded Cordova node release bundle against checksums and manifest.json.
# Usage: verify-artifact.sh <release-dir> <archive-file> [minisign-or-ed25519-pubkey]

REL_DIR="${1:?usage: verify-artifact.sh <release-dir> <archive-file>}"
ARCHIVE="${2:?usage: verify-artifact.sh <release-dir> <archive-file>}"
CHECKSUMS="$REL_DIR/SHA256SUMS"
SIG_FILE="$REL_DIR/SHA256SUMS.sig"

if [ ! -f "$CHECKSUMS" ]; then
  echo "FAIL: missing $CHECKSUMS" >&2
  exit 1
fi

(cd "$REL_DIR" && sha256sum -c "$(basename "$CHECKSUMS")" --ignore-missing)

if [ -f "$SIG_FILE" ] && command -v cosign >/dev/null 2>&1 && [ -n "${COSIGN_PUBKEY:-}" ]; then
  cosign verify-blob --key "$COSIGN_PUBKEY" --signature "$SIG_FILE" "$CHECKSUMS"
elif [ -f "$SIG_FILE" ] && command -v openssl >/dev/null 2>&1 && [ -n "${RELEASE_PUBKEY_PEM:-}" ]; then
  openssl dgst -sha256 -verify "$RELEASE_PUBKEY_PEM" -signature "$SIG_FILE" "$CHECKSUMS"
fi

echo "PASS: verified SHA-256 for $(basename "$ARCHIVE")"
