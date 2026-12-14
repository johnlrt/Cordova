#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

python3 scripts/contracts_gen.py --check

if command -v go >/dev/null 2>&1; then
  (cd contracts/generated/go && go test ./...)
fi
if command -v cargo >/dev/null 2>&1; then
  (
    cd contracts/generated/rust
    if ! cargo test --offline 2>/dev/null; then
      cargo test
    fi
  )
fi
