#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

echo "==> M4B Stagenet Verification"
if [ -n "${MONERO_STAGENET_RPC:-}" ]; then
  echo "Probing live monero-wallet-rpc at $MONERO_STAGENET_RPC..."
  USER_ARGS=()
  if [ -n "${MONERO_WALLET_RPC_USER:-}" ] && [ -n "${MONERO_WALLET_RPC_PASS:-}" ]; then
    USER_ARGS=(--digest --user "${MONERO_WALLET_RPC_USER}:${MONERO_WALLET_RPC_PASS}")
  fi
  curl -sf "${USER_ARGS[@]}" -X POST "${MONERO_STAGENET_RPC}/json_rpc" \
    -H "Content-Type: application/json" \
    -d '{"jsonrpc":"2.0","id":"1","method":"get_height","params":{}}' | grep -q '"height"'
  curl -sf "${USER_ARGS[@]}" -X POST "${MONERO_STAGENET_RPC}/json_rpc" \
    -H "Content-Type: application/json" \
    -d '{"jsonrpc":"2.0","id":"2","method":"get_balance","params":{"account_index":0}}' | grep -q '"balance"'
  echo "PASS: live stagenet wallet RPC reachable and authenticated"
else
  echo "STATUS: unavailable — MONERO_STAGENET_RPC / synced Monero stagenet daemon is not available on this host."
  echo "Running deterministic Digest HTTP RPC + Cryptonote subaddress + transfer_split/relay_tx contract verification..."
  (cd "$ROOT/server" && go test -count=1 -race -v ./internal/wallet/...)
  echo "PASS (offline RPC contract verified; live stagenet daemon = unavailable)"
fi
