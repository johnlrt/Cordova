#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd "$SCRIPT_DIR/../.." && pwd)"
cd "$ROOT_DIR"

LOCAL_DIR="$ROOT_DIR/.local"
CERTS_DIR="$LOCAL_DIR/certs"
CA_KEY="$CERTS_DIR/ca.key"
CA_CRT="$CERTS_DIR/ca.crt"
SRV_KEY="$CERTS_DIR/server.key"
SRV_CRT="$CERTS_DIR/server.crt"
DEV_ENV="$LOCAL_DIR/dev.env"

COMPOSE_FILES=(
  -f infra/compose.yaml
  -f infra/compose.dev.yaml
  -f infra/compose.lan.yaml
)

banner() {
  echo ""
  echo "=================================================================="
  echo "  $1"
  echo "=================================================================="
}

check_prereqs() {
  if ! command -v docker >/dev/null 2>&1; then
    echo "[ERR] docker CLI не найден. Установите Docker и повторите." >&2
    exit 1
  fi
  if ! docker compose version >/dev/null 2>&1; then
    echo "[ERR] Требуется Docker Compose v2 ('docker compose')." >&2
    exit 1
  fi
  if ! docker info >/dev/null 2>&1; then
    echo "[ERR] Docker daemon не запущен." >&2
    exit 1
  fi
  for f in infra/compose.yaml infra/compose.dev.yaml infra/compose.lan.yaml; do
    if [ ! -f "$ROOT_DIR/$f" ]; then
      echo "[ERR] Отсутствует обязательный файл: $f" >&2
      exit 1
    fi
  done
}

detect_lan_ip() {
  local ip=""
  if command -v ip >/dev/null 2>&1; then
    ip="$(ip route get 1.1.1.1 2>/dev/null | awk '{for(i=1;i<=NF;i++) if($i=="src") {print $(i+1); exit}}' || true)"
  fi
  if [ -z "$ip" ] && command -v ipconfig >/dev/null 2>&1; then
    ip="$(ipconfig getifaddr en0 2>/dev/null || ipconfig getifaddr en1 2>/dev/null || true)"
  fi
  if [ -z "$ip" ] && command -v hostname >/dev/null 2>&1; then
    ip="$(hostname -I 2>/dev/null | awk '{print $1}' || true)"
  fi
  if [ -z "$ip" ]; then
    ip="127.0.0.1"
  fi
  printf '%s' "$ip"
}

rand_hex32() {
  if command -v openssl >/dev/null 2>&1; then
    openssl rand -hex 32
  elif command -v python3 >/dev/null 2>&1; then
    python3 -c 'import secrets; print(secrets.token_hex(32))'
  else
    docker run --rm alpine:3.25.1@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e \
      sh -c 'head -c 32 /dev/urandom | od -An -tx1 | tr -d " \n"'
  fi
}

cert_has_ip() {
  local cert="$1"
  local target_ip="$2"
  if [ ! -f "$cert" ]; then
    return 1
  fi
  if command -v openssl >/dev/null 2>&1; then
    local txt escaped_ip
    txt="$(openssl x509 -in "$cert" -noout -text 2>/dev/null || true)"
    escaped_ip="$(printf '%s' "$target_ip" | sed 's/[.]/\\./g')"
    printf '%s\n' "$txt" | grep -qE "(^|[^0-9A-Za-z])DNS:localhost([^0-9A-Za-z]|$)" \
      && printf '%s\n' "$txt" | grep -qE "(^|[^0-9A-Za-z])IP Address:${escaped_ip}([^0-9.]|$)"
    return $?
  fi
  return 1
}

ensure_lan_certs() {
  local lan_ip="$1"
  mkdir -p "$CERTS_DIR"
  chmod 755 "$LOCAL_DIR" "$CERTS_DIR"

  local san="DNS:localhost,IP:127.0.0.1"
  if [ "$lan_ip" != "127.0.0.1" ]; then
    san="${san},IP:${lan_ip}"
  fi

  local need_ca=0
  local need_srv=0
  if [ ! -f "$CA_CRT" ] || [ ! -f "$CA_KEY" ]; then
    need_ca=1
    need_srv=1
  elif [ ! -f "$SRV_CRT" ] || [ ! -f "$SRV_KEY" ]; then
    need_srv=1
  elif ! cert_has_ip "$SRV_CRT" "$lan_ip"; then
    echo "[!] Текущий server.crt не содержит LAN IP ($lan_ip) — переподписываем server.crt тем же CA..."
    need_srv=1
  fi

  if [ "$need_ca" -eq 0 ] && [ "$need_srv" -eq 0 ]; then
    echo "[OK] TLS-сертификаты актуальны для SAN: $san"
    return 0
  fi

  if command -v openssl >/dev/null 2>&1; then
    local tmp_dir
    tmp_dir="$(mktemp -d)"
    cat > "$tmp_dir/ca.ext" <<'EOF'
[req]
distinguished_name=dn
x509_extensions=v3_ca
prompt=no
[dn]
CN=Cordova Local Dev CA
[v3_ca]
basicConstraints=critical,CA:TRUE
keyUsage=critical,keyCertSign,cRLSign
subjectKeyIdentifier=hash
EOF
    cat > "$tmp_dir/srv.ext" <<EOF
basicConstraints=CA:FALSE
keyUsage=digitalSignature,keyEncipherment
extendedKeyUsage=serverAuth
subjectAltName=${san}
EOF
    if [ "$need_ca" -eq 1 ]; then
      (
        umask 077
        openssl req -x509 -newkey rsa:2048 -nodes -days 3650 \
          -config "$tmp_dir/ca.ext" -keyout "$CA_KEY" -out "$CA_CRT" >/dev/null 2>&1
      )
      chmod 600 "$CA_KEY"
      chmod 644 "$CA_CRT"
      echo "[OK] Создан локальный Dev CA: $CA_CRT"
    fi
    (
      umask 077
      openssl req -newkey rsa:2048 -nodes \
        -keyout "$SRV_KEY" -out "$tmp_dir/server.csr" -subj "/CN=${lan_ip}" >/dev/null 2>&1
    )
    openssl x509 -req -in "$tmp_dir/server.csr" -CA "$CA_CRT" -CAkey "$CA_KEY" -CAcreateserial \
      -out "$SRV_CRT" -days 365 -sha256 -extfile "$tmp_dir/srv.ext" >/dev/null 2>&1
    rm -rf "$tmp_dir"
    # Dev-only self-signed key readable by non-root nginx uid 101 inside container
    chmod 644 "$SRV_CRT"
    chmod 600 "$SRV_KEY"
    echo "[OK] Подписан server.crt с SAN: $san"
  else
    echo "[!] Локальный openssl не найден — генерируем сертификаты через Docker (alpine)..."
    docker run --rm -v "${CERTS_DIR}:/certs" \
      alpine:3.25.1@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e \
      sh -c '
set -e
umask 077
san="$1"
lan_ip="$2"
need_ca="$3"
apk add --no-cache openssl >/dev/null
cat > /tmp/ca.ext <<EOF
[req]
distinguished_name=dn
x509_extensions=v3_ca
prompt=no
[dn]
CN=Cordova Local Dev CA
[v3_ca]
basicConstraints=critical,CA:TRUE
keyUsage=critical,keyCertSign,cRLSign
subjectKeyIdentifier=hash
EOF
cat > /tmp/srv.ext <<EOF
basicConstraints=CA:FALSE
keyUsage=digitalSignature,keyEncipherment
extendedKeyUsage=serverAuth
subjectAltName=${san}
EOF
if [ "$need_ca" = "1" ]; then
  openssl req -x509 -newkey rsa:2048 -nodes -days 3650 -config /tmp/ca.ext -keyout /certs/ca.key -out /certs/ca.crt >/dev/null 2>&1
fi
openssl req -newkey rsa:2048 -nodes -keyout /certs/server.key -out /tmp/server.csr -subj "/CN=${lan_ip}" >/dev/null 2>&1
openssl x509 -req -in /tmp/server.csr -CA /certs/ca.crt -CAkey /certs/ca.key -CAcreateserial -out /certs/server.crt -days 365 -sha256 -extfile /tmp/srv.ext >/dev/null 2>&1
chmod 644 /certs/ca.crt /certs/server.crt
chmod 600 /certs/ca.key /certs/server.key
' _ "$san" "$lan_ip" "$need_ca"
    echo "[OK] Сертификаты обновлены для SAN: $san"
  fi
}

ensure_dev_env() {
  mkdir -p "$LOCAL_DIR"
  if [ ! -f "$DEV_ENV" ]; then
    (
      umask 077
      cat > "$DEV_ENV" <<EOF
# Auto-generated local development configuration (never used in production).
# Empty PUBLIC_ORIGIN in DEV_MODE=1 allows both https://localhost:8443 and https://<LAN-IP>:8443.
PUBLIC_ORIGIN=
MONERO_NETWORK=stagenet
DEV_MODE=1
DEV_INSECURE_COOKIES=0
TOKENIZER_SECRET=$(rand_hex32)
API_KEY_PEPPER=$(rand_hex32)
NODE_SECRET_MASTER_KEY=$(rand_hex32)
EOF
    )
    chmod 600 "$DEV_ENV"
    echo "[OK] Создан .local/dev.env (PUBLIC_ORIGIN пустой для LAN + localhost)"
  else
    if grep -Eq '^PUBLIC_ORIGIN=.+' "$DEV_ENV"; then
      local tmp_env
      tmp_env="$(mktemp)"
      sed 's/^PUBLIC_ORIGIN=.*/PUBLIC_ORIGIN=/' "$DEV_ENV" > "$tmp_env"
      mv "$tmp_env" "$DEV_ENV"
      chmod 600 "$DEV_ENV"
      echo "[OK] Обновлён .local/dev.env: PUBLIC_ORIGIN очищен для LAN + localhost (секреты сохранены)"
    else
      echo "[OK] Используется существующий .local/dev.env"
    fi
  fi
}

lan_compose() {
  docker compose --env-file "$DEV_ENV" "${COMPOSE_FILES[@]}" "$@"
}

show_status() {
  local ip
  ip="$(detect_lan_ip)"
  banner "CORDOVA SERVER (PC #1) — СТАТУС И АДРЕСА"
  echo ""
  echo "  ГЛАВНЫЙ АДРЕС ДЛЯ ПК #2 И ПК #3 (Wi-Fi / LAN):"
  echo "    >>>  https://${ip}:8443  <<<"
  echo ""
  echo "  Локально:      https://localhost:8443"
  echo "  CA-сертификат (скопируйте на ПК #2 и ПК #3):"
  echo "    $CA_CRT"
  echo ""
  if [ -f "$DEV_ENV" ]; then
    lan_compose ps -a --format 'table {{.Service}}\t{{.State}}\t{{.Status}}\t{{.Ports}}' || true
  else
    echo "[!] Стек ещё не инициализирован (.local/dev.env отсутствует)."
  fi
}

start_server() {
  banner "ЗАПУСК CORDOVA SERVER (LAN + DEV_MODE=1)"
  local ip
  ip="$(detect_lan_ip)"
  echo "[OK] Обнаружен LAN IPv4: $ip"
  ensure_lan_certs "$ip"
  ensure_dev_env
  lan_compose config -q
  lan_compose up -d --build --wait
  lan_compose restart nginx >/dev/null 2>&1 || true
  echo "[OK] Стек Cordova запущен и готов к работе!"
  show_status
}

stop_server() {
  banner "ОСТАНОВКА CORDOVA SERVER"
  if [ ! -f "$DEV_ENV" ]; then
    echo "[!] .local/dev.env не найден."
    return 0
  fi
  lan_compose down
  echo "[OK] Сервисы остановлены (volumes и .local/ сохранены)."
}

open_dashboard() {
  local ip url
  ip="$(detect_lan_ip)"
  url="https://${ip}:8443"
  echo "Открываю дашборд: $url"
  if command -v xdg-open >/dev/null 2>&1; then
    xdg-open "$url" >/dev/null 2>&1 &
  elif command -v open >/dev/null 2>&1; then
    open "$url" >/dev/null 2>&1 &
  else
    echo "Откройте вручную в браузере: $url"
  fi
}

show_logs() {
  if [ ! -f "$DEV_ENV" ]; then
    echo "[!] Сначала запустите сервер."
    return 0
  fi
  read -r -p "Сервис [Enter = все, либо server/nginx/tokenizer/redis/kafka]: " svc
  echo "Логи (Ctrl+C для возврата в меню)..."
  if [ -n "$svc" ]; then
    lan_compose logs -f --tail=100 "$svc" || true
  else
    lan_compose logs -f --tail=100 || true
  fi
}

check_prereqs
show_status

while true; do
  echo ""
  echo "----------------------- МЕНЮ СЕРВЕРА (PC #1) -----------------------"
  echo "  [1] Запустить / Перезапустить сервер (обновить LAN-сертификат + up)"
  echo "  [2] Показать статус сервисов, LAN IP и путь к ca.crt"
  echo "  [3] Открыть дашборд Cordova в браузере"
  echo "  [4] Показать логи сервисов"
  echo "  [5] Остановить сервер (сохраняет данные)"
  echo "  [0] Выход"
  echo "--------------------------------------------------------------------"
  read -r -p "Выберите действие [1-5, 0]: " choice
  case "$choice" in
    1) start_server ;;
    2) show_status ;;
    3) open_dashboard ;;
    4) show_logs ;;
    5) stop_server ;;
    0) break ;;
    *) echo "[!] Неизвестный пункт: $choice" ;;
  esac
done
