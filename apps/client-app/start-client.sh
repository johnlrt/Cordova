#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PORT="${CORDOVA_CLIENT_PORT:-4173}"

CA_CERT="${CORDOVA_CA_CERT:-}"
if [ -z "$CA_CERT" ]; then
  for cand in \
    "$SCRIPT_DIR/ca.crt" \
    "${XDG_CONFIG_HOME:-$HOME/.config}/cordova-node/ca.crt" \
    "$SCRIPT_DIR/../../.local/certs/ca.crt"; do
    if [ -f "$cand" ]; then
      CA_CERT="$cand"
      break
    fi
  done
fi

echo ""
echo "=================================================================="
echo "  CORDOVA CLIENT APP (PC #3)"
echo "=================================================================="
if [ -n "$CA_CERT" ]; then
  echo "[OK]  Найден CA-сертификат: $CA_CERT"
  export CORDOVA_CA_CERT="$CA_CERT"
else
  echo "[!]   ca.crt не найден рядом с приложением ($SCRIPT_DIR/ca.crt)."
  echo "      Для строгой проверки TLS скопируйте ca.crt с ПК #1 в эту папку."
fi

APP_URL="http://127.0.0.1:${PORT}/"
echo "[OK]  Локальный адрес приложения: $APP_URL"
echo "      Нажмите Ctrl+C для остановки."
echo ""

export CORDOVA_CLIENT_PORT="$PORT"

(
  sleep 1
  if command -v xdg-open >/dev/null 2>&1; then
    xdg-open "$APP_URL" >/dev/null 2>&1 || true
  elif command -v open >/dev/null 2>&1; then
    open "$APP_URL" >/dev/null 2>&1 || true
  fi
) &

if command -v node >/dev/null 2>&1; then
  exec node "$SCRIPT_DIR/proxy-server.js"
elif command -v python3 >/dev/null 2>&1; then
  exec python3 "$SCRIPT_DIR/proxy_server.py"
else
  echo "[ERR] Требуется node или python3 для запуска локального CORS/TLS прокси." >&2
  exit 1
fi
