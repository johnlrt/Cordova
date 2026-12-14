#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

(cd "$ROOT/server" && make build >/dev/null)
echo "==> Running adversarial threat-matrix suite (T01-T09, T14)"
(cd "$ROOT/tests/system" && go mod tidy && RUN_ADVERSARIAL=1 \
  go test -count=1 -v -run TestAdversarialThreatMatrix ./...)
echo "==> test-adversarial PASSED"
