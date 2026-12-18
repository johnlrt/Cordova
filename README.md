# Cordova v1 (`deliciouscow`)

> **Другие языки:** [简体中文](README.zh-CN.md)

**Cordova v1** — децентрализованная по вычислительным мощностям, но централизованно маршрутизируемая и биллингуемая сеть сообщества для инференса LLM с OpenAI-совместимым API (`/v1/chat/completions`, `/v1/models`) и расчётами в целых **piconero** (`1 XMR = 10^12` piconero).

- **Архитектура и контракты:** [`docs/plan/PLAN.md`](docs/plan/PLAN.md) ([`PLAN-back.md`](docs/plan/PLAN-back.md), [`PLAN-front.md`](docs/plan/PLAN-front.md), [`PLAN-infra.md`](docs/plan/PLAN-infra.md))
- **Текущий статус и верификация:** [`docs/STATUS.md`](docs/STATUS.md) · [`docs/verification.md`](docs/verification.md) · [`ANALYSIS.md`](ANALYSIS.md)

> **Предупреждение о приватности (`privacy-v1`):** ноды сообщества получают промпты в открытом виде (plaintext) и технически способны их сохранять. Кроме того, до 1% допустимых пользовательских запросов могут дублироваться в памяти на вторую независимую ноду для верификации качества (`A11`). Не отправляйте секреты или данные, которые нельзя раскрывать обслуживающей ноде.

---

## Состав репозитория

- [`server/`](server/README.md) — Go control plane и 6 специализированных воркеров (`cordova-server`, `tokenizer`, `payments`, `event-publisher`, `ranker`, `projections`, `migrate`):
  - Auth и доступ: Argon2id, TOTP step-up, одноразовые recovery-коды, CSRF, `__Host-cordova_session`, API-ключи (`cvk_`), device-code enrollment и Ed25519 JWT для нод.
  - Протоколы и биллинг: C3 Node WebSocket (`/api/node/ws`), C4 Dashboard Live WebSocket (`/api/live`), OpenAI HTTP/SSE, целочисленный Redis Lua ledger (`> 2^53` + `WAITAOF`), C9 доверенный токенизатор.
  - Аналитика, антифрод и выплаты: Kafka 4.x KRaft outbox/ranker/projections, антифрод (`ShadowSampler`, `CanaryScheduler`, `CheckThroughputAnomaly`), single-writer `flock` Monero RPC (`C8`).
- [`node/`](node/README.md) — 8-крейтовый Rust-агент (`cordova-node`, `#![forbid(unsafe_code)]`): команды `login`, `run`, `status`, `logout`, `config`, C3 WebSocket, fail-closed `SOCKS5h` прокси, Ed25519-проверка `CatalogManifest` и управляемый subprocess `llama-server` (`--cache-reuse 0`, очистка слотов).
- [`frontend/`](frontend/README.md) — Svelte 5 + SvelteKit 2 (`adapter-static`) + TypeScript strict: маршруты `/`, `/login`, `/register`, `/recover`, `/dashboard/*`, `/docs/*`, strict CSP (без `DEV_MODE`-хелперов в production build).
- [`contracts/`](contracts/openapi.yaml) — единые схемы OpenAPI 3.1, Node/Live WS v1 (`contracts/ws/v1.schema.json`), Tokenizer C9 (`contracts/internal/tokenizer.schema.json`), [`versions.lock.json`](contracts/versions.lock.json) и генератор (`make contracts-gen && make contracts-check`). **Не редактируйте файлы в `contracts/generated/*` вручную.**
- [`infra/`](infra/compose.yaml) — Docker Compose (`compose.yaml`, `compose.{dev,test,prod,replica}.yaml`), Dockerfiles (`Dockerfile.{server,frontend,nginx,backup,node}`) на `alpine:3.25.1`, Nginx TLS/WS/SSE, Redis ACL/replica, Kafka 4.x KRaft, зашифрованные бэкапы `restic`, Prometheus/Alertmanager, скрипты проверки релизных артефактов ([`verify-artifact.sh`](infra/release/verify-artifact.sh), [`verify-artifact.ps1`](infra/release/verify-artifact.ps1)).
- [`scripts/`](scripts/cordova-dev.sh) — скрипты локального запуска (`cordova-dev.sh`, `cordova-dev.ps1`, [`start-node.bat`](scripts/start-node.bat)) и проверки/гейты (`config-check.sh`, `contracts-check.sh`, `network-check.sh`, `release-gate.sh`, `restore-drill.sh` и др.).
- [`tests/system/`](tests/system/adversarial_test.go) — кросс-сервисные тесты приватности, нагрузочной квалификации и adversarial-матрицы.
- [`docs/`](docs/STATUS.md) — спецификации (`docs/plan/`), операционные ранбуки ([`infra-runbook.md`](docs/infra-runbook.md), [`backend-runbook.md`](docs/backend-runbook.md), [`wallet-operations.md`](docs/wallet-operations.md), [`backup-restore.md`](docs/backup-restore.md), [`node-setup.md`](docs/node-setup.md), [`release-node.md`](docs/release-node.md)).

---

## Мини-гайд по запуску

### 1. Быстрый локальный запуск всего стека (Docker)

**Требования:**
- **Linux / macOS:** Docker Engine (или Docker Desktop) + Docker Compose v2 (`docker compose`), `bash`.
- **Windows:** Docker Desktop (Compose v2) + PowerShell 5.1 / 7+ (и встроенный `curl.exe`).
- Свободный порт `8443` на `127.0.0.1`.

> По умолчанию dev-профиль поднимает `nginx` (`https://localhost:8443`), `server`, `tokenizer`, `ranker`, `event-publisher`, `projections`, `redis`, `kafka` и `mock-node`. Сервисы `monerod`, `monero-wallet-rpc` и `payments` отключены (`profiles: ["payments"]`), реальные XMR и `mainnet` не используются.
> При первом запуске автоматически генерируются `.local/dev.env`, локальный CA/TLS сертификат, демо-аккаунт `devdemo` / `correcthorsebatterystaple` (данные и `DEMO_API_KEY` сохраняются в `.local/demo.env`) и подключается `mock-node` с моделью `cordova-chat-small-v1`.

**Linux / macOS:**
```sh
./scripts/cordova-dev.sh up       # подготовка .local/, запуск dev-стека и mock-node (или: make dev-up)
./scripts/cordova-dev.sh status   # статус сервисов (или: make dev-status)
./scripts/cordova-dev.sh logs     # логи сервисов (или: make dev-logs)
./scripts/cordova-dev.sh smoke    # E2E проверка UI, auth, mock-node и SSE (или: make dev-smoke)
./scripts/cordova-dev.sh down     # остановка без удаления volumes и .local/ (или: make dev-down)
./scripts/cordova-dev.sh reset    # полная очистка volumes и .local/ (требует подтверждения DELETE)
```

**Windows (PowerShell):**
```powershell
.\scripts\cordova-dev.ps1 up
.\scripts\cordova-dev.ps1 status
.\scripts\cordova-dev.ps1 logs
.\scripts\cordova-dev.ps1 smoke
.\scripts\cordova-dev.ps1 down
.\scripts\cordova-dev.ps1 reset
```

После `up`:
1. Откройте `https://localhost:8443` (подтвердите локальный dev-сертификат) — доступны `/dashboard`, `/dashboard/keys`, `/dashboard/nodes`, `/dashboard/billing`, `/docs/api`.
2. Или проверьте потоковый ответ из консоли (подставив `DEMO_API_KEY` из `.local/demo.env`):
   ```sh
   curl -skN https://localhost:8443/v1/chat/completions \
     -H "Authorization: Bearer <DEMO_API_KEY>" \
     -H "Content-Type: application/json" \
     -d '{"model":"cordova-chat-small-v1","stream":true,"messages":[{"role":"user","content":"hello"}]}'
   ```

---

### 2. Запуск ноды (`cordova-node`) на Windows / Linux / macOS

Подробная инструкция: [`docs/node-setup.md`](docs/node-setup.md).

**На Windows (быстрый запуск через `.bat`):**
1. Скачайте релизный архив `cordova-node-windows-x86_64-*.zip` со страницы **GitHub Releases** (либо соберите из исходников: `cd node && cargo build --release --locked -p cordova-node`).
2. Положите рядом с `cordova-node.exe` бинарник `llama-server.exe` (+ `.dll`) от зафиксированного в [`contracts/versions.lock.json`](contracts/versions.lock.json) релиза `ggml-org/llama.cpp` и файл модели `.gguf`.
3. Запустите [`scripts/start-node.bat`](scripts/start-node.bat) (ищет `cordova-node.exe` по явному `%CORDOVA_NODE_BIN%`, рядом со скриптом, в `release\node\` или `node\target\release\`) или используйте CLI напрямую.

**Через CLI (Windows / Linux / macOS):**
```sh
# 1. Привязка ноды к аккаунту (откроет/выведет verification URI и user_code)
cordova-node login --server https://<CORDOVA_HOST>

# 2. Подтвердите код в браузере на странице /dashboard/nodes

# 3. Запуск ноды (опционально с fail-closed прокси: --proxy socks5h://127.0.0.1:9050)
cordova-node run

# Проверка статуса и выход
cordova-node status
cordova-node logout
```

---

### 3. Сборка и проверки на хосте (без запуска dev-стека)

```sh
make config-check     # проверка Compose-конфигурации, секретов, портов и nginx SSE
make contracts-check  # проверка синхронизации OpenAPI/WS/C9 контрактов и 106 фикстур
make network-check    # проверка изоляции внутренних сетей и портов (наружу только nginx)
make test             # полный прогон проверок Go, Rust и Frontend
make build            # релизная сборка server/bin/*, node/target/release/cordova-node, frontend/build
make release-gate     # полный квалификационный гейт M0–M6 (19 проверок, нужен Docker)
```

---

### 4. Staging и Capped Production Pilot (Docker Compose)

> **Важно:** `MONERO_NETWORK=mainnet` запрещён до успешного прохождения всех гейтов `M0`–`M6` на `stagenet`, проверки реальной модели GGUF + `llama-server`, 1-часового `load-pilot`, `restore-drill` и юридической проверки.

1. **Топология:** 2 хоста в одном регионе — основной App-хост ([`infra/compose.yaml`](infra/compose.yaml) + [`infra/compose.prod.yaml`](infra/compose.prod.yaml)) и отдельный приватный хост под реплику Redis ([`infra/compose.replica.yaml`](infra/compose.replica.yaml)) по WireGuard/VPC с `REDIS_REQUIRE_REPLICA=1` (`WAITAOF`).
2. **Конфигурация:** заполните боевые секреты через `*_FILE` по шаблону [`infra/environments/prod.env.example`](infra/environments/prod.env.example), установите `DEV_MODE=0`, `DEV_INSECURE_COOKIES=0`, отключите swap/core dumps и настройте off-host `restic`.
3. **Документация для оператора:** перед выкаткой обязательно сверьтесь с [`docs/infra-runbook.md`](docs/infra-runbook.md), [`docs/wallet-operations.md`](docs/wallet-operations.md) и [`docs/backup-restore.md`](docs/backup-restore.md).
