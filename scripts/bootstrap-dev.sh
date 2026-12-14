#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

mkdir -p .local/certs
chmod 700 .local .local/certs

rand_hex32() {
  if command -v openssl >/dev/null 2>&1; then
    openssl rand -hex 32
  elif command -v python3 >/dev/null 2>&1; then
    python3 -c 'import secrets; print(secrets.token_hex(32))'
  elif command -v docker >/dev/null 2>&1; then
    docker run --rm alpine:3.21.3@sha256:a8560b36e8b8210634f77d9f7f9efd7ffa463e380b75e2e74aff4511df3ef88c \
      sh -c 'head -c 32 /dev/urandom | od -An -tx1 | tr -d " \n"'
  else
    echo "ERROR: need openssl, python3, or docker to generate dev secrets" >&2
    exit 1
  fi
}

if [ ! -f .local/certs/ca.crt ] || [ ! -f .local/certs/server.crt ] || [ ! -f .local/certs/server.key ]; then
  if command -v openssl >/dev/null 2>&1; then
    TMP_SSL="$(mktemp -d)"
    cat > "$TMP_SSL/ext.cnf" <<'EOF'
basicConstraints=CA:FALSE
keyUsage=digitalSignature,keyEncipherment
extendedKeyUsage=serverAuth
subjectAltName=DNS:localhost,IP:127.0.0.1
EOF
    openssl req -x509 -newkey rsa:2048 -nodes -days 3650 \
      -keyout .local/certs/ca.key -out .local/certs/ca.crt \
      -subj "/CN=Cordova Local Dev CA" >/dev/null 2>&1
    openssl req -newkey rsa:2048 -nodes \
      -keyout .local/certs/server.key -out "$TMP_SSL/server.csr" \
      -subj "/CN=localhost" >/dev/null 2>&1
    openssl x509 -req -in "$TMP_SSL/server.csr" -CA .local/certs/ca.crt -CAkey .local/certs/ca.key -CAcreateserial \
      -out .local/certs/server.crt -days 365 -sha256 -extfile "$TMP_SSL/ext.cnf" >/dev/null 2>&1
    rm -rf "$TMP_SSL"
    chmod 600 .local/certs/ca.key .local/certs/server.key
    chmod 644 .local/certs/ca.crt .local/certs/server.crt
    echo "Generated local dev CA and CA-signed localhost cert in .local/certs/"
  else
    echo "ERROR: openssl is required to generate local dev CA and TLS certificates" >&2
    exit 1
  fi
else
  echo "Keeping existing dev certs in .local/certs/"
fi

if [ ! -f .local/dev.env ]; then
  umask 077
  cat > .local/dev.env <<EOF
# Auto-generated local development configuration (never used in production).
PUBLIC_ORIGIN=https://localhost:8443
MONERO_NETWORK=stagenet
DEV_MODE=1
DEV_INSECURE_COOKIES=0
TOKENIZER_SECRET=$(rand_hex32)
API_KEY_PEPPER=$(rand_hex32)
NODE_SECRET_MASTER_KEY=$(rand_hex32)
EOF
  chmod 600 .local/dev.env
  echo "Generated local dev secrets in .local/dev.env"
else
  echo "Keeping existing .local/dev.env"
fi
