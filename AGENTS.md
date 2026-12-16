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
