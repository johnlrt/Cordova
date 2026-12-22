# Runbook: Живые Staging-гейты Cordova v1 — Gate 1 (M0 Live GGUF) и Gate 2 (Monero Stagenet)

> **Статус безопасности:** Этот runbook предназначен **только для `stagenet` / staging**.
> **НИКОГДА** не включайте `MONERO_NETWORK=mainnet`, не используйте реальные средства и **не храните** приватные ключи Ed25519, пароли RPC, сид-фразы, сертификаты или `.gguf`-артефакты в отслеживаемых путях репозитория. Все секреты и ключи ниже генерируются вне репозитория (например, в `${STAGE_DIR:-$HOME/.local/cordova-staging}`, права `0700`/`0600`).

Связанные документы:
- [`contracts/versions.lock.json`](../contracts/versions.lock.json) — зафиксированные версии инструментов, образов, `llama.cpp` и запись модели `cordova-chat-small-v1`.
- [`contracts/ws/v1.schema.json`](../contracts/ws/v1.schema.json) — схема C3 (`CatalogManifest`, `CatalogSnapshotPayload`).
- [`contracts/internal/tokenizer.schema.json`](../contracts/internal/tokenizer.schema.json) — схема C9 (приватный HTTP-сервис токенизации).
- [`docs/node-setup.md`](node-setup.md), [`docs/wallet-operations.md`](wallet-operations.md), [`docs/verification.md`](verification.md).

---

## Подготовка рабочего каталога (вне git)

```bash
export STAGE_DIR="${STAGE_DIR:-$HOME/.local/cordova-staging}"
mkdir -p "$STAGE_DIR"/{src,models,secrets,keys,monero/chain,monero/wallet,config}
chmod 700 "$STAGE_DIR" "$STAGE_DIR/secrets" "$STAGE_DIR/keys" "$STAGE_DIR/monero/wallet"
export CATALOG_VERSION="00000000-0000-4000-8000-000000000001"   # UUIDv4 (см. defaultCatalogVersion)
export LLAMA_COMMIT="5dbb191752a217f1269217fbaa3cb71b811da5d8" # из contracts/versions.lock.json
export MODEL_ID="cordova-chat-small-v1"
```

---

## Gate 1 — M0 Live GGUF (`cordova-chat-small-v1` / `Qwen2.5-1.5B-Instruct Q4_K_M`)

### 1.1. Клонирование и сборка `llama-server` (pinned commit)

Закреплённый коммит в `contracts/versions.lock.json:37-40`:
`5dbb191752a217f1269217fbaa3cb71b811da5d8` (`llama.cpp`).

```bash
git clone https://github.com/ggml-org/llama.cpp.git "$STAGE_DIR/src/llama.cpp"
cd "$STAGE_DIR/src/llama.cpp"
git fetch --all --tags
git checkout --detach "$LLAMA_COMMIT"
test "$(git rev-parse HEAD)" = "$LLAMA_COMMIT"

# CPU-сборка (для GPU добавьте -DGGML_CUDA=ON или -DGGML_VULKAN=ON / Metal на macOS)
cmake -B build \
  -DCMAKE_BUILD_TYPE=Release \
  -DLLAMA_BUILD_SERVER=ON \
  -DLLAMA_BUILD_TESTS=OFF \
  -DLLAMA_BUILD_EXAMPLES=OFF
cmake --build build --config Release --target llama-server -j"$(nproc 2>/dev/null || echo 4)"

export LLAMA_SERVER_BIN="$STAGE_DIR/src/llama.cpp/build/bin/llama-server"
"$LLAMA_SERVER_BIN" --version
```

> **Инварианты запуска `llama-server` в Cordova:** и Go-токенизатор (`server/internal/tokenizer/manager.go:632-644`), и Rust-нода (`node/crates/inference/src/lib.rs:544-558`) запускают `llama-server` на loopback `127.0.0.1:<port>` с флагами `--parallel`, `--slots`, `--cache-reuse 0`, `--no-webui`, `--log-disable` и передают секрет через переменную окружения `LLAMA_API_KEY` (а **не** через `--api-key` в argv).

---

### 1.2. Получение / конвертация и проверка `Qwen2.5-1.5B-Instruct Q4_K_M` GGUF

Целевые параметры записи модели из `contracts/versions.lock.json:41-56` и `server/internal/tokenizer/tokenizer.go:120-136`:
- `id` / `model_id`: `cordova-chat-small-v1`
- `upstream_source`: `Qwen/Qwen2.5-1.5B-Instruct (Q4_K_M operator-converted GGUF)`
- `license_spdx`: `Apache-2.0`
- `context_tokens`: `8192`
- `max_output_tokens`: `2048`
- `input_rate_piconero_per_million`: `"10000000000"`
- `output_rate_piconero_per_million`: `"20000000000"`
- `owner_share_bps`: `8000`
- `price_version`: `"00000000-0000-4000-8000-000000000001"` (UUIDv4)

#### Вариант A: операторская конвертация из upstream HF-весов (рекомендуется для reproducibility)

```bash
# Соберите llama-quantize из того же коммита LLAMA_COMMIT
cd "$STAGE_DIR/src/llama.cpp"
cmake --build build --config Release --target llama-quantize -j"$(nproc 2>/dev/null || echo 4)"

# Скачайте Qwen/Qwen2.5-1.5B-Instruct (включая tokenizer.json, tokenizer_config.json)
python3 - <<'PY'
import os
from huggingface_hub import snapshot_download
target = os.path.join(os.environ["STAGE_DIR"], "models", "qwen2.5-1.5b-instruct-hf")
snapshot_download(
    repo_id="Qwen/Qwen2.5-1.5B-Instruct",
    local_dir=target,
    local_dir_use_symlinks=False,
)
print("Downloaded to:", target)
PY

# Конвертация в f16 GGUF и квантизация в Q4_K_M
python3 "$STAGE_DIR/src/llama.cpp/convert_hf_to_gguf.py" \
  "$STAGE_DIR/models/qwen2.5-1.5b-instruct-hf" \
  --outfile "$STAGE_DIR/models/qwen2.5-1.5b-instruct-f16.gguf" \
  --outtype f16

"$STAGE_DIR/src/llama.cpp/build/bin/llama-quantize" \
  "$STAGE_DIR/models/qwen2.5-1.5b-instruct-f16.gguf" \
  "$STAGE_DIR/models/cordova-chat-small-v1.q4_k_m.gguf" \
  Q4_K_M

export GGUF_PATH="$STAGE_DIR/models/cordova-chat-small-v1.q4_k_m.gguf"
chmod 444 "$GGUF_PATH"
```

> **Требование к файлу:** и `VerifyRegularFileSHA256` (`server/internal/tokenizer/manager.go:97-123`), и `safe_artifact_path` (`node/crates/model-manager/src/lib.rs:340-365`) **запрещают симлинки** и требуют обычный файл. В `model_dir` ноды имя файла должно иметь вид `<model_id>-<artifact_sha256>.gguf`.

#### Проверка запуска `llama-server` и извлечение chat-template / tokenizer metadata

```bash
export TEST_API_KEY="$(python3 -c 'import secrets; print(secrets.token_hex(32))')"
LLAMA_API_KEY="$TEST_API_KEY" "$LLAMA_SERVER_BIN" \
  --model "$GGUF_PATH" \
  --host 127.0.0.1 \
  --port 18089 \
  --ctx-size 8192 \
  --parallel 1 \
  --slots \
  --cache-reuse 0 \
  --no-webui \
  --log-disable &
LLAMA_PID=$!
trap 'kill "$LLAMA_PID" 2>/dev/null || true' EXIT

# Дождитесь готовности /health
for _ in $(seq 1 60); do
  if curl -sf -H "Authorization: Bearer $TEST_API_KEY" http://127.0.0.1:18089/health | grep -q '"ok"'; then
    echo "llama-server healthy"
    break
  fi
  sleep 0.5
done

# Проверка /apply-template и /tokenize (add_special/parse_special=false для C9)
curl -sf -H "Authorization: Bearer $TEST_API_KEY" -H "Content-Type: application/json" \
  -X POST http://127.0.0.1:18089/apply-template \
  -d '{"messages":[{"role":"user","content":"Say ok"}]}'

curl -sf -H "Authorization: Bearer $TEST_API_KEY" -H "Content-Type: application/json" \
  -X POST http://127.0.0.1:18089/tokenize \
  -d '{"content":"hello world","add_special":false,"parse_special":false,"with_pieces":false}'

kill "$LLAMA_PID" 2>/dev/null || true
trap - EXIT
```

---

### 1.3. Вычисление `artifact_sha256`, `tokenizer_sha256`, `template_sha256` и обновление `contracts/versions.lock.json`

Все три дайджеста должны быть **строго 64-символьным нижним hex SHA-256** (`^[0-9a-f]{64}$` — проверяется `tokenizer.IsSHA256Hex` в `server/internal/tokenizer/tokenizer.go:60-71` и `validate_sha256_hex` в `node/crates/model-manager/src/lib.rs:332-337`).

- `artifact_sha256` — **точный SHA-256 файла `.gguf`** (проверяется в рантайме обеими сторонами: `VerifyRegularFileSHA256` и `download_with_resume_and_verify`).
- `tokenizer_sha256` и `template_sha256` — **важно:** в репозитории нет утилиты автоматического вычисления этих двух хешей из GGUF-заголовков; они проверяются как согласованные пины между `cordova-tokenizer` (`TOKENIZER_MODELS_CONFIG`), `cordova-server` (`TOKENIZER_MODEL_PINS_FILE`), `contracts/versions.lock.json` и подписанным `CatalogManifest`. Используйте детерминированный источник — файлы `tokenizer.json` и поле `chat_template` из `tokenizer_config.json` того же HF-снимка, из которого конвертирован GGUF, и зафиксируйте команду в `docs/verification.md`.

```bash
export HF_DIR="$STAGE_DIR/models/qwen2.5-1.5b-instruct-hf"

# Извлекаем канонический chat_template без trailing newline (UTF-8)
python3 - "$HF_DIR/tokenizer_config.json" "$STAGE_DIR/models/chat_template.jinja" <<'PY'
import json, sys
with open(sys.argv[1], "r", encoding="utf-8") as f:
    cfg = json.load(f)
tpl = cfg.get("chat_template")
if not isinstance(tpl, str) or not tpl:
    raise SystemExit("chat_template missing or non-string in tokenizer_config.json")
with open(sys.argv[2], "w", encoding="utf-8", newline="") as out:
    out.write(tpl)
print(f"Extracted chat_template ({len(tpl.encode('utf-8'))} bytes)")
PY

# Считаем 64-hex lowercase SHA-256 и размер файла
export ARTIFACT_SHA256="$(sha256sum "$GGUF_PATH" | awk '{print tolower($1)}')"
export ARTIFACT_SIZE_BYTES="$(stat -c%s "$GGUF_PATH" 2>/dev/null || wc -c < "$GGUF_PATH" | tr -d ' ')"
export TOKENIZER_SHA256="$(sha256sum "$HF_DIR/tokenizer.json" | awk '{print tolower($1)}')"
export TEMPLATE_SHA256="$(sha256sum "$STAGE_DIR/models/chat_template.jinja" | awk '{print tolower($1)}')"

echo "artifact_sha256=$ARTIFACT_SHA256"
echo "artifact_size_bytes=$ARTIFACT_SIZE_BYTES"
echo "tokenizer_sha256=$TOKENIZER_SHA256"
echo "template_sha256=$TEMPLATE_SHA256"
```

> На Windows Git Bash при отсутствии `sha256sum` замените `sha256sum <file>` на `python3 -c 'import hashlib,sys; print(hashlib.sha256(open(sys.argv[1],"rb").read()).hexdigest())' <file>`.

#### Обновление `contracts/versions.lock.json` и проверка контрактов

Подставьте вычисленные значения в объект `models[0]` файла `contracts/versions.lock.json` (заменив `null` и `"pending_operator_artifact"`):

```json
{
  "id": "cordova-chat-small-v1",
  "upstream_source": "Qwen/Qwen2.5-1.5B-Instruct (Q4_K_M operator-converted GGUF)",
  "license_spdx": "Apache-2.0",
  "context_tokens": 8192,
  "max_output_tokens": 2048,
  "input_rate_piconero_per_million": "10000000000",
  "output_rate_piconero_per_million": "20000000000",
  "owner_share_bps": 8000,
  "artifact_sha256": "<ARTIFACT_SHA256>",
  "tokenizer_sha256": "<TOKENIZER_SHA256>",
  "template_sha256": "<TEMPLATE_SHA256>",
  "verification_status": "verified_operator_artifact"
}
```

После обновления выполните генерацию и проверку контрактов (из корня репозитория):

```bash
make contracts-gen && make contracts-check
```

> **Примечание:** `scripts/contracts_gen.py` не читает `contracts/versions.lock.json` автоматически — `make contracts-gen && make contracts-check` проверяет синхронность схем `contracts/openapi.yaml`, `contracts/ws/v1.schema.json`, `contracts/internal/tokenizer.schema.json` и генерируемых Go/Rust/TS-артефактов (`106/106` fixtures). Поэтому пины в `model-pins.json` и `tokenizer-models.json` ниже необходимо обновлять согласованно вручную/скриптом.

---

### 1.4. Генерация пары ключей Ed25519 и подпись `CatalogManifest`

#### Точный формат канонической подписи (из исходного кода Rust `model-manager`)

Реализация находится в `node/crates/model-manager/src/lib.rs:49-83, 146-176`:
1. Сериализуется структура `CatalogManifest` (`contracts/ws/v1.schema.json:88-107`, `#[serde(deny_unknown_fields)]` в `contracts/generated/rust`).
2. Из корневого JSON-объекта удаляется ключ `"signature"`.
3. Все ключи объектов (включая вложенный объект `"model"`) **рекурсивно сортируются в лексикографическом порядке** (`BTreeMap<&str, &serde_json::Value>`).
4. Компактная сериализация JSON без пробелов (`separators=(",", ":")`), **без перевода строки в конце**, UTF-8.
5. Подписывается алгоритмом **Ed25519** по полученным UTF-8 байтам.
6. `signature` кодируется в **стандартный padded Base64** (64-байтная подпись → 88 символов с `==`/`=`, проверяется `decode_base64_standard`).
7. Публичный ключ передаётся ноде в виде **64-символьного hex** (32 байта Ed25519 verifying key) через `--catalog-pubkey` или `CORDOVA_CATALOG_PUBKEY_HEX` (`node/crates/cordova-node/src/main.rs:77-78`, `parse_catalog_verifying_key` в `model-manager/src/lib.rs:156-162`).
8. Вне `--dev-insecure-catalog` (`allow_loopback_http_for_tests: false`):
   - `artifact_url` **обязан** использовать `https://`;
   - хост **обязан** присутствовать в `--allowed-model-hosts` / `CORDOVA_ALLOWED_MODEL_HOSTS` (по умолчанию `models.cordova.invalid`, `main.rs:81-87`);
   - SSRF-фильтр блокирует `localhost`, loopback, RFC1918, link-local, `0.0.0.0/8`, CGNAT, NAT64, IPv4-mapped IPv6 (`model-manager/src/lib.rs:178-267`).
   - `catalog_key` **обязателен** (`model-manager/src/lib.rs:481-483`).

#### Генерация Ed25519-ключей и подпись манифеста (вне git!)

```bash
export CATALOG_ARTIFACT_URL="https://<your-model-cdn-host>/cordova-chat-small-v1-${ARTIFACT_SHA256}.gguf"
export ALLOWED_MODEL_HOSTS="<your-model-cdn-host>"

python3 - "$STAGE_DIR" <<'PY'
import base64, json, os, sys
from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PrivateKey
from cryptography.hazmat.primitives import serialization

stage = sys.argv[1]
keys_dir = os.path.join(stage, "keys")
priv_path = os.path.join(keys_dir, "catalog_ed25519.key")
pub_path = os.path.join(keys_dir, "catalog_ed25519.pub.hex")

if not os.path.exists(priv_path):
    sk = Ed25519PrivateKey.generate()
    raw_sk = sk.private_bytes(
        encoding=serialization.Encoding.Raw,
        format=serialization.PrivateFormat.Raw,
        encryption_algorithm=serialization.NoEncryption(),
    )
    fd = os.open(priv_path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    with os.fdopen(fd, "wb") as f:
        f.write(raw_sk)
else:
    with open(priv_path, "rb") as f:
        sk = Ed25519PrivateKey.from_private_bytes(f.read())

raw_pk = sk.public_key().public_bytes(
    encoding=serialization.Encoding.Raw,
    format=serialization.PublicFormat.Raw,
)
pk_hex = raw_pk.hex()
with open(pub_path, "w", encoding="utf-8") as f:
    f.write(pk_hex + "\n")

manifest = {
    "model": {
        "id": os.environ["MODEL_ID"],
        "object": "model",
        "created": 0,
        "owned_by": "cordova",
        "context_tokens": 8192,
        "max_output_tokens": 2048,
        "input_rate_piconero_per_million": "10000000000",
        "output_rate_piconero_per_million": "20000000000",
        "owner_share_bps": 8000,
        "price_version": os.environ["CATALOG_VERSION"],
    },
    "artifact_url": os.environ["CATALOG_ARTIFACT_URL"],
    "artifact_sha256": os.environ["ARTIFACT_SHA256"],
    "artifact_size_bytes": int(os.environ["ARTIFACT_SIZE_BYTES"]),
    "tokenizer_sha256": os.environ["TOKENIZER_SHA256"],
    "template_sha256": os.environ["TEMPLATE_SHA256"],
    "llama_commit": os.environ["LLAMA_COMMIT"],
    "add_bos": True,
    "min_memory_bytes": 2147483648,       # 2 GiB (уточните после замера RAM/VRAM)
    "memory_per_slot_bytes": 536870912,   # 512 MiB (уточните для ctx=8192)
    "license_spdx": "Apache-2.0",
    "version": os.environ["CATALOG_VERSION"],
}

# Канонический JSON: рекурсивная сортировка ключей, без пробелов, без trailing newline, без "signature"
# Внимание: ensure_ascii=False соответствует serde_json::to_string (UTF-8 без лишнего \uXXXX)
canonical = json.dumps(manifest, sort_keys=True, separators=(",", ":"), ensure_ascii=False).encode("utf-8")
sig = sk.sign(canonical)
manifest["signature"] = base64.b64encode(sig).decode("ascii")

out_path = os.path.join(stage, "config", "catalog-manifest.json")
with open(out_path, "w", encoding="utf-8") as f:
    json.dump(manifest, f, indent=2, ensure_ascii=False)
    f.write("\n")

print("CORDOVA_CATALOG_PUBKEY_HEX=" + pk_hex)
print("Wrote signed manifest to:", out_path)
PY

export CORDOVA_CATALOG_PUBKEY_HEX="$(tr -d '\r\n' < "$STAGE_DIR/keys/catalog_ed25519.pub.hex")"
```

> **Самопроверка подписи:** убедитесь, что локальная копия `catalog-manifest.json` проверяется функцией `verify_manifest_signature` (`node/crates/model-manager/src/lib.rs:164-176`) с тем же `CORDOVA_CATALOG_PUBKEY_HEX`. При необходимости добавьте `model-manager`-тест или временный `openssl pkeyutl` check (без коммита ключей).

#### Файлы конфигурации и переменные окружения / CLI-флаги

1. **`$STAGE_DIR/config/model-pins.json`** для `cordova-server` (`TOKENIZER_MODEL_PINS_FILE`, формат `ModelPinsConfig` из `server/internal/tokenizer/pins.go:13-62`, строго `DisallowUnknownFields`, права не world-writable `0600`):
   ```bash
   cat > "$STAGE_DIR/config/model-pins.json" <<EOF
   {
     "models": [
       {
         "model_id": "${MODEL_ID}",
         "tokenizer_sha256": "${TOKENIZER_SHA256}",
         "template_sha256": "${TEMPLATE_SHA256}"
       }
     ]
   }
   EOF
   chmod 600 "$STAGE_DIR/config/model-pins.json"
   ```

2. **`$STAGE_DIR/config/tokenizer-models.json`** для `cordova-tokenizer` (`TOKENIZER_MODELS_CONFIG`, формат `ManagedModelSpec` из `server/internal/tokenizer/manager.go:44-94`, без симлинков, права `0600`):
   ```bash
   cat > "$STAGE_DIR/config/tokenizer-models.json" <<EOF
   {
     "models": [
       {
         "model_id": "${MODEL_ID}",
         "gguf_path": "${GGUF_PATH}",
         "artifact_sha256": "${ARTIFACT_SHA256}",
         "tokenizer_sha256": "${TOKENIZER_SHA256}",
         "template_sha256": "${TEMPLATE_SHA256}",
         "context_tokens": 8192,
         "add_bos": true,
         "parse_template_special": false
       }
     ]
   }
   EOF
   chmod 600 "$STAGE_DIR/config/tokenizer-models.json"
   ```

3. **Env vars для `cordova-tokenizer`** (`server/cmd/tokenizer/main.go:27-77`):
   - `DEV_MODE=0`
   - `ADDR=:8090`
   - `CATALOG_VERSION=${CATALOG_VERSION}` (UUIDv4, совпадает с `cordova-server`)
   - `TOKENIZER_SECRET_FILE=<path-to-secret>` (или `TOKENIZER_SECRET`)
   - `LLAMA_SERVER_BIN=${LLAMA_SERVER_BIN}`
   - `TOKENIZER_MODELS_CONFIG=${STAGE_DIR}/config/tokenizer-models.json`
   - *(альтернатива для одной модели вместо `TOKENIZER_MODELS_CONFIG`)*: `LLAMA_MODEL_ID`, `LLAMA_MODEL_PATH`, `LLAMA_ARTIFACT_SHA256`, `LLAMA_TOKENIZER_SHA256`, `LLAMA_TEMPLATE_SHA256`, `LLAMA_CONTEXT_TOKENS=8192`, `LLAMA_ADD_BOS=1`.

4. **Env vars для `cordova-server`** (`server/cmd/cordova-server/main.go:150-299, 461-480`):
   - `DEV_MODE=0`, `DEV_INSECURE_COOKIES=0`, `DEV_PASSTHROUGH_MESSAGES=0`
   - `CATALOG_VERSION=${CATALOG_VERSION}`
   - `TOKENIZER_URL=http://tokenizer:8090`
   - `TOKENIZER_SECRET_FILE=<path-to-secret>`
   - `TOKENIZER_MODEL_PINS_FILE=${STAGE_DIR}/config/model-pins.json` (**требует** `TOKENIZER_URL`; без него падает на старте — `main.go:462-464`)

5. **CLI-флаги / env vars для `cordova-node`** (`node/crates/cordova-node/src/main.rs:76-154`):
   ```bash
   # Авторизация / регистрация ноды (subcommand login, НЕ enroll!)
   cordova-node login --server https://<gateway-origin> --name staging-gpu-1

   # Запуск с живым llama-server и строгой проверкой подписанного каталога
   CORDOVA_CATALOG_PUBKEY_HEX="$CORDOVA_CATALOG_PUBKEY_HEX" \
   CORDOVA_ALLOWED_MODEL_HOSTS="$ALLOWED_MODEL_HOSTS" \
   cordova-node run \
     --backend llama \
     --llama-bin "$LLAMA_SERVER_BIN" \
     --llama-model "$GGUF_PATH" \
     --model "$MODEL_ID" \
     --model-dir "$STAGE_DIR/models" \
     --foreground \
     --log-level info
   ```
   *(Не включайте `--dev-insecure-catalog`, `--dev-insecure-transport` и `--dev-allow-unverified-prompt` на staging/prod.)*

---

### 1.5. Запуск parity-тестов (`CORDOVA_TEST_GGUF`) и критерии прохождения

Каноническая переменная Go-теста `TestLiveGGUFTokenizerOptional` (`server/internal/tokenizer/parity_test.go:561`), `scripts/release-gate.sh` и `scripts/verify-foundations.sh` — **`CORDOVA_TEST_GGUF`** (оба скрипта также принимают legacy-алиасы `CORDOVA_LIVE_GGUF` и `LLAMA_MODEL_GGUF` как fallback):

```bash
export CORDOVA_TEST_GGUF="$GGUF_PATH"
export LLAMA_SERVER_BIN="$LLAMA_SERVER_BIN"

# 1. Опциональный живой тест Go-пакета tokenizer (TestLiveGGUFTokenizerOptional)
(cd server && go test -count=1 -race -v ./internal/tokenizer -run TestLiveGGUFTokenizerOptional)

# 2. Полный набор C9 parity-тестов (fake + live optional)
make test-tokenizer-parity

# 3. Smoke живого cordova-tokenizer с реальным GGUF и модельными пинами
TOK_SECRET="$(python3 -c 'import secrets; print(secrets.token_hex(32))')"
DEV_MODE=0 \
ADDR="127.0.0.1:18090" \
CATALOG_VERSION="$CATALOG_VERSION" \
TOKENIZER_SECRET="$TOK_SECRET" \
LLAMA_SERVER_BIN="$LLAMA_SERVER_BIN" \
TOKENIZER_MODELS_CONFIG="$STAGE_DIR/config/tokenizer-models.json" \
./server/bin/cordova-tokenizer &
TOK_PID=$!
trap 'kill "$TOK_PID" 2>/dev/null || true' EXIT

for _ in $(seq 1 60); do
  if curl -sf http://127.0.0.1:18090/readyz | grep -q '"ready"'; then
    break
  fi
  sleep 0.5
done

# Проверка /readyz, /internal/tokenizer/prepare и /internal/tokenizer/count
curl -sf http://127.0.0.1:18090/readyz
curl -sf -H "Authorization: Bearer $TOK_SECRET" -H "Content-Type: application/json" \
  -X POST http://127.0.0.1:18090/internal/tokenizer/prepare \
  -d "{\"model_id\":\"${MODEL_ID}\",\"catalog_version\":\"${CATALOG_VERSION}\",\"messages\":[{\"role\":\"user\",\"content\":\"hello world\"}]}"

curl -sf -H "Authorization: Bearer $TOK_SECRET" -H "Content-Type: application/json" \
  -X POST http://127.0.0.1:18090/internal/tokenizer/count \
  -d "{\"model_id\":\"${MODEL_ID}\",\"catalog_version\":\"${CATALOG_VERSION}\",\"text\":\"hello world привет мир <|im_end|>\"}"

kill "$TOK_PID" 2>/dev/null || true
trap - EXIT

# 4. Запуск rust model-runner и privacy-проверок
make test-model-runner
make test-node-privacy
```

*(На Windows без `gcc` уберите `-race` из `go test` либо выполняйте в Linux-контейнере / на staging-хосте.)*

#### Критерии прохождения Gate 1 (PASS)
- `git rev-parse HEAD` в `llama.cpp` ровно `5dbb191752a217f1269217fbaa3cb71b811da5d8`.
- `contracts/versions.lock.json` содержит реальные 64-hex lowercase `artifact_sha256`, `tokenizer_sha256`, `template_sha256` и `verification_status: "verified_operator_artifact"`.
- `make contracts-check` → `exit 0` (`106/106` fixtures).
- `TestLiveGGUFTokenizerOptional` **не** пропущен (`--- PASS: TestLiveGGUFTokenizerOptional`, `exit 0`).
- `/readyz` возвращает `200`, `status: "ready"`, `catalog_version: "<CATALOG_VERSION>"`, `models: ["cordova-chat-small-v1"]`.
- `/internal/tokenizer/prepare` возвращает непустой `input_token_ids`, `input_tokens == len(input_token_ids)`, `context_tokens == 8192`, точные `tokenizer_sha256` и `template_sha256` (совпадающие с `model-pins.json`, иначе `HelperClient` ставит `Verified = false`).
- `/internal/tokenizer/count` даёт одинаковый результат для целого текста и суммы по склеенным произвольно разбитым чанкам (с `add_special=false`, `parse_special=false`), включая UTF-8/кириллицу и `<|im_end|>`.
- Временный `llama-server` завершён; в логах и на диске нет содержимого тестовых промптов (`SENTINEL`).
- В `docs/verification.md` записаны `artifact_sha256`, `tokenizer_sha256`, `template_sha256`, рецепт их извлечения, версия железа/драйвера и дословные результаты тестов.

> **Важный блокер E2E с `cordova-server`:** см. расхождение **#1** ниже — текущий `server/internal/ws/ws.go:1083-1093` отправляет в `catalog.snapshot` сырые `[]types.Model` вместо подписанных `[]CatalogManifest`. До исправления `ws.go` полная E2E-подкачка каталога по WS на боевую `cordova-node` не пройдёт валидацию подписи/схемы C3.

---

## Gate 2 — Monero Stagenet (`monerod` + `monero-wallet-rpc` + `make test-payments-stagenet`)

> **ЖЁСТКИЙ ЗАПРЕТ:** используйте **только `--stagenet`**. Никогда не запускайте эти команды с mainnet-флагами или `MONERO_NETWORK=mainnet`.

### 2.1. Запуск и синхронизация `monerod --stagenet` (pruned, internal/loopback RPC)

В репозитории зафиксированы образы (`contracts/versions.lock.json:34-35`, `infra/compose.yaml:386,421`):
- `ghcr.io/sethforprivacy/simple-monerod:v0.18.3.4@sha256:d0e5c768e38870ccd22a9a07b3ebe4b2d0f12988388bab499cfa45d08273d4b1`
- `ghcr.io/sethforprivacy/simple-monero-wallet-rpc:v0.18.3.4@sha256:b139e87dafffbba91ff60a9dd56fe03279a37d6af5352a668cfe37d718304b97`

#### Standalone-запуск через Docker (loopback RPC `127.0.0.1:38081`, pruned)

```bash
docker network create cordova-stagenet-internal 2>/dev/null || true

docker run -d --name cordova-stagenet-monerod \
  --network cordova-stagenet-internal \
  --cap-drop ALL --security-opt no-new-privileges:true \
  -p 127.0.0.1:38081:38081 \
  -v "$STAGE_DIR/monero/chain:/home/monero/.bitmonero" \
  ghcr.io/sethforprivacy/simple-monerod:v0.18.3.4@sha256:d0e5c768e38870ccd22a9a07b3ebe4b2d0f12988388bab499cfa45d08273d4b1 \
  --stagenet \
  --prune-blockchain \
  --rpc-restricted-bind-ip=0.0.0.0 \
  --rpc-restricted-bind-port=38081 \
  --confirm-external-bind \
  --no-igd \
  --non-interactive
```

*(Если используете Compose `infra/compose.yaml`, там `monerod` принудительно слушает порт **`18081`** внутри internal-сети `chain-rpc`, а не стандартный stagenet-порт `38081` — см. расхождение #8.)*

#### Проверка синхронизации `monerod --stagenet`

```bash
curl -sf http://127.0.0.1:38081/json_rpc \
  -H "Content-Type: application/json" \
  -d '{"jsonrpc":"2.0","id":"0","method":"get_info"}' | python3 -m json.tool
```

Критерий готовности `monerod`:
- `"stagenet": true` (**обязательно**, `"mainnet": false`, `"testnet": false`)
- `"synchronized": true`
- `"height"` совпадает с `"target_height"` (или отстаёт не более чем на 1 блок)
- `"busy_syncing": false`

---

### 2.2. Подготовка stagenet-кошелька, пополнение и запуск `monero-wallet-rpc --stagenet`

#### 1. Генерация паролей RPC и кошелька (вне git, права `0600`)

```bash
export MONERO_WALLET_RPC_USER="cordova-wallet-rpc"
umask 077
python3 -c 'import secrets; print(secrets.token_urlsafe(32))' > "$STAGE_DIR/secrets/monero_wallet_rpc_pass"
python3 -c 'import secrets; print(secrets.token_urlsafe(32))' > "$STAGE_DIR/secrets/monero_wallet_pass"
export MONERO_WALLET_RPC_PASS="$(tr -d '\r\n' < "$STAGE_DIR/secrets/monero_wallet_rpc_pass")"

cat > "$STAGE_DIR/secrets/monero-wallet-rpc.conf" <<EOF
rpc-login=${MONERO_WALLET_RPC_USER}:${MONERO_WALLET_RPC_PASS}
EOF
chmod 600 "$STAGE_DIR/secrets/monero-wallet-rpc.conf" \
  "$STAGE_DIR/secrets/monero_wallet_rpc_pass" \
  "$STAGE_DIR/secrets/monero_wallet_pass"
```

> **Инвариант C8 (`docs/wallet-operations.md:6`):** **никогда** не включайте `--disable-rpc-login`. Используется только HTTP Digest Auth (RFC 2617/7616; `MoneroRPCWallet` поддерживает MD5 и SHA-256 — `server/internal/wallet/monero_rpc.go:127-190`).

#### 2. Создание горячего (staging) stagenet-кошелька и (опционально) тестового sender/owner-кошелька

Запустите `monero-wallet-rpc` с `--stagenet`, подключённый к синхронизированному `monerod`:

```bash
docker run -d --name cordova-stagenet-wallet-rpc \
  --network cordova-stagenet-internal \
  --cap-drop ALL --security-opt no-new-privileges:true \
  -p 127.0.0.1:38082:38082 \
  -v "$STAGE_DIR/monero/wallet:/wallet" \
  -v "$STAGE_DIR/secrets:/run/secrets:ro" \
  ghcr.io/sethforprivacy/simple-monero-wallet-rpc:v0.18.3.4@sha256:b139e87dafffbba91ff60a9dd56fe03279a37d6af5352a668cfe37d718304b97 \
  --stagenet \
  --daemon-address=cordova-stagenet-monerod:38081 \
  --rpc-bind-ip=0.0.0.0 \
  --rpc-bind-port=38082 \
  --confirm-external-bind \
  --config-file=/run/secrets/monero-wallet-rpc.conf \
  --wallet-dir=/wallet \
  --non-interactive
```

Создайте stagenet-кошелёк `staging-hot` (если ещё не существует) и проверьте его адрес (начинается на `'5'` для primary, субадреса на `'7'`):

```bash
WALLET_PASS="$(tr -d '\r\n' < "$STAGE_DIR/secrets/monero_wallet_pass")"

# Передаём Digest credentials через stdin --config -, чтобы не светить пароль в ps/history
printf 'user = "%s:%s"\n' "$MONERO_WALLET_RPC_USER" "$MONERO_WALLET_RPC_PASS" | \
  curl -sf --digest --config - -X POST http://127.0.0.1:38082/json_rpc \
    -H "Content-Type: application/json" \
    -d "{\"jsonrpc\":\"2.0\",\"id\":\"1\",\"method\":\"create_wallet\",\"params\":{\"filename\":\"staging-hot\",\"password\":\"${WALLET_PASS}\",\"language\":\"English\"}}"

# Проверка основного адреса ('5'...) и при необходимости создание субадреса ('7'...)
printf 'user = "%s:%s"\n' "$MONERO_WALLET_RPC_USER" "$MONERO_WALLET_RPC_PASS" | \
  curl -sf --digest --config - -X POST http://127.0.0.1:38082/json_rpc \
    -H "Content-Type: application/json" \
    -d '{"jsonrpc":"2.0","id":"2","method":"get_address","params":{"account_index":0}}'
```

Если контейнер перезапускался, откройте кошелёк методом `open_wallet`:

```bash
printf 'user = "%s:%s"\n' "$MONERO_WALLET_RPC_USER" "$MONERO_WALLET_RPC_PASS" | \
  curl -sf --digest --config - -X POST http://127.0.0.1:38082/json_rpc \
    -H "Content-Type: application/json" \
    -d "{\"jsonrpc\":\"2.0\",\"id\":\"3\",\"method\":\"open_wallet\",\"params\":{\"filename\":\"staging-hot\",\"password\":\"${WALLET_PASS}\"}}"
```

#### 3. Пополнение stagenet-кошелька

1. Получите тестовые stagenet XMR через публичный stagenet faucet на полученный `5...`-адрес (или субадрес `7...`).
2. Дождитесь `>= 10` подтверждений (≈ 20 минут, см. тайминги ниже) и проверьте `get_balance`:
   ```bash
   printf 'user = "%s:%s"\n' "$MONERO_WALLET_RPC_USER" "$MONERO_WALLET_RPC_PASS" | \
     curl -sf --digest --config - -X POST http://127.0.0.1:38082/json_rpc \
       -H "Content-Type: application/json" \
       -d '{"jsonrpc":"2.0","id":"4","method":"get_balance","params":{"account_index":0}}'
   ```
3. Для проверки полного цикла выплаты подготовьте второй stagenet-адрес получателя (начинается на `'5'` или `'7'`, длина 95 символов; integrated addresses `106` символов отвергаются `ValidateAddressFormat` в `server/internal/wallet/wallet.go:127-154`).

---

### 2.3. Запуск `make test-payments-stagenet` и полная staging-проверка C8

#### Автоматический скрипт `make test-payments-stagenet`

`scripts/test-payments-stagenet.sh` использует канонические переменные из `server/cmd/payments/main.go:77-85` (с безопасной передачей пароля через временный `0600` файл `-K` для `curl`, без утечки в argv/`ps`):
- `MONERO_WALLET_RPC` — базовый URL без `/json_rpc` (например, `http://127.0.0.1:38082`; legacy-алиасы `MONERO_STAGENET_RPC` и `MONERO_STAGENET_RPC_URL` поддерживаются как fallback)
- `MONERO_WALLET_RPC_USER` — логин HTTP Digest Auth
- `MONERO_WALLET_RPC_PASS_FILE` (приоритетно, как в `auth.ReadSecretEnv`) или `MONERO_WALLET_RPC_PASS` — пароль HTTP Digest Auth

```bash
export MONERO_NETWORK="stagenet"
export MONERO_WALLET_RPC="http://127.0.0.1:38082"
export MONERO_WALLET_RPC_USER="cordova-wallet-rpc"
export MONERO_WALLET_RPC_PASS_FILE="$STAGE_DIR/secrets/monero_wallet_rpc_pass"

make test-payments-stagenet
```

Ожидаемый вывод:
```text
==> M4B Stagenet Verification
Probing live monero-wallet-rpc at http://127.0.0.1:38082...
PASS: live stagenet wallet RPC reachable and authenticated
```

#### Полная проверка `cordova-payments` на живом stagenet (так как скрипт проверяет только `get_height` + `get_balance`)

Обязательные env vars для `server/cmd/payments/main.go:30-165` при `DEV_MODE=0`:
- `MONERO_NETWORK=stagenet`
- `REDIS_ADDR=<host:port>` (с `REDIS_PASSWORD_FILE` / TLS при prod-конфиге)
- `MONERO_WALLET_RPC=http://127.0.0.1:38082`
- `MONERO_WALLET_RPC_USER=cordova-wallet-rpc`
- `MONERO_WALLET_RPC_PASS_FILE=${STAGE_DIR}/secrets/monero_wallet_rpc_pass` (или `MONERO_WALLET_RPC_PASS`)
- `PAYMENTS_METADATA_KEY_ID=stagenet-k1`
- `PAYMENTS_METADATA_KEY_FILE=${STAGE_DIR}/secrets/payments_metadata_key` (32 байта / 64 hex для AES-256-GCM)
- `PAYMENTS_LOCK_FILE=${STAGE_DIR}/payments.lock` (OS `flock` single-writer)
- `COLD_ATTESTATION_FILE=${STAGE_DIR}/config/cold-attestation.json` (подписана Ed25519, возраст `<= 24h`)
- `COLD_ATTESTATION_PUBKEY_HEX=<64-hex Ed25519 pubkey>`
- `PAYMENTS_ESTIMATED_FEE_PICONERO=50000000` (необязательно; по умолчанию `50_000_000` при `DEV_MODE=0`)

Дополнительные проверки:
```bash
# Офлайн fault-injection и контрактные тесты C8 (Digest RPC, subaddress, reorg, prepared->relay)
make test-payment-faults
```

#### Ожидаемые тайминги подтверждений и регламент C8

| Этап | Значение / тайминг | Источник |
| --- | --- | --- |
| Время блока Monero stagenet | ~2 мин | сеть Monero |
| Порог зачисления депозита | `>= 10` подтверждений (~20 мин), `!locked`, `!double_spend_seen`, `unlock_time` выполнен | `server/internal/wallet/monero_rpc.go:80`, `docs/wallet-operations.md:11` |
| Mempool (`pool`) | Никогда не зачисляется | `monero_rpc.go:421`, `docs/wallet-operations.md:11` |
| Перекрывающее окно сканирования | `60` блоков | `server/internal/worker/worker.go:26` |
| Полная перепроверка `min_height=0` | каждые `24h` | `worker.go:27` |
| Интервал опроса воркера | `15s` | `worker.go:24` |
| Интервал финансовой сверки | каждые `5m` и перед каждым payout-батчем | `worker.go:25`, `docs/wallet-operations.md:30` |
| Созревание `EarningLot` | `24h` (или `>= 7d` при активном fraud hold) | `docs/wallet-operations.md:17` |
| Окна выплат | `00:00`, `06:00`, `12:00`, `18:00 UTC` | `docs/wallet-operations.md:18` |
| Минимальная выплата | `10_000_000_000` piconero (`0.01 XMR`) | `monero_rpc.go:81-83` |
| Подтверждение выплаты | `10` подтверждений (`broadcast` → `confirmed`) | `docs/wallet-operations.md:23` |
| Макс. возраст cold-аттестации | `<= 24h` | `docs/wallet-operations.md:32` |

#### Критерии прохождения Gate 2 (PASS)
- `monerod --stagenet` сообщает `"stagenet": true`, `"synchronized": true`, `height == target_height`.
- `monero-wallet-rpc --stagenet` доступен только по internal/loopback с обязательным `--rpc-login` (Digest Auth без пароля возвращает `401`).
- `make test-payments-stagenet` завершается `exit 0` и выводит `PASS: live stagenet wallet RPC reachable and authenticated`.
- `make test-payment-faults` завершается `exit 0`.
- Для полной квалификации M4B (`docs/plan/PLAN.md:97`):
  - Создан уникальный субадрес (`7...`, `label = account_id`), выполнен `store`.
  - Депозит зачислен **ровно один раз** только после `>= 10` подтверждений.
  - Выплата подготовлена через `transfer_split` (`do_not_relay: true, get_tx_metadata: true`), сохранена зашифрованной под `WAITAOF`, отправлена через `relay_tx` один раз и подтверждена на `10` подтверждениях.
  - `ReconcileWalletAndLedger` проходит с разницей **`0` piconero** (`wallet_total == cash_hot + uncredited_in_flight`), `control:payouts` не закрыт.

---

## Troubleshooting

| Симптом | Вероятная причина | Решение |
| --- | --- | --- |
| `401 Unauthorized` от `monero-wallet-rpc` | Неверный логин/пароль в `monero-wallet-rpc.conf`, либо клиент без `--digest` | Используйте `curl --digest --config -`; убедитесь, что `MONERO_WALLET_RPC_USER`/`PASS` совпадают с `rpc-login=` и `MONERO_WALLET_RPC_PASS_FILE` не содержит `\r\n`. |
| `connection refused` на порту `18081` / `38081` | Несовпадение порта `monerod` (Compose использует `18081`, стандарт stagenet — `38081`) | Проверьте `--rpc-restricted-bind-port` у `monerod` и `--daemon-address` у `monero-wallet-rpc`. |
| `ErrWriterLockHeld` при запуске `cordova-payments` | Уже запущен другой экземпляр, удерживающий `flock` на `PAYMENTS_LOCK_FILE` | Убедитесь, что работает **ровно 1** реплика `cordova-payments`; никогда не запускайте две копии. |
| `control:payouts = closed:reconciliation_mismatch` | Расхождение `>= 1` piconero между `wallet_total` и `cash_hot + uncredited_in_flight` (например, незачтённая комиссия или внешний перевод) | Не сбрасывайте флаг вслепую; сравните `get_balance`/`get_transfers` с журналом `ledger`, проверьте `PAYMENTS_ESTIMATED_FEE_PICONERO` и холодные переводы. |
| `control:payouts = closed:stale_cold_attestation` | Файл `COLD_ATTESTATION_FILE` старше `24h` или не проходит проверку `COLD_ATTESTATION_PUBKEY_HEX` | Выпустите свежую офлайн Ed25519-аттестацию и перезапустите/обновите `COLD_ATTESTATION_FILE`. |
| `control:payouts = closed:reorg_deficit` | Реорганизация цепи опустила подтверждённые поступления ниже `CumulativeCredits` | Разберите дефицит по замороженному аккаунту (`FrozenReason="chain_reorg_deficit"`) и проводке `chain_loss_expense`. |
| Payout-батч в статусе `unknown` (`Under reconciliation`) | Таймаут/неопределённая ошибка при `transfer_split` | **Никогда** не переподготавливайте и не разблокируйте батч автоматически. Сначала проверьте `get_transfers` / `get_transfer_by_txid` в `monero-wallet-rpc`. |
| `TestLiveGGUFTokenizerOptional` показывает `SKIP` | Не выставлены `LLAMA_SERVER_BIN` или `CORDOVA_TEST_GGUF` | Экспортируйте обе переменные (не только `CORDOVA_LIVE_GGUF`!). |
| `cordova-server` отказывается стартовать с `TOKENIZER_MODEL_PINS_FILE requires TOKENIZER_URL` | `TOKENIZER_MODEL_PINS_FILE` задан без `TOKENIZER_URL` | Задайте `TOKENIZER_URL=http://<host>:8090` (`SimpleEstimator` не умеет проверять пины). |
| `cordova-server` / `cordova-tokenizer`: `model pins file must not be world-writable` | Права на `model-pins.json` открыты на запись всем (`0666`) | Выполните `chmod 600 model-pins.json` (на Unix). |
| `HelperClient` возвращает `Verified=false` | `tokenizer_sha256` или `template_sha256` в ответе `/internal/tokenizer/prepare` не совпадают с `model-pins.json` (или верхний регистр hex) | Приведите все дайджесты к 64-char lowercase hex и синхронизируйте `model-pins.json` с `tokenizer-models.json`. |
| `cordova-node`: `catalog signature verification failed` | Несоответствие канонического JSON, неверный `CORDOVA_CATALOG_PUBKEY_HEX` или `signature` не padded standard Base64 | Убедитесь, что при подписи ключи рекурсивно отсортированы, нет пробелов и `\n`, удалён `"signature"`, `ensure_ascii=False`. |
| `cordova-node`: `artifact download host allowlist must not be empty` / SSRF error | Не задан `CORDOVA_ALLOWED_MODEL_HOSTS` или `artifact_url` ведёт на `http://`/localhost/приватный IP | Задайте реальный HTTPS-хост в `CORDOVA_ALLOWED_MODEL_HOSTS` (только публичный DNS/IP вне dev-режима). |
| `monerod` синхронизирует mainnet вместо stagenet | Переопределённый `command:` в кастомном override потерял флаг `--stagenet` | В текущем `infra/compose.prod.yaml:351,364` `--stagenet` восстановлен (см. **#9**). Перед запуском всё равно проверяйте `docker compose ... config` на наличие обоих `--stagenet` и `"stagenet": true` в `get_info`. |

---

## Найденные расхождения и пробелы (с точными `file:line`)

Ниже перечислены все несоответствия, выявленные при сверке `contracts/versions.lock.json`, `server/internal/tokenizer/pins.go`, `scripts/test-payments-stagenet.sh`, `docs/node-setup.md`, `docs/wallet-operations.md` и кода `server/` / `node/` / `infra/`:

| # | Серьёзность | Область | Файл:строка | Описание расхождения |
| --- | --- | --- | --- | --- |
| 1 | **Critical** | `CatalogManifest` WS-протокол | `server/internal/ws/ws.go:1083-1093` vs `contracts/ws/v1.schema.json:88-107,176-180` vs `node/crates/ws-client/src/lib.rs:868-881` vs `node/crates/model-manager/src/lib.rs:473-518` | `server` отправляет в `catalog.snapshot` массив сырых `types.Model` и **не формирует / не подписывает `CatalogManifest`** (отсутствуют `artifact_url`, `artifact_sha256`, `artifact_size_bytes`, `tokenizer_sha256`, `template_sha256`, `llama_commit`, `add_bos`, `min_memory_bytes`, `memory_per_slot_bytes`, `license_spdx`, `version`, `signature`). Rust-нода строго декодирует `CatalogSnapshotPayload` (`#[serde(deny_unknown_fields)]`) и требует Ed25519-подпись. |
| 2 | **High** *(частично)* | Разные env vars для GGUF-гейта | `server/internal/tokenizer/parity_test.go:559-564`, `scripts/release-gate.sh`, `scripts/verify-foundations.sh` | Имена выровнены на канонический `CORDOVA_TEST_GGUF` (с legacy-fallback `CORDOVA_LIVE_GGUF` / `LLAMA_MODEL_GGUF` в обоих скриптах). Остаётся открытым: `release-gate.sh` и `verify-foundations.sh` только проверяют непустоту, а `TestLiveGGUFTokenizerOptional` (`parity_test.go:577-580`) подставляет фиктивные `testTokSHA="111..."` и `testTplSHA="222..."`. |
| 3 | **Resolved** | Разные env vars для Stagenet RPC | `server/cmd/payments/main.go:83`, `scripts/{test-payments-stagenet,release-gate,verify-foundations}.sh` | **Исправлено:** все три скрипта и runbook выровнены на канонический `MONERO_WALLET_RPC` с legacy-fallback на `MONERO_STAGENET_RPC` и `MONERO_STAGENET_RPC_URL`. |
| 4 | **High** | Поверхностный `test-payments-stagenet.sh` | `scripts/test-payments-stagenet.sh` vs `docs/plan/PLAN.md:97` | Передача пароля через `MONERO_WALLET_RPC_PASS_FILE` и временный `0600` `-K`-файл `curl` **исправлена**. Остаётся открытым: скрипт проверяет только `get_height` и `get_balance`, **не** полный цикл deposit→10 confs→`transfer_split`→`relay_tx`→reconcile. |
| 5 | **Resolved** | Несоответствие CLI в `docs/node-setup.md` | `docs/node-setup.md` vs `node/crates/cordova-node/src/main.rs:114,121,164,909-934` | **Исправлено:** `docs/node-setup.md` обновлён на `cordova-node login`, флаг `--install-service`, актуальные пути `config.json` (`credentials/src/lib.rs:106-139`) и относительные ссылки на `infra/release/verify-artifact.{sh,ps1}`. |
| 6 | **Resolved** | `--api-key` vs `LLAMA_API_KEY` | `docs/node-setup.md` vs `node/crates/inference/src/lib.rs:476,558` и `server/internal/tokenizer/manager.go:644` | **Исправлено:** в `docs/node-setup.md` задокументированы `LLAMA_API_KEY` env var (без `--api-key` в argv) и `CORDOVA_LLAMA_API_KEY` / `--llama-api-key` для `--llama-url`. |
| 7 | **Medium** | Расхождение схем `versions.lock.json` / `pins.go` / `manager.go` / `contracts_gen.py` | `contracts/versions.lock.json:43-54` vs `server/internal/tokenizer/pins.go:14-18` vs `server/internal/tokenizer/manager.go:44-53` vs `scripts/contracts_gen.py` | В `versions.lock.json` поле называется `id`, пины `null` (`pending_operator_artifact`), и `contracts_gen.py` не читает этот файл. В `pins.go` поле называется `model_id` (без `artifact_sha256`), `DisallowUnknownFields()`. В `manager.go` добавлены `gguf_path`, `artifact_sha256`, `context_tokens`, `add_bos`, `parse_template_special`. Нет встроенного скрипта для детерминированного вычисления `tokenizer_sha256`/`template_sha256` из GGUF. |
| 8 | **Medium** | Порт и пользователь Monero RPC в Compose | `infra/compose.yaml:181,400,436,533` vs `infra/compose.prod.yaml:67,153,352,366` | В `infra/compose.yaml:181,533` `MONERO_WALLET_RPC_USER` по умолчанию `cordova`, тогда как в `infra/compose.prod.yaml:67,153` оба сервиса (`payments` и `backup`) уже выровнены на `cordova-wallet-rpc`. Однако RPC-порт stagenet-`monerod` в обоих файлах (`compose.yaml:400,436`, `compose.prod.yaml:352,366`) всё ещё задан как `18081` (порт mainnet) вместо стандартного stagenet-порта `38081`. |
| 9 | **Resolved** *(было Critical)* | Отсутствовал `--stagenet` в override `compose.prod.yaml` | `infra/compose.yaml:399,434` vs `infra/compose.prod.yaml:351,364` | Ранее `compose.prod.yaml` полностью заменял `command:` без `--stagenet`. **Исправлено:** `infra/compose.prod.yaml:351,364` явно восстанавливает `--stagenet` для `monero-wallet-rpc` и `monerod` (в отрендеренном `docker compose config` присутствуют оба `--stagenet`). При любом новом override проверяйте сохранение `--stagenet`. |
| 10 | **Low** | Неподдерживаемый `MONERO_NETWORK=testnet` | `server/cmd/cordova-server/main.go:128` vs `server/internal/wallet/wallet.go:137-150` | Справка `cordova-server` перечисляет `stagenet | testnet | mainnet`, но `ValidateAddressFormat` принимает **только** `stagenet` (теги `24`/`36`) и `mainnet` (теги `18`/`42`); для `testnet` любой адрес отвергается. |
