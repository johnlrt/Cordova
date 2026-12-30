#!/usr/bin/env bash
set -euo pipefail

# Verify downloaded Cordova node release bundle against signed checksums (fail-closed).
# Usage: verify-artifact.sh [--allow-no-tlog] <release-dir> <archive-file> [release-pubkey-pem]

ALLOW_NO_TLOG=0
POSITIONAL=()
while [ "$#" -gt 0 ]; do
  case "$1" in
    --allow-no-tlog)
      ALLOW_NO_TLOG=1
      shift
      ;;
    --)
      shift
      while [ "$#" -gt 0 ]; do
        POSITIONAL+=("$1")
        shift
      done
      ;;
    -*)
      echo "FAIL: unknown flag: $1" >&2
      exit 2
      ;;
    *)
      POSITIONAL+=("$1")
      shift
      ;;
  esac
done

REL_DIR="${POSITIONAL[0]:?usage: verify-artifact.sh [--allow-no-tlog] <release-dir> <archive-file> [release-pubkey-pem]}"
ARCHIVE="${POSITIONAL[1]:?usage: verify-artifact.sh [--allow-no-tlog] <release-dir> <archive-file> [release-pubkey-pem]}"
PUBKEY_ARG="${POSITIONAL[2]:-}"
CHECKSUMS="$REL_DIR/SHA256SUMS"
SIG_FILE="$REL_DIR/SHA256SUMS.sig"
TARGET_NAME="$(basename "$ARCHIVE")"
TARGET_PATH="$ARCHIVE"
if [ ! -f "$TARGET_PATH" ] && [ -f "$REL_DIR/$TARGET_NAME" ]; then
  TARGET_PATH="$REL_DIR/$TARGET_NAME"
fi

if [ ! -f "$CHECKSUMS" ]; then
  echo "FAIL: missing $CHECKSUMS" >&2
  exit 1
fi
if [ ! -f "$TARGET_PATH" ]; then
  echo "FAIL: missing archive $ARCHIVE" >&2
  exit 1
fi
if [ ! -f "$SIG_FILE" ]; then
  echo "FAIL: missing required signature $SIG_FILE" >&2
  exit 1
fi

PUBKEY_PEM="${PUBKEY_ARG:-${RELEASE_PUBKEY_PEM:-}}"
BUNDLE_FILE="$REL_DIR/SHA256SUMS.bundle"
if [ -n "${COSIGN_PUBKEY:-}" ] && command -v cosign >/dev/null 2>&1; then
  if [ -f "$BUNDLE_FILE" ]; then
    cosign verify-blob --key "$COSIGN_PUBKEY" --bundle "$BUNDLE_FILE" "$CHECKSUMS" >/dev/null
  elif [ "$ALLOW_NO_TLOG" -eq 1 ]; then
    cosign verify-blob --key "$COSIGN_PUBKEY" --insecure-ignore-tlog --signature "$SIG_FILE" "$CHECKSUMS" >/dev/null
  else
    echo "FAIL: missing required transparency-log bundle $BUNDLE_FILE (pass --allow-no-tlog to explicitly skip tlog verification)" >&2
    exit 1
  fi
elif [ -n "$PUBKEY_PEM" ] && [ -f "$PUBKEY_PEM" ] && command -v openssl >/dev/null 2>&1; then
  if openssl pkey -pubin -in "$PUBKEY_PEM" -text -noout 2>/dev/null | grep -qi 'ed25519'; then
    openssl pkeyutl -verify -rawin -pubin -inkey "$PUBKEY_PEM" -sigfile "$SIG_FILE" -in "$CHECKSUMS" >/dev/null
  else
    openssl dgst -sha256 -verify "$PUBKEY_PEM" -signature "$SIG_FILE" "$CHECKSUMS" >/dev/null
  fi
else
  echo "FAIL: valid signature verification key/tool required (COSIGN_PUBKEY+cosign or RELEASE_PUBKEY_PEM/arg+openssl)" >&2
  exit 1
fi

EXPECTED_HASH="$(python3 - "$CHECKSUMS" "$TARGET_NAME" <<'PY'
import re, sys
sums_path, target = sys.argv[1], sys.argv[2]
matched = []
with open(sums_path, "r", encoding="utf-8") as f:
    for line in f:
        m = re.match(r"^([0-9a-fA-F]{64})\s+\*?(.+?)\s*$", line)
        if m and m.group(2) == target:
            matched.append(m.group(1).lower())
if len(matched) != 1:
    sys.stderr.write(f"FAIL: expected exactly 1 entry for {target} in {sums_path}, found {len(matched)}\n")
    sys.exit(1)
print(matched[0])
PY
)"

if command -v sha256sum >/dev/null 2>&1; then
  ACTUAL_HASH="$(sha256sum "$TARGET_PATH" | awk '{print tolower($1)}')"
else
  ACTUAL_HASH="$(shasum -a 256 "$TARGET_PATH" | awk '{print tolower($1)}')"
fi

if [ "$ACTUAL_HASH" != "$EXPECTED_HASH" ]; then
  echo "FAIL: SHA-256 mismatch for $TARGET_NAME ($ACTUAL_HASH != $EXPECTED_HASH)" >&2
  exit 1
fi

echo "PASS: verified signature and SHA-256 for $TARGET_NAME"
