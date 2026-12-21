# Cordova `v1.0.0-rc2` — Краткий отчёт по созданию и проверкам релиза

_Дата фиксации: 2026-12-18._

## 1. Метаданные релиза
- **Коммит (`main`):** `3ee6e3c3e7d37ec78f8ba4f4c452dbf84245b408` (`chore: add Windows node launcher scripts/start-node.bat`; базовый RC2-коммит: `492652d0904b51ab2687490cfed570d88a2c33c9`)
- **Аннотированные теги:** `v1.0.0-rc2`, `node-v1.0.0-rc2`
- **GitHub Draft Pre-release:** https://github.com/johnlrt/Cordova/releases/tag/untagged-e8ee94e7a7ea8b84aa42
  - Прикреплённые артефакты (6): `cordova-node-windows-x86_64-rc2.zip`, `SHA256SUMS`, `sbom-server.cdx.json`, `sbom-frontend.cdx.json`, `sbom-backup.cdx.json`, `sbom-nginx.cdx.json`
- **Локальный Windows-архив (unsigned RC2):** `release/cordova-node-windows-x86_64-rc2.zip` (`4 815 259` байт, SHA-256: `4419d94155556bbb98c23f119717cfc4beec054df9e3220bf4b79a9afb5995e0`), `release/SHA256SUMS` (`61` файл, проверено `sha256sum -c`)

## 2. Локальные и контейнерные проверки (`PASS`)
| Проверка | Результат | Ключевые детали |
| --- | --- | --- |
| `scripts/config-check.sh`, `network-check.sh`, `contracts-check.sh` | **PASS** | `106/106` фикстур, `8` файлов контрактов в sync (Go `2/2`, Rust `2/2`), `gofmt` чист |
| Статические и security-сканеры | **PASS** | `actionlint` (`0`), `shellcheck` (`0`), `hadolint` (`5/5`), `trivy fs` (`0` CVE / `0` секретов), `gosec` (`0`), `govulncheck` (`0`), `npm audit` (`0`), `cargo audit v0.23.0` (`0` CVE / 239 deps, 1 allowed warning `RUSTSEC-2026-0543` на `chrono`) |
| `trivy image` (`--severity HIGH,CRITICAL --exit-code 1`) | **PASS (`4/4` образов `rc2`)** | `0` HIGH/CRITICAL во всех 4 образах (`alpine:3.25.1`): `cordova-server:rc2` (`sha256:4615add6...`), `cordova-frontend:rc2` (`sha256:7533b553...`), `cordova-backup:rc2` (`sha256:fb9c0305...`), `cordova-nginx:rc2` (`sha256:5518c633...`) |
| Go Linux `-race` на живых Docker Redis + Kafka | **PASS** | Все пакеты `go test -race -p 2 -count=1 ./...` (`0` ошибок, `0` гонок данных); Go fuzz `10s` (`1 046 160` execs) |
| Rust `cordova-node` (8 крейтов, `#![forbid(unsafe_code)]`) | **PASS** | `cargo fmt --check`, `cargo clippy -- -D warnings`, `cargo test --workspace --locked` (`33/33`), release `.exe` |
| Frontend (`Svelte 5 / SvelteKit 2`) | **PASS** | `npm ci`, `contracts:check`, `check` (`0`), `lint` (`0`), `test` (`14/14`), `build` (без `DEV_MODE` credit helper) |
| `restore-drill` (`rc2`) и `test-privacy` | **PASS** | `cordova-backup:rc2` (`restic 0.20.0`) + Redis: `RTO=3.05s`, `RPO=0`; `TestEndToEndPrivacySentinel` (`0` утечек) |
| `TestAdversarialThreatMatrix` | **PASS (MemoryStore)** | `0.99s` на `MemoryStore` + `SimpleEstimator` |

## 3. Проверки GitHub Actions (после пуша тегов `2026-12-18`)
| Workflow / Run ID | Статус | Детали по джобам |
| --- | --- | --- |
| `CI` (`50217723772`, `main`) | **FAIL** | `config-contracts-linters`, `frontend`, `node`, `server`, `audit-quick`: **success**; `smoke-and-edge` (`make test-edge`): **failure** |
| `Integration & Qualification` (`50217723851`, `main`) | **FAIL** | `backend-redis-kafka`: **success**; `browser-wcag`: **failure** |
| `OCI Images, SBOM & Cosign Sign` (`50153419269`, `main`) | **PASS** | `build-scan-sign` (сборка + Syft + Trivy, без registry push): **success** |
| `OCI Images, SBOM & Cosign Sign` (`50217742558`, `v1.0.0-rc2`) | **FAIL** | `build-scan-sign`: **failure** (на тегах `v*` требуется заданная переменная `vars.GHCR_REGISTRY`) |
| `Node Release Matrix` (`50217742596`, `node-v1.0.0-rc2`) | **CANCELLED** | `linux-x86_64`, `linux-aarch64`, `windows-x86_64`: **success**; `macos-14` джобы: **cancelled**; `package-and-sign`: **skipped** |

## 4. Открытые блокеры до Staging Live и Mainnet Pilot
1. Разобрать и исправить падения CI в джобах `smoke-and-edge` (`make test-edge`) и `browser-wcag`.
2. Выполнить `10m` фаззинг Go/Rust и `LOAD_DURATION=3600s make load-pilot`.
3. Пройти живые Staging-гейты: `R2` (`CORDOVA_LIVE_GGUF` + pinned `llama-server` + Ed25519 `CatalogManifest`), `R3` (синхронизированный `monerod`/`wallet-rpc` `stagenet`, сверка `diff = 0`), `I7` (алерты Alertmanager).
4. Задать `vars.GHCR_REGISTRY` и секреты подписи/деплоя (`COSIGN_KEY`, `RELEASE_SIGNING_KEY`, `DEPLOY_*`), перезапустить теги `v*` / `node-v*` и дождаться macOS-раннеров.
5. `MONERO_NETWORK=mainnet` остаётся **запрещённым** до прохождения пунктов 1–4 и готовности `R7`.
