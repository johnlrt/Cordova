#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

bash scripts/bootstrap-dev.sh
set -a
# shellcheck source=/dev/null
. ./.local/dev.env
set +a

TMP="$(mktemp -d)"
NGINX_NAME="cordova-pw-nginx-$$"
cleanup() {
  local rc=$?
  if [ "$rc" -ne 0 ]; then
    if [ -f "$TMP/server.log" ]; then
      echo "=== cordova-server log (tail) ===" >&2
      tail -n 40 "$TMP/server.log" >&2 || true
    fi
    echo "=== nginx container log (tail) ===" >&2
    docker logs --tail 40 "$NGINX_NAME" >&2 || true
  fi
  docker rm -f "$NGINX_NAME" >/dev/null 2>&1 || true
  kill "${SRV_PID:-}" 2>/dev/null || true
  rm -rf "$TMP"
  exit "$rc"
}
trap cleanup EXIT

BIND_IP="$(docker network inspect bridge --format '{{range .IPAM.Config}}{{.Gateway}}{{end}}' 2>/dev/null || true)"
if [ -z "$BIND_IP" ]; then
  BIND_IP="127.0.0.1"
fi
export ADDR="${BIND_IP}:8080"
export SNAP_PATH="$TMP/state.json"
export STATIC_DIR="$ROOT/frontend/build"
export DEV_MODE=1
export DEV_INSECURE_COOKIES=0
export PUBLIC_ORIGIN="https://127.0.0.1:8443"

"$ROOT/server/bin/cordova-server" >"$TMP/server.log" 2>&1 &
SRV_PID=$!

for _ in $(seq 1 40); do
  if curl -sf "http://${BIND_IP}:8080/healthz" >/dev/null; then break; fi
  sleep 0.2
done
curl -sf "http://${BIND_IP}:8080/healthz" >/dev/null

NGINX_IMAGE="cordova-nginx:local-test"
docker build -q -f "$ROOT/infra/Dockerfile.nginx" -t "$NGINX_IMAGE" "$ROOT" >/dev/null
mkdir -p "$TMP/nginx-certs"
chmod 755 "$TMP" "$TMP/nginx-certs"
cp "$ROOT/.local/certs/server.crt" "$ROOT/.local/certs/server.key" "$TMP/nginx-certs/"
chmod 644 "$TMP/nginx-certs/server.crt" "$TMP/nginx-certs/server.key"

MSYS_NO_PATHCONV=1 docker run -d --name "$NGINX_NAME" \
  --read-only \
  --tmpfs /var/cache/nginx:mode=1777 \
  --tmpfs /var/run:mode=1777 \
  --tmpfs /tmp:mode=1777 \
  --add-host=server:host-gateway \
  -p 127.0.0.1:8443:8443 \
  -v "$ROOT/infra/nginx/nginx.conf:/etc/nginx/conf.d/default.conf:ro" \
  -v "$ROOT/infra/nginx/headers.conf:/etc/nginx/headers.conf:ro" \
  -v "$TMP/nginx-certs:/etc/nginx/certs:ro" \
  "$NGINX_IMAGE" >/dev/null

for _ in $(seq 1 40); do
  if curl -sfk "https://127.0.0.1:8443/healthz" >/dev/null; then break; fi
  sleep 0.2
done
curl -sfk "https://127.0.0.1:8443/healthz" >/dev/null

# Wait for Linux IPv6 DAD on the newly created Docker veth/bridge interface(s) to settle.
# Otherwise, DAD completion emits RTM_NEWADDR/RTM_NEWROUTE ~1-2s after `docker run`, and
# Chromium's NetworkChangeNotifierLinux aborts in-flight JS fetches with net::ERR_NETWORK_CHANGED.
if command -v ip >/dev/null 2>&1; then
  for _ in $(seq 1 50); do
    if [ -z "$(ip -6 addr show tentative 2>/dev/null || true)" ]; then
      break
    fi
    sleep 0.1
  done
  sleep 0.2
fi

CACHE_DIR="${PLAYWRIGHT_BROWSERS_PATH:-}"
if [ -z "$CACHE_DIR" ]; then
  if [ -d "$HOME/.cache/ms-playwright" ]; then
    CACHE_DIR="$HOME/.cache/ms-playwright"
  elif [ -d "/opt/ms-playwright" ]; then
    CACHE_DIR="/opt/ms-playwright"
  else
    CACHE_DIR="$HOME/.cache/ms-playwright"
  fi
fi
PW_ARGS=()
if [ -n "${PLAYWRIGHT_PROJECTS:-}" ]; then
  for proj in $PLAYWRIGHT_PROJECTS; do
    PW_ARGS+=("--project=$proj")
  done
else
  PW_ARGS+=("--project=chromium")
  if compgen -G "$CACHE_DIR/firefox-*" >/dev/null; then
    PW_ARGS+=("--project=firefox")
  fi
  if compgen -G "$CACHE_DIR/webkit-*" >/dev/null; then
    PW_ARGS+=("--project=webkit")
  fi
fi

(cd "$ROOT/frontend" && BASE_URL="https://127.0.0.1:8443" npx playwright test "${PW_ARGS[@]}")
