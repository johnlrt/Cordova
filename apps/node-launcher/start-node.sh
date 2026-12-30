#!/usr/bin/env bash
set -euo pipefail

DEV_ALLOW_UNVERIFIED_PROMPT=0
DEV_INSECURE_TRANSPORT=0
while [ "$#" -gt 0 ]; do
  case "$1" in
    --dev-allow-unverified-prompt)
      DEV_ALLOW_UNVERIFIED_PROMPT=1
      ;;
    --dev-insecure-transport)
      DEV_INSECURE_TRANSPORT=1
      ;;
    -h|--help)
      echo "Usage: $0 [--dev-allow-unverified-prompt] [--dev-insecure-transport]"
      exit 0
      ;;
    *)
      echo "[ERR] Unknown argument: $1" >&2
      exit 1
      ;;
  esac
  shift
done

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT=""
if [ -f "$SCRIPT_DIR/../../node/Cargo.toml" ]; then
  REPO_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"
fi

CONFIG_BASE="${XDG_CONFIG_HOME:-$HOME/.config}/cordova-node"
STATE_FILE="$CONFIG_BASE/node-launcher.env"
WARN_VRAM_BYTES=$((3758096384)) # 3.5 GiB
DEFAULT_MODEL_ID="cordova-chat-small-v1"

banner() {
  echo ""
  echo "=================================================================="
  echo "  $1"
  echo "=================================================================="
}

normalize_url() {
  local raw="$1"
  raw="$(printf '%s' "$raw" | sed 's/^[[:space:]]*//; s/[[:space:]]*$//; s/^"//; s/"$//; s:/*$::')"
  if [ -z "$raw" ]; then
    printf ''
    return
  fi
  if [[ "$raw" != http://* && "$raw" != https://* ]]; then
    if [[ "$raw" == *:* ]]; then
      raw="https://${raw}"
    else
      raw="https://${raw}:8443"
    fi
  fi
  printf '%s' "$raw"
}

find_node_bin() {
  local cands=()
  [ -n "${CORDOVA_NODE_BIN:-}" ] && cands+=("$CORDOVA_NODE_BIN")
  cands+=("$SCRIPT_DIR/cordova-node")
  if [ -n "$REPO_ROOT" ]; then
    cands+=(
      "$REPO_ROOT/release/node/cordova-node"
      "$REPO_ROOT/node/target/release/cordova-node"
      "$REPO_ROOT/node/target/debug/cordova-node"
    )
  fi
  for p in "${cands[@]}"; do
    if [ -x "$p" ]; then
      printf '%s' "$p"
      return 0
    fi
  done
  if command -v cordova-node >/dev/null 2>&1; then
    command -v cordova-node
    return 0
  fi
  return 1
}

find_llama_bin() {
  local saved="${1:-}"
  local cands=()
  [ -n "${LLAMA_SERVER_BIN:-}" ] && cands+=("$LLAMA_SERVER_BIN")
  [ -n "$saved" ] && cands+=("$saved")
  cands+=("$SCRIPT_DIR/llama-server" "$SCRIPT_DIR/llama/llama-server" "$SCRIPT_DIR/models/llama-server")
  if [ -n "$REPO_ROOT" ]; then
    cands+=("$REPO_ROOT/release/node/llama-server" "$REPO_ROOT/models/llama-server" "$REPO_ROOT/llama-server")
  fi
  for p in "${cands[@]}"; do
    if [ -x "$p" ]; then
      printf '%s' "$p"
      return 0
    fi
  done
  if command -v llama-server >/dev/null 2>&1; then
    command -v llama-server
    return 0
  fi
  return 1
}

find_ca_cert() {
  local saved="${1:-}"
  local cands=()
  [ -n "${CORDOVA_CA_CERT:-}" ] && cands+=("$CORDOVA_CA_CERT")
  [ -n "$saved" ] && cands+=("$saved")
  cands+=("$SCRIPT_DIR/ca.crt" "$CONFIG_BASE/ca.crt")
  if [ -n "$REPO_ROOT" ]; then
    cands+=("$REPO_ROOT/.local/certs/ca.crt")
  fi
  for p in "${cands[@]}"; do
    if [ -f "$p" ]; then
      printf '%s' "$p"
      return 0
    fi
  done
  return 1
}

file_size_bytes() {
  local f="$1"
  if stat -c%s "$f" >/dev/null 2>&1; then
    stat -c%s "$f"
  else
    stat -f%z "$f"
  fi
}

format_size() {
  local bytes="$1"
  awk -v b="$bytes" 'BEGIN {
    if (b >= 1073741824) printf "%.2f GB", b / 1073741824.0;
    else printf "%.0f MB", b / 1048576.0;
  }'
}

SAVED_SERVER_URL=""
SAVED_NODE_NAME="$(hostname 2>/dev/null || echo 'gpu-node')"
SAVED_CA_CERT=""
SAVED_LLAMA_BIN=""
SAVED_MODEL_ID="$DEFAULT_MODEL_ID"

load_state() {
  [ -f "$STATE_FILE" ] || return 0
  local line key val
  while IFS= read -r line || [ -n "$line" ]; do
    line="${line%$'\r'}"
    case "$line" in
      ''|'#'*) continue ;;
      *=*)
        key="${line%%=*}"
        val="${line#*=}"
        ;;
      *) continue ;;
    esac
    case "$key" in
      SAVED_SERVER_URL) SAVED_SERVER_URL="$val" ;;
      SAVED_NODE_NAME)  SAVED_NODE_NAME="$val" ;;
      SAVED_CA_CERT)    SAVED_CA_CERT="$val" ;;
      SAVED_LLAMA_BIN)  SAVED_LLAMA_BIN="$val" ;;
      SAVED_MODEL_ID)   SAVED_MODEL_ID="$val" ;;
    esac
  done < "$STATE_FILE"
}

load_state

save_state() {
  mkdir -p "$CONFIG_BASE"
  (
    umask 077
    cat > "$STATE_FILE" <<EOF
SAVED_SERVER_URL=${SERVER_URL}
SAVED_NODE_NAME=${NODE_NAME}
SAVED_CA_CERT=${CA_CERT}
SAVED_LLAMA_BIN=${LLAMA_BIN}
SAVED_MODEL_ID=${CATALOG_MODEL}
EOF
  )
  chmod 600 "$STATE_FILE" 2>/dev/null || true
}

banner "CORDOVA NODE LAUNCHER (PC #2 — RTX 3050 4 GB VRAM)"

if command -v nvidia-smi >/dev/null 2>&1; then
  GPU_LINE="$(nvidia-smi --query-gpu=name,memory.total,driver_version --format=csv,noheader 2>/dev/null | head -n 1 || true)"
  [ -n "$GPU_LINE" ] && echo "[OK]  Обнаружен GPU: $GPU_LINE"
else
  echo "[!]   nvidia-smi не найден — проверьте драйвер GPU или используйте Plan B (mock)."
fi

NODE_BIN="$(find_node_bin || true)"
if [ -z "$NODE_BIN" ]; then
  echo "[ERR] cordova-node не найден. Соберите: cd node && cargo build --release --locked -p cordova-node" >&2
  exit 1
fi
echo "[OK]  Найден cordova-node: $NODE_BIN"

DEFAULT_PROMPT="${SAVED_SERVER_URL:-https://192.168.43.1:8443}"
read -r -p "IP или URL сервера Cordova (PC #1) [Enter = ${DEFAULT_PROMPT}]: " RAW_URL
if [ -z "$RAW_URL" ]; then
  SERVER_URL="$DEFAULT_PROMPT"
else
  SERVER_URL="$(normalize_url "$RAW_URL")"
fi
ALLOW_INSECURE=0
if [[ "$SERVER_URL" == http://* ]]; then
  if [ "$DEV_INSECURE_TRANSPORT" -eq 1 ]; then
    ALLOW_INSECURE=1
    echo "[!]   ВНИМАНИЕ: используется незашифрованный http:// (разрешено флагом --dev-insecure-transport)."
  else
    echo "[!]   ВНИМАНИЕ: $SERVER_URL использует незашифрованный HTTP (передача токенов без TLS)."
    read -r -p "Всё равно разрешить небезопасный HTTP (--dev-insecure-transport)? [y/N]: " CONFIRM_HTTP
    if [[ "$CONFIRM_HTTP" =~ ^[YyДд]$ ]]; then
      ALLOW_INSECURE=1
    else
      echo "[ERR] Отказ: http:// отклонён по умолчанию. Используйте https:// или передайте --dev-insecure-transport." >&2
      exit 1
    fi
  fi
fi
echo "[OK]  Сервер: $SERVER_URL"

CA_CERT="$(find_ca_cert "$SAVED_CA_CERT" || true)"
if [ "$ALLOW_INSECURE" -eq 0 ]; then
  if [ -n "$CA_CERT" ]; then
    echo "[OK]  Найден CA-сертификат: $CA_CERT"
  else
    echo "[!]   ca.crt не найден рядом со скриптом ($SCRIPT_DIR/ca.crt)."
    read -r -p "Путь к ca.crt (или Enter для системного TLS): " CA_INPUT
    if [ -n "$CA_INPUT" ]; then
      if [ ! -f "$CA_INPUT" ]; then
        echo "[ERR] Файл не найден: $CA_INPUT" >&2
        exit 1
      fi
      CA_CERT="$CA_INPUT"
    fi
  fi
fi

NODE_NAME="$SAVED_NODE_NAME"
LLAMA_BIN="$SAVED_LLAMA_BIN"
CATALOG_MODEL="${SAVED_MODEL_ID:-$DEFAULT_MODEL_ID}"
save_state

echo ""
echo "Выберите режим работы ноды:"
echo "  [1] Реальный GPU (llama-server + .gguf на RTX 3050 4 GB VRAM)"
echo "  [2] Запасной режим / Plan B (mock backend — без GPU и без GGUF)"
read -r -p "Режим [Enter = 1]: " MODE_CHOICE
MODE_CHOICE="${MODE_CHOICE:-1}"

SELECTED_MODE="llama"
SELECTED_GGUF=""

if [ "$MODE_CHOICE" = "2" ]; then
  SELECTED_MODE="mock"
  echo "[!]   Выбран Plan B: mock backend."
else
  LLAMA_BIN="$(find_llama_bin "$SAVED_LLAMA_BIN" || true)"
  if [ -z "$LLAMA_BIN" ]; then
    read -r -p "Путь к llama-server (или 'mock' для Plan B): " IN_BIN
    if [ "$IN_BIN" = "mock" ]; then
      SELECTED_MODE="mock"
    elif [ -x "$IN_BIN" ]; then
      LLAMA_BIN="$IN_BIN"
    else
      echo "[ERR] llama-server не найден или не исполняемый: $IN_BIN" >&2
      exit 1
    fi
  fi
fi

if [ "$SELECTED_MODE" = "llama" ]; then
  echo "[OK]  Найден llama-server: $LLAMA_BIN"
  save_state

  MODEL_PATHS=()
  MODEL_LABELS=()
  MODEL_SOURCES=()
  MODEL_BYTES=()

  add_model() {
    local p="$1" label="$2" src="$3"
    [ -f "$p" ] || return 0
    for existing in "${MODEL_PATHS[@]:-}"; do
      [ "$existing" = "$p" ] && return 0
    done
    local sz
    sz="$(file_size_bytes "$p")"
    MODEL_PATHS+=("$p")
    MODEL_LABELS+=("$label")
    MODEL_SOURCES+=("$src")
    MODEL_BYTES+=("$sz")
  }

  SCAN_DIRS=("$SCRIPT_DIR/models" "$SCRIPT_DIR" "$HOME/.cache/cordova-node/models")
  [ -n "$REPO_ROOT" ] && SCAN_DIRS+=("$REPO_ROOT/models")
  for d in "${SCAN_DIRS[@]}"; do
    if [ -d "$d" ]; then
      while IFS= read -r f; do
        [ -n "$f" ] && add_model "$f" "$(basename "$f")" "models/"
      done < <(find "$d" -maxdepth 3 -type f -name '*.gguf' 2>/dev/null)
    fi
  done

  if command -v ollama >/dev/null 2>&1; then
    while IFS= read -r mname; do
      [ -z "$mname" ] && continue
      [ "$mname" = "NAME" ] && continue
      mf_path="$(ollama show "$mname" --modelfile 2>/dev/null | awk 'toupper($1)=="FROM"{$1=""; sub(/^[ \t]+/,""); gsub(/^"|"$|^'\''|'\''$/,""); print; exit}' || true)"
      [ -n "$mf_path" ] && add_model "$mf_path" "$mname" "ollama"
    done < <(ollama list 2>/dev/null | awk '{print $1}')
  fi

  if [ "${#MODEL_PATHS[@]}" -gt 0 ]; then
    echo ""
    echo "Доступные модели .gguf:"
    for i in "${!MODEL_PATHS[@]}"; do
      sz="${MODEL_BYTES[$i]}"
      sz_fmt="$(format_size "$sz")"
      warn=""
      if [ "$sz" -gt "$WARN_VRAM_BYTES" ]; then
        warn="  [!] > 3.5 GB — риск OOM на RTX 3050 4 GB VRAM!"
      fi
      echo "  [$((i + 1))] ${MODEL_LABELS[$i]} (${sz_fmt}, ${MODEL_SOURCES[$i]})${warn}"
    done
    echo "  [0] Указать путь к .gguf вручную"
    read -r -p "Выберите модель [Enter = 1]: " MSEL
    MSEL="${MSEL:-1}"
    if [[ "$MSEL" =~ ^[0-9]+$ ]] && [ "$MSEL" -ge 1 ] && [ "$MSEL" -le "${#MODEL_PATHS[@]}" ]; then
      idx=$((MSEL - 1))
      SELECTED_GGUF="${MODEL_PATHS[$idx]}"
      if [ "${MODEL_BYTES[$idx]}" -gt "$WARN_VRAM_BYTES" ]; then
        echo "[!]   ВНИМАНИЕ: модель > 3.5 GB — возможен OOM или сброс на CPU на RTX 3050 4 GB VRAM."
      fi
    else
      read -r -p "Путь к файлу .gguf: " SELECTED_GGUF
    fi
  else
    echo "[!]   В models/ и Ollama не найдено .gguf файлов."
    read -r -p "Путь к .gguf (или 'mock' для Plan B): " IN_GGUF
    if [ "$IN_GGUF" = "mock" ]; then
      SELECTED_MODE="mock"
    else
      SELECTED_GGUF="$IN_GGUF"
    fi
  fi

  if [ "$SELECTED_MODE" = "llama" ] && [ ! -f "$SELECTED_GGUF" ]; then
    echo "[ERR] Файл модели не найден: $SELECTED_GGUF" >&2
    exit 1
  fi
fi

# Check enrollment status
STATUS_OUT="$("$NODE_BIN" status 2>&1 || true)"
NEED_LOGIN=0
if echo "$STATUS_OUT" | grep -q "Enrolled node_id="; then
  ENROLLED_SRV="$(echo "$STATUS_OUT" | sed -n 's/.*server=\([^ ]*\).*/\1/p' | sed 's:/*$::')"
  if [ "$ENROLLED_SRV" != "$SERVER_URL" ]; then
    echo "[!]   Нода привязана к $ENROLLED_SRV, а выбран $SERVER_URL."
    read -r -p "Перепривязать к $SERVER_URL? [Y/n]: " RE
    if [ -z "$RE" ] || [[ "$RE" =~ ^[YyДд] ]]; then
      NEED_LOGIN=1
    fi
  else
    echo "[OK]  $STATUS_OUT"
  fi
else
  echo "[!]   Нода ещё не привязана к серверу."
  NEED_LOGIN=1
fi

if [ "$NEED_LOGIN" -eq 1 ]; then
  read -r -p "Имя ноды в дашборде [Enter = ${NODE_NAME}]: " IN_NAME
  [ -n "$IN_NAME" ] && NODE_NAME="$IN_NAME"
  save_state

  LOGIN_ARGS=()
  [ -n "$CA_CERT" ] && LOGIN_ARGS+=(--ca-cert "$CA_CERT")
  [ "$ALLOW_INSECURE" -eq 1 ] && LOGIN_ARGS+=(--dev-insecure-transport)
  LOGIN_ARGS+=(login --server "$SERVER_URL" --name "$NODE_NAME")

  banner "ПРИВЯЗКА НОДЫ К СЕРВЕРУ (DEVICE-CODE LOGIN)"
  "$NODE_BIN" "${LOGIN_ARGS[@]}" 2>&1 | while IFS= read -r line; do
    if [[ "$line" =~ enter\ code:\ ([A-Za-z0-9-]+) ]]; then
      code="${BASH_REMATCH[1]}"
      echo ""
      echo "  ############################################################"
      echo "  #   КОД ПРИВЯЗКИ НОДЫ:    ${code}"
      echo "  ############################################################"
      echo "  Откройте: ${SERVER_URL}/dashboard/nodes"
      echo ""
    else
      echo "$line"
    fi
  done
fi

ENABLE_UNVERIFIED_PROMPT="$DEV_ALLOW_UNVERIFIED_PROMPT"
if [ "$ENABLE_UNVERIFIED_PROMPT" -eq 0 ]; then
  read -r -p "Разрешить непроверенные промпты (--dev-allow-unverified-prompt)? Только для локальной отладки [y/N]: " CONFIRM_DEV
  if [[ "$CONFIRM_DEV" =~ ^[YyДд]$ ]]; then
    ENABLE_UNVERIFIED_PROMPT=1
  fi
fi

export CORDOVA_LOG_LEVEL=info
export CORDOVA_MAX_CONCURRENCY=1
export LLAMA_ARG_N_GPU_LAYERS=99
[ -n "$CA_CERT" ] && export CORDOVA_CA_CERT="$CA_CERT"
if [ "$ALLOW_INSECURE" -eq 1 ]; then
  export CORDOVA_DEV_INSECURE_TRANSPORT=1
else
  unset CORDOVA_DEV_INSECURE_TRANSPORT
fi
if [ "$ENABLE_UNVERIFIED_PROMPT" -eq 1 ]; then
  export CORDOVA_DEV_ALLOW_UNVERIFIED_PROMPT=1
else
  unset CORDOVA_DEV_ALLOW_UNVERIFIED_PROMPT
fi

RUN_ARGS=()
[ -n "$CA_CERT" ] && RUN_ARGS+=(--ca-cert "$CA_CERT")
[ "$ALLOW_INSECURE" -eq 1 ] && RUN_ARGS+=(--dev-insecure-transport)
RUN_ARGS+=(--max-concurrency 1 --log-level info run)

if [ "$SELECTED_MODE" = "llama" ]; then
  RUN_ARGS+=(
    --backend llama
    --llama-bin "$LLAMA_BIN"
    --llama-model "$SELECTED_GGUF"
    --llama-port 8081
    --llama-ready-timeout-secs 90
    --model "$CATALOG_MODEL"
  )
else
  RUN_ARGS+=(
    --backend mock
    --model "$CATALOG_MODEL"
  )
fi
[ "$ENABLE_UNVERIFIED_PROMPT" -eq 1 ] && RUN_ARGS+=(--dev-allow-unverified-prompt)

banner "ЗАПУСК CORDOVA NODE — ЖИВЫЕ ЛОГИ (Ctrl+C ДЛЯ ОСТАНОВКИ)"
echo "  Режим:         $SELECTED_MODE"
echo "  Сервер:        $SERVER_URL"
echo "  Catalog Model: $CATALOG_MODEL"
[ -n "$SELECTED_GGUF" ] && echo "  GGUF файл:     $SELECTED_GGUF"
[ "$ENABLE_UNVERIFIED_PROMPT" -eq 1 ] && echo "  Dev-флаг:      --dev-allow-unverified-prompt (явно включён)"
[ "$ALLOW_INSECURE" -eq 1 ] && echo "  Транспорт:     --dev-insecure-transport (явно включён)"
echo "=================================================================="
echo ""

exec "$NODE_BIN" "${RUN_ARGS[@]}"
