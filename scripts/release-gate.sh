#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

echo "=================================================================="
echo "Cordova Full Release Qualification Gate (M0-M6)"
echo "=================================================================="

declare -a GATE_RESULTS=()

run_gate() {
  local name="$1"
  shift
  echo
  echo ">>> Running gate: $name ($*)"
  if "$@"; then
    GATE_RESULTS+=("PASS | $name")
  else
    GATE_RESULTS+=("FAIL | $name")
    return 1
  fi
}

run_gate "config-check" make config-check
run_gate "contracts-check" make contracts-check
run_gate "network-check" make network-check
run_gate "unit-tests-and-lints" make test
run_gate "test-tokenizer-parity" make test-tokenizer-parity
run_gate "test-node-transport" make test-node-transport
run_gate "test-model-runner" make test-model-runner
run_gate "test-node-privacy" make test-node-privacy
run_gate "test-node-routing" make test-node-routing
run_gate "test-ledger-recovery" make test-ledger-recovery
run_gate "test-rank-fraud" make test-rank-fraud
run_gate "test-payment-faults" make test-payment-faults
run_gate "test-payments-stagenet" make test-payments-stagenet
run_gate "restore-drill" make restore-drill
run_gate "test-edge" make test-edge
run_gate "test-product" make test-product
run_gate "test-privacy" make test-privacy
run_gate "load-pilot" make load-pilot
run_gate "test-adversarial" make test-adversarial

echo
echo "=================================================================="
echo "External / Host Capability Honest Inventory"
echo "=================================================================="
GOPATH_BIN=""
if command -v go >/dev/null 2>&1; then
  GOPATH_DIR="$(go env GOPATH 2>/dev/null || true)"
  if [ -n "$GOPATH_DIR" ]; then
    GOPATH_BIN="$GOPATH_DIR/bin"
  fi
fi
TOOL_PATH="$PATH"
for candidate in "$GOPATH_BIN" "${CARGO_HOME:-$HOME/.cargo}/bin" "$HOME/.cargo/bin" "/opt/cargo/bin"; do
  if [ -n "$candidate" ] && [ -d "$candidate" ]; then
    TOOL_PATH="$TOOL_PATH:$candidate"
  fi
done
DOCKER_READY=0
if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then
  DOCKER_READY=1
fi
for tool in restic shellcheck hadolint actionlint gosec govulncheck trivy cosign syft cargo-audit; do
  if PATH="$TOOL_PATH" command -v "$tool" >/dev/null 2>&1; then
    echo "TOOL PRESENT: $tool"
  elif [ "$DOCKER_READY" -eq 1 ] && { [ "$tool" = "restic" ] || [ "$tool" = "hadolint" ] || [ "$tool" = "trivy" ]; }; then
    echo "TOOL PRESENT: $tool (Docker)"
  else
    echo "UNAVAILABLE (CI-only / not installed on VM): $tool"
  fi
done
RPC_URL="${MONERO_WALLET_RPC:-${MONERO_STAGENET_RPC:-${MONERO_STAGENET_RPC_URL:-}}}"
if [ -z "$RPC_URL" ]; then
  echo "UNAVAILABLE: live synced Monero stagenet daemon (offline RPC contract verified)"
fi
GGUF_PATH="${CORDOVA_TEST_GGUF:-${CORDOVA_LIVE_GGUF:-${LLAMA_MODEL_GGUF:-}}}"
if [ -z "$GGUF_PATH" ]; then
  echo "UNAVAILABLE: live Qwen2.5-1.5B GGUF weights / llama-server / GPU hardware (hermetic fake runner verified)"
fi
if [ "${LOAD_DURATION:-15s}" != "3600s" ]; then
  echo "UNAVAILABLE: full 1-hour sustained pilot soak (executed shortened soak LOAD_DURATION=${LOAD_DURATION:-15s})"
fi
PW_ENGINES=()
PW_MISSING=()
for engine in chromium firefox webkit; do
  pw_found=0
  for dir in "${PLAYWRIGHT_BROWSERS_PATH:-}" "$HOME/.cache/ms-playwright" "/opt/ms-playwright"; do
    if [ -z "$dir" ] || [ ! -d "$dir" ]; then
      continue
    fi
    if compgen -G "$dir/${engine}-*" >/dev/null; then
      pw_found=1
      break
    fi
  done
  if [ "$pw_found" -eq 1 ]; then
    PW_ENGINES+=("$engine")
  else
    PW_MISSING+=("$engine")
  fi
done
if [ "${#PW_MISSING[@]}" -eq 0 ]; then
  echo "BROWSERS PRESENT (Playwright): ${PW_ENGINES[*]}"
else
  echo "UNAVAILABLE: Playwright ${PW_MISSING[*]} (executed ${PW_ENGINES[*]:-none} Linux)"
fi
echo "UNAVAILABLE: Windows x86_64 & macOS hosts (executed Linux x86_64 + CI matrix)"

echo
echo "=================================================================="
echo "Release Gate Summary"
echo "=================================================================="
for r in "${GATE_RESULTS[@]}"; do
  echo "  $r"
done
echo "==> ALL RUNNABLE GATES PASSED"
