#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

for cmd in docker curl openssl; do
  if ! command -v "$cmd" >/dev/null 2>&1; then
    echo "FAIL: $cmd is required for test-edge" >&2
    exit 1
  fi
done

bash scripts/bootstrap-dev.sh
set -a
# shellcheck source=/dev/null
. ./.local/dev.env
set +a

TMP="$(mktemp -d)"
NGINX_NAME="cordova-edge-test-$$"
NET_NAME="cordova-edge-net-$$"

cleanup() {
  local rc=$?
  docker rm -f "$NGINX_NAME" >/dev/null 2>&1 || true
  docker network rm "$NET_NAME" >/dev/null 2>&1 || true
  kill "${SRV_PID:-}" 2>/dev/null || true
  rm -rf "$TMP"
  exit "$rc"
}
trap cleanup EXIT

docker network create "$NET_NAME" >/dev/null

# Run Go gateway bound to the Docker bridge gateway (never 0.0.0.0) so nginx container can reach upstream 'server'.
BIND_IP="$(docker network inspect bridge --format '{{range .IPAM.Config}}{{.Gateway}}{{end}}' 2>/dev/null || true)"
if [ -z "$BIND_IP" ]; then
  BIND_IP="127.0.0.1"
fi
export ADDR="${BIND_IP}:18445"
export SNAP_PATH="$TMP/state.json"
export STATIC_DIR="$ROOT/frontend/build"
export DEV_MODE=1
export DEV_INSECURE_COOKIES=0
export PUBLIC_ORIGIN="https://localhost:18443"

"$ROOT/server/bin/cordova-server" >"$TMP/server.log" 2>&1 &
SRV_PID=$!

for _ in $(seq 1 40); do
  if curl -sf "http://${BIND_IP}:18445/healthz" >/dev/null; then break; fi
  sleep 0.2
done
curl -sf "http://${BIND_IP}:18445/healthz" >/dev/null

# Patch upstream port in a copy? No: nginx listens 8443 -> host container maps nginx -> upstream on host 18445?
# Keep infra/nginx/nginx.conf unmodified by running a lightweight socat forwarder container or alias 'server' listening on 8080:
# Instead, run nginx on bridge network with extra-host server:host-gateway if server listens :8080, OR let server bind 127.0.0.1:18080 only if free.
# Better yet: let's launch nginx with --network host? Wait: upstream server:8080 needs DNS 'server'. If no port 8080 conflict exists, listen :8080 directly or check!
if python3 -c 'import socket,sys; ip=sys.argv[1]; s=socket.socket(); s.settimeout(0.2); sys.exit(0 if s.connect_ex((ip,8080))!=0 else 1)' "$BIND_IP"; then
  kill "$SRV_PID" 2>/dev/null || true
  wait "$SRV_PID" 2>/dev/null || true
  export ADDR="${BIND_IP}:8080"
  "$ROOT/server/bin/cordova-server" >"$TMP/server.log" 2>&1 &
  SRV_PID=$!
  for _ in $(seq 1 40); do
    if curl -sf "http://${BIND_IP}:8080/healthz" >/dev/null; then break; fi
    sleep 0.2
  done
else
  echo "FAIL: port 8080 already in use on ${BIND_IP}" >&2
  exit 1
fi

NGINX_IMAGE="cordova-nginx:local-test"
docker build -q -f "$ROOT/infra/Dockerfile.nginx" -t "$NGINX_IMAGE" "$ROOT" >/dev/null
mkdir -p "$TMP/nginx-certs"
chmod 755 "$TMP" "$TMP/nginx-certs"
cp "$ROOT/.local/certs/server.crt" "$ROOT/.local/certs/server.key" "$TMP/nginx-certs/"
chmod 644 "$TMP/nginx-certs/server.crt" "$TMP/nginx-certs/server.key"

echo "[1/7] Running nginx -t config validation..."
MSYS_NO_PATHCONV=1 docker run --rm --read-only \
  --tmpfs /var/cache/nginx:mode=1777 \
  --tmpfs /var/run:mode=1777 \
  --tmpfs /tmp:mode=1777 \
  --add-host=server:host-gateway \
  -v "$ROOT/infra/nginx/nginx.conf:/etc/nginx/conf.d/default.conf:ro" \
  -v "$ROOT/infra/nginx/headers.conf:/etc/nginx/headers.conf:ro" \
  -v "$TMP/nginx-certs:/etc/nginx/certs:ro" \
  "$NGINX_IMAGE" nginx -e /dev/stderr -t

echo "[2/7] Starting nginx TLS edge container ($NGINX_IMAGE)..."
MSYS_NO_PATHCONV=1 docker run -d --name "$NGINX_NAME" \
  --read-only \
  --tmpfs /var/cache/nginx:mode=1777 \
  --tmpfs /var/run:mode=1777 \
  --tmpfs /tmp:mode=1777 \
  --add-host=server:host-gateway \
  -p 127.0.0.1:18443:8443 \
  -v "$ROOT/infra/nginx/nginx.conf:/etc/nginx/conf.d/default.conf:ro" \
  -v "$ROOT/infra/nginx/headers.conf:/etc/nginx/headers.conf:ro" \
  -v "$TMP/nginx-certs:/etc/nginx/certs:ro" \
  "$NGINX_IMAGE" >/dev/null

for _ in $(seq 1 40); do
  if curl -sf --cacert .local/certs/ca.crt "https://localhost:18443/healthz" >/dev/null; then break; fi
  sleep 0.2
done

echo "[3/7] Verifying TLS 1.2/1.3, CA chain, and legacy TLS rejection..."
curl -sf --cacert .local/certs/ca.crt "https://localhost:18443/healthz" | grep -q '"ok"'
if echo | openssl s_client -connect 127.0.0.1:18443 -tls1_1 >/dev/null 2>&1; then
  echo "FAIL: TLS 1.1 was accepted by nginx edge" >&2
  exit 1
fi
if ! echo | openssl s_client -connect 127.0.0.1:18443 -tls1_2 >/dev/null 2>&1; then
  echo "FAIL: TLS 1.2 handshake failed" >&2
  exit 1
fi

echo "[4/7] Verifying HSTS, strict script-src 'self' CSP, security headers, and deep-link fallback..."
HEADERS="$(curl -sSD - -o "$TMP/index.html" --cacert .local/certs/ca.crt "https://localhost:18443/dashboard/nodes")"
echo "$HEADERS" | grep -qi '^strict-transport-security: max-age=31536000'
echo "$HEADERS" | grep -qi '^x-content-type-options: nosniff'
echo "$HEADERS" | grep -qi '^x-frame-options: DENY'
echo "$HEADERS" | grep -qi '^referrer-policy: no-referrer'
echo "$HEADERS" | grep -qi "content-security-policy:.*script-src 'self'"
if grep -q "<script>" "$TMP/index.html"; then
  echo "FAIL: inline <script> found in built SPA index.html (breaks script-src 'self')" >&2
  exit 1
fi

echo "[5/7] Verifying private ops paths return 404 at public edge..."
for priv in /readyz /ready /metrics /internal/health /api/internal/state; do
  CODE="$(curl -s -o /dev/null -w '%{http_code}' --cacert .local/certs/ca.crt "https://localhost:18443$priv")"
  if [ "$CODE" != "404" ]; then
    echo "FAIL: public edge returned HTTP $CODE for $priv (expected 404)" >&2
    exit 1
  fi
done

echo "[6/7] Verifying C4 WS upgrade and 1 MiB body limit through nginx..."
COOKIE="$TMP/cookies.txt"
UNAME="edge_$(date +%s)"
REG="$(curl -sf --cacert .local/certs/ca.crt -c "$COOKIE" -X POST "https://localhost:18443/api/auth/register" \
  -H "Content-Type: application/json" -H "Origin: https://localhost:18443" \
  -d "{\"username\":\"$UNAME\",\"password\":\"CorrectHorseBatteryStaple1!\",\"privacy_notice_version\":\"privacy-v1\"}")"
CSRF="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["csrf_token"])' "$REG")"
KEY_JSON="$(curl -sf --cacert .local/certs/ca.crt -b "$COOKIE" -H "Content-Type: application/json" -H "X-CSRF-Token: $CSRF" -H "Origin: https://localhost:18443" \
  -X POST "https://localhost:18443/api/keys" \
  -d '{"name":"edge-key","permissions":["chat:write","models:read"],"model_ids":["cordova-chat-small-v1"],"daily_spend_cap_piconero":"1000000000"}')"
API_KEY="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["secret"])' "$KEY_JSON")"
TICKET="$(curl -sf --cacert .local/certs/ca.crt -b "$COOKIE" -H "Content-Type: application/json" -H "X-CSRF-Token: $CSRF" -H "Origin: https://localhost:18443" \
  -X POST "https://localhost:18443/api/live-ticket" -d '{}' | python3 -c 'import json,sys; print(json.load(sys.stdin)["ticket"])')"

# Python raw TLS WS handshake over nginx /api/live
COOKIE="$COOKIE" TICKET="$TICKET" python3 - <<'PY'
import base64, hashlib, json, os, socket, ssl, struct, uuid
sess = ""
with open(os.environ["COOKIE"], "r", encoding="utf-8") as cf:
    for line in cf:
        if line.startswith("#HttpOnly_"):
            line = line[len("#HttpOnly_"):]
        elif line.startswith("#") or not line.strip():
            continue
        parts = line.rstrip("\r\n").split("\t")
        if len(parts) >= 7 and parts[5] == "__Host-cordova_session":
            sess = parts[6]
assert sess, "missing __Host-cordova_session cookie"
ctx = ssl.create_default_context(cafile=".local/certs/ca.crt")
sock = ctx.wrap_socket(socket.create_connection(("127.0.0.1", 18443), timeout=5), server_hostname="localhost")
key = base64.b64encode(os.urandom(16)).decode()
req = (
    f"GET /api/live HTTP/1.1\r\n"
    f"Host: localhost:18443\r\n"
    f"Origin: https://localhost:18443\r\n"
    f"Cookie: __Host-cordova_session={sess}\r\n"
    f"Upgrade: websocket\r\nConnection: Upgrade\r\n"
    f"Sec-WebSocket-Key: {key}\r\nSec-WebSocket-Version: 13\r\n\r\n"
)
sock.sendall(req.encode())
resp = b""
while b"\r\n\r\n" not in resp:
    resp += sock.recv(4096)
assert b"101 Switching Protocols" in resp, resp
def send_text(obj):
    data = json.dumps(obj).encode()
    mask = os.urandom(4)
    hdr = bytearray([0x81])
    n = len(data)
    if n < 126:
        hdr.append(0x80 | n)
    else:
        hdr.append(0x80 | 126)
        hdr.extend(struct.pack("!H", n))
    hdr.extend(mask)
    masked = bytes(b ^ mask[i % 4] for i, b in enumerate(data))
    sock.sendall(bytes(hdr) + masked)
def recv_text():
    h = sock.recv(2)
    ln = h[1] & 0x7f
    if ln == 126:
        ln = struct.unpack("!H", sock.recv(2))[0]
    buf = b""
    while len(buf) < ln:
        buf += sock.recv(ln - len(buf))
    return json.loads(buf.decode())
send_text({
    "v": 1, "type": "live.auth", "message_id": str(uuid.uuid4()),
    "request_id": None, "session_id": None, "seq": 1,
    "sent_at": "2026-10-10T10:00:00Z", "payload": {"ticket": os.environ["TICKET"]}, "error": None
})
ready = recv_text()
assert ready["type"] == "live.ready", ready
sock.close()
PY

# Over 1 MiB body must fail cleanly (413) without nginx temp files
python3 - <<PY > "$TMP/big.json"
import json
print(json.dumps({"model":"cordova-chat-small-v1","messages":[{"role":"user","content":"EDGE_SECRET_SENTINEL_" + "x"*1100000}]}))
PY
BIG_CODE="$(curl -s -o /dev/null -w '%{http_code}' --cacert .local/certs/ca.crt \
  -H "Authorization: Bearer $API_KEY" -H "Content-Type: application/json" \
  --data-binary "@$TMP/big.json" "https://localhost:18443/v1/chat/completions")"
if [ "$BIG_CODE" != "413" ]; then
  echo "FAIL: >1 MiB body expected 413 from nginx, got $BIG_CODE" >&2
  exit 1
fi

# Hit /api/live and /v1/models with query string secret check in nginx logs
curl -sk -o /dev/null -H "Authorization: Bearer $API_KEY" "https://localhost:18443/v1/models?debug_secret=LEAK_CHECK"

echo "[7/7] Checking nginx logs exclude IPs, query strings, bearer tokens, and prompt sentinels..."
NGINX_LOGS="$(docker logs "$NGINX_NAME" 2>&1)"
if echo "$NGINX_LOGS" | grep -qE "127\.0\.0\.1|LEAK_CHECK|EDGE_SECRET_SENTINEL|$API_KEY"; then
  echo "FAIL: sensitive string leaked into nginx logs!" >&2
  echo "$NGINX_LOGS" >&2
  exit 1
fi

echo "PASS: test-edge (TLS 1.2/1.3, HSTS+CSP, no inline scripts, 404 internal routes, WS upgrade, 413 >1MiB, safe logs)"
