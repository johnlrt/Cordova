#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

echo "==> [1/3] Frontend TypeScript/Svelte check, ESLint, unit tests & production build"
(cd "$ROOT/frontend" && npm run check && npm run lint && npm test && npm run build)

echo "==> [2/3] Building cordova-server for browser edge qualification"
(cd "$ROOT/server" && go build -o bin/cordova-server ./cmd/cordova-server)

echo "==> [3/3] Running Playwright + Axe WCAG 2.2 AA browser suite over nginx TLS (Chromium)"
bash "$ROOT/scripts/test-browser-edge.sh"

CACHE_DIR="${PLAYWRIGHT_BROWSERS_PATH:-$HOME/.cache/ms-playwright}"
FF_COUNT="$(find "$CACHE_DIR" -maxdepth 1 -name 'firefox-*' 2>/dev/null | wc -l || echo 0)"
WK_COUNT="$(find "$CACHE_DIR" -maxdepth 1 -name 'webkit-*' 2>/dev/null | wc -l || echo 0)"
if grep -q "firefox" "$ROOT/frontend/playwright.config.ts" 2>/dev/null && [ "$FF_COUNT" -gt 0 ] && [ "$WK_COUNT" -gt 0 ]; then
  (cd "$ROOT/frontend" && BASE_URL="https://127.0.0.1:8443" npx playwright test --project=firefox --project=webkit)
else
  echo "STATUS: unavailable — Firefox/WebKit Playwright browser suites are unavailable on this VM (Chromium WCAG 2.2 AA suite PASSED)."
fi

echo "==> test-product PASSED"
