#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

TMP="$(mktemp -d)"
NGINX_NAME="cordova-smoke-nginx-$$"
cleanup() {
  local rc=$?
  docker rm -f "$NGINX_NAME" >/dev/null 2>&1 || true
  kill "${SRV_PID:-}" "${NODE_PID:-}" 2>/dev/null || true
  if [ "$rc" -ne 0 ]; then
    for logf in "$TMP/server.log" "$TMP/node.log" "$TMP/login.log"; do
      if [ -s "$logf" ]; then
        echo "=== $(basename "$logf") ===" >&2
        cat "$logf" >&2 || true
      fi
    done
  fi
  rm -rf "$TMP"
  exit "$rc"
}
trap cleanup EXIT

bash scripts/bootstrap-dev.sh
set -a
# shellcheck source=/dev/null
. ./.local/dev.env
set +a

BIND_IP="$(docker network inspect bridge --format '{{range .IPAM.Config}}{{.Gateway}}{{end}}' 2>/dev/null || true)"
if [ -z "$BIND_IP" ]; then
  BIND_IP="127.0.0.1"
fi
export ADDR="${BIND_IP}:8080"
export SNAP_PATH="$TMP/state.json"
export STATIC_DIR="$ROOT/frontend/build"
export DEV_MODE=1
export DEV_PASSTHROUGH_MESSAGES=1
export DEV_INSECURE_COOKIES=0
export PUBLIC_ORIGIN="https://localhost:18444"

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
  -p 127.0.0.1:18444:8443 \
  -v "$ROOT/infra/nginx/nginx.conf:/etc/nginx/conf.d/default.conf:ro" \
  -v "$ROOT/infra/nginx/headers.conf:/etc/nginx/headers.conf:ro" \
  -v "$TMP/nginx-certs:/etc/nginx/certs:ro" \
  "$NGINX_IMAGE" >/dev/null

for _ in $(seq 1 40); do
  if curl -sf --cacert .local/certs/ca.crt "https://localhost:18444/healthz" >/dev/null; then break; fi
  sleep 0.2
done

BASE_URL="https://localhost:18444"
ORIGIN="https://localhost:18444"

# 1. Verify frontend static HTML is served through nginx TLS
HTML=$(curl -sf --cacert .local/certs/ca.crt "$BASE_URL/")
echo "$HTML" | grep -q "Cordova"

# 2. Register user (privacy-v1), deposit, create API key
COOKIE="$TMP/cookies.txt"
REG=$(curl -sf --cacert .local/certs/ca.crt -c "$COOKIE" -X POST "$BASE_URL/api/auth/register" \
  -H "Content-Type: application/json" -H "Origin: $ORIGIN" \
  -d '{"username":"smokeuser","password":"CorrectHorseBatteryStaple1!","privacy_notice_version":"privacy-v1"}')
CSRF=$(node -e "console.log(JSON.parse(process.argv[1]).csrf_token)" "$REG")

curl -sf --cacert .local/certs/ca.crt -b "$COOKIE" -H "Content-Type: application/json" -H "Origin: $ORIGIN" -H "X-CSRF-Token: $CSRF" \
  -X POST "$BASE_URL/api/dev/deposit" \
  -d '{"amount_piconero":"10000000000"}' >/dev/null

KEY_JSON=$(curl -sf --cacert .local/certs/ca.crt -b "$COOKIE" -H "Content-Type: application/json" -H "Origin: $ORIGIN" -H "X-CSRF-Token: $CSRF" \
  -X POST "$BASE_URL/api/keys" \
  -d '{"name":"smoke-key","permissions":["chat:write","models:read","usage:read"],"model_ids":["cordova-chat-small-v1"],"daily_spend_cap_piconero":"10000000000"}')
API_KEY=$(node -e "console.log(JSON.parse(process.argv[1]).secret)" "$KEY_JSON")

# 3. Enroll Rust cordova-node through nginx TLS edge
export CORDOVA_NODE_CONFIG="$TMP/node-config.json"
export CORDOVA_CA_CERT="$ROOT/.local/certs/ca.crt"
"$ROOT/node/target/release/cordova-node" login --server "$BASE_URL" --name "smoke-node" >"$TMP/login.log" 2>&1 &
LOGIN_PID=$!

USER_CODE=""
for _ in $(seq 1 40); do
  if grep -q "enter code:" "$TMP/login.log" 2>/dev/null; then
    USER_CODE=$(sed -n 's/.*enter code: //p' "$TMP/login.log" | tr -d '[:space:]')
    break
  fi
  sleep 0.2
done
[ -n "$USER_CODE" ]

curl -sf --cacert .local/certs/ca.crt -b "$COOKIE" -H "Content-Type: application/json" -H "Origin: $ORIGIN" -H "X-CSRF-Token: $CSRF" \
  -X POST "$BASE_URL/api/nodes/link" \
  -d "{\"user_code\":\"$USER_CODE\",\"name\":\"smoke-node\"}" >/dev/null

wait "$LOGIN_PID"

# 4. Run Rust cordova-node
"$ROOT/node/target/release/cordova-node" run --backend mock --model cordova-chat-small-v1 --dev-allow-unverified-prompt >"$TMP/node.log" 2>&1 &
NODE_PID=$!

# Wait for model to become ready (Bearer key required on /v1/models)
READY=0
for _ in $(seq 1 40); do
  if curl -sf --cacert .local/certs/ca.crt -H "Authorization: Bearer $API_KEY" "$BASE_URL/v1/models" | grep -q '"availability":"ready"'; then
    READY=1
    break
  fi
  sleep 0.2
done
if [ "$READY" -ne 1 ]; then
  echo "=== /v1/models ===" >&2
  curl -sS -i --cacert .local/certs/ca.crt -H "Authorization: Bearer $API_KEY" "$BASE_URL/v1/models" >&2 || true
  echo "" >&2
  echo "=== node.log ===" >&2
  cat "$TMP/node.log" >&2 || true
  echo "=== server.log ===" >&2
  cat "$TMP/server.log" >&2 || true
  echo "=== login.log ===" >&2
  cat "$TMP/login.log" >&2 || true
fi
[ "$READY" -eq 1 ]

# 5. Call OpenAI /v1/chat/completions through nginx TLS (non-stream + stream)
RESP=$(curl -sf --cacert .local/certs/ca.crt -X POST "$BASE_URL/v1/chat/completions" \
  -H "Authorization: Bearer $API_KEY" -H "Content-Type: application/json" \
  -d '{"model":"cordova-chat-small-v1","messages":[{"role":"user","content":"hello"}]}')
echo "$RESP" | grep -q "Hello from Cordova Rust node"

SSE=$(curl -sfN --cacert .local/certs/ca.crt -X POST "$BASE_URL/v1/chat/completions" \
  -H "Authorization: Bearer $API_KEY" -H "Content-Type: application/json" \
  -d '{"model":"cordova-chat-small-v1","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"stream"}]}')
echo "$SSE" | grep -q "data: \[DONE\]"

echo "PASS: M1 full-stack smoke (nginx TLS + Go server + Rust cordova-node + Svelte static build)"
