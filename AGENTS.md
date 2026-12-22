# AGENTS.md

## 2026-12-15 — Full audit

### Project Summary
Cordova v1 is a community-hosted, OpenAI-compatible (`/v1/chat/completions`) LLM inference network metered in whole Monero piconero (`1 XMR = 1e12`). It consists of a Go control plane and 6 specialized worker binaries (`server/`), an 8-crate `#![forbid(unsafe_code)]` Rust inference node daemon (`node/`), a Svelte 5 static dashboard (`frontend/`), shared OpenAPI/WS/tokenizer contracts (`contracts/`), and Docker/Nginx/Redis/Kafka/Monero infrastructure (`infra/`). The authoritative plan is `docs/plan/PLAN.md` (with `PLAN-back.md`, `PLAN-front.md`, `PLAN-infra.md`); there is no root `PLAN.md` and no `.git` repo in this workspace.

### Verified Build / Test / Lint Commands
- **Config & network checks (no Docker daemon needed):**
  - `bash scripts/config-check.sh` → PASS (`0.05s`)
  - `bash scripts/network-check.sh` → PASS (`<1s`)
- **Contracts & codegen sync:**
  - `bash scripts/contracts-check.sh` → PASS (`10.0s`; `106/106` fixtures, 8 generated files, Go `2/2`, Rust `2/2`)
- **Go server & workers (`server/`):**
  - `gofmt -l server contracts/generated/go` → clean
  - `cd server && go vet ./... && go test -race -count=1 -cover ./...` → PASS (`57.1s`; `47` passed, `0` failed, `14` skipped without `REDIS_ADDR`/`KAFKA_BROKERS`/`CORDOVA_LIVE_GGUF`)
- **Rust node (`node/`):**
  - `cd node && cargo fmt --check && cargo clippy --workspace --all-targets -- -D warnings && cargo test --workspace --locked` → PASS (`32.4s`; `28` passed, `0` failed)
- **Frontend (`frontend/`) — currently BLOCKED on this host:**
  - `cd frontend && npm run check && npm run lint && npm test` → exit `127` (`svelte-kit: command not found`; `frontend/node_modules` not installed)
- **Docker integration / E2E / adversarial / load (`make release-gate`) — currently BLOCKED on this host:**
  - Docker daemon is not running; `scripts/test-adversarial.sh:8` also runs `go mod tidy` (mutates `tests/system/go.mod`/`go.sum`).

### Key File Map
- **Plans & Status:** `docs/plan/PLAN.md`, `docs/plan/PLAN-{back,front,infra}.md`, `docs/STATUS.md`, `docs/verification.md`
- **Contracts:** `contracts/{openapi.yaml,versions.lock.json}`, `contracts/ws/v1.schema.json`, `contracts/internal/tokenizer.schema.json`, `scripts/contracts_gen.py`
- **Go Server (`server/`):** `cmd/{cordova-server,tokenizer,payments,event-publisher,ranker,projections,migrate}/main.go`, `internal/{httpapi,ledger,store,storage/redis/lua,router,limits,recovery,ws,tokenizer,events,ranking,projections,antifraud,wallet,worker,observability}/`
- **Rust Node (`node/`):** `crates/{cordova-node,protocol,ws-client,credentials,hardware,proxy,model-manager,inference}/src/`, `fuzz/fuzz_targets/envelope_parser.rs`
- **Frontend (`frontend/`):** `src/routes/**`, `src/lib/{api,live,state,domain,components}/`, `scripts/externalize-inline-scripts.mjs`
- **Infra & CI:** `infra/compose*.yaml`, `infra/Dockerfile.{server,node,frontend}`, `infra/{nginx,redis,kafka,backup,monitoring,release,environments}/`, `.github/workflows/{ci,integration,audit,fuzz,images,deploy,node-release}.yml`
- **System Tests & Out-of-Plan Prototype:** `tests/system/{adversarial,privacy,load_pilot}_test.go`; `mini/` (out-of-plan Node prototype — do not deploy)

### Plan Status Snapshot (see `ANALYSIS.md` §1 for full table)
- **Overall verdict: RED** — 34 findings (**2 Critical, 19 High, 12 Medium, 1 Low**).
- **M0 (Partial):** Contracts/codegen (`106/106`) pass; live GGUF and live stagenet spikes remain unverified.
- **M1–M3 (Broken/Divergent):** Critical `X-Request-ID` billing bypass, spoofable rate limits, `/api/live` missing cookie auth, `CATALOG_VERSION` `"v1-m1"` mismatch, broken node trust boundaries, `VerifyLedgerIntegrity` missing hash checks, and `RedisStore` full-DB reload omitting `tx.Holds`.
- **M4A–M4B (Broken/Divergent):** Antifraud unwired, `projections` unread, `ranking` uptime locked at `1.0`, `int64` overflow in payout fee split, stranded `"queued"` payouts, and hold-release re-maturity collision.
- **M5–M6 (Broken/Divergent / Unverifiable):** Unauthenticated prod Redis (`protected-mode no`, `acl.template` `~*`), plaintext prod Kafka, broken `backup` container entrypoint, 21/25 Prometheus metrics always zero, stubbed CI signing/release/deploy/Go-fuzzing; frontend & Docker suites unverified here.

### Known Landmines (Highest-Severity Pointers)
- **Free inference / billing bypass:** `server/internal/httpapi/server.go:125-128`, `openai_handlers.go:237-240, 609`, `ledger/redis_scripts.go:193-199` (client `X-Request-ID` used as ledger `operation_id`).
- **Payout `int64` overflow:** `server/internal/worker/worker.go:477, 596` (`(totalFee * amount) / totalBatchAmount` overflows > `9.22e18` post-broadcast).
- **Rate-limit spoof & Argon2id OOM:** `server/internal/limits/limits.go:97-121, 285-314`, `infra/nginx/nginx.conf:34-101`, `server/internal/auth/auth.go:34-38, 200-272`.
- **Unauthenticated prod Redis / plaintext Kafka:** `infra/redis/redis.conf:2`, `infra/redis/acl.template:6,9,12`, `server/internal/store/redis.go:36-41`, `infra/compose.prod.yaml:41-109`.
- **Node trust & auto-unquarantine:** `server/internal/ws/ws.go:565, 695-709`, `ws/control.go:306-453`, `recovery/recovery.go:68-73`, `router/router.go:774-781`.
- **Rust node defaults & slot bugs:** `node/crates/cordova-node/src/main.rs:120-132, 198, 259-266` (`catalog_key: None`, empty host allowlist, `REDACTED` proxy clobber), `model-manager/src/lib.rs:112, 119-123, 222`, `inference/src/lib.rs:356, 563, 597, 723` (`id_slot: 0`, UTF-8 lossy), `ws-client/src/lib.rs:696` (cancel leaks KV slot).
- **Silent fail-open & env drift:** `cmd/cordova-server/main.go:88-127` (`CATALOG_VERSION="v1-m1"`), `cmd/payments/main.go:38, 114` (`StrictC8=false`), workers ignoring `*_FILE` env vars.
- **Ledger/payout state bugs:** `ledger/integrity.go:23-68`, `ledger/store_ops.go:857-888`, `worker/worker.go:360-406, 627, 773`, `antifraud/holds.go:116-120`, `store/redis.go:147-461` (`tx.Holds` not persisted).

### What Was Already Checked (2026-12-15)
- Full source read of all Go `cmd/` + `internal/` packages, all 8 Rust node crates + fuzz target, core Svelte 5 libs/routes, all `infra/` Compose/Docker/nginx/Redis/Kafka/backup/monitoring/release files, all 7 `.github/workflows/*.yml`, `tests/system/`, `scripts/`, and `mini/`.
- Ran `config-check.sh`, `network-check.sh`, `contracts-check.sh`, `gofmt`, `go vet`, `go test -race -cover`, `cargo fmt/clippy/test`.

### What Was NOT Checked / Unresolved
- Frontend `npm run check/lint/test` and Playwright/Axe WCAG E2E (`frontend/node_modules` absent).
- All Docker-backed Redis/Kafka/Nginx/backup-restore/system/load/adversarial tests (Docker daemon stopped).
- External security scanners (`gosec`, `govulncheck`, `cargo-audit`, `npm audit`, `trivy`, `shellcheck`, `hadolint`, `actionlint`) not installed on this host.
- Live `llama-server` + signed GGUF weights, real GPUs, live Monero stagenet daemon, and Windows/macOS release packaging.

### Ground Rules for Future Agents
- Do **not** edit contracts manually in `contracts/generated/*` or `frontend/src/lib/api/generated/contracts.ts` — edit `contracts/` schemas and run `make contracts-gen && make contracts-check`.
- Do **not** trust `docs/STATUS.md` or `tests/system/adversarial_test.go` / `load_pilot_test.go` assertions blindly (see `ANALYSIS.md` §5 for masked bugs).
- Never modify source, test, config, or lockfiles during read-only audit tasks; never commit or deploy `mini/`.
- Full evidence, verbatim outputs, and detailed findings live in **`ANALYSIS.md`** (source of truth).

## 2026-12-15 — Remediation pass

- **Status:** Remediation pass complete against `ANALYSIS.md` (34 findings: **31 fixed, 0 false-positive, 3 blocked, 0 deferred**).
- **Fixed counts by severity:** Critical `2/2` (`✅ Fixed`), High `19/19` (`✅ Fixed`), Medium `9/12` (`✅ Fixed`) + `3/12` (`⛔ Blocked`), Low `1/1` (`✅ Fixed`).
- **Environment constraints & blockers:** `frontend/node_modules` absent (no `npm` deps installed), Docker daemon stopped, `gosec`/`shellcheck`/`hadolint`/`actionlint`/`trivy`/`cosign` absent locally.
- **Verification after final edit:**
  - `bash scripts/config-check.sh` -> PASS
  - `bash scripts/network-check.sh` -> PASS
  - `bash scripts/contracts-check.sh` -> PASS (`106/106` fixtures, 8 files in sync, Go `2/2`, Rust `2/2`)
  - `gofmt -l server contracts/generated/go` -> clean
  - `cd server && go vet ./... && go build ./... && go test -race -count=1 ./...` -> PASS (`0` failed, `14` skipped without `REDIS_ADDR`/`KAFKA_BROKERS`/`CORDOVA_LIVE_GGUF`)
  - `cd server && go test ./internal/ws/... -run='^$' -fuzz=FuzzDecodeEnvelopeStrict -fuzztime=3s` -> PASS (`265,947` execs)
  - `cd tests/system && go vet ./...` -> PASS
  - `cd node && cargo fmt --check && cargo clippy --workspace --all-targets -- -D warnings && cargo test --workspace --locked` -> PASS (`31` passed, `0` failed)
- **Next agent starting point (3 `⛔ Blocked` Medium findings in `ANALYSIS.md`):**
  1. `LOG-M7` (`ANALYSIS.md` §3): Go TOTP rotation + `handleRecover` wipe verified; `frontend/src/lib/live/connection.ts` (`seq === inSeq+1`, `session_id`) updated by inspection — run `cd frontend && npm ci && npm run check && npm run lint && npm test`.
  2. `SEC-M2` (`ANALYSIS.md` §4): `infra/release/verify-artifact.{sh,ps1}` hardened and `.sh` tested with `openssl`; implement/verify live `.github/workflows/{images,node-release,deploy}.yml` signing, packaging, and deploy in CI with registry/signing credentials.
  3. `SEC-M4` (`ANALYSIS.md` §4): Non-root `USER`, `healthcheck`, and `limits` added to `Dockerfile.frontend`/`compose*.yaml` (`config-check.sh` PASS); pin external CI tool `@sha256` digests in `.github/workflows/{ci,images,audit}.yml` (`hadolint`, `syft`, `trivy`, `cosign`) and run Docker integration/`make release-gate` + `gosec ./...`.
- **New landmines surfaced:**
  - `ws.Envelope` strict JSON decoding (`DecodeStrictJSON` on C3 frames) rejects any extra field — structs must carry all C3 `contracts/ws/v1.schema.json` properties (`LastChunkIndex`, `CommandID`, `OperationType`).
  - Equal node `RankScore` ties fall back to Go map iteration order unless ranked distinctly in multi-node tests (`api_test.go:TestOutputLimitRefundReserveBeforeRouteAndExcludeOwners` stabilized).
  - `RedisStore` `WithLock`/`WithReadLock` no longer populates `tx.Ledger` (removed unbounded `XRANGE ledger`), while `tx.Holds` is now persisted/reloaded; full non-ledger `WithLock` decomposition remains a larger `store.Store` interface refactor.
  - Clock callbacks shared with background HTTP/WS goroutines must use a mutex under `-race` (`api_test.go`).

## 2026-12-18 — Full audit

### Project Summary
Cordova v1 (`deliciouscow`, commit `3ee6e3c` on `main`) is a community-hosted, OpenAI-compatible (`/v1/chat/completions`, `/v1/models`) LLM inference network metered in whole Monero piconero (`1 XMR = 1e12`). It comprises a Go control plane and 6 worker binaries (`server/`), an 8-crate `#![forbid(unsafe_code)]` Rust node daemon (`node/`), a Svelte 5 static dashboard (`frontend/`), shared OpenAPI/WS/C9 contracts (`contracts/`), and Docker/Nginx/Redis/Kafka/Monero infrastructure (`infra/`). Authoritative specification: `docs/plan/PLAN.md` (`PLAN-{back,front,infra}.md`).

### Verified Build / Test / Lint Commands (Windows 11 host, 2026-12-18)
- **Config, network & contracts (via Git Bash `C:\Program Files\Git\bin\bash.exe`; default `C:\WINDOWS\system32\bash.exe` fails WSL `/bin/bash`):**
  - `bash scripts/config-check.sh` → exit `0`, PASS
  - `bash scripts/network-check.sh` → exit `0`, PASS
  - `bash scripts/contracts-check.sh` → exit `0`, PASS (`106/106` fixtures, `8` files in sync, Go `2/2`, Rust `2/2`)
- **Go server & static checks (`server/`):**
  - `gofmt -l server contracts/generated/go` → exit `0` (clean)
  - `cd server && go vet ./... && gosec -quiet ./... && govulncheck ./...` → exit `0` (`0` issues, `0` vulns)
  - `cd server && go test -count=1 -cover ./...` → exit `0` (`27.27s`; `82` passed, `0` failed, `14` skipped without `REDIS_ADDR`/`KAFKA_BROKERS`/`CORDOVA_LIVE_GGUF`; **48.4%** statement coverage; `-race` skipped on Windows without `gcc`)
- **Rust node (`node/`):**
  - `cd node && cargo fmt --check && cargo clippy --workspace --all-targets -- -D warnings && cargo test --workspace --locked` → exit `0` (`15.43s`; `33` passed, `0` failed)
- **Frontend (`frontend/`):**
  - `cd frontend && npm run check && npm run lint && npm test && npm audit --audit-level=high` → exit `0` (`svelte-check` 0 errors/warnings, `eslint` 0 errors, Vitest `5/5` files / `14/14` passed in `356ms`, `0` vulns)
- **System / Extra / CI:**
  - `actionlint -no-color .github/workflows/*.yml` → exit `0`
  - `cd tests/system && go vet ./...` and `RUN_ADVERSARIAL=1 go test -count=1 -v -run TestAdversarialThreatMatrix ./...` → exit `0` (`2.324s`; `MemoryStore` + `SimpleEstimator` caveat)
  - `cd tools/cordova-user-test && go vet ./...` → exit `0`
  - **Blocked / failing CI:** `make test-edge` (`smoke-and-edge` CI) fails on `/api/live` missing `Cookie`/`Origin`; `make test-product` (`browser-wcag` CI) fails in `isolation.spec.ts:51` (`VITE_DEV_MODE` unset on build).

### Key File Map
- **Plans & Status:** `docs/plan/PLAN.md`, `docs/plan/PLAN-{back,front,infra}.md`, `docs/STATUS.md`, `docs/verification.md`, `docs/RELEASE_RC2.md`
- **Contracts:** `contracts/{openapi.yaml,versions.lock.json}`, `contracts/ws/v1.schema.json`, `contracts/internal/tokenizer.schema.json`, `scripts/contracts_gen.py`
- **Go Server (`server/`):** `cmd/{cordova-server,tokenizer,payments,event-publisher,ranker,projections,migrate}/main.go`, `cmd/cordova-server/wizard.go`, `internal/{httpapi,ledger,store,storage/redis/lua,router,limits,recovery,ws,tokenizer,events,ranking,projections,antifraud,wallet,worker,observability}/`
- **Rust Node (`node/`):** `crates/{cordova-node,protocol,ws-client,credentials,hardware,proxy,model-manager,inference}/src/`, `fuzz/fuzz_targets/envelope_parser.rs`
- **Frontend (`frontend/`):** `src/routes/**`, `src/lib/{api,live,state,domain,components}/`, `tests/browser/*.spec.ts`
- **Infra, CI & Extras:** `infra/compose*.yaml`, `infra/Dockerfile.{server,node,frontend,nginx,backup}`, `infra/{nginx,redis,kafka,backup,monitoring,release,environments}/`, `.github/workflows/*.yml`, `scripts/start-node.bat`, `tools/cordova-user-test/`, `mini/` (out-of-plan — do not deploy)

### Plan Status Snapshot (see `ANALYSIS.md` §1)
- **Overall verdict: RED** — **41 findings (2 Critical, 23 High, 13 Medium, 3 Low)**.
- **M0 (`🟡 Partial`):** Contracts/fixtures pass (`106/106`), but `cordova-chat-small-v1` hashes are `null` (`pending_operator_artifact`) and live GGUF/stagenet spikes remain unverified.
- **M1–M3 (`⚠️ Broken/Divergent`):** `LOG-C1` swallowed `ExecRefund` + `ClearActiveRequest` leaks `user.reserved`; non-streaming `clientCancelled` bills undelivered output; `test-edge.sh` breaks `/api/live`; Rust node has dirty KV-slot 2s abort leak, `reqwest` proxy leak, non-loopback `--llama-url`, raw error/SSE leaks, dead `ModelManager` lease guard, C1 manifest signature & IPv4-mapped SSRF gaps, and uncancelled disconnect tasks; Go `ws`/`router` has `Hub.catalogVer` race, `welcome` ghost leak, untrusted `model.state` `MaxSlots`, duplicate `benchmark.result` `slot_index`, and `ensureChild` 2s recovery deadlock.
- **M4A–M4B (`⚠️ Broken/Divergent`):** `CanaryScheduler` ignores target node & pays before verifying; `BenchmarkTracker` is unwired; `ranking.Processor` corrupts duplicate offsets & un-quarantines nodes; `OutboxPublisher` never trims (`XLen` backpressure) & Kafka consumers skip errors; `ReconcileWalletAndLedger` fails on unconfirmed deposits & omits fees; `LuaReorgReversalScript` stalls on `cash_hot < depositD`; `EarningLot` never updates on payout; `WAITAOF` leaves `control:payouts` open.
- **M5–M6 (`⚠️ Broken/Divergent` / `🔍 Unverifiable`):** `SEC-C1` `compose.prod.yaml` omits `REDIS_PASSWORD_FILE`, `KAFKA_TLS_DIR`, and `SASL_SSL` broker-1 healthcheck; `compose.replica.yaml`, `backup/snapshot.sh`, `deploy.yml`, `browser-wcag` (`isolation.spec.ts:51`), and `cordova-dev.ps1` fail; `10m` fuzz, `1h` load pilot, live GGUF/stagenet, `I7`, and legal review remain unverified.

### Known Landmines (Highest-Severity Pointers)
- **Prod Compose broken:** `infra/compose.prod.yaml:6-116`, `infra/compose.replica.yaml:2-36`, `infra/backup/snapshot.sh:40-48`, `infra/compose.yaml:40-65, 353-358, 479-511`
- **Reservation leak & billing bugs:** `server/internal/httpapi/openai_handlers.go:921-925, 951-953, 1139-1244` (`ExecRefund` + `ClearActiveRequest`, non-stream cancel billing)
- **Fail-open wizards & auth oracles:** `server/cmd/cordova-server/main.go:152-193`, `node/crates/cordova-node/src/main.rs:264-266, 438, 588, 616`, `server/internal/httpapi/auth_handlers.go:261-265`, `node_handlers.go:17-26, 297-358`, `server.go:305-360`
- **Rust node KV/proxy/SSRF/C3 bugs:** `node/crates/ws-client/src/lib.rs:441-492, 557-775, 860-971`, `inference/src/lib.rs:209-229, 289-295, 333-395, 570-598, 1020-1062`, `model-manager/src/lib.rs:49-104, 429, 576`
- **Ledger/payments/antifraud state bugs:** `server/internal/worker/{reconcile.go:264-279, worker.go:361-482, 711-735, 886-904}`, `ledger/{integrity.go:55-159, store_ops.go:88-130, redis_scripts.go:740-743}`, `store/{redis.go:197-480, 684-690, migrate.go:56-94}`, `antifraud/{canary.go:171-241, benchmark.go:53-68}`, `ranking/rank.go:312-470`, `events/outbox.go:38-56`
- **WS/Tokenizer/CI breaks:** `server/internal/ws/{ws.go:333-335, 760-826, control.go:357-576}`, `tokenizer/manager.go:348-650`, `scripts/test-edge.sh:147-157`, `frontend/tests/browser/isolation.spec.ts:51`, `.github/workflows/deploy.yml:28-71`

### What Was Already Checked (2026-12-18)
- Systematic read of all Go `cmd/` + `internal/` packages, all 8 Rust crates + fuzz target, Svelte 5 `frontend/src/` + browser specs, `infra/` Compose/Docker/nginx/Redis/Kafka/backup/monitoring/release files, all 7 `.github/workflows/*.yml`, `scripts/`, `tests/system/`, `tools/cordova-user-test/`, and `mini/`.
- Executed `config-check.sh`, `network-check.sh`, `contracts-check.sh`, `gofmt`, `go vet`, `gosec`, `govulncheck`, `actionlint`, `go test -count=1 -cover` (`48.4%`), `TestAdversarialThreatMatrix`, `cargo fmt/clippy/test`, `npm run check/lint/test/audit`.

### What Was NOT Checked / Unresolved
- Live Docker Compose stacks (`make smoke`, `make test-edge`, `make test-product` Playwright/Axe, `make restore-drill`, `make test-privacy`, `make load-pilot`, `make release-gate`), Go `-race` on Linux, `10m` Go/Rust fuzz soaks, live `llama-server` + signed GGUF (`CORDOVA_LIVE_GGUF`), live Monero `stagenet` daemon, and Alertmanager `I7` webhook delivery.

### Ground Rules & Source of Truth
- Never edit `contracts/generated/*` or `frontend/src/lib/api/generated/contracts.ts` manually; edit `contracts/` schemas and run `make contracts-gen && make contracts-check`.
- Never commit or deploy `mini/`, `exe/`, or `dist-win-test/`, and never modify source/test/config/lockfiles during read-only audits.
- Full evidence, verbatim code quotes, and all 41 findings live in **`ANALYSIS.md`**.

## 2026-12-18 — Remediation pass (P0–P3)

- **Status:** Remediation pass complete against `ANALYSIS.md` (`41/41` findings addressed across `P0 -> P1 -> P2 -> P3`: `39` fixed and verified locally; `2` [`SEC-H12` live `deploy.yml` SSH host, `SEC-M5` live `COSIGN_KEY`/registry/multi-OS CI runners] fixed in configs/workflows and `actionlint`/`hadolint`/`edge` verified, remaining gated on CI secrets/runners). `mini/` removed from git.
- **Post-final-edit verification (`2026-12-18`):**
  - `bash scripts/config-check.sh`, `bash scripts/network-check.sh`, `bash scripts/contracts-check.sh` (`106/106` fixtures, Go `2/2`, Rust `2/2`), `gofmt -l server contracts/generated/go`, `actionlint` (`7/7`), containerized `shellcheck`, containerized `hadolint` (`5/5` incl. `Dockerfile.{nginx,backup}`) → all `exit 0`.
  - `cd server && go vet ./... && gosec -quiet ./... && govulncheck ./... && go test -count=1 -cover ./...` → `exit 0` (`16.3s`; `98` PASS, `0` FAIL, `17` SKIP, **`52.6%`** coverage; `gosec` 0, `govulncheck` 0).
  - Containerized Linux Go (`CGO_ENABLED=0`, `-p 1`) vs live Docker Redis AOF + Kafka 4.0.0 → `exit 0` (`26.93s`; `113` PASS, `0` FAIL, `2` SKIP; Alpine `apk add gcc musl-dev` timed out on `dl-cdn.alpinelinux.org` after the final 3-line C3 `nil`->`[]` fix, whereas prior Linux `-race` passed `48.12s` across all 16 packages).
  - Live-Redis `TestAdversarialThreatMatrix` (`1.34s`, `exit 0`) + live-Redis/Kafka `TestEndToEndPrivacySentinel` (`11.14s`, `exit 0`) + 5-step Restic restore drill (`snap_time=16.4s`, `observed_rto=3.95s`, `exit 0`).
  - `cd node && cargo fmt --check && cargo clippy --workspace --all-targets -- -D warnings && cargo test --workspace --locked` → `exit 0` (`10.75s`; `40` PASS, `0` FAIL across `node/` crates; `42/42` incl. contracts).
  - `cd frontend && npm run check && npm run lint && npm test && npm run build && npm audit --audit-level=high` → `exit 0` (`0` errors, `18/18` Vitest, `0` high vulns).
  - Windows PowerShell (`MSYS_NO_PATHCONV=1`, `--ssl-no-revoke`) Edge + `smoke-m1` (`22s`, `exit 0`) + Playwright (`--workers=2`, `36.7s`, `exit 0`: `12/12` across Chromium, Firefox, WebKit incl. light & dark Axe WCAG 2.2 AA).
- **New invariants & Windows runner caveats:**
  - `SEC-H1` fail-closed defaults mean dev unverified prompt smoke requires explicit opt-in (`DEV_PASSTHROUGH_MESSAGES=1` on `cordova-server` + `--dev-allow-unverified-prompt` on `cordova-node`, wired only in `scripts/smoke-m1.sh` and `infra/compose.dev.yaml`).
  - `ws.Hub.StartAttempt` and `Hub.StartBenchmark` must normalize `nil` Go slices (`InputTokenIDs`, `Stop`) to `[]int{}` / `[]string{}` because Rust `cordova_contracts::InferenceStartPayload` (`#[serde(deny_unknown_fields)]`) rejects JSON `null`.
  - Under Git Bash on Windows, Docker bind mounts in `scripts/{test-edge,test-browser-edge,smoke-m1}.sh` require `$env:MSYS_NO_PATHCONV="1"` with Windows host paths, `curl.exe` Schannel requires `--ssl-no-revoke` for the local CA, and `scripts/restore-drill.sh:66` `--user "$(id -u):$(id -g)"` fails against Windows bind mounts (`197609:197121` SID); keep Playwright at `--workers=2` against single-process `cordova-server` so parallel Argon2id slots do not trigger nginx `502`.
- **Remaining externally blocked items (see `docs/verification.md`):** M0 signed GGUF/`llama-server` parity (`CORDOVA_TEST_GGUF`, legacy alias `CORDOVA_LIVE_GGUF`), live synced `stagenet` `monerod`/`monero-wallet-rpc` (`MONERO_WALLET_RPC`), 2-host Linux staging deployment, live post-edit Linux `-race` re-run, CI registry/signing/SSH secrets, and `MONERO_NETWORK=mainnet` / legal sign-off (`R7`).

## 2026-12-22 — Pre-push swarm readiness (`catalog.snapshot`, `I7`, Rust `10m` fuzz)
- **Signed `catalog.snapshot`:** `server/internal/ws/catalog.go`, `ws.go`, `cmd/cordova-server/main.go` (incl. `CATALOG_MANIFESTS_FILE` + `CATALOG_PUBKEY_HEX`, `gosec` G706 clean at `main.go:336`) now emit `[]contracts.CatalogManifest` with canonical Ed25519 signature; Go fixture `server/internal/ws/testdata/catalog_snapshot_signed.json` verified in Rust `cordova-node-model-manager` (`test_go_server_catalog_snapshot_fixture_compat`, `4/4`).
- **Scripts & docs aligned:** Canonical `CORDOVA_TEST_GGUF` and `MONERO_WALLET_RPC` (+ `MONERO_WALLET_RPC_PASS_FILE` `0600` curl `-K`) with legacy fallbacks across `scripts/{test-payments-stagenet,release-gate,verify-foundations}.sh` and `docs/{node-setup,staging-m0-stagenet-runbook,staging-checklist}.md` (`bash -n` & `shellcheck` `exit 0`).
- **I7 Alertmanager webhook drill:** **PASS** (`prom/alertmanager:v0.28.1` + unmodified `infra/monitoring/alertmanager.yml`, `firing` + `resolved` HTTP `200`, `5m39s`, `.local/i7-drill.log`, temp resources removed).
- **Rust 10m `cargo-fuzz` (`node/fuzz/fuzz_targets/envelope_parser.rs`):** **PASS** (`rustlang/rust:nightly`, `cargo-fuzz v0.13.2`, **`39,562,524` runs / `601s`**, `65,827 exec/s`, `cov: 1910`, `ft: 8042`, `0` crashes, `.local/rust-fuzz-10m.log`, container removed).
- **Final `verifier` regression:** `config`/`network`/`contracts` (`106/106`), `gofmt`, `go vet`, `gosec` `0`, `server` `124` pass / `17` skip / `0` fail, `node` `fmt`/`clippy`/`test` `41/41`, `frontend` `check`/`lint`/`test` `18/18`, `actionlint` `exit 0`.

## 2026-12-22 — Qualification run (`stress-qual.log` & `load-pilot-redis-1h.log`)
- **Go 10m fuzz (`FuzzDecodeEnvelopeStrict`):** **PASS** (`exit=0`, `601.329s` / `609.61s` total, `execs: 48,454,916`, `new interesting: 386`, `total: 738`, `0` crashes).
- **1h load-pilot (`TestLoadPilot100SocketsAnd20Streams`, live Docker `redis:7.4.2-alpine --appendonly yes`, `everysec`):**
  - `2026-12-22` (`LOAD_DURATION=30s`, post hot-path `loadTx` removal + `XADD` + `welcome`-before-register + 80 keys): **PASS** (`94.67s`, `100/100` nodes, `completed=1570`, `errors=0`, `error_codes=map[]`, `churn_events=5`, `p50=12.15ms`, `p95=22.89ms`, `p99=25.74ms`, `cordova_reservations_active=0`).
  - `2026-12-22` (`LOAD_DURATION=3600s`, `.local/load-pilot-redis-1h.log`): **PASS** (`exit=0`, `3664.43s` / `3665.81s` wrapper, `100/100` nodes, **`completed=184669`**, **`errors=0`**, `error_codes=map[]`, **`churn_events=600`**, **`p50=11.78ms`**, **`p95=16.85ms`**, **`p99=20.78ms`**, **`cordova_reservations_active=0`**).
  - Key fixes: added direct Redis fast-path helpers in `server/internal/store/helpers.go` (`ResolveAPIKeyByHash`, `RecordUsageAccepted`, `UpdateUsageTerminal`, `EmitLiveEvent` via `XADD`, `GetNodesByIDs`, `UpdateNodeHeartbeat`, `ConsumeNodeJTIAndLoad`, `CreateNodeChallenge`, `ConsumeNodeChallengeAndGetNode`); wired across `httpapi/{openai_handlers,node_handlers}.go`, `ws/ws.go`, `router/router.go`; fixed `ws.go` `welcome`-before-routable race (`TestServeNodeWSWelcomeAlwaysFirstFrame`); kept all rate limits intact.
- **Optional tools:** `cargo-fuzz`, `llama-server`, `monerod`, `monero-wallet-rpc` — all `UNAVAILABLE`.
