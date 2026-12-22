#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

echo "==> M4B Stagenet Verification"
RPC_URL="${MONERO_WALLET_RPC:-}"
if [ -z "$RPC_URL" ] && [ -n "${MONERO_STAGENET_RPC:-}" ]; then
  echo "NOTE: MONERO_STAGENET_RPC is a legacy alias; prefer MONERO_WALLET_RPC." >&2
  RPC_URL="$MONERO_STAGENET_RPC"
elif [ -z "$RPC_URL" ] && [ -n "${MONERO_STAGENET_RPC_URL:-}" ]; then
  echo "NOTE: MONERO_STAGENET_RPC_URL is a legacy alias; prefer MONERO_WALLET_RPC." >&2
  RPC_URL="$MONERO_STAGENET_RPC_URL"
fi
RPC_URL="${RPC_URL%/}"

if [ -n "$RPC_URL" ]; then
  echo "Probing live monero-wallet-rpc at $RPC_URL..."
  RPC_PASS="${MONERO_WALLET_RPC_PASS:-}"
  if [ -n "${MONERO_WALLET_RPC_PASS_FILE:-}" ]; then
    if [ ! -f "$MONERO_WALLET_RPC_PASS_FILE" ]; then
      echo "ERROR: MONERO_WALLET_RPC_PASS_FILE not found: $MONERO_WALLET_RPC_PASS_FILE" >&2
      exit 1
    fi
    RPC_PASS="$(tr -d '\r\n' < "$MONERO_WALLET_RPC_PASS_FILE")"
  fi
  RPC_USER="$(printf '%s' "${MONERO_WALLET_RPC_USER:-}" | tr -d '\r\n')"
  RPC_PASS="$(printf '%s' "$RPC_PASS" | tr -d '\r\n')"

  CURL_CFG=""
  cleanup_curl_cfg() {
    if [ -n "${CURL_CFG:-}" ] && [ -f "$CURL_CFG" ]; then
      rm -f "$CURL_CFG"
    fi
  }
  trap cleanup_curl_cfg EXIT

  USER_ARGS=()
  if [ -n "$RPC_USER" ] && [ -n "$RPC_PASS" ]; then
    CURL_CFG="$(mktemp)"
    chmod 600 "$CURL_CFG"
    ESC_USER="${RPC_USER//\\/\\\\}"
    ESC_USER="${ESC_USER//\"/\\\"}"
    ESC_PASS="${RPC_PASS//\\/\\\\}"
    ESC_PASS="${ESC_PASS//\"/\\\"}"
    {
      printf 'digest\n'
      printf 'user = "%s:%s"\n' "$ESC_USER" "$ESC_PASS"
    } > "$CURL_CFG"
    USER_ARGS=(-K "$CURL_CFG")
  fi
  curl -sf "${USER_ARGS[@]}" -X POST "${RPC_URL}/json_rpc" \
    -H "Content-Type: application/json" \
    -d '{"jsonrpc":"2.0","id":"1","method":"get_height","params":{}}' | grep -q '"height"'
  curl -sf "${USER_ARGS[@]}" -X POST "${RPC_URL}/json_rpc" \
    -H "Content-Type: application/json" \
    -d '{"jsonrpc":"2.0","id":"2","method":"get_balance","params":{"account_index":0}}' | grep -q '"balance"'
  echo "PASS: live stagenet wallet RPC reachable and authenticated"
else
  echo "STATUS: unavailable — MONERO_WALLET_RPC (or legacy MONERO_STAGENET_RPC / MONERO_STAGENET_RPC_URL) / synced Monero stagenet daemon is not available on this host."
  echo "Running deterministic Digest HTTP RPC + Cryptonote subaddress + transfer_split/relay_tx contract verification..."
  (cd "$ROOT/server" && go test -count=1 -race -v ./internal/wallet/...)
  echo "PASS (offline RPC contract verified; live stagenet daemon = unavailable)"
fi
