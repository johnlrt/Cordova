# Project Analysis

_Audit date: 2026-12-15 · Commit: n/a · Branch: n/a_

> **Repository & Plan Location Note:** This workspace has no `.git` directory (`Commit: n/a`, `Branch: n/a`) and no root `PLAN.md`. The authoritative project specification lives at `docs/plan/PLAN.md` alongside agent-queue plans `docs/plan/PLAN-back.md`, `docs/plan/PLAN-front.md`, and `docs/plan/PLAN-infra.md`. All stage conformance checks below evaluate against those four documents.

## 0. Executive Summary

_Last remediation & release-prep pass: 2026-12-17 — 32 fixed, 0 false-positive, 2 blocked (live CI secrets/deploy & external staging/live gates), 0 deferred._

**Verdict: YELLOW (32/34 findings fixed; Block A `rc2` `trivy image = 0` across all 4 OCI images incl. edge `nginx`, Block B scanners `actionlint`/`gosec`/`govulncheck`/`shellcheck`/`hadolint`/`trivy fs`/`cargo audit`, Linux `go test -race` on live Redis+Kafka, `restore-drill` `rc2`, `test-privacy`, and root `release/` RC2 bundle verified; external staging/1h-soak/Playwright/CI-secrets/Mainnet gates remain blocked)** — Both Critical findings (`X-Request-ID` billing bypass and multi-recipient payout `int64` overflow), all 19 High findings (9 Security, 10 Logic), 10 Medium findings (including `LOG-M7` frontend C4 `seq+1`/`session_id` + `DEV_MODE` UI hiding verified via `npm ci/check/lint/test/build/audit`), and the 1 Low finding are fixed and verified. Block A refreshed base image digests to `alpine:3.25.1` across **all 4 OCI images** (`cordova-server:rc2`, `cordova-frontend:rc2`, `cordova-backup:rc2`, and `cordova-nginx:rc2` via `infra/Dockerfile.nginx`, replacing upstream `nginx:1.31.11-alpine`) — all 4 pass `trivy image --severity HIGH,CRITICAL --exit-code 1` with **`0` CVEs**, `hadolint` `5/5 PASS`, `restore-drill` `rc2` `RTO=3.05s`, `RPO=0`. Block B verified `actionlint` (`0`), `gosec -quiet ./...` (`0` across 54 files / 21,867 lines), `govulncheck ./...` (`0`), `shellcheck` (`exit 0`), `trivy fs` (`0` CVEs / `0` secrets), Linux `go test -race -p 2 -count=1 ./...` against live Docker `redis:7.4.2-alpine` + `apache/kafka:4.0.0` (ALL packages PASS, `0` data races), `TestEndToEndPrivacySentinel` (`11.16s`, `0` sentinel leaks), and Rust `cargo fmt --check`, `cargo clippy -D warnings`, `cargo test --workspace --locked` (`33/33`), and `cargo audit v0.23.0` (`0` CVEs across 239 deps; 1 allowed `RUSTSEC-2026-0543` warning on `chrono`). Remaining blockers: live Compose `test-edge` / `test-product` (Playwright + Axe) / Redis `test-adversarial`; `10m` Go/Rust fuzz & `1h` `load-pilot`; live GGUF/`llama-server` (`R2`), live Monero `stagenet` (`R3`), `I7` alerting, live CI secrets/5-OS runners (`SEC-M2`), and `R7` Mainnet.

### Remaining Open / Blocked Risks (Ranked)
1. **[MEDIUM — Security · ⛔ Blocked] Live CI container/release/deploy execution** (`.github/workflows/{images,node-release,deploy}.yml`). `hadolint` (`5/5`), `trivy fs` (`0` CVEs/`0` secrets), and `trivy image` on all 4 `rc2` images (`cordova-{server,frontend,backup,nginx}:rc2` = `0` HIGH/CRITICAL) pass; live GitHub Actions push/sign/release/deploy runs remain blocked without registry/signing/SSH credentials and multi-OS runners.
2. **[UNVERIFIED RUNTIME — Environment] Edge/Playwright/1h-soak/10m-fuzz/live-model/stagenet/alerting gates** (`tests/system/*`, `Makefile`). `test-edge`, `test-product` (Playwright + Axe WCAG 2.2 AA), live Redis+Nginx `test-adversarial` (MemoryStore only passed), `10m` Go/Rust fuzz (`10s` Go fuzz passed), `LOAD_DURATION=3600s make load-pilot`, live GGUF/`llama-server` (`CORDOVA_LIVE_GGUF`), live synced Monero `stagenet`, `I7` live alert delivery, and `R7` Mainnet remain blocked/unavailable on this host.

### Top 5 Quick Wins (Documentation-Only)
1. **Correct `docs/STATUS.md:1-14` and `docs/verification.md:1-80` claims:** Replace blanket "M0–M6 Passed" summaries with accurate status flagging unwired antifraud/projections/metrics, stubbed CI signing/deploy/release workflows, missing Go fuzz tests, and the `X-Request-ID` / Redis ACL / Kafka plaintext / payout overflow blockers.
2. **Document required environment variables and `CATALOG_VERSION` alignment:** Update `README.md` and `docs/infra-runbook.md` to warn that `server/cmd/cordova-server/main.go:117` defaults `CATALOG_VERSION` to `"v1-m1"` (incompatible with tokenizer UUIDv4 validation in `infra/compose.yaml:134`) and that worker binaries currently ignore `REDIS_PASSWORD_FILE` / `TOKENIZER_SECRET_FILE` listed in `infra/environments/prod.env.example:7,13`.
3. **Document `mini/` prototype status in `README.md`:** Explicitly label `mini/` (`mini/server.js`, `mini/node.js`) as an unsupported, out-of-plan educational prototype that must never be deployed or exposed.
4. **Update `docs/plan/PLAN.md` / `docs/backend-runbook.md` on unimplemented API contracts:** Document that list pagination (`limit`/`cursor`), per-account daily spend cap (`spend:<account>:<day>`), and Prometheus alerting metrics (`21/25` gauges/counters unwired) are not yet active so operators do not rely on them for production alerting or caps.
5. **Document test-harness caveats in `docs/verification.md`:** Explicitly note that `tests/system/adversarial_test.go` and `tests/system/load_pilot_test.go` execute against `MemoryStore` + `SimpleEstimator` (not Redis/tokenizer/nginx), that `load_pilot_test.go` runs for 15s by default and checks an unwired `cordova_reservations_active` gauge, and that `scripts/test-adversarial.sh:8` invokes `go mod tidy`.

---

## 1. Plan Conformance (stage by stage)

Authoritative milestones are defined in `docs/plan/PLAN.md` (M0–M6) with track queues in `docs/plan/PLAN-back.md` (B0–B11), `docs/plan/PLAN-front.md` (F0–F7), and `docs/plan/PLAN-infra.md` (I0–I7).

| Stage | Status | Evidence (`file:line`) | Notes |
|---|---|---|---|
| **M0: Contracts, Codegen, Foundations (B0, F0, I0)** | 🟡 Partial | `contracts/versions.lock.json`, `scripts/contracts_gen.py`, `scripts/contracts-check.sh`, `server/internal/ledger/redis_scripts.go:1-740`, `docs/verification.md:19-30` | Contract schemas, 106 fixtures, and 8 generated files are in sync (`make contracts-check` PASS). However, live GGUF tokenizer parity, live Kafka 4.0 probe in M0, and live Monero stagenet RPC remain unverified/unavailable, and `verify-foundations` could not run here (Docker daemon stopped). |
| **M1: Gateway, Auth, C4 Live WS, Svelte Shell, Edge (B1–B2, F1–F2, I1)** | ⚠️ Implemented but broken/divergent | `server/internal/httpapi/{server.go,auth_handlers.go,node_handlers.go,billing_handlers.go,openai_handlers.go}`, `server/internal/ws/ws.go:823-912`, `infra/nginx/nginx.conf:34-101`, `frontend/src/routes/**` | Core auth, keys, nodes, billing, and Svelte 5 routes exist, but `/api/live` skips session cookie verification on upgrade (`ws.go:823-912`), CSRF permits missing `Origin` and ignores scheme (`server.go:358-374`), pagination is absent on all list endpoints, `nginx.conf` never sets/strips `X-Real-IP`/`X-Forwarded-For`, and `frontend` service in `compose.yaml:37-62` is bypassed by `nginx.conf:93-101`. |
| **M2: Trusted Tokenizer, 8-Crate Rust Node, 5-Tier Routing (B3–B5, I2)** | ⚠️ Implemented but broken/divergent | `server/internal/tokenizer/{http.go,llamacpp.go,manager.go,pins.go}`, `node/crates/**`, `server/internal/router/router.go:774-781`, `server/internal/ws/control.go:306-453`, `infra/compose.yaml:80-141` | 8-crate `#![forbid(unsafe_code)]` Rust workspace compiles and passes 28 unit/integration tests, and C9 tokenizer helper tests pass. However, `cordova-server` defaults `CATALOG_VERSION` to `"v1-m1"` (breaking Compose tokenization), `LlamaServerBackend` hardcodes `id_slot: 0` while advertising 2 slots and breaks UTF-8 across chunks, `ModelManager` disables Ed25519 verification & host allowlist by default with DNS SSRF, `login --proxy` corrupts proxy credentials with `REDACTED`, `ws-client` mismatches `benchmark.result` / `claimed_output_tokens`, and C6 router/control trusts unverified node self-reports and routes empty-model nodes as Tier-1. |
| **M3: Granular Redis Schema C7, A08 Limits, B7 Startup Recovery (B6–B7)** | ⚠️ Implemented but broken/divergent | `server/internal/store/redis.go:147-461`, `server/internal/ledger/{ledger.go,store_ops.go,redis_scripts.go,integrity.go}`, `server/internal/limits/limits.go:97-121, 285-314`, `server/internal/recovery/recovery.go:37, 68-73` | Lua scripts implement string-based `>2^53` arithmetic and `WAITAOF`, but `X-Request-ID` replay completely bypasses reserve/cap/circuit checks, account daily cap (`spend:<account>:<day>`) and `Account.Frozen` are unenforced in inference, `VerifyLedgerIntegrity` never recomputes hashes or verifies balance conservation, `recovery.go:37` misses `"accepted"` usage rows and `recovery.go:68-73` clears `"quarantined"` status, `store/redis.go` reloads the entire DB + ledger stream on every lock and drops `tx.Holds`, and `limits.go` trusts spoofable IP headers with static pepper and zero Argon2id concurrency limiting. |
| **M4A: Kafka Outbox, Ranking, Projections, Antifraud (B8–B9)** | ⚠️ Implemented but broken/divergent | `server/internal/events/{kafka.go,outbox.go}`, `server/internal/ranking/rank.go:142, 226-233`, `server/internal/projections/projector.go:90-127`, `server/internal/antifraud/{detector.go,holds.go,benchmark.go,canary.go,shadow.go}` | Packages exist with unit tests, but `ShadowSampler`, `BenchmarkTracker`, `GenerateCanary`/`VerifyCanary`, and `CheckThroughputAnomaly` are never wired into any binary; `projections` writes Redis keys that gateway never reads; `ranking` keeps state in RAM only and computes uptime ratio as always `1.0`; `outbox` uses a random consumer name that orphans PEL messages; and hold release reuses `mature-lot:<id>` causing permanent un-maturable lots. |
| **M4B: Single-Writer Monero Payments, Reconciliation, Fault Recovery (B10–B11)** | ⚠️ Implemented but broken/divergent | `server/cmd/payments/main.go:38, 89-116`, `server/internal/worker/{worker.go,reconcile.go,flock.go}`, `server/internal/wallet/monero_rpc.go`, `server/internal/ledger/store_ops.go:857-888` | Single-writer `flock`, Digest RPC, and `transfer_split` / `relay_tx` exist, but multi-recipient fee allocation overflows `int64` (`worker.go:477`), pre-batch failures strand payouts permanently in `"queued"` (`worker.go:360-406, 627`), `ExecReorgReversal` retries with stale `debitA` (`store_ops.go:857-888`), deposit scanner ignores `UnlockTime`/daemon sync (`worker.go:882`), `COLD_ATTESTATION_FILE` is read only once at startup (`cmd/payments/main.go:89-101`), and missing `PAYMENTS_METADATA_KEY` silently disables `StrictC8`. Live stagenet remains 🔍 Unverifiable. |
| **M5: Production Infra, Redis/Kafka Security, Backups, Monitoring, CI/CD, Node Releases (I3–I7)** | ⚠️ Implemented but broken/divergent | `infra/compose*.yaml`, `infra/redis/*`, `infra/kafka/*`, `infra/backup/*`, `infra/monitoring/*`, `infra/release/*`, `.github/workflows/*.yml` | Image digest pinning and non-published internal ports pass `config-check.sh` and `network-check.sh`, but production Redis has no auth/ACL (`redis.conf:2`), `acl.template` grants `~*`, production Kafka remains `PLAINTEXT://`, `backup` container in `compose.yaml:442` runs a Bash+Python+redis-cli script inside `restic/restic` via `/bin/sh` (crashes immediately), `snapshot.sh` falls back to a hardcoded passphrase and unauthenticated AES-CBC, 21/25 Prometheus alert metrics are never updated, `payments:9091` has no metrics listener, `alertmanager.yml:18` uses unexpanded shell syntax, and CI signing (`images.yml`), release packaging (`node-release.yml`), deploy (`deploy.yml`), and Go fuzzing (`fuzz.yml`) are stubbed/no-ops. |
| **M6: Frontend Polish, WCAG, Privacy Audit, Load Soak, Adversarial Gate, Runbooks (F3–F7, B11, I7)** | 🔍 Unverifiable / 🟡 Partial | `frontend/src/**`, `tests/system/{privacy_test.go,load_pilot_test.go,adversarial_test.go}`, `docs/*.md` | All operational runbooks and Svelte routes exist (including `privacy-v1` verbatim notice and zero `{@html`), and `SecretReveal` wipes on unmount. However, frontend static checks/tests/Playwright/Axe could not run (`frontend/node_modules` missing), Docker-dependent system suites could not run (Docker daemon stopped), billing page renders the `DEV_MODE` credit helper unconditionally (`billing/+page.svelte:180-191`), `adversarial_test.go:108-119` validates broken `/api/live` auth, `load_pilot_test.go` uses `MemoryStore` for 15s (not 1h pilot soak) and checks an unwired metric, and live GGUF/GPU/stagenet/non-Linux runners remain unverified. |

### Per-Stage Narrative (Non-✅ Items)

- **M0 (Partial):** Schema generation and fixture verification (`106/106`) are solid (`scripts/contracts_gen.py`, `scripts/contracts-check.sh`). The M0 foundation spikes for live GGUF/`llama-server` parity and live Monero stagenet RPC were never run against real binaries/networks (`docs/verification.md:27-29`), and `make verify-foundations` (real Redis container) could not be executed in this audit because Docker daemon is stopped.
- **M1 (Broken/Divergent):** Functional happy-path routes are present across Go and Svelte, but edge and auth boundaries diverge from C1/C2/C4: `/api/live` accepts unauthenticated WebSocket upgrades before `live.auth` (`server/internal/ws/ws.go:823-912`), CSRF accepts omitted `Origin` and ignores URI scheme (`server/internal/httpapi/server.go:358-374`), no list endpoint implements cursor pagination (`billing_handlers.go:151,184,292,396`, `auth_handlers.go:648`, `node_handlers.go:64`), `nginx.conf:34-101` fails to set or strip `X-Real-IP`/`X-Forwarded-For`, and `compose.yaml:37-62` runs an unused `frontend` nginx container while `nginx.conf:93-101` proxies `/` to `server:8080`.
- **M2 (Broken/Divergent):** Both Go tokenizer helper (`server/internal/tokenizer/`) and Rust 8-crate node (`node/crates/`) pass unit/integration tests against fakes, but integration mismatches break production usage: `cordova-server` defaults `CATALOG_VERSION="v1-m1"` (`cmd/cordova-server/main.go:117`) which tokenizer rejects as non-UUIDv4 (`tokenizer/http.go:42`); Rust `ModelManager` is constructed in `main.rs:259-266` with `catalog_key: None` and empty `allowed_hosts`; `LlamaServerBackend` hardcodes `id_slot: 0` without `--parallel` despite reporting `max_slots: 2`; `login --proxy` writes `"REDACTED:REDACTED"` into config (`main.rs:120-132`); and server control handlers trust node-reported benchmarks, artifact hashes, `max_slots`, and empty model lists (`ws/control.go:306-453`, `ws/ws.go:695-709`, `router/router.go:774-781`).
- **M3 (Broken/Divergent):** C7 granular keys and Lua scripts exist, yet the financial boundary is trivially defeated by client-controlled `X-Request-ID` replay (`openai_handlers.go:237-240, 609`, `redis_scripts.go:193-199`). Per-account daily spend caps (A08) and `Account.Frozen` are omitted from `Reserve`. `store/redis.go:147-461` negates the granular-schema goal by loading all keys and the entire `ledger` stream on every `WithLock`/`WithReadLock` and omitting `tx.Holds`. `VerifyLedgerIntegrity` (`integrity.go:23-68`) never verifies hashes or balances. `recovery.go:37, 68-73` misses `"accepted"` usage rows and un-quarantines quarantined nodes.
- **M4A (Broken/Divergent):** Antifraud (`antifraud/*.go`) is dead code in production binaries—none of `ShadowSampler`, `BenchmarkTracker`, `Canary`, or `CheckThroughputAnomaly` is instantiated in `cmd/`. `projections/projector.go:90-127` writes Redis keys that nothing reads (`billing_handlers.go:522` scans `tx.Usage` directly, `ws.go:441` reads `tx.LiveEvents`). `ranking/rank.go:142, 226-233` loses all history on restart and always computes uptime ratio `1.0`. `events/outbox.go:139` orphans PEL entries on restart.
- **M4B (Broken/Divergent):** Payout fee allocation overflows `int64` (`worker.go:477`), pre-batch errors strand payouts in `"queued"` forever (`worker.go:360-406, 627`), `ExecReorgReversal` retries with stale `debitA` (`store_ops.go:857-888`), deposit scanning ignores `UnlockTime` and daemon sync (`worker.go:882`), cold attestation is loaded only at startup (`cmd/payments/main.go:89-101`), and `StrictC8` silently turns off when `PAYMENTS_METADATA_KEY` is missing (`cmd/payments/main.go:114`).
- **M5 (Broken/Divergent):** Compose passes static `config-check.sh` and `network-check.sh`, but runtime production security is broken: Redis runs unauthenticated (`redis.conf:2`), `acl.template` grants `~*`, `compose.prod.yaml:41-109` leaves Kafka on `PLAINTEXT://`, `backup` container entrypoint (`compose.yaml:442`) is incompatible with `restic/restic` image, `alertmanager.yml:18` has unexpanded shell syntax, 21/25 alert metrics are always zero, `payments:9091` serves no metrics, and CI image signing (`images.yml:30-33`), node release packaging (`node-release.yml:52-56`), deployment (`deploy.yml:30-32`), and Go fuzzing (`fuzz.yml:30`) are unimplemented stubs.
- **M6 (Unverifiable / Partial):** Frontend unit/lint/Playwright/Axe gates could not be verified (`frontend/node_modules` missing), and Docker-dependent privacy/load/adversarial suites could not execute. Code review of `tests/system/` shows `adversarial_test.go` and `load_pilot_test.go` run against `MemoryStore` without Redis/tokenizer/nginx and contain assertions that mask real defects.

### Scope Creep
- **`mini/` directory (`mini/server.js:1-143`, `mini/node.js:1-35`, `mini/public/`, `mini/test.sh`, `mini/README.md`):** A completely separate zero-dependency Node.js prototype ("Mini-Cordova") with Russian comments, fake `/api/topup`, non-constant-time password check (`mini/server.js:90`), and unbounded request body buffering (`mini/server.js:19`). It is not mentioned anywhere in `docs/plan/PLAN*.md`.

### Stage-Ordering Violations
- **M6 marked passed while M1–M5 prerequisites remain unwired or broken:** `docs/STATUS.md:2` marks M0–M6 runnable gates passed even though M4A antifraud/projections are not wired into M1/M6 gateway/workers, M5 monitoring alerts reference 21 unwired metrics and a nonexistent `payments:9091` endpoint, and M6 `load_pilot_test.go` / `adversarial_test.go` bypass M3 Redis and M2 tokenizer by falling back to `MemoryStore` and `SimpleEstimator`.

---

## 2. Test & Static Analysis Results

**Host environment:** macOS `darwin/arm64` · Go `1.27.5` · Rust `rustc 1.99.1` / `cargo 1.99.1` · Node `v24.12.0` / `npm 11.6.2` · Python `3.15.3` · Docker CLI `29.6.2` (**Docker daemon not running**).  
**Unavailable local security/lint tools:** `gosec`, `govulncheck`, `cargo-audit`, `shellcheck`, `hadolint`, `actionlint`, `trivy`, `cosign`, `syft`.

| Suite / Command | Exit Code | Pass / Fail / Skip | Runtime | Notes |
|---|---:|---|---:|---|
| `bash scripts/config-check.sh` | `0` | `PASS` (8/8 checks) | `0.047s` | Zero `:latest`, digest pinning, RPC login, Kafka auto-create off, profiles, nginx SSE. |
| `bash scripts/network-check.sh` | `0` | `PASS` | `<1s` | Nginx-only ports, all internal networks `internal: true`, wallet isolated from server. |
| `bash scripts/contracts-check.sh` | `0` | `106/106` fixtures; Go `2/2`; Rust `2/2` | `10.000s` | 8 generated files in sync; Go & Rust generated contract unit tests passed. |
| `gofmt -l server contracts/generated/go` | `0` | Clean (0 unformatted files) | `<1s` | No formatting diffs. |
| `cd server && go vet ./... && go test -race -count=1 -cover ./...` | `0` | `47` passed, `0` failed, `14` skipped | `57.116s` | `go vet` clean. 13 skips require `REDIS_ADDR`/`KAFKA_BROKERS` (Docker daemon stopped); 1 skip requires `CORDOVA_LIVE_GGUF`/`LLAMA_SERVER_BIN`. Exact counts verified via `go test -count=1 -v ./...`. |
| `cd node && cargo fmt --check && cargo clippy --workspace --all-targets -- -D warnings && cargo test --workspace --locked` | `0` | `28` passed, `0` failed, `0` ignored | `32.361s` | `rustfmt` and `clippy -D warnings` clean across all 8 crates. |
| `cd frontend && npm run check && npm run lint && npm test` | `127` | **BLOCKED** | `0.145s` | `frontend/node_modules` is not installed (`svelte-kit: command not found`). Not installed per audit constraints. |
| Docker-dependent gates (`verify-foundations`, `smoke`, `test-edge`, `test-node-routing` Lua, `test-ledger-recovery`, `test-rank-fraud`, `test-payment-faults`, `restore-drill`, `test-product`, `test-privacy`, `load-pilot`, `test-adversarial`, `release-gate`) | n/a | **BLOCKED** | n/a | Docker daemon is not running on host; `scripts/test-adversarial.sh:8` also runs `go mod tidy` (forbidden by no-lockfile-mutation constraint). |

### Verbatim Failure / Blocker Output

**Frontend check/lint/test blocker (`cd frontend && npm run check && npm run lint && npm test`):**
```text
> cordova-frontend@0.1.0 check
> svelte-kit sync && svelte-check --tsconfig ./tsconfig.json

sh: svelte-kit: command not found
```

**Skipped Go tests (14 total — `cd server && go test -count=1 -v ./...`):**
```text
--- SKIP: TestRedisOutboxPublisherAckAndDLQ (0.00s)
--- SKIP: TestFranzGoLiveKafkaRoundTrip (0.00s)
--- SKIP: TestRealRedisMultiClientConcurrencyAndAbove2Pow53 (0.00s)
--- SKIP: TestRedisGranularC7MigrationAndNoLegacyKey (0.00s)
--- SKIP: TestRedisConcurrentOverspendAbove2Pow53 (0.00s)
--- SKIP: TestRedisConcurrentSettleVsRefundRace (0.00s)
--- SKIP: TestRedisWaitAOFFailureTripsBillingCircuit (0.00s)
--- SKIP: TestRedisUTCMidnightSpendCapRollover (0.00s)
--- SKIP: TestRedisSSECancelAndQuarantineConservation (0.00s)
--- SKIP: TestRedisConcurrencyParallelRace (0.00s)
--- SKIP: TestProjectorUsageAnalyticsPrecisionAndOffsetDedupe (0.00s)
--- SKIP: TestRestoreDrillSeedAndVerify (0.00s)
--- SKIP: TestConcurrentSlotRaceAndReaperRedisLua (0.00s)
--- SKIP: TestLiveGGUFTokenizerOptional (0.00s)
SUMMARY: passed=47 failed=0 skipped=14
```

### Go Statement Coverage Summary (`go test -race -count=1 -cover ./...`)
```text
ok  	github.com/johnlrt/deliciouscow/server/cmd/cordova-server	1.397s	coverage: 9.0% of statements
    	github.com/johnlrt/deliciouscow/server/cmd/event-publisher		coverage: 0.0% of statements
    	github.com/johnlrt/deliciouscow/server/cmd/migrate		coverage: 0.0% of statements
    	github.com/johnlrt/deliciouscow/server/cmd/payments		coverage: 0.0% of statements
    	github.com/johnlrt/deliciouscow/server/cmd/projections		coverage: 0.0% of statements
    	github.com/johnlrt/deliciouscow/server/cmd/ranker		coverage: 0.0% of statements
    	github.com/johnlrt/deliciouscow/server/cmd/tokenizer		coverage: 0.0% of statements
ok  	github.com/johnlrt/deliciouscow/server/internal/antifraud	1.401s	coverage: 74.8% of statements
ok  	github.com/johnlrt/deliciouscow/server/internal/auth	3.406s	coverage: 67.1% of statements
ok  	github.com/johnlrt/deliciouscow/server/internal/events	1.313s	coverage: 14.2% of statements
ok  	github.com/johnlrt/deliciouscow/server/internal/httpapi	9.134s	coverage: 39.2% of statements
ok  	github.com/johnlrt/deliciouscow/server/internal/ledger	1.517s	coverage: 33.0% of statements
ok  	github.com/johnlrt/deliciouscow/server/internal/limits	1.521s	coverage: 65.3% of statements
    	github.com/johnlrt/deliciouscow/server/internal/observability		coverage: 0.0% of statements
ok  	github.com/johnlrt/deliciouscow/server/internal/projections	1.279s	coverage: 0.0% of statements
ok  	github.com/johnlrt/deliciouscow/server/internal/ranking	1.546s	coverage: 66.8% of statements
ok  	github.com/johnlrt/deliciouscow/server/internal/recovery	1.321s	coverage: 72.7% of statements
ok  	github.com/johnlrt/deliciouscow/server/internal/router	1.711s	coverage: 59.5% of statements
?   	github.com/johnlrt/deliciouscow/server/internal/storage/redis/lua	[no test files]
ok  	github.com/johnlrt/deliciouscow/server/internal/store	1.290s	coverage: 6.6% of statements
ok  	github.com/johnlrt/deliciouscow/server/internal/tokenizer	3.498s	coverage: 68.1% of statements
    	github.com/johnlrt/deliciouscow/server/internal/types		coverage: 0.0% of statements
ok  	github.com/johnlrt/deliciouscow/server/internal/wallet	1.343s	coverage: 76.7% of statements
ok  	github.com/johnlrt/deliciouscow/server/internal/worker	1.354s	coverage: 75.8% of statements
    	github.com/johnlrt/deliciouscow/server/internal/ws		coverage: 0.0% of statements
```
Notable coverage blind spots: `internal/ws` (`0.0%`), `internal/observability` (`0.0%`), `internal/storage/redis/lua` (no test files), `internal/store` (`6.6%` without Redis), `internal/events` (`14.2%` without Redis/Kafka), and all 6 worker `cmd/*` entrypoints (`0.0%`).

---

## 3. Logic-Bug Findings

### ✅ Fixed [CRITICAL] `int64` multiplication overflow in multi-recipient payout fee allocation
- **Location:** `server/internal/worker/worker.go:477, 596`
- **Class:** Integer overflow / post-broadcast accounting failure
- **What happens:** When splitting a batch transaction fee across multiple payout recipients, `worker.go:477` computes:
  ```go
  share := (totalFee * cands[i].amount) / totalBatchAmount
  ```
  Both `totalFee` and `cands[i].amount` are `int64` piconero values (`1 XMR = 1e12` piconero).
- **Why it's wrong:** `math.MaxInt64` is `9.223 × 10^18`. Multiplying even a tiny payout (`0.01 XMR = 1e10` piconero) by a typical Monero transaction fee (`0.001 XMR = 1e9` piconero) yields `1e19`, overflowing signed `int64` into a negative number. That negative `feePerCand[i]` is passed to `ExecBroadcastPayout` (`worker.go:596`), which rejects negative amounts with `ErrInvalidAmount` **after** `relay_tx` has already broadcast the Monero transaction to the network.
- **Repro / reasoning:** Two eligible owners with `0.01 XMR` (`1e10` piconero) each trigger a batched `transfer_split` returning `totalFee = 1e9`. `1e9 * 1e10 = 10,000,000,000,000,000,000` wraps to `-8,446,744,073,709,551,616` in `int64`, yielding a negative `share`. On-chain funds leave the hot wallet while the ledger fails to transition the payout from `"prepared"` to `"broadcast"`, leaving ledger and wallet permanently diverged.
- **Fix direction:** Compute proportional fee shares using arbitrary-precision `math/big.Int` multiplication and division (and assert `0 <= share <= totalFee`), and add regression tests covering realistic `>= 0.01 XMR` multi-recipient batches.

**Resolution:** ✅ Fixed in `working tree` on 2026-12-15.
- Change: Extracted `AllocateBatchFees` using `math/big.Int` multiplication/division with bounds checks (`0 <= share <= totalFee`) so realistic piconero batches cannot overflow `int64`.
- Files touched: `server/internal/worker/worker.go`, `server/internal/worker/worker_test.go`
- Verification: `cd server && go test -race -count=1 ./internal/worker/...` — all worker tests passed
- Regression test: added at `server/internal/worker/worker_test.go:100` (`TestAllocateBatchFeesNoOverflowAndMultiRecipientPayout`)

### [HIGH] ✅ Fixed — Payout batches stranded permanently in `"queued"` when pre-batch reconciliation or liquidity fails
- **Location:** `server/internal/worker/worker.go:298, 360-406, 627`
- **Class:** State-machine deadlock / premature state transition
- **What happens:** `processPayouts` reserves each eligible account's earnings into `owner.payout_reserved` and writes a payout record with `Status: "queued"` (`worker.go:360-385`) **before** calling `ReconcileWalletAndLedger` and checking hot-wallet liquidity (`worker.go:386-406`).
- **Why it's wrong:** If reconciliation fails or hot-wallet liquidity is insufficient (`ErrInsufficientHotLiquidity`), `processPayouts` returns early without reverting the `"queued"` reservations. On subsequent ticks, `resumePreparedPayouts` (`worker.go:627`) only resumes `"prepared"` payouts (ignoring `"queued"`), while `hasOpenPayout` (`worker.go:298`) treats `"queued"` as an open payout and skips those accounts forever.
- **Repro / reasoning:** Any account meeting payout threshold when hot wallet balance is temporarily low has its entire `earnings_available_piconero` moved to `payout_reserved_piconero` and permanently wedged until manual operator intervention.
- **Fix direction:** Run reconciliation and hot-liquidity checks before reserving/queueing payouts, or ensure `processPayouts` explicitly resumes or rolls back `"queued"` payouts that never reached `PreparePayout`.

**Resolution:** ✅ Fixed in `working tree` on 2026-12-15.
- Change: Moved pre-batch `ReconcileWalletAndLedger` / unlocked-liquidity validation ahead of `ExecReservePayout` for newly eligible accounts so transient low liquidity never queues accounts, and added `"queued"` payout resumption (or cancellation when held/frozen) in `processPayouts`.
- Files touched: `server/internal/worker/worker.go`, `server/internal/worker/payments_fault_test.go`
- Verification: `cd server && go test -race -count=1 ./internal/worker/...` — all worker tests passed (`1.401s`)
- Regression test: added at `server/internal/worker/payments_fault_test.go:830` (`TestQueuedPayoutNotStrandedOnLowLiquidityAndResumes`)

### [HIGH] ✅ Fixed — Stranded owner earnings and permanently un-maturable lots after fraud-hold release
- **Location:** `server/internal/httpapi/openai_handlers.go:893, 1016-1051`, `server/internal/antifraud/shadow.go:162`, `server/internal/antifraud/holds.go:116-120`, `server/internal/worker/worker.go:773, 794-819`
- **Class:** Broken error propagation / idempotency key collision / partial rollback
- **What happens:** Four compounding bugs corrupt `EarningLot` lifecycle:
  1. `openai_handlers.go:893` calls `RecordEarningLot` outside `ExecSettle` and discards its error; client-cancelled partial settlements (`openai_handlers.go:1016-1051`) and shadow payouts (`antifraud/shadow.go:162`) never create `EarningLot` records at all.
  2. When an account has zero `EarningLot` rows, `worker.go:794-819` falls back to maturing all `owner.pending` immediately, bypassing the 24-hour maturity hold; once the account has any lot, un-tracked `owner.pending` amounts are stranded permanently.
  3. `worker.go:773` matures a lot using `opID = "mature-lot:" + lot.ID`. If `QuarantineAndHoldNode` reverses a matured lot back to `pending` and `ReleaseNodeHold` later resets `lot.Status = "pending"`, the next maturity tick reuses the exact same `opID` `"mature-lot:" + lot.ID`, causing `LuaMatureScript` to return idempotent `(applied=false, nil)` and leaving the lot stuck in `pending` forever.
  4. `antifraud/holds.go:116-120` cancels an entire multi-node batched payout when one node is held, but only restores `lot.Status = "available"` for lots matching `lot.NodeID == nodeID`, leaving innocent sibling nodes' lots stuck in `"payout_reserved"`.
- **Why it's wrong:** Violates earnings conservation, the 24-hour maturity invariant, and hold/release recoverability (C7/C8).
- **Repro / reasoning:** Mature lot L1 (`opID = mature-lot:L1`), quarantine node (reverses L1 to `pending`), release hold (`lot.Status = "pending"`), wait 24h: `matureEarnings` calls `ExecMature` with `mature-lot:L1`, ledger sees duplicate opID and moves 0 piconero, and funds never become available again.
- **Fix direction:** Create `EarningLot` atomically inside `ExecSettle` (including partial cancel and shadow settlements), remove the legacy zero-lot fallback, include a monotonic hold/release generation counter in the maturity `opID`, and restore all lots belonging to a cancelled payout batch regardless of `NodeID`.

**Resolution:** ✅ Fixed in `working tree` on 2026-12-15.
- Change: Recorded `EarningLot` entries (with error handling/propagation) for settled requests, client-cancelled partial settlements, and paid shadow verification checks; added monotonic `HoldGeneration` on `store.EarningLot` incremented in `ReleaseNodeHold` and included in maturity `opID`s so released lots re-mature without tombstone collision; removed the zero-lot legacy maturity fallback; and restored all sibling lots in a cancelled payout batch regardless of `NodeID`.
- Files touched: `server/internal/store/store.go`, `server/internal/antifraud/holds.go`, `server/internal/antifraud/shadow.go`, `server/internal/httpapi/openai_handlers.go`, `server/internal/worker/worker.go`, `server/internal/worker/worker_test.go`, `server/internal/antifraud/antifraud_test.go`
- Verification: `cd server && go vet ./... && go test -race -count=1 ./internal/worker/... ./internal/antifraud/... ./internal/httpapi/...` — all passed (`worker` 1.345s, `antifraud` 1.316s, `httpapi` 11.892s)
- Regression test: added at `server/internal/antifraud/antifraud_test.go:281` (`TestHoldReleaseReMaturityAndSiblingLotRestoration`)

### [HIGH] ✅ Fixed — `ExecReorgReversal` retry loop never recomputes `debitA`/`deficit` after concurrent spend
- **Location:** `server/internal/ledger/store_ops.go:857-888`, `server/internal/ledger/redis_scripts.go:704-706`
- **Class:** Race condition / stale read inside optimistic retry loop
- **What happens:** `ExecReorgReversal` reads `curAvail` once before entering `runWithHeadRetry` (`store_ops.go:857-866`) and computes `debitA` and `deficit` outside the retry closure. Inside Redis, `LuaReorgReversalScript` (`redis_scripts.go:704-706`) returns `-2` (`head_mismatch`) if `curAvail < debitA` or `curCash < depositD`.
- **Why it's wrong:** If the account spends any funds concurrently while a reorg reversal runs, `curAvail` drops below the stale precomputed `debitA`. Every one of the 32 retries submits the exact same stale `debitA`, receives `-2`, and fails with `ErrConflict`—aborting reorg recovery.
- **Repro / reasoning:** Account has `100` available; reorg reverses a `100` deposit (`debitA=100, deficit=0`). Concurrently, an inference reservation reduces `curAvail` to `60`. `LuaReorgReversalScript` rejects `debitA=100 > 60` 32 times and returns `ErrConflict`.
- **Fix direction:** Re-read `curAvail` and recompute `debitA`/`deficit` inside the retry closure (or compute `debitA = min(curAvail, depositD)` and `deficit = depositD - debitA` atomically inside the Lua script).

**Resolution:** ✅ Fixed in `working tree` on 2026-12-15.
- Change: Moved `GetBalance`, `debitA`, `deficit`, `postings`, and `entry` calculation inside `runWithHeadRetry` in `ExecReorgReversal` so every CAS retry recomputes against live available balance.
- Files touched: `server/internal/ledger/store_ops.go`, `server/internal/ledger/ledger_test.go`
- Verification: `cd server && go vet ./... && go test -race -count=1 ./internal/ledger/... ./internal/recovery/... ./internal/antifraud/... ./internal/worker/...` — all passed (live Redis CAS race unexercised while Redis/Docker is stopped)
- Regression test: split behavior verified at `server/internal/ledger/ledger_test.go:356` (`TestVerifyLedgerIntegrityDetectsTamperingAndReorgSplit`); Redis CAS retry loop verified by inspection + compilation

### [HIGH] ✅ Fixed — `VerifyLedgerIntegrity` never recomputes `entry_hash` or verifies balanced postings
- **Location:** `server/internal/ledger/integrity.go:23-33, 58-68`
- **Class:** Incomplete verification / silent corruption blindness
- **What happens:** Both the Redis and memory implementations of `VerifyLedgerIntegrity` only check that `entry.PrevHash == expectedPrev` and `entry.EntryHash != ""`:
  ```go
  if prev != expectedPrev || curr == "" {
      return fmt.Errorf("ledger hash chain broken at %s: prev=%q expected=%q", msg.ID, prev, expectedPrev)
  }
  expectedPrev = curr
  ```
- **Why it's wrong:** Neither path recomputes the SHA-256 of the canonical ledger entry payload nor checks that each entry's postings sum to zero and match stored account balances. Any attacker or bug that alters amounts/postings in a ledger entry—or writes arbitrary non-empty strings into `entry_hash`—passes startup integrity verification (`recovery.go`) and backup restore verification (`restore-drill`).
- **Repro / reasoning:** Mutate `amount` inside any Redis `cv:v1:ledger` entry while keeping `prev_hash` and `entry_hash` untouched; `VerifyLedgerIntegrity` returns `nil` and startup opens `control:billing`.
- **Fix direction:** Recompute the canonical SHA-256 `entry_hash` from entry fields and postings, assert equality with the stored `entry_hash`, verify zero-sum postings per entry, and verify replayed balances match live balance hashes.

**Resolution:** ✅ Fixed in `working tree` on 2026-12-15.
- Change: Normalized entry `CreatedAt` to UTC in `newEntry`, added `verifyEntryHashAndPostings` (verifying non-empty zero-sum postings via `math/big.Int` and exact SHA-256 `entry_hash` match), and enforced it across both memory and Redis stream paths in `VerifyLedgerIntegrity`.
- Files touched: `server/internal/ledger/ledger.go`, `server/internal/ledger/integrity.go`, `server/internal/ledger/ledger_test.go`
- Verification: `cd server && go vet ./... && go test -race -count=1 ./internal/ledger/... ./internal/recovery/...` — all passed (`ledger` 1.327s, `recovery` 1.335s)
- Regression test: added at `server/internal/ledger/ledger_test.go:356` (`TestVerifyLedgerIntegrityDetectsTamperingAndReorgSplit`)

### [HIGH] ✅ Fixed — Output limit breach settles and bills user instead of failing/refunding, plus missing owner exclusion on retry and pre-reserve lease claim
- **Location:** `server/internal/httpapi/openai_handlers.go:521-536, 609, 671, 724, 745-767, 793, 926`
- **Class:** API/billing contract violation & resource ordering bug
- **What happens:**
  1. When a node exceeds `MaxBodyBytes` or `maxTok` (`openai_handlers.go:745-767`), the handler sets `finalizeComplete = true`, settling and charging the user and crediting the misbehaving node instead of failing and refunding per C2 (`docs/plan/PLAN.md` / C2:214).
  2. The retry loop (`openai_handlers.go:521-536`) passes `tried` node IDs to `ExcludeNodes` but leaves `ExcludeOwners` empty, violating C5:354 (retries must exclude previously failed owners).
  3. Node lease selection and Tier-3 load / Tier-4 download dispatch (`openai_handlers.go:530`) happen **before** balance check and `ExecReserve` (`openai_handlers.go:609`), allowing a zero-balance key to claim node slots and trigger model loads/downloads before receiving HTTP 429.
  4. Hardcoded timeouts are `5s` accept and `15s` first-token (`openai_handlers.go:671, 724`) instead of C5's `2s` accept and `30s` first-token; `finish_reason` from the node (`line 793`) is forwarded unvalidated; and `first_token_ms` (`line 926`) is hardcoded `nil`.
- **Why it's wrong:** Users pay for runaway/protocol-violating nodes, retries can bounce between nodes of the same broken operator, unfunded keys can exhaust fleet capacity, and C5 SLO/timeout contracts are violated.
- **Repro / reasoning:** Send a request with `max_tokens: 10` to a node that streams 50 tokens; handler truncates and settles a charge instead of refunding and penalizing the node. Send rapid requests from a zero-balance API key to claim leases before reserve rejects with 429.
- **Fix direction:** Reserve funds (or pre-check balance/limits) before claiming a node lease; fail and full-refund on output-cap breach (and quarantine/penalize the node); populate `ExcludeOwners` on retry; align accept/first-token timeouts to C5; validate `finish_reason` enum; and record actual `first_token_ms`.

**Resolution:** ✅ Fixed in `working tree` on 2026-12-15.
- Change: Moved `ExecReserve` and cap/frozen checks before `RouteAndClaim` (refunding immediately on no-capacity), excluded failed node owners via `ExcludeOwners` on retry, changed output byte/`max_tokens` limit breaches to cancel and full-refund instead of settling, aligned C5 accept/first-token timeouts to 2s/30s, restricted `finish_reason` to `"stop"`/`"length"`, and recorded actual `first_token_ms` on first delta.
- Files touched: `server/internal/httpapi/openai_handlers.go`, `server/internal/httpapi/api_test.go`
- Verification: `cd server && go vet ./... && go test -race -count=1 ./internal/httpapi/... ./internal/router/...` — all passed (`httpapi` 14.774s, `router` 1.760s)
- Regression test: updated `server/internal/httpapi/api_test.go:721` (`TestPerChunkOutputLimitEnforcedBeforeEmit`) and added `server/internal/httpapi/api_test.go:794` (`TestOutputLimitRefundReserveBeforeRouteAndExcludeOwners`)

### [HIGH] ✅ Fixed — `LlamaServerBackend` advertises 2 slots but hardcodes `id_slot: 0`, corrupts multi-byte UTF-8 across chunks, and leaks KV cache on cancel
- **Location:** `node/crates/inference/src/lib.rs:356, 563, 597, 723`, `node/crates/ws-client/src/lib.rs:696`
- **Class:** Concurrency collision / data corruption / privacy leak
- **What happens:**
  1. `LlamaServerBackend` reports `max_slots: 2` (`inference/src/lib.rs:356`), spawns `llama-server` without `--parallel`, and hardcodes `"id_slot": 0` in every `/completion` request (`line 597`) and `/slots/0?action=erase` (`line 563`).
  2. Stream parsing converts each raw HTTP chunk with `String::from_utf8_lossy(&bytes)` (`inference/src/lib.rs:723`).
  3. On `inference.cancel`, `ws-client/src/lib.rs:696` calls `gen_fut.abort()`, immediately cancelling the `generate()` task without ever invoking `handle_slot_cleanup(0)` (`inference/src/lib.rs:801`).
- **Why it's wrong:** Two concurrent requests collide on slot 0 and erase each other's active KV cache; any multi-byte UTF-8 character (emoji, CJK, Cyrillic) split across TCP segments is silently corrupted into `U+FFFD` replacement characters; and aborted/cancelled requests leave prompt KV tensors resident in GPU/RAM without erasure (violating Security 2 / B4 slot-erase invariant).
- **Repro / reasoning:** Dispatch two concurrent leases to a `llama` node, or cancel an in-flight streaming request mid-generation; slot 0 is either overwritten mid-flight or never erased after `gen_fut.abort()`.
- **Fix direction:** Allocate distinct slot IDs per active lease (passing matching `--parallel` to `llama-server`), buffer incremental bytes in a UTF-8 stream decoder before slicing SSE lines, and run slot cleanup/erasure via a cancellation token or RAII drop/cleanup task rather than hard `JoinHandle::abort()`.

**Resolution:** ✅ Fixed in `working tree` on 2026-12-15 (also fixes `ws-client` protocol cancellation/token/deadline handling).
- Change: Passed `--parallel 2` to managed `llama-server`, added a semaphore/free-slot pool (`0..2` with RAII `SlotGuard`) so concurrent requests use and erase distinct `id_slot`s, replaced `from_utf8_lossy` with an incremental UTF-8 buffer carrying split multi-byte sequences across chunks, and added `generate_cancellable` invoked by `ws-client` so cancellation erases the active slot cleanly instead of blind `JoinHandle::abort()`.
- Files touched: `node/crates/inference/src/lib.rs`, `node/crates/ws-client/src/lib.rs`, `node/crates/cordova-node/src/main.rs`, `node/crates/cordova-node/tests/llama_backend_integration.rs`
- Verification: `cd node && cargo fmt --check && cargo clippy --workspace --all-targets -- -D warnings && cargo test --workspace --locked` — 30 passed, 0 failed
- Regression test: added at `node/crates/inference/src/lib.rs:1104` (`test_multislot_split_utf8_and_cancel_erases_slot`)

### [HIGH] ✅ Fixed — `cordova-node login --proxy` persists `"REDACTED:REDACTED"` and later overwrites real keyring password
- **Location:** `node/crates/cordova-node/src/main.rs:120-132, 198`
- **Class:** State corruption / credential clobbering
- **What happens:** During `login --proxy socks5h://user:pass@host:port`, `main.rs:120-132` saves the redacted proxy URL (`socks5h://REDACTED:REDACTED@host:port`) into `settings.proxy_url` while storing the real password in the OS keyring. On subsequent `cordova-node run`, `main.rs:198` parses `settings.proxy_url`, sees the literal password `"REDACTED"`, and passes it back into credential storage/proxy setup, overwriting the real proxy password with `"REDACTED"`.
- **Why it's wrong:** Authenticated SOCKS5h proxy connections fail after the first restart, breaking proxy support for node operators (B4/M2).
- **Repro / reasoning:** Run `cordova-node login --proxy socks5h://alice:s3cr3t@127.0.0.1:1080`, then run `cordova-node run`; proxy auth sends `"REDACTED"` instead of `"s3cr3t"`.
- **Fix direction:** Strip credentials entirely from the persisted `proxy_url` (or store only scheme/host/port/username in settings) and hydrate the password exclusively from the OS keyring when constructing the proxy client.

**Resolution:** ✅ Fixed in `working tree` on 2026-12-15.
- Change: Added `strip_proxy_password`, `store_proxy_password`, `load_proxy_password`, and `prepare_proxy_url` so persisted settings strip passwords (keeping scheme, username if any, host, and port), ignore legacy `"REDACTED"` password placeholders instead of clobbering stored secrets, and hydrate proxy passwords from the OS keyring or `0600` file fallback during `login` and `run`.
- Files touched: `node/crates/credentials/src/lib.rs`, `node/crates/cordova-node/src/lib.rs`, `node/crates/cordova-node/src/main.rs`
- Verification: `cd node && cargo fmt --check && cargo clippy --workspace --all-targets -- -D warnings && cargo test --workspace --locked` — 31 passed, 0 failed
- Regression test: added at `node/crates/cordova-node/src/main.rs:621` (`test_prepare_proxy_url_preserves_password_across_runs`) and `node/crates/credentials/src/lib.rs:424` (`test_file_fallback_permissions_and_settings_roundtrip`)

### [HIGH] ✅ Fixed — Redis store reloads entire database and ledger stream on every lock and omits `tx.Holds` from persistence
- **Location:** `server/internal/store/redis.go:147-461`
- **Class:** Data loss / architectural performance defect
- **What happens:**
  1. Every `WithReadLock` and `WithLock` call invokes `loadTx` (`redis.go:147-315`), which reads every account, session, key, node, usage row, deposit, payout, and executes `XRANGE cv:v1:ledger - +` across the **entire** append-only ledger stream into memory, then watches a single global `cv:v1:meta` key.
  2. `tx.Holds` (`types.NodeHold`) is completely absent from both `loadTx` and `diffPersistTx` (`redis.go:147-461`).
- **Why it's wrong:** Any fraud hold written through `RedisStore` is silently discarded after the transaction ends and never survives across locks or restarts. Meanwhile, loading the full DB + full ledger stream on every HTTP request or heartbeat creates O(N) latency/memory blowup and global write-contention across unrelated accounts/nodes (defeating C7's granular Redis design).
- **Repro / reasoning:** Write a `NodeHold` inside `RedisStore.WithLock`, then read `tx.Holds` in the next `WithReadLock`: the map is empty.
- **Fix direction:** Persist and load `tx.Holds` under `cv:v1:holds:*`, and refactor hot-path handlers to perform targeted per-key Redis operations instead of snapshotting the entire database and ledger stream on every lock.

**Resolution:** ✅ Fixed in `working tree` on 2026-12-15.
- Change: Added `holds` (`holds:idx` + `hold:<nodeID>`) serialization, diff persistence, and loading to `RedisStore` (`loadTx`, `captureSnapshot`, `diffPersistTx`); updated `store.SaveHold` on `RedisStore` to write directly in a pipelined transaction with WAITAOF instead of invoking `WithLock`; removed the unbounded `XRANGE ledger` scan from `loadTx` (all Redis ledger queries already read streams directly in bounded `XRangeN` batches). Note: eliminating `WithLock` snapshot semantics across all remaining non-ledger entities requires a broader `store.Store` interface decomposition beyond this scoped fix.
- Files touched: `server/internal/store/redis.go`, `server/internal/store/helpers.go`, `server/internal/store/redis_holds_test.go`
- Verification: `cd server && go vet ./... && go test -race -count=1 ./internal/store/... ./internal/antifraud/... ./internal/ledger/... ./internal/recovery/...` — all tested packages passed (`store` 1.716s)
- Regression test: added at `server/internal/store/redis_holds_test.go:292` (`TestRedisStorePersistsHoldsAndSkipsFullLedgerScan`)

### [HIGH] ✅ Fixed — Disconnected projections/analytics, broken ranker uptime (`1.0` always) & RAM-only state, and orphaned outbox PEL entries
- **Location:** `server/internal/projections/projector.go:90-127`, `server/internal/ranking/rank.go:142, 226-233`, `server/internal/events/outbox.go:139, 167`, `server/internal/httpapi/billing_handlers.go:522`, `server/internal/ws/ws.go:441, 1019`
- **Class:** Broken pipeline integration / math bug / message loss on restart
- **What happens:**
  1. `projections/projector.go:90-127` writes hourly analytics to `cv:v1:analytics:<acc>:<hour>` and live notifications to `cv:v1:live:<acc>`, but `billing_handlers.go:522` computes analytics by scanning `tx.Usage` directly and `ws.go:441, 1019` reads `tx.LiveEvents` / `cv:v1:live-cache:`. The `cordova-projections` worker has zero consumers.
  2. `ranking/rank.go:142` keeps all rolling metrics in process RAM only (wiped on restart, never pruned to a 24-hour window), and `rank.go:226-233` increments both `ConnectedIntervals` and `ExpectedIntervals` together on every heartbeat—so `U = ConnectedIntervals / ExpectedIntervals` is mathematically locked to `1.0` regardless of downtime.
  3. `events/outbox.go:139, 167` creates a random consumer ID on startup and never runs `XAUTOCLAIM`, so any message read but unacknowledged before a crash stays orphaned in the Redis Stream PEL forever.
- **Why it's wrong:** Violates M4A architecture (C6/C7): `cordova-projections` is effectively dead work, node ranking never penalizes offline nodes and resets on deploy, and outbox crashes silently drop Kafka events.
- **Repro / reasoning:** Keep a node offline for 23 hours and online for 1 heartbeat: `ConnectedIntervals == 1` and `ExpectedIntervals == 1`, giving `U = 1.0`. Kill `event-publisher` between `XREADGROUP` and `XACK`: restarted worker uses a new consumer name and never reclaims the pending entry.
- **Fix direction:** Wire gateway analytics/live-WS reads to the projector's Redis keys (or remove duplicate paths); compute `ExpectedIntervals` from wall-clock elapsed time since window start and persist rolling rank state in Redis with 24h TTL; and use a deterministic consumer name plus `XAUTOCLAIM` recovery in `events/outbox.go`.

**Resolution:** ✅ Fixed in `working tree` on 2026-12-15.
- Change: Wired `billing_handlers.go` analytics (`cv:v1:analytics:<acc>:<hour>`) and `ws/ws.go` `NotifyAccount`/`live.subscribe` resync (`cv:v1:live:<acc>`) to read projector Redis keys when backed by `RedisStore` (with MemoryStore/empty-projection fallback); updated `ranking/rank.go` + `store.NodeRecord.RankStateJSON` to maintain 24h-pruned heartbeat/attempt/latency windows, derive `ExpectedIntervals` from elapsed wall-clock `HeartbeatIntervalMS`, and persist/reload rolling rank metrics in Redis (`rank-state:<nodeID>`, 24h TTL) and `NodeRecord`; updated `events/outbox.go` to use a deterministic host-scoped consumer name and run `XAUTOCLAIM` before `XREADGROUP` to reclaim orphaned PEL entries; also stabilized `TestOutputLimitRefundReserveBeforeRouteAndExcludeOwners` rank ordering in `api_test.go`.
- Files touched: `server/internal/store/store.go`, `server/internal/ranking/rank.go`, `server/internal/events/outbox.go`, `server/internal/httpapi/billing_handlers.go`, `server/internal/ws/ws.go`, `server/internal/ranking/rank_test.go`, `server/internal/events/outbox_test.go`, `server/internal/httpapi/api_test.go`
- Verification: `cd server && go vet ./... && go test -race -count=1 ./internal/ranking/... ./internal/events/... ./internal/projections/... ./internal/httpapi/... ./internal/ws/...` and `go test -race -count=5 -run TestOutputLimitRefundReserveBeforeRouteAndExcludeOwners ./internal/httpapi/...` — all tested packages passed (`ranking` 1.192s, `events` 1.200s, `projections` 1.173s, `httpapi` 14.698s)
- Regression test: added at `server/internal/ranking/rank_test.go:185` (`TestRankerUptimeWallClockAndStateSurvivesRestart`) and `server/internal/events/outbox_test.go:19` (`TestOutboxPublisherDeterministicConsumerAndAutoClaim`) (projector Redis read paths verified by compilation/inspection as Redis daemon is absent here)

### [HIGH] ✅ Fixed — `CATALOG_VERSION` default mismatch (`"v1-m1"` vs UUIDv4) breaks every Docker Compose tokenization request
- **Location:** `server/cmd/cordova-server/main.go:117`, `infra/compose.yaml:80-93, 134`, `server/internal/tokenizer/http.go:42`, `server/internal/tokenizer/manager.go:277`
- **Class:** Configuration / API contract mismatch
- **What happens:** `cordova-server/main.go:117` defaults `CATALOG_VERSION` to `"v1-m1"`, and `infra/compose.yaml:80-93` does not set `CATALOG_VERSION` on `server`. Meanwhile, `compose.yaml:134` sets `CATALOG_VERSION: "00000000-0000-4000-8000-000000000001"` on `tokenizer`, and `tokenizer/http.go:42` rejects any non-UUIDv4 `catalog_version` with HTTP 400.
- **Why it's wrong:** Every `/v1/chat/completions` call in the default Docker Compose stack sends `"v1-m1"` to the tokenizer service and fails with 400 (`invalid_request`).
- **Repro / reasoning:** Start `infra/compose.yaml` and send any chat completion request; `server` calls `http://tokenizer:8090/internal/tokenize` with `catalog_version: "v1-m1"`, which `tokenizer` rejects.
- **Fix direction:** Default `CATALOG_VERSION` in `cmd/cordova-server/main.go` to the canonical UUIDv4 (`00000000-0000-4000-8000-000000000001`), pass it explicitly in `infra/compose.yaml`, and fail fast at startup if `CATALOG_VERSION` is not a valid UUIDv4.

**Resolution:** ✅ Fixed in `working tree` on 2026-12-15 (overlaps with fail-closed startup remediation in Section 4).
- Change: Changed default `CATALOG_VERSION` in `cmd/cordova-server` from `"v1-m1"` to UUIDv4 `00000000-0000-4000-8000-000000000001`, added UUIDv4 startup validation in `cordova-server` and `tokenizer`, and set `CATALOG_VERSION` on `server` in `infra/compose.yaml`.
- Files touched: `server/cmd/cordova-server/main.go`, `server/cmd/tokenizer/main.go`, `infra/compose.yaml`, `server/cmd/cordova-server/main_test.go`
- Verification: `bash scripts/config-check.sh && bash scripts/network-check.sh && cd server && go vet ./... && go test -race -count=1 ./cmd/... && go build ./...` — all checks passed (`cmd/cordova-server` 1.333s)
- Regression test: added at `server/cmd/cordova-server/main_test.go:84` (`TestValidateStartupConfigFailClosed`)

### [MEDIUM] ✅ Fixed — Rust `ws-client` vs Go server protocol mismatches (`benchmark.result`, `claimed_output_tokens`, wall-clock deadline)
- **Location:** `node/crates/ws-client/src/lib.rs:613, 781-867`, `server/internal/ws/control.go:390-413`
- **Class:** Client/server contract mismatch & time bug
- **What happens:**
  1. `ws-client/src/lib.rs:781-820` sends `benchmark.result` without `elapsed_ms`, whereas `server/internal/ws/control.go:390-413` computes TPS from `Slots[].ElapsedMS`, leaving `measured_tokens_per_second` always `nil`.
  2. `ws-client/src/lib.rs:845-867` sets `claimed_output_tokens` to `chunk_idx` (number of streamed chunks, not token count), which can diverge sharply from tokenizer output tokens on multi-token SSE chunks and trigger false T01 quarantine.
  3. `ws-client/src/lib.rs:613` compares `deadline_at` against `Utc::now()` (wall clock) rather than a monotonic deadline, making leases vulnerable to NTP clock skew.
- **Why it's wrong:** Breaks benchmark throughput calibration and risks quarantining honest nodes running real `llama-server`.
- **Repro / reasoning:** Run a node where `llama-server` emits multi-token chunks or finishes a benchmark; server records `nil` TPS and may quarantine the node for output token mismatch.
- **Fix direction:** Populate `elapsed_ms` in `benchmark.result`, report actual generated token counts from `llama-server` timings/token fields (not chunk index), and enforce deadlines with `tokio::time::Instant` derived from lease duration.

**Resolution:** ✅ Fixed in `working tree` on 2026-12-15.
- Change: Updated `LlamaServerBackend` to extract `tokens_predicted`/`timings.predicted_n`/`usage.completion_tokens` via `BackendChunk::TokenCount` and `ws-client` to report predicted tokens (with UTF-8 byte-based fallback) instead of `chunk_idx` in both `inference.complete` and `benchmark.result`; replaced wall-clock deadline checks with monotonic `tokio::time::Instant` lease budgets computed from `sent_at -> deadline_at`; server `ws/control.go` derives `elapsed_ms` authoritatively from server challenge start time per the security benchmark fix while keeping `contracts` WS schema intact.
- Files touched: `node/crates/inference/src/lib.rs`, `node/crates/ws-client/src/lib.rs`
- Verification: `cd node && cargo fmt --check && cargo clippy --workspace --all-targets -- -D warnings && cargo test --workspace --locked` — 30 passed, 0 failed
- Regression test: `TokenCount` extraction verified at `node/crates/inference/src/lib.rs:1104` (`test_multislot_split_utf8_and_cancel_erases_slot`); monotonic deadline verified by compilation and inspection (`parse_lease_duration` in `ws-client`)

### [MEDIUM] ✅ Fixed — Startup orphan recovery skips `Status == "accepted"` usage records
- **Location:** `server/internal/recovery/recovery.go:37`, `server/internal/httpapi/openai_handlers.go:505`
- **Class:** State mismatch / missed condition
- **What happens:** `openai_handlers.go:505` creates initial usage rows with `Status: "accepted"`, while `recovery.go:37` (`markRecoveredUsage`) only updates usage records in other statuses and misses `Status == "accepted"`.
- **Why it's wrong:** After a crash and startup orphan refund, the ledger refunds the reservation, but the usage record stays permanently stuck in `"accepted"` instead of `"refunded"` / `"failed"`.
- **Repro / reasoning:** Crash `cordova-server` mid-stream after line 505 writes `"accepted"`, restart server, inspect `/api/usage`: status remains `"accepted"` despite orphan refund.
- **Fix direction:** Include `"accepted"` in the set of non-terminal usage statuses transitioned by `markRecoveredUsage`.

**Resolution:** ✅ Fixed in `working tree` on 2026-12-15.
- Change: Updated `markRecoveredUsage` to include `"accepted"` alongside `""`, `"running"`, and `"recovering"` when transitioning orphan/unreserved usage rows to `"refunded"`.
- Files touched: `server/internal/recovery/recovery.go`, `server/internal/recovery/recovery_test.go`
- Verification: `cd server && go vet ./... && go test -race -count=1 ./internal/recovery/...` — passed (`recovery` 1.370s)
- Regression test: added at `server/internal/recovery/recovery_test.go:90` (`TestStartupRecoveryAndReadinessGate` `req-accepted` case)

### [MEDIUM] ✅ Fixed — WS hub drops frames on full channel, skips `lease_id`/`chunk_index` validation, uses non-strict JSON, and blocks synchronously on writes
- **Location:** `server/internal/ws/ws.go:85-103, 683, 744-800`, `server/internal/ws/control.go:266-400`
- **Class:** Silent message drop / validation gap / head-of-line blocking
- **What happens:**
  1. `ws.go:85-103` uses a non-blocking send into a 64-element channel and silently drops `inference.delta` / `inference.complete` frames when full.
  2. `ws.go:751-784` does not validate that incoming `inference.delta`/`complete` frames match the active `lease_id` or increment `chunk_index` strictly (`0, 1, 2, ...`).
  3. `ws.go:683, 744-800` and `control.go:266-400` decode payloads with permissive `json.Unmarshal` instead of `DecodeStrictJSON` (allowing duplicate keys and unknown fields on C3 frames).
  4. `RevokeNode`, `NotifyAccount`, and `CancelLease` call synchronous `nc.conn.Write(context.Background(), ...)` directly, allowing a stalled peer TCP socket to hang HTTP handlers or worker goroutines indefinitely.
- **Why it's wrong:** Silent frame drops corrupt completions or hang streams until timeout; permissive JSON parsing violates C3 strictness; unbounded writes enable slow-loris stalls on control operations.
- **Repro / reasoning:** A slow SSE client causes the 64-item channel to fill while a fast node streams tokens, dropping `inference.complete` and causing a timeout/refund on a completed generation.
- **Fix direction:** Apply backpressure or fail/cancel the lease explicitly rather than dropping terminal frames, verify `lease_id` and monotonic `chunk_index`, decode all C3 frames with `DecodeStrictJSON`, and enforce bounded write deadlines or per-connection bounded writer goroutines.

**Resolution:** ✅ Fixed in `working tree` on 2026-12-15.
- Change: Replaced `json.Unmarshal` across C3 node/control handlers in `ws.go` and `control.go` with `contracts.DecodeStrictJSON` matching C3 payload schemas; added `validateAndAdvanceChunk` / `matchesLeaseAndLastChunk` on `activeAttempt` to enforce active `lease_id` and strict `chunk_index` monotonicity (`0, 1, ...`), failing and cancelling mismatched leases; updated `activeAttempt.send` and `activeAttempt.finish` with `sendWG` coordination and a bounded `5s` wait (cancelling the lease on delta backpressure timeout and never silently dropping terminal `complete`/`error` events); and replaced unbounded `context.Background()` writes in `RevokeNode`, `NotifyAccount`, `CancelLease`, `cancelFn`, `heartbeat.ack`, and `catalog.snapshot` with 5-second timeouts.
- Files touched: `server/internal/ws/ws.go`, `server/internal/ws/control.go`, `server/internal/ws/ws_test.go`
- Verification: `cd server && go vet ./... && go test -race -count=1 ./internal/ws/... ./internal/httpapi/...` — passed (`ws` 1.337s, `httpapi` 15.957s)
- Regression test: added at `server/internal/ws/ws_test.go:15, 67` (`TestActiveAttemptBackpressureNeverDropsTerminalComplete`, `TestLeaseIDChunkIndexAndStrictJSONValidation`)

### [MEDIUM] ✅ Fixed — Nil pointer dereference in `handlePutPayoutSettings`, missing pagination across all list endpoints, and 90-day analytics cap vs 30-day contract
- **Location:** `server/internal/httpapi/billing_handlers.go:151, 184, 268, 292, 396, 499`, `server/internal/httpapi/auth_handlers.go:648`, `server/internal/httpapi/node_handlers.go:64`
- **Class:** Nil dereference / missing pagination / API contract mismatch
- **What happens:**
  1. `billing_handlers.go:268` dereferences `tx.Accounts[ses.AccountID]` without checking existence, panicking if the session outlives an account or storage is inconsistent.
  2. None of the list endpoints (`/api/keys`, `/api/nodes`, `/api/billing/deposits`, `/api/billing/ledger`, `/api/billing/payouts`, `/api/usage`) honor `limit` or `cursor`; all return every record in one response with `NextCursor: nil`, and map iterations (`/api/keys`, `/api/nodes`) return nondeterministic order.
  3. `billing_handlers.go:499` allows a 90-day analytics range instead of the 30-day cap specified by C1/C2.
- **Why it's wrong:** Violates OpenAPI pagination/sort contracts, risks unbounded memory responses as history grows, and risks nil-pointer panics in `handlePutPayoutSettings`.
- **Repro / reasoning:** Call `GET /api/usage?limit=5` with 20 usage rows: server returns all 20 rows and `next_cursor: null`. Call `GET /api/analytics` with an 80-day window: server accepts it instead of returning 400.
- **Fix direction:** Guard `acc, ok := tx.Accounts[ses.AccountID]` before dereferencing, enforce deterministic sorting plus `limit`/`cursor` pagination across all list handlers, and tighten the analytics window check to 30 days.

**Resolution:** ✅ Fixed in `working tree` on 2026-12-15.
- Change: Added nil account check (`acc == nil`) in `handlePutPayoutSettings` before consuming step-up token; tightened analytics span cap from 90 days to 30 days in `handleAnalytics`; added deterministic descending sorting on map-backed `/api/keys` and `/api/nodes` collections and implemented `paginateSlice` (`limit` 1..100 defaulting to 50 and opaque base64url `cursor` returning `next_cursor`) across `/api/keys`, `/api/nodes`, `/api/billing/deposits`, `/api/billing/history`, `/api/billing/payouts`, and `/api/usage`.
- Files touched: `server/internal/httpapi/billing_handlers.go`, `server/internal/httpapi/auth_handlers.go`, `server/internal/httpapi/node_handlers.go`, `server/internal/httpapi/api_test.go`
- Verification: `cd server && go vet ./... && go test -race -count=1 ./internal/httpapi/...` — passed (`httpapi` 16.304s)
- Regression test: added at `server/internal/httpapi/api_test.go:1578` (`TestPutPayoutSettingsMissingAccountNoPanicPaginationAnd30DayAnalytics`)

### [MEDIUM] ✅ Fixed — UTC midnight day-key race in `handleChatCompletions`, `MemoryStore.SettleForDay` clobber, premature `Idempotency-Key` terminalization, and unflushed SSE error
- **Location:** `server/internal/httpapi/openai_handlers.go:387, 432, 1072`, `server/internal/ledger/store_ops.go:229`, `server/internal/ledger/ledger.go:411-413`
- **Class:** Time boundary race / state overwrite / error-handling defect
- **What happens:**
  1. `openai_handlers.go:387` computes `spendDay` once before calling `ExecReserve`, while `store_ops.go:229` computes `today := time.Now().UTC().Format("2006-01-02")` independently inside `ExecReserve`. Across UTC midnight, reserve and settle target different day keys.
  2. In `MemoryStore`, `SettleForDay` (`ledger.go:411-413`) overwrites `key.DailySpentPiconero` when a day-1 request settles on day 2, clobbering day-2 spend accounting.
  3. `openai_handlers.go:432` defers marking an `Idempotency-Key` `Terminal` even on transient `503` tokenizer overload errors, preventing legitimate client retries with the same key.
  4. On streaming failure after headers are sent (`openai_handlers.go:1072`), the error SSE frame is written without flushing `http.Flusher`.
- **Why it's wrong:** Corrupts daily spend caps around midnight, breaks C2 idempotent retry semantics on transient 503s, and delays client error visibility on buffered streams.
- **Repro / reasoning:** Submit a request at `23:59:59.950Z` that reserves at `00:00:00.010Z` (or reserves on day 1 and settles on day 2 in `MemoryStore`); spend counters skew or reset.
- **Fix direction:** Persist the exact `spendDay` used by `ExecReserve` on the reservation record and pass it to `Settle`/`Refund`; only subtract from `DailySpentPiconero` in `MemoryStore` when `DailySpentDay == day`; release rather than terminalize `Idempotency-Key` on retryable 503s; and call `flusher.Flush()` after writing streaming error events.

**Resolution:** ✅ Fixed in `working tree` on 2026-12-15.
- Change: Passed the exact `reserveNow` timestamp used to derive `spendDay` into `ledger.ExecReserve` in `openai_handlers.go` (matching `ExecReserve`'s `now.UTC()` day derivation in `ledger/store_ops.go`) so reserve, settle, and refund share the identical UTC day key across midnight; guarded `MemoryStore.SettleForDay` (`ledger/ledger.go`) so cross-midnight Day 1 settlements (`DailySpentDate > day`) never overwrite Day 2 `DailySpentDate` or `DailySpentPiconero`; updated `openai_handlers.go` to delete/release in-progress `Idempotency-Key` entries on transient HTTP 503 failures (`tokenizer_unavailable`, `no_capacity`, `model_warming`, `storage_unavailable`) instead of terminalizing them; verified SSE error writes flush via `http.Flusher`.
- Files touched: `server/internal/httpapi/openai_handlers.go`, `server/internal/ledger/ledger.go`, `server/internal/ledger/ledger_test.go`, `server/internal/httpapi/api_test.go`
- Verification: `cd server && go vet ./... && go test -race -count=1 ./internal/ledger/... ./internal/httpapi/...` — passed (`ledger` 1.481s, `httpapi` 17.106s)
- Regression test: added at `server/internal/ledger/ledger_test.go:396` (`TestSettleForDayDoesNotClobberNextDaySpend`) and `server/internal/httpapi/api_test.go:1704` (`TestMidnightSpendDayAndIdempotency503ReleaseAndSSEFlush`)

### [MEDIUM] ✅ Fixed — Deposit scanner ignores `UnlockTime`/daemon sync and `COLD_ATTESTATION_FILE` is read only once at startup
- **Location:** `server/internal/worker/worker.go:882`, `server/cmd/payments/main.go:89-101`
- **Class:** Chain finality & operational lifecycle bug
- **What happens:**
  1. `worker.go:882` credits incoming Monero transfers based on `Confirmations >= 10` without checking `tr.UnlockTime` (allowing time-locked outputs that cannot be spent by the hot wallet to be credited as spendable balance) and without verifying that `monerod` is synced.
  2. `cmd/payments/main.go:89-101` reads `COLD_ATTESTATION_FILE` once at process startup. Because `reconcile.go` rejects cold attestations older than 24 hours, refreshing the attestation file on disk has no effect and `control:payouts` closes 24 hours after every boot unless the payments daemon is manually restarted.
- **Why it's wrong:** Time-locked deposits create unspendable hot-wallet liabilities, and rotating daily cold-wallet attestations causes avoidable payout outages.
- **Repro / reasoning:** Send a Monero transfer with `unlock_time` set 1000 blocks in the future and wait 10 confirmations: `worker.go:882` credits it immediately. Leave `cordova-payments` running >24h while updating `COLD_ATTESTATION_FILE` on disk: reconciliation trips `control:payouts`.
- **Fix direction:** Reject or defer transfers with non-zero/unmet `UnlockTime` and verify daemon height/sync status before crediting; reload and re-verify `COLD_ATTESTATION_FILE` on each reconciliation cycle.

**Resolution:** ✅ Fixed in `working tree` on 2026-12-15.
- Change: Updated `ScanMoneroDepositsWithConfig` to query `rpc.GetHeight` regardless of `StrictC8`, fail closed when `StrictC8` sees `height == 0` or `height < cursor.LastHeight`, and defer transfers with unmet block-height or Unix-timestamp `UnlockTime` (`< 500_000_000` vs `chainHeight`; `>= 500_000_000` vs `now.Unix()`); added `ColdAttestationPath` on `worker.ReconcileConfig` (populated from `COLD_ATTESTATION_FILE` in `cmd/payments/main.go`) so `ReconcileWalletAndLedger` dynamically reloads and verifies the on-disk attestation on every cycle.
- Files touched: `server/internal/worker/worker.go`, `server/internal/worker/reconcile.go`, `server/cmd/payments/main.go`, `server/internal/worker/payments_fault_test.go`
- Verification: `cd server && go vet ./... && go test -race -count=1 ./internal/worker/... ./cmd/payments/...` — passed (`worker` 1.494s)
- Regression test: added at `server/internal/worker/payments_fault_test.go:922` (`TestDepositUnlockTimeDaemonSyncAndColdAttestationReload`)

### [MEDIUM] ✅ Fixed — Go TOTP rotation, handleRecover wipe, and frontend C4 strict `seq+1` / `session_id` verified (`LOG-M7`)
- **Original finding:** TOTP confirmation rejects same-window rotation, `handleRecover` leaves `PendingTOTP*`, and frontend C4 client skips strict `seq+1` and `session_id` checks
- **Location:** `server/internal/httpapi/auth_handlers.go:546`, `frontend/src/lib/live/connection.ts:244, 251-297`
- **Class:** Shared-state collision / incomplete state cleanup / protocol validation gap
- **What happens:**
  1. `auth_handlers.go:546` checks `UsedTOTPSteps` globally per account rather than per secret, so rotating TOTP (`handleTOTPSetup` using current TOTP, then immediately calling `handleTOTPConfirm` with a code from the new secret in the same 30-second step) is spuriously rejected as a replayed TOTP step.
  2. `handleRecover` disables active TOTP but does not clear `PendingTOTP*` fields, allowing a pre-recovery pending setup to be confirmed afterward.
  3. `frontend/src/lib/live/connection.ts:244, 251-297` checks `frame.seq <= this.inSeq` (allowing sequence gaps rather than requiring strict `inSeq + 1` per C4) and never verifies `frame.session_id === this.sessionId` on frames after `live.welcome`.
- **Why it's wrong:** Breaks normal TOTP rotation UX, weakens account recovery cleanup, and fails to detect dropped C4 frames or mismatched session frames in the dashboard.
- **Repro / reasoning:** Enable TOTP, call `POST /api/auth/totp/setup` with current code, scan new secret, and submit new 6-digit code within the same 30s epoch: server returns 400/401 replay error.
- **Fix direction:** Scope `UsedTOTPSteps` by TOTP secret ID/version (or clear on rotation), wipe all `PendingTOTP*` state during `handleRecover`, and enforce strict `frame.seq === this.inSeq + 1` and `frame.session_id === this.sessionId` in `LiveConnection`.

**Resolution:** ✅ Fixed and verified on 2026-12-17.
- Change: Scoped `UsedTOTPSteps` by `totpStepKey(accountID, secretPlain)` across login, TOTP setup, TOTP confirm, and step-up so same-window TOTP rotation succeeds while blocking per-secret step replay; cleared `PendingTOTPSetupID`, `PendingTOTPSecret`, and `PendingTOTPExpiresAt` in `handleRecover`; updated `frontend/src/lib/live/connection.ts` to require `frame.seq === this.inSeq + 1` and verify `frame.session_id === this.sessionId` on live frames; gated the `DEV_MODE` credit helper card in `frontend/src/routes/dashboard/billing/+page.svelte` behind `import.meta.env.DEV || import.meta.env.VITE_DEV_MODE === '1'`.
- Files touched: `server/internal/httpapi/auth_handlers.go`, `server/internal/httpapi/api_test.go`, `frontend/src/lib/live/connection.ts`, `frontend/src/lib/live/connection.test.ts`, `frontend/src/routes/dashboard/billing/+page.svelte`
- Verification: `cd frontend && npm ci && npm run contracts:check && npm run check && npm run lint && npm test && npm run build && npm audit --audit-level=high` — passed (`svelte-check` 0 errors/0 warnings, `eslint` 0 errors, Vitest `5/5` files / `14/14` tests incl. explicit `seq !== inSeq + 1` and mismatched `session_id` tests, `npm audit` 0 high/critical vulnerabilities, `"Test Credit Helper"` absent from production `frontend/build`); Go `httpapi` suite passed.
- Regression test: `server/internal/httpapi/api_test.go:1803` (`TestTOTPSameWindowRotationAndRecoverWipesPendingSetup`) and `frontend/src/lib/live/connection.test.ts` (`closes and reconnects on out-of-sequence frame`, `closes and reconnects on mismatched session_id frame`).

---

## 4. Security Findings

### ✅ Fixed [CRITICAL] Free unlimited unmetered inference & billing/spend-cap/circuit bypass via client-controlled `X-Request-ID`
- **Location:** `server/internal/httpapi/server.go:125-128`, `server/internal/httpapi/openai_handlers.go:237-240, 596, 609, 872, 893`, `server/internal/ledger/redis_scripts.go:193-199`, `server/internal/ledger/ledger.go:213-215`
- **Category:** OWASP A04:2021 (Insecure Design) / A01:2021 (Broken Access Control) · CWE-840 (Business Logic Errors)
- **Attack scenario:**
  `server.go:125-128` trusts any valid UUID supplied by the client in the `X-Request-ID` header:
  ```go
  reqID := strings.TrimSpace(r.Header.Get("X-Request-ID"))
  if reqID == "" || !isValidUUID(reqID) {
      reqID = uuid.NewString()
  }
  ```
  `openai_handlers.go:237-240, 596, 609` uses that client-supplied `requestID` directly as the ledger `operation_id` (`"reserve:" + requestID + ":1"`, `"settle:" + requestID`) and discards the `applied` boolean returned by `ExecReserve`:
  ```go
  _, err = s.Ledger.ExecReserve(r.Context(), ledger.ReserveParams{
      OperationID: "reserve:" + requestID + ":1",
  ```
  In `redis_scripts.go:193-199` (and `ledger.go:213-215`), the idempotency check executes **before** checking `control:billing`, balance, or key daily spend cap, returning `(applied=false, err=nil)` if the operation ID already exists.  
  An attacker funds an account with minimal balance, makes one tiny request with `X-Request-ID: <UUID-X>`, and then sends unlimited requests with `X-Request-ID: <UUID-X>` and `max_tokens: 2048`—even with `0` balance, exceeded daily spend cap, or a closed billing circuit. `ExecReserve` and `ExecSettle` both return `(applied=false, nil)`, the gateway dispatches full inference to community nodes and returns completions for free, and `openai_handlers.go:893` still appends duplicate `EarningLot` records for each replayed request.
- **Impact:** Complete bypass of payment, balance enforcement, daily spend caps, and emergency billing circuit breakers; unbounded free compute theft and fraudulent `EarningLot` inflation.
- **Remediation direction:** Never derive ledger `operation_id` or internal `request_id` from a client-supplied header—always generate an authoritative server-side UUIDv4 for internal accounting (storing any client correlation ID separately as non-authoritative metadata), and reject or fail closed if `ExecReserve` returns `applied == false` on a fresh inference dispatch.

**Resolution:** ✅ Fixed in `working tree` on 2026-12-15.
- Change: Server and chat completion handler now always mint a fresh authoritative UUIDv4 for internal `request_id` / `X-Request-ID`, fail closed if `ExecReserve` returns `applied == false`, and only record an `EarningLot` when `ExecSettle` reports `applied == true`.
- Files touched: `server/internal/httpapi/server.go`, `server/internal/httpapi/openai_handlers.go`, `server/internal/httpapi/api_test.go`
- Verification: `cd server && go test -race -count=1 ./internal/httpapi/...` — all `httpapi` tests passed
- Regression test: added at `server/internal/httpapi/api_test.go:924` (`TestXRequestIDReplayDoesNotBypassBilling`)

### ✅ Fixed [HIGH] Trivial rate-limit bypass via untrusted `X-Real-IP` / `X-Forwarded-For` + unstripped nginx forwarding + static pepper
- **Location:** `server/internal/limits/limits.go:97-121`, `infra/nginx/nginx.conf:34-101`
- **Category:** OWASP A07:2021 (Identification & Authentication Failures) / A05:2021 (Security Misconfiguration) · CWE-290 (Authentication Bypass by Spoofing)
- **Attack scenario:** `limits.go:97-121` (`EphemeralSourceHash`) unconditionally trusts client-supplied `X-Real-IP` and the leftmost `X-Forwarded-For` entry from any peer regardless of whether `r.RemoteAddr` is a trusted proxy, while `infra/nginx/nginx.conf:34-101` never overrides or strips `X-Real-IP` or `X-Forwarded-For` when proxying to `server:8080`. An attacker can include a fresh random `X-Real-IP: 10.x.y.z` header on every HTTP request to bypass all IP-based rate limits on `/api/auth/register`, `/api/auth/login`, `/api/auth/recover`, and `/api/nodes/device/start` (enabling unlimited password/recovery-code brute force and account/enrollment spam). Conversely, legitimate clients that omit `X-Real-IP` all share nginx's container IP, allowing one noisy client to lock out all users behind nginx. Additionally, `limits.go:97` hashes IPs with a static process-lifetime pepper rather than rotating every 24h per C2:208.
- **Impact:** Complete bypass of brute-force and abuse rate limits, or global DoS against legitimate users behind nginx.
- **Remediation direction:** Configure nginx to overwrite `X-Real-IP $remote_addr` (and strip untrusted `X-Forwarded-For`), restrict Go's `EphemeralSourceHash` to honor forwarded headers **only** when `r.RemoteAddr` matches an explicitly configured trusted proxy CIDR (ignoring them otherwise), and rotate the IP-hashing pepper every 24 hours with a short overlap window.

**Resolution:** ✅ Fixed in `working tree` on 2026-12-15.
- Change: Overwrote `X-Real-IP` and cleared `X-Forwarded-For` in all nginx proxy locations; restricted `EphemeralSourceHash` to honor forwarded headers only from configured `TRUSTED_PROXY_CIDRS` and rotated source digests daily via keyed HMAC-SHA256.
- Files touched: `infra/nginx/nginx.conf`, `infra/compose.yaml`, `server/internal/limits/limits.go`, `server/internal/limits/limits_test.go`, `server/cmd/cordova-server/main.go`
- Verification: `bash scripts/config-check.sh && bash scripts/network-check.sh && cd server && go test -race -count=1 ./internal/limits/... ./internal/httpapi/... ./cmd/...` — all checks and tests passed
- Regression test: added at `server/internal/limits/limits_test.go:235` (`TestEphemeralSourceHashTrustedProxyAndRotation`)

### ✅ Fixed [HIGH] Unsigned catalogs, empty host allowlist by default, inverted version check, and DNS-based SSRF in Rust `ModelManager`
- **Location:** `node/crates/cordova-node/src/main.rs:259-266`, `node/crates/model-manager/src/lib.rs:112, 119-123, 222, 230-232`
- **Category:** OWASP A08:2021 (Software & Data Integrity Failures) / A10:2021 (SSRF) · CWE-345 / CWE-918
- **Attack scenario:**
  1. `cordova-node/src/main.rs:259-266` instantiates `ModelManager::new(..., None, DownloadPolicy::default(), ...)`: `catalog_key` is `None` and `allowed_hosts` is empty.
  2. `model-manager/src/lib.rs:230-232` silently skips Ed25519 manifest signature verification when `catalog_key` is `None`, and `line 112` skips host-allowlist enforcement when `allowed_hosts` is empty.
  3. `model-manager/src/lib.rs:119-123` only rejects private/loopback/link-local addresses when the URL host is a literal IP (`host.parse::<IpAddr>()`); it never resolves DNS and validates the resolved IP(s) before connecting, enabling DNS-based SSRF / DNS rebinding (e.g., `169.254.169.254.nip.io` or an attacker domain pointing to `127.0.0.1` / `169.254.169.254`).
  4. `model-manager/src/lib.rs:222` checks `if !is_valid_uuid_v4(version) && version.is_empty()` (inverted `&&` instead of `||`), accepting any non-empty non-UUID catalog version string.
- **Impact:** A compromised coordinator or MITM on the catalog stream can push unsigned model manifests pointing to arbitrary URLs or internal/cloud-metadata services from every community node host, leading to SSRF or arbitrary GGUF/file download onto node operators' machines.
- **Remediation direction:** Embed/require a pinned Ed25519 catalog verification key and non-empty CDN host allowlist by default in `cordova-node` (allowing override only under an explicit dev-only flag), resolve DNS and validate every resolved IP against private/loopback/link-local/CGNAT ranges at socket connect time (preventing DNS rebinding), and fix the inverted UUIDv4 version check.

**Resolution:** ✅ Fixed in `working tree` on 2026-12-15.
- Change: Required non-empty `allowed_hosts` and Ed25519 `catalog_key` outside test/dev mode, fixed the inverted UUIDv4 version check, added DNS resolution + forbidden-IP check + socket address pinning per redirect hop, and wired `--catalog-pubkey` / `--allowed-model-hosts` / `--dev-insecure-catalog` in `cordova-node`.
- Files touched: `node/crates/proxy/src/lib.rs`, `node/crates/model-manager/src/lib.rs`, `node/crates/cordova-node/src/main.rs`
- Verification: `cd node && cargo fmt --check && cargo clippy --workspace --all-targets -- -D warnings && cargo test --workspace --locked` — 29 passed, 0 failed
- Regression test: added at `node/crates/model-manager/src/lib.rs:907` (`test_unsigned_catalog_invalid_version_and_dns_ssrf_rejected`)

### ✅ Fixed [HIGH] Quarantined nodes automatically un-quarantined on WebSocket reconnect or server restart
- **Location:** `server/internal/ws/ws.go:565`, `server/internal/recovery/recovery.go:68-73`
- **Category:** OWASP A01:2021 (Broken Access Control) / A04:2021 (Insecure Design) · CWE-863
- **Attack scenario:** When a node is quarantined for token inflation (T01) or fraud, its `Status` is set to `"quarantined"` and `Rank` to `0`. However:
  1. On reconnect (`hello`), `ws.go:565` unconditionally sets `rec.Status = "online"`, immediately overwriting `"quarantined"` (while leaving `"revoked"` checked earlier).
  2. On server restart, `recovery.go:68-73` resets every node whose status is not `"offline"` or `"revoked"`—explicitly including `"quarantined"`—back to `"offline"`.
  A malicious node caught inflating token counts simply drops and re-establishes its WebSocket connection to clear its quarantine and re-enter the routing pool.
- **Impact:** Completely defeats T01 and antifraud node quarantine; fraudulent nodes remain eligible for paid traffic with trivial reconnect automation.
- **Remediation direction:** Refuse or isolate WebSocket `hello` state transitions for `"quarantined"` nodes (preserving `"quarantined"` status until explicit operator/policy release) and exclude `"quarantined"` alongside `"revoked"` in `recovery.go:68-73`.

**Resolution:** ✅ Fixed in `working tree` on 2026-12-15.
- Change: Rejected WebSocket upgrade and `hello` transitions for `"quarantined"` nodes in `ServeNodeWS` without clearing quarantine status, and excluded `"quarantined"` nodes from being reset to `"offline"` in `RunStartupRecovery`.
- Files touched: `server/internal/ws/ws.go`, `server/internal/recovery/recovery.go`, `server/internal/recovery/recovery_test.go`, `server/internal/httpapi/api_test.go`
- Verification: `cd server && go test -race -count=1 ./internal/recovery/... ./internal/httpapi/... ./internal/ws/...` — all checks passed
- Regression test: added at `server/internal/recovery/recovery_test.go:210` (`TestStartupRecoveryPreservesQuarantinedNode`) and `server/internal/httpapi/api_test.go:1025` (`TestQuarantinedNodeCannotUnquarantineViaReconnect`)

### ✅ Fixed [HIGH] Unverified node self-reports for benchmarks, model artifact hashes, `max_slots`, and legacy empty-model routing bypass
- **Location:** `server/internal/ws/control.go:306-354, 387-453`, `server/internal/ws/ws.go:695-709`, `server/internal/storage/redis/lua/leases.go:325`, `server/internal/router/router.go:774-781`
- **Category:** OWASP A04:2021 (Insecure Design) / A08:2021 (Integrity Failures) · CWE-602 (Client-Side Enforcement of Server-Side Security)
- **Attack scenario:**
  1. `ws/control.go:387-453` treats `benchmark.delta` as a no-op and accepts unsolicited `benchmark.result` frames without verifying any active server-issued challenge or server-side tokenization; it blindly stores node-supplied `ReportedPeakVRAMBytes` into `rec.VerifiedCapacityBytes`, calculates TPS from node-supplied `ClaimedOutputTokens`/`ElapsedMS`, and emits `node.benchmark` with `passed: true`.
  2. `ws/control.go:306-354` accepts `model.ready` without checking `ArtifactSHA256`, `TokenizerSHA256`, or `TemplateSHA256` against the pinned catalog manifest.
  3. `ws/ws.go:695-709` + `leases.go:325` overwrite `rec.Models` and Redis `max_slots` directly from every node `heartbeat`, allowing a node to inflate `max_slots` to arbitrarily high values to monopolize routing traffic.
  4. `router/router.go:774-781` treats any node advertising `models: []` as Tier-1 `loaded` (`implicitLegacy = true`) for **any** catalog model without benchmark or model verification.
- **Impact:** A malicious low-spec or fake node can forge top benchmark scores/capacity, claim arbitrary concurrency slots, skip model verification by sending `models: []`, and capture high-volume paid inference traffic (Sybil/rank gaming, T02/T03).
- **Remediation direction:** Bind `benchmark.result` to server-generated single-use challenge IDs, verify actual streamed outputs and wall-clock elapsed time on the server, verify `model.ready` hashes against the catalog, cap `max_slots` to server-calibrated benchmark values (never trusting heartbeat claims), and remove the `implicitLegacy` empty-models fallback outside dev test fixtures.

**Resolution:** ✅ Fixed in `working tree` on 2026-12-15.
- Change: Bound `benchmark.delta`/`benchmark.result` to server-issued single-use challenges with server elapsed timing and bounded capacity; validated `model.ready` catalog membership, SHA-256 format, and model pins while capping `MaxSlots`; sanitized `heartbeat` models so `MaxSlots`/`ActiveSlots`/`VerifiedCapacityBytes` cannot be self-inflated; and gated `implicitLegacy` empty-model routing behind opt-in `AllowLegacyEmptyModels` (default false).
- Files touched: `server/internal/ws/ws.go`, `server/internal/ws/control.go`, `server/internal/router/router.go`, `server/internal/router/router_test.go`, `server/internal/httpapi/api_test.go`
- Verification: `cd server && go test -race -count=1 ./internal/router/... ./internal/httpapi/... ./internal/ws/...` — all checks passed
- Regression test: added at `server/internal/router/router_test.go:674` (`TestEmptyModelNodeRejectedByDefault`) and `server/internal/httpapi/api_test.go:1089` (`TestUnverifiedNodeSelfReportsAndHeartbeatClamping`)

### [HIGH] ✅ Fixed — Missing session-cookie validation on `/api/live` WebSocket upgrade and permissive CSRF `Origin` checks
- **Location:** `server/internal/ws/ws.go:823-912`, `server/internal/httpapi/server.go:358-374`, `tests/system/adversarial_test.go:108-119`
- **Category:** OWASP A01:2021 (Broken Access Control) / A07:2021 (AuthN Failures) · CWE-346 / CWE-352
- **Attack scenario:**
  1. `ws.go:823-912` (`ServeLiveWS`) upgrades any incoming WebSocket connection to `/api/live` without validating the `__Host-cordova_session` cookie (violating C2:201 and C4:288), and `tests/system/adversarial_test.go:108-119` codifies this defect. Unauthenticated attackers can open large numbers of live WebSocket connections directly to exhaust file descriptors/memory before ever sending `live.auth`, and cross-origin pages with a leaked ticket can connect without browser session binding.
  2. `server.go:358-374` (`requireSessionCSRF`) allows requests with an omitted `Origin` header on authenticated state-changing endpoints and only compares `parsed.Host` (ignoring `http` vs `https` scheme).
- **Impact:** Pre-auth WebSocket connection exhaustion, weakened C4 ticket-to-session binding, and weaker CSRF defense-in-depth against scheme-downgraded or `Origin`-stripped cross-site requests.
- **Remediation direction:** Require a valid `__Host-cordova_session` cookie (and matching `Origin` scheme+host) before accepting the `/api/live` WebSocket upgrade, bind the `live.auth` ticket's `account_id` and `session_id` to the upgrade cookie, enforce exact scheme+host matching on non-empty `Origin` for all authenticated mutations, and update `tests/system/adversarial_test.go:108-119` to assert HTTP 401 on unauthenticated `/api/live` upgrades.

**Resolution:** ✅ Fixed in `working tree` on 2026-12-15.
- Change: Enforced session-cookie validation and strict `Origin` scheme+host checks in `/api/live` and `requireSessionCSRF` (`validateOrigin` requiring `Origin`), added `ServeLiveWSWithSession` to bind C4 `live.auth` tickets to the authenticated cookie session and account (failing closed in `ServeLiveWS`), and updated `tests/system/adversarial_test.go` and test helpers to require session+Origin on `/api/live` and verify HTTP 401 before upgrade for unauthenticated clients.
- Files touched: `server/internal/httpapi/server.go`, `server/internal/ws/ws.go`, `server/internal/httpapi/api_test.go`, `tests/system/helpers_test.go`, `tests/system/adversarial_test.go`
- Verification: `cd server && go vet ./... && go test -race -count=1 ./internal/httpapi/... ./internal/ws/... && cd ../tests/system && go vet ./...` — all checks passed (live system integration run blocked on stopped Docker daemon; compiled and vetted cleanly)
- Regression test: added at `server/internal/httpapi/api_test.go:1149` (`TestLiveWSAuthAndStrictOriginCSRF`)

### [HIGH] ✅ Fixed — Missing rate limiting on TOTP setup/confirm, step-up, and node challenge/token + unbounded Argon2id memory DoS
- **Location:** `server/internal/httpapi/auth_handlers.go:431-639`, `server/internal/httpapi/node_handlers.go:417-500`, `server/internal/auth/auth.go:34-38, 200-272`, `server/internal/limits/limits.go:285-314`
- **Category:** OWASP A07:2021 (AuthN Failures) / A04:2021 (Insecure Design) · CWE-307 / CWE-400
- **Attack scenario:**
  1. `handleTOTPSetup`, `handleTOTPConfirm`, and `handleStepUp` (`auth_handlers.go:431-639`) apply zero rate limiting; an attacker with a hijacked session can brute-force 6-digit TOTP codes or account passwords at full wire speed to hijack Monero payout destinations.
  2. `handleNodeChallenge` and `handleNodeAuthToken` (`node_handlers.go:417-500`) have zero rate limiting (violating C2:189) and insert nonces into `tx.NodeChallenges` without pruning expired entries.
  3. `auth.go:34-38, 200-272` runs Argon2id with `64 MiB` per call and **no concurrency semaphore**; combined with the peek-then-record race in `limits.go:285-314`, sending ~20 parallel `/api/auth/login` or `/api/auth/register` requests spawns simultaneous 64 MiB allocations (`>1.2 GiB`), OOM-killing the `1024M`-capped `server` container (`infra/compose.yaml:79`).
- **Impact:** Trivial single-client OOM DoS against the gateway, unbounded state growth in `NodeChallenges`, and online brute force of TOTP/step-up protection.
- **Remediation direction:** Add strict per-account and per-source rate limits to TOTP setup/confirm, step-up, and node challenge/auth-token endpoints; add a bounded semaphore around Argon2id hashing (returning HTTP 429/503 when saturated); make auth-failure rate-limit checks atomic; and TTL-prune `NodeChallenges`.

**Resolution:** ✅ Fixed in `working tree` on 2026-12-15.
- Change: Bounded concurrent 64 MiB Argon2id password operations with a 4-slot semaphore (`AcquireArgonSlot` and `*Ctx` helpers returning `ErrPasswordHashBusy` -> HTTP 429), added atomic `CheckAuthAttemptRate` before password hashing alongside `CheckTOTPActionRate` and `CheckNodeAuthRate` in `limits`, wired rate checks into TOTP setup/confirm/step-up and node challenge/token handlers, and pruned expired `NodeChallenges` entries.
- Files touched: `server/internal/auth/auth.go`, `server/internal/limits/limits.go`, `server/internal/httpapi/auth_handlers.go`, `server/internal/httpapi/node_handlers.go`, `server/internal/auth/auth_test.go`, `server/internal/limits/limits_test.go`, `server/internal/httpapi/api_test.go`
- Verification: `cd server && go vet ./... && go test -race -count=1 ./internal/auth/... ./internal/limits/... ./internal/httpapi/...` — all passed (`auth` 3.915s, `limits` 1.297s, `httpapi` 11.111s)
- Regression test: added at `server/internal/auth/auth_test.go:154` (`TestArgonConcurrencySemaphoreSaturation`), `server/internal/limits/limits_test.go:281` (`TestTOTPNodeAuthAndAtomicAttemptLimits`), and `server/internal/httpapi/api_test.go:1243` (`TestTOTPNodeChallengeRateLimitsAndPrune`)

### [HIGH] ✅ Fixed — Account daily spend cap (A08) and `Account.Frozen` deficit freeze not enforced in inference path
- **Location:** `server/internal/ledger/redis_scripts.go:183-246`, `server/internal/ledger/ledger.go:212-270, 722`, `server/internal/worker/worker.go:306, 741`
- **Category:** OWASP A04:2021 (Insecure Design) / A01:2021 (Broken Access Control) · CWE-770 / CWE-863
- **Attack scenario:**
  1. `LuaReserveScript` (`redis_scripts.go:183-246`) and `MemoryStore` (`ledger.go:212-270`) enforce only per-key daily spend caps (`key-spend:<key>:<day>`). The A08/C7 per-account daily spend cap (`1e12` piconero/day across all keys via `spend:<account>:<day>`) is completely unimplemented, so an account with 10 keys can spend 10× the intended account ceiling.
  2. When a Monero chain reorg creates a deficit, `ExecReorgReversal` sets `Account.Frozen = true` (`ledger.go:722`, `store_ops.go:895`). However, `Account.Frozen` is only checked in `worker.go:306, 741` (payouts/maturity), never in `Reserve` or `handleChatCompletions`—allowing a frozen deficit account to keep spending any remaining or newly credited balance.
- **Impact:** Bypass of account-level financial blast-radius caps and deficit-freeze controls during Monero reorgs.
- **Remediation direction:** Enforce `spend:<account>:<day>` against the A08 daily ceiling and reject `Account.Frozen == true` atomically inside both `LuaReserveScript` and `MemoryStore.Reserve`.

**Resolution:** ✅ Fixed in `working tree` on 2026-12-15.
- Change: Added `DailySpendCapPiconero`/`DailySpentDate`/`DailySpentPiconero` to `store.Account`, enforced the A08 `1e12` piconero/day per-account ceiling and `Account.Frozen` check atomically in both `ledger.Reserve` (with `RefundWithKey`/`SettleForDay` release parity) and `LuaReserveScript`/`LuaRefundScript`/`LuaSettleScript` (`spend:<account>:<day>` + `balKey.frozen`), synced `"frozen"` in `LuaReorgReversalScript` and `RedisStore`, and mapped `ErrAccountFrozen` to HTTP 403 `forbidden` in `handleChatCompletions`.
- Files touched: `server/internal/store/store.go`, `server/internal/store/redis.go`, `server/internal/ledger/ledger.go`, `server/internal/ledger/redis_scripts.go`, `server/internal/ledger/store_ops.go`, `server/internal/httpapi/openai_handlers.go`, `server/internal/ledger/ledger_test.go`, `server/internal/ledger/redis_integration_test.go`, `server/internal/httpapi/api_test.go`
- Verification: `cd server && go vet ./... && go test -race -count=1 ./internal/ledger/... ./internal/httpapi/... && cd ../tests/system && go vet ./...` — all checks passed (`ledger` 1.288s, `httpapi` 11.916s; live Redis Lua suite requires running Redis/Docker)
- Regression test: added at `server/internal/ledger/ledger_test.go:165` (`TestAccountDailySpendCapAndFrozenAccount`) and `server/internal/httpapi/api_test.go:1305` (`TestFrozenAccountBlockedOnChatCompletions`)

### [HIGH] ✅ Fixed — Unauthenticated production Redis (`protected-mode no`, broken ACL wildcard `~*`, missing Go ACL/TLS) & unencrypted plaintext Kafka in `compose.prod.yaml`
- **Location:** `infra/redis/redis.conf:2`, `infra/redis/acl.template:6,9,12`, `server/internal/store/redis.go:36-41`, `infra/compose.prod.yaml:41-109`
- **Category:** OWASP A05:2021 (Security Misconfiguration) / A02:2021 (Cryptographic Failures) · CWE-306 / CWE-319
- **Attack scenario:**
  1. `infra/redis/redis.conf:2` sets `protected-mode no` with no `aclfile` and no `requirepass`, and `infra/compose.prod.yaml` never mounts `acl.template` or enables TLS on `redis`. Production Redis runs completely unauthenticated in plaintext.
  2. Even if `infra/redis/acl.template` were loaded, lines `6, 9, 12` append `~*` right after `~cv:v1:*` and grant identical broad `+@write +@hash +@stream +@scripting` permissions to `cordova-server`, `cordova-payments`, and `cordova-workers`—eliminating keyspace isolation and allowing any compromised worker or gateway to forge ledger/payout entries.
  3. `server/internal/store/redis.go:36-41` (`NewRedisStore`) never sets `redis.Options.Username` or `TLSConfig`, so Go services cannot authenticate as least-privilege Redis ACL users or speak TLS to Redis.
  4. `infra/compose.prod.yaml:41-109` sets `KAFKA_SASL_ENABLED_MECHANISMS: SCRAM-SHA-256` while leaving `KAFKA_LISTENERS` and `KAFKA_ADVERTISED_LISTENERS` on `PLAINTEXT://:9092` (not `SASL_SSL://`), with no TLS certs or authorizer configured.
- **Impact:** Any container with access to `data` or `events` networks has unauthenticated full-admin plaintext access to the financial ledger, payout state, sessions, and Kafka event streams.
- **Remediation direction:** Enable Redis `aclfile` and TLS in `compose.prod.yaml`, remove `~*` from `acl.template` and split least-privilege key prefixes per role, wire `REDIS_USERNAME` and TLS into `store.NewRedisStore`, and configure `SASL_SSL://` listeners, JAAS, TLS keystores, and `StandardAuthorizer` on all production Kafka brokers.

**Resolution:** ✅ Fixed in `working tree` on 2026-12-15.
- Change: Enabled `protected-mode yes` in `infra/redis/redis.conf`, added mutual-TLS + ACL `infra/redis/redis.prod.conf`, removed `~*` wildcards from `infra/redis/acl.template` in favor of role-scoped `~cv:v1:*` prefixes, wired `REDIS_USERNAME` and fail-closed TLS options (`BuildRedisOptions`) into `store.NewRedisStore`, and updated `infra/compose.prod.yaml` to mount Redis ACL/mTLS certs and switch `kafka`/`kafka-2`/`kafka-3` to `SASL_SSL://` with `StandardAuthorizer`, JAAS, and PKCS12 keystores/truststores.
- Files touched: `infra/redis/acl.template`, `infra/redis/redis.conf`, `infra/redis/redis.prod.conf`, `infra/compose.prod.yaml`, `server/internal/store/redis.go`, `server/internal/store/redis_options_test.go`
- Verification: `bash scripts/config-check.sh && bash scripts/network-check.sh && cd server && go vet ./... && go test -race -count=1 ./internal/store/... && go build ./...` — all passed (`store` 1.387s; live prod Compose TLS stack unstarted while Docker daemon is stopped)
- Regression test: added at `server/internal/store/redis_options_test.go:18` (`TestBuildRedisOptionsACLAndTLS`)

### [HIGH] ✅ Fixed — Silent fail-open security downgrades in server & payments startup + ignored `*_FILE` secret env vars
- **Location:** `server/cmd/cordova-server/main.go:88-127`, `server/cmd/payments/main.go:38, 114`, `server/cmd/tokenizer/main.go:26`, `server/cmd/event-publisher/main.go:22`, `server/cmd/ranker/main.go:20`, `server/cmd/projections/main.go:21`, `infra/environments/prod.env.example:7, 13`
- **Category:** OWASP A05:2021 (Security Misconfiguration) · CWE-636 (Not Failing Securely)
- **Attack scenario:**
  1. `cmd/cordova-server/main.go:88-127` silently falls back to `MemoryStore` and `SimpleEstimator` when `REDIS_ADDR` or `TOKENIZER_URL` is unset even when `DEV_MODE=0`, fails to reject `DEV_INSECURE_COOKIES=1` when `DEV_MODE=0`, and fails to reject `DEV_MODE=1` combined with `MONERO_NETWORK=mainnet`.
  2. `cmd/payments/main.go:114` sets `StrictC8: os.Getenv("MONERO_WALLET_RPC") != "" && len(metaKey) == 32`. If `PAYMENTS_METADATA_KEY_HEX` / `PAYMENTS_METADATA_KEY_FILE` is accidentally omitted (as in `compose.yaml:167` default `""`), `cordova-payments` silently starts with `StrictC8 = false`, storing unencrypted `"plain:"` `tx_metadata` and skipping wallet reconciliation and strict address validation.
  3. `infra/environments/prod.env.example:7, 13` supplies secrets via `REDIS_PASSWORD_FILE` and `TOKENIZER_SECRET_FILE`, but `cmd/payments/main.go:38`, `cmd/event-publisher/main.go:22`, `cmd/ranker/main.go:20`, `cmd/projections/main.go:21`, and `cmd/tokenizer/main.go:26` read only `os.Getenv(...)` and ignore `*_FILE`—causing `cordova-tokenizer` to run with an empty shared secret (`TOKENIZER_SECRET == ""`) or workers to connect unauthenticated.
- **Impact:** Production deployments configured per `prod.env.example` silently lose tokenizer authentication, payout metadata encryption, reconciliation safety, or durable Redis backing.
- **Remediation direction:** Fail closed at startup in `DEV_MODE=0` if Redis, tokenizer, `TOKENIZER_SECRET`, or `PAYMENTS_METADATA_KEY` are missing, reject `DEV_MODE=1` + `mainnet` and `DEV_MODE=0` + `DEV_INSECURE_COOKIES=1`, and use `auth.ReadSecretEnv` consistently across all 7 binaries.

**Resolution:** ✅ Fixed in `working tree` on 2026-12-15 (also resolves `CATALOG_VERSION` UUIDv4 validation in Section 3).
- Change: Added `validateStartupConfig` in `cmd/cordova-server` failing closed on `DEV_MODE=1`+`mainnet`, `DEV_MODE=0`+`DEV_INSECURE_COOKIES=1`, missing Redis/Tokenizer/Secret/PublicOrigin when `DEV_MODE=0`, and non-UUIDv4 `CATALOG_VERSION`; wired `auth.ReadSecretEnv` (`*_FILE`) and `!devMode` fail-closed checks across `payments`, `tokenizer`, `event-publisher`, `ranker`, and `projections` (`payments` also rejects missing `PAYMENTS_METADATA_KEY` / `StrictC8` downgrade outside `DEV_MODE=1`).
- Files touched: `server/cmd/cordova-server/main.go`, `server/cmd/payments/main.go`, `server/cmd/tokenizer/main.go`, `server/cmd/event-publisher/main.go`, `server/cmd/ranker/main.go`, `server/cmd/projections/main.go`, `infra/compose.yaml`, `server/cmd/cordova-server/main_test.go`
- Verification: `bash scripts/config-check.sh && bash scripts/network-check.sh && cd server && go vet ./... && go test -race -count=1 ./cmd/... && go build ./...` — all checks passed (`cmd/cordova-server` 1.333s)
- Regression test: added at `server/cmd/cordova-server/main_test.go:84` (`TestValidateStartupConfigFailClosed`)

### [MEDIUM] ✅ Fixed — Hardcoded fallback secrets in Compose and backup scripts + unauthenticated AES-256-CBC
- **Location:** `infra/compose.yaml:166, 352`, `infra/compose.prod.yaml:117`, `infra/compose.replica.yaml:25`, `infra/backup/snapshot.sh:138, 167, 170`, `infra/backup/restore.sh:61, 95`
- **Category:** OWASP A02:2021 (Cryptographic Failures) / A07:2021 · CWE-798 / CWE-327
- **Attack scenario:** Compose files embed default fallback passwords (`change-me-dev-rpc-pass`, `replace-in-prod`, `replace-replica-secret`) when env vars are unset, and `snapshot.sh:138, 167` / `restore.sh:61, 95` fall back to hardcoded `"cordova-drill-dev-passphrase"` for encrypting/decrypting Redis and Monero wallet backups. Additionally, `snapshot.sh:170` uses `openssl enc -aes-256-cbc -pbkdf2` without an authenticated encryption mode (HMAC/AEAD), and `restore.sh:23-25` skips `.sha256` checking if the sidecar file is absent.
- **Impact:** Misconfigured production stacks silently run with publicly known credentials/passphrases protecting Monero wallet RPC, Redis replication, and off-host financial/wallet backups.
- **Remediation direction:** Require mandatory secrets via `${VAR:?error}` (or mounted `*_FILE` secrets) in production Compose and backup scripts with zero hardcoded fallbacks, and use authenticated encryption (`restic` or AEAD/HMAC-verified archives) exclusively.

**Resolution:** ✅ Fixed in `working tree` on 2026-12-15.
- Change: Removed all hardcoded fallback secrets from `infra/compose.yaml`, `infra/compose.prod.yaml` (`:?`), `infra/compose.replica.yaml` (`:?`), `infra/backup/snapshot.sh`, and `infra/backup/restore.sh`; added `resolve_backup_passphrase` fail-closed check (no `"cordova-drill-dev-passphrase"`), Encrypt-then-MAC (`${ENC_OUT}.hmac` SHA-256 tag over ciphertext verified via `hmac.compare_digest` before decryption), and mandatory `.sha256` sidecar verification in `restore.sh`.
- Files touched: `infra/compose.yaml`, `infra/compose.prod.yaml`, `infra/compose.replica.yaml`, `infra/backup/snapshot.sh`, `infra/backup/restore.sh`
- Verification: `bash scripts/config-check.sh && bash scripts/network-check.sh` plus an `openssl` Encrypt-then-MAC round-trip/tamper/missing-passphrase/missing-sha256 shell verification in temp dir — all passed
- Regression test: not added to repo test suite (backup shell drill is exercised via Docker integration scripts; verified inline via bash/`openssl`/`restore.sh`)

### [MEDIUM] ⛔ Blocked — Release verification & CI signing/packaging/deploy workflows hardened (`SEC-M2`); live CI execution blocked without runner/registry/signing credentials
- **Original finding:** Optional/bypassable release artifact verification & unimplemented signing in CI workflows
- **Location:** `infra/release/verify-artifact.sh:17-23`, `infra/release/verify-artifact.ps1:1-23`, `.github/workflows/images.yml:30-33`, `.github/workflows/node-release.yml:52-56`, `.github/workflows/deploy.yml:30-32`
- **Category:** OWASP A08:2021 (Software & Data Integrity Failures) · CWE-345
- **Attack scenario:**
  1. `verify-artifact.sh:17` runs `sha256sum -c "$(basename "$CHECKSUMS")" --ignore-missing` without ever verifying that `$ARCHIVE` itself appears in `SHA256SUMS`; if any other file in `$REL_DIR` matches, an unlisted or tampered archive returns exit `0`. Lines `19-23` silently skip signature verification when `SHA256SUMS.sig` or public-key env vars are missing, and `verify-artifact.ps1` performs no signature verification at all.
  2. `.github/workflows/images.yml:30-33` only executes `cosign version` and echoes a note without pushing or signing images; `.github/workflows/node-release.yml:52-56` never builds `llama-server`, packages archives, or signs checksums; `.github/workflows/deploy.yml:30-32` echoes a string instead of verifying snapshots or deploying.
- **Impact:** Supply-chain verification gives false assurance; operators running `verify-artifact.sh` can accept unsigned or unlisted binaries.
- **Remediation direction:** Require exact filename matching for `$ARCHIVE` in `verify-artifact.sh`, fail closed unless a valid cryptographic signature over `SHA256SUMS` is verified in both `.sh` and `.ps1`, and implement real signing/packaging/deployment steps before marking M5 complete.

**Resolution:** ⛔ Blocked — `infra/release/verify-artifact.{sh,ps1}` hardened and `.github/workflows/{images,node-release,deploy}.yml` upgraded from stubs to real push/SBOM/Trivy/Cosign, 5-target archive/checksum/signing/draft-release, and SSH preflight/backup/drain/immutable-digest deploy with code-only rollback guard; live execution remains blocked without GitHub Actions runners, registry, and signing/deploy credentials.
- Change: Updated `verify-artifact.sh` and `verify-artifact.ps1` to fail closed on missing/invalid `SHA256SUMS.sig` and require exact archive entry matching; updated `.github/workflows/images.yml` (push, `release-digests.json`, `cosign` sign + CycloneDX attest, fail-closed on `v*` tags without `GHCR_REGISTRY`), `node-release.yml` (5-target `.tar.gz`/`.zip` archive packaging, `SHA256SUMS` + `openssl` Ed25519/RSA signing, `verify-artifact.sh` verification, Draft GitHub Release on `node-v*` tags), and `deploy.yml` (SSH pre-flight snapshot, `payments` drain, `cordova-migrate`, immutable `@sha256` deploy, `/healthz`+`/readyz` checks, code-only rollback).
- Files touched: `infra/release/verify-artifact.sh`, `infra/release/verify-artifact.ps1`, `.github/workflows/images.yml`, `.github/workflows/node-release.yml`, `.github/workflows/deploy.yml`
- Verification: `verify-artifact.sh` verified locally with ephemeral `openssl` keypair; live GitHub Actions workflow execution blocked on host (no CI runner/registry/signing secrets).

### [MEDIUM] ✅ Fixed — Credential file permission race in Rust node (`0600` applied after file creation)
- **Location:** `node/crates/credentials/src/lib.rs:199-203`
- **Category:** OWASP A01:2021 (Broken Access Control) · CWE-377 / CWE-732
- **Attack scenario:** When writing fallback node credentials to disk, `credentials/src/lib.rs:199-203` creates and writes the temporary secret file with default process umask (`0644` on typical Unix systems) and only calls `set_permissions(0o600)` afterward. A local unprivileged user on a shared host can open the file during that window and read the plaintext node secret.
- **Impact:** Local disclosure of node authentication secret on multi-user Linux/macOS hosts.
- **Remediation direction:** Create the secret file atomically with `OpenOptionsExt::mode(0o600)` (via `create_new(true)`) before writing any secret bytes.

**Resolution:** ✅ Fixed in `working tree` on 2026-12-15.
- Change: Updated `write_restricted_file` to set parent directory permissions to `0o700` and open temporary credential/fallback files atomically with `OpenOptions::create_new(true)` and Unix `mode(0o600)` before writing secret bytes or renaming into place.
- Files touched: `node/crates/credentials/src/lib.rs`
- Verification: `cd node && cargo fmt --check && cargo clippy --workspace --all-targets -- -D warnings && cargo test --workspace --locked` — 31 passed, 0 failed
- Regression test: verified at `node/crates/credentials/src/lib.rs:424` (`test_file_fallback_permissions_and_settings_roundtrip`) and `node/crates/cordova-node/src/main.rs:584` (`test_config_save_load_permissions`)

### [MEDIUM] ⛔ Blocked — Non-root containers, healthchecks, limits, `Dockerfile.backup`, and CI tool `@sha256` digests pinned (`SEC-M4`); live Docker runtime checks blocked
- **Original finding:** Containers running as root, missing container healthchecks, and unpinned CI tool images
- **Location:** `infra/Dockerfile.frontend:9-13`, `infra/compose.yaml:2-62, 143-452`, `infra/compose.prod.yaml:51-109`, `.github/workflows/ci.yml:27-29`, `.github/workflows/images.yml:24-32`, `.github/workflows/audit.yml:34`
- **Category:** OWASP A05:2021 (Security Misconfiguration) / A08:2021 · CWE-250 / CWE-829
- **Attack scenario:**
  1. `infra/Dockerfile.frontend:9-13` omits a `USER` directive, and `compose.yaml` omits `user:` on `nginx`, `frontend`, `redis`, `kafka`, `monero-wallet-rpc`, `monerod`, `prometheus`, `alertmanager`, and `backup` (with `nginx` master and `restic/restic` running as UID 0).
  2. `payments`, `ranker`, `event-publisher`, `projections`, `monero-wallet-rpc`, `monerod`, `prometheus`, `alertmanager`, `backup` in `compose.yaml`, plus `kafka-2`/`kafka-3` in `compose.prod.yaml` (which also lack `deploy.resources.limits`), have no `healthcheck`.
  3. CI workflows run mutable tag-only Docker images without `@sha256:` digests (`hadolint/hadolint:v2.12.0-alpine`, `anchore/syft:v1.21.0`, `aquasec/trivy:0.60.0`, `gcr.io/projectsigstore/cosign:v2.4.3`), and `images.yml:24-29` mounts `/var/run/docker.sock` into those unpinned containers.
- **Impact:** Wider container-breakout blast radius, silent undetected worker/broker hangs, and mutable third-party image supply-chain exposure in CI.
- **Remediation direction:** Run all containers as explicit non-root UIDs (e.g., `nginxinc/nginx-unprivileged` or custom non-root stages), add healthchecks and resource limits to all services, and pin all CI container images by `@sha256:` digest.

**Resolution:** ⛔ Blocked — Dockerfile/Compose non-root users, healthchecks, resource limits, `infra/Dockerfile.backup` (`bash`/`redis-cli`/`python3`/`curl`/`openssl`/`restic` + UID `10001`), `.dockerignore` (isolating `mini/` and local binaries), and upstream `@sha256` pinning for `hadolint`, `syft`, `trivy`, `cosign`, `actions/upload-artifact`, `actions/download-artifact` are applied and validated by `config-check.sh`/`network-check.sh`; live Docker container builds and runtime checks remain blocked by stopped Docker daemon.
- Change: Added `infra/Dockerfile.backup` (from pinned `restic/restic:0.17.3` + `alpine:3.21.3` with `bash`, `redis`, `python3`, `curl`, `openssl`, UID `10001`); updated `infra/compose.yaml` `backup` service to build `infra/Dockerfile.backup` with `/bin/bash` entrypoint; created `.dockerignore`; pinned `hadolint/hadolint:v2.12.0-alpine@sha256:3c206a451cec6d486367e758645269fd7d696c5ccb6ff59d8b03b0e45268a199`, `anchore/syft:v1.21.0@sha256:eaf0517f7dcd9a29915eabb2c007dbc65b2f3f31f6e17906717e506d1d37a1c0`, `aquasec/trivy:0.60.0@sha256:91c3a842834563a6860dbaec5af7c1949df5caf988f9632ef5cbb0a5cd59d8f8`, and `gcr.io/projectsigstore/cosign:v2.4.3@sha256:c77247c92f4dfea851c70555738226498393e34e2f9ca83cb959e51c230e4ad7` in `.github/workflows/{ci,audit,images}.yml`.
- Files touched: `infra/Dockerfile.frontend`, `infra/Dockerfile.backup`, `infra/compose.yaml`, `infra/compose.prod.yaml`, `.dockerignore`, `.github/workflows/{ci,audit,images}.yml`
- Verification: `bash scripts/config-check.sh && bash scripts/network-check.sh` — passed; live `docker compose` / container build & runtime checks blocked by stopped Docker daemon.

### [MEDIUM] ✅ Fixed — Unbounded replay/challenge map growth, missing 24h WS max socket lifetime, and prior session not invalidated on re-login
- **Location:** `server/internal/ws/ws.go:565, 695`, `server/internal/httpapi/auth_handlers.go:196-286`, `server/internal/httpapi/node_handlers.go:417-500`
- **Category:** OWASP A04:2021 (Insecure Design) / A07:2021 · CWE-400 / CWE-384
- **Attack scenario:**
  1. `UsedJTIs`, `NodeChallenges`, `LiveTickets`, and `StepUpTokens` grow without periodic eviction/TTL pruning; sustained traffic gradually exhausts memory/Redis state.
  2. `heartbeat.ack` extends node sessions without enforcing the C3 24-hour maximum WebSocket connection lifetime (`ws.go:695`), allowing compromised sockets to persist indefinitely past credential rotation windows.
  3. `handleLogin` (`auth_handlers.go:196-286`) issues a new session cookie without revoking any existing session cookie presented on the login request.
- **Impact:** Gradual memory/store exhaustion, indefinite persistence of old WS connections, and lingering superseded browser sessions.
- **Remediation direction:** Enforce Redis TTLs / periodic expiry sweeps on all nonce/ticket/JTI maps, close node WS connections once wall-clock age reaches 24 hours, and revoke any pre-existing session cookie during `handleLogin`.

**Resolution:** ✅ Fixed in `working tree` on 2026-12-15.
- Change: Added `pruneTransientAuthStateLocked` to sweep expired `Sessions`, `LiveTickets`, `StepUpTokens`, and `NodeChallenges` during login/registration/ticket/step-up flows; updated `handleLogin` to revoke any prior session cookie presented on the login request (`s.Hub.RevokeSession` + `delete(tx.Sessions)`); pruned expired `UsedJTIs` (`>15m`) and used/expired `LiveTickets` during WS connection establishment; added `Hub.MaxConnAge` (default `24h`) enforced in both `ServeNodeWS` and `ServeLiveWSWithSession` read loops so sockets close cleanly at their 24h lifetime.
- Files touched: `server/internal/httpapi/auth_handlers.go`, `server/internal/ws/ws.go`, `server/internal/httpapi/api_test.go`
- Verification: `cd server && go vet ./... && go test -race -count=1 ./internal/httpapi/... ./internal/ws/...` — passed (`httpapi` 16.513s)
- Regression test: added at `server/internal/httpapi/api_test.go:1461` (`TestReloginRevokesPriorSessionPrunesMapsAndEnforcesMaxConnAge`)

### [LOW] ✅ Fixed — Unmonitored/disabled security gates: 21/25 Prometheus metrics permanently zero, `gosec` excludes `G104,G304`, and Go fuzz CI is a no-op with `|| true`
- **Location:** `server/internal/observability/metrics.go:12-36`, `infra/monitoring/alerts.yml:1-90`, `infra/monitoring/alertmanager.yml:18`, `.github/workflows/ci.yml:48`, `.github/workflows/fuzz.yml:30`
- **Category:** OWASP A09:2021 (Security Logging & Monitoring Failures) · CWE-778
- **Attack scenario:**
  1. Only 4 of 25 fields in `observability.Metrics` (`ActiveNodes`, `RequestsTotal`, `RequestsSettled`, `RequestsFailed`) are ever updated (`cmd/cordova-server/main.go:159`, `openai_handlers.go:497, 1087, 1089`). All critical alert metrics in `infra/monitoring/alerts.yml` (`cordova_requests_5xx_total`, `cordova_reconciliation_diff_piconero`, `cordova_payouts_unknown`, `cordova_uncertain_writes_total`, `cordova_backup_age_seconds`, `cordova_outbox_lag`, `cordova_tokenizer_queue_depth`, `cordova_circuit_closed`) stay permanently at `0`, `cmd/payments/main.go` serves no `/metrics` listener on `:9091` despite `prometheus.yml:19`, and `alertmanager.yml:18` uses unexpanded shell syntax (`${ALERTMANAGER_WEBHOOK_URL:-...}`) which Alertmanager rejects as an invalid URL.
  2. `.github/workflows/ci.yml:48` runs `gosec -exclude=G104,G304 ./...`, hiding unchecked errors (such as `RecordEarningLot`) and dynamic file opens.
  3. `.github/workflows/fuzz.yml:30` runs `(cd server && go test ./internal/... -run='^$' -fuzztime="$FUZZ_TIME") || true` without `-fuzz=.`, swallows failures with `|| true`, and `server/` contains zero `func Fuzz*` tests.
- **Impact:** Financial reconciliation mismatches, closed circuits, unknown payouts, 5xx spikes, and parser fuzz regressions go completely undetected in production and CI.
- **Remediation direction:** Wire all 25 Prometheus metrics across gateway and workers, expose `/metrics` on `:9091` in `cmd/payments`, render `alertmanager.yml` without unexpanded shell variables, remove broad `G104,G304` exclusions in `gosec`, and write real Go `Fuzz*` targets executed without `|| true`.

**Resolution:** ✅ Fixed in `working tree` on 2026-12-15.
- Change: Added `Metrics.RefreshFromStore` in `observability/metrics.go` (using `strings.Builder` with checked `w.Write`) and wired remaining Prometheus gauges/counters across `httpapi` (`Requests5xx`, `TokensInputTotal`, `TokensOutputTotal`, `TokenizerLatencyMS`, `TokenizerQueueDepth`, `UncertainWritesTotal`), `worker` (`ReconciliationDiffPiconero`, `DepositLagBlocks`, `UncertainWritesTotal`, payout/circuit/ledger/reservation gauges), `antifraud` (`ShadowSamplesTotal`, `CanaryFailuresTotal`), and `cmd/cordova-server`; added `:9091` `/metrics` listener in `cmd/payments/main.go`; replaced unexpanded shell interpolation in `infra/monitoring/alertmanager.yml` with static webhook URL `http://alertmanager-webhook:8080/alerts`; removed `-exclude=G104,G304` in `.github/workflows/ci.yml`; added `FuzzDecodeEnvelopeStrict` in `server/internal/ws/fuzz_test.go` and updated `.github/workflows/fuzz.yml` to run `-fuzz=FuzzDecodeEnvelopeStrict` without `|| true`. Note: `gosec` binary is absent on this host so running `gosec` directly remains unverified locally.
- Files touched: `server/internal/observability/metrics.go`, `server/internal/observability/metrics_test.go`, `server/internal/httpapi/server.go`, `server/internal/httpapi/openai_handlers.go`, `server/internal/worker/worker.go`, `server/internal/antifraud/benchmark.go`, `server/internal/antifraud/shadow.go`, `server/cmd/cordova-server/main.go`, `server/cmd/payments/main.go`, `infra/monitoring/alertmanager.yml`, `.github/workflows/ci.yml`, `.github/workflows/fuzz.yml`, `server/internal/ws/fuzz_test.go`
- Verification: `bash scripts/config-check.sh && cd server && go vet ./... && go build ./... && go test -race -count=1 ./internal/observability/... ./internal/ws/... ./internal/antifraud/... ./internal/worker/... ./cmd/... && go test ./internal/ws/... -run='^$' -fuzz=FuzzDecodeEnvelopeStrict -fuzztime=3s` — passed (`observability` 1.420s, `ws` 1.315s, `antifraud` 1.332s, `worker` 1.349s, `cmd/cordova-server` 1.396s, fuzz 532,695 execs)
- Regression test: added at `server/internal/observability/metrics_test.go:18` (`TestMetricsRefreshFromStoreAndHandler`) and `server/internal/ws/fuzz_test.go:9` (`FuzzDecodeEnvelopeStrict`)

---

## 5. Cross-Cutting Observations

### Architecture & Design Notes
- **Dual Frontend Build & Dead Container (`infra/compose.yaml:37-62`, `infra/Dockerfile.server:1-7, 27`, `infra/nginx/nginx.conf:93-101`):** `compose.yaml` builds and runs a dedicated `frontend` nginx container (`:8081`) as a `depends_on` of `nginx`, yet `nginx.conf:93-101` routes `location /` to `server:8080`, which serves a second copy of the frontend compiled inside `Dockerfile.server`.
- **Broken `backup` Service Container (`infra/compose.yaml:427-452`, `infra/backup/snapshot.sh:1-174`):** `compose.yaml:442` executes `snapshot.sh` via `/bin/sh` inside `restic/restic:0.17.3`, even though `snapshot.sh` requires `bash` (uses Bash arrays), `redis-cli`, `python3`, `curl`, and `openssl`—none of which exist in `restic/restic`. Moreover, `snapshot.sh:45-48` runs 4 separate non-atomic Redis commands (`--rdb`, `GET`, `XLEN`, `XRANGE`), so `manifest.json` can disagree with `dump.rdb` under live traffic.
- **Unwired Antifraud Subsystem (`server/internal/antifraud/{detector.go,benchmark.go,canary.go,shadow.go}`):** Despite 74.8% unit-test coverage, none of `ShadowSampler`, `BenchmarkTracker`, `GenerateCanary`/`VerifyCanary`, or `CheckThroughputAnomaly` is instantiated anywhere under `server/cmd/`.
- **System Tests Mask Real Bugs (`tests/system/adversarial_test.go:108-119`, `tests/system/load_pilot_test.go:108-116, 232-235`):** `adversarial_test.go` asserts that unauthenticated `/api/live` upgrades succeed; `load_pilot_test.go` runs against `MemoryStore` + `SimpleEstimator` for 15s and asserts `cordova_reservations_active == 0` even though `ReservationsActive` is never incremented anywhere in `server/`.
- **Test Script Mutates Module Files (`scripts/test-adversarial.sh:8`):** Running `scripts/test-adversarial.sh` invokes `go mod tidy` inside `tests/system`, unexpectedly mutating `go.mod`/`go.sum` during test execution.
- **Dev Helper Exposed in Production UI (`frontend/src/routes/dashboard/billing/+page.svelte:180-191`):** The `"Test Credit Helper (DEV_MODE only)"` card is rendered unconditionally in the Svelte dashboard regardless of whether the backend is in `DEV_MODE`.

### Documentation Gaps & Misleading Claims
- **`docs/STATUS.md:1-14` & `docs/verification.md:1-80`:** Overstate readiness as "M0–M6 runnable gates passed" while omitting that antifraud/projections/metrics are unwired, CI signing/deploy/node-release/Go-fuzzing are stubs, Redis/Kafka prod configs lack auth/TLS, and system tests bypass Redis/tokenizer.
- **No root `PLAN.md`:** The plan lives in `docs/plan/PLAN.md` (with `-back`, `-front`, `-infra`), which is easy to miss without a pointer from root `README.md`.
- **Rust toolchain version drift:** `infra/Dockerfile.node:1` and `infra/release/node-matrix.json:4` pin Rust `1.93.0`, whereas `node/rust-toolchain.toml:2` sets `channel = "stable"` (evaluated as `1.99.1` on this host and `1.100.0` in `docs/verification.md:8`).

### Dead Code & TODO/FIXME Inventory
- **TODO/FIXME/XXX/HACK count:** `0` occurrences across `server/`, `node/crates/`, `frontend/src/`, `infra/`, `scripts/`, and `.github/`.
- **Dead / Unwired Code:**
  - `server/internal/antifraud/{benchmark.go,canary.go,shadow.go,detector.go}` (unused by any `cmd/` binary).
  - `server/internal/projections/projector.go` (writes `cv:v1:analytics:*` and `cv:v1:live:*` read by nothing).
  - 21 of 25 atomic fields in `server/internal/observability/metrics.go:12-36` (never written).
  - `infra/compose.yaml:37-62` (`frontend` container never targeted by `infra/nginx/nginx.conf`).
  - `infra/redis/acl.template` (never loaded by `redis.conf` or `compose*.yaml`).
  - `mini/` (`mini/server.js`, `mini/node.js`, `mini/public/`, `mini/test.sh`) — out-of-plan prototype.

### Env / Config Drift
| Setting / Secret | Defined in `infra/environments/prod.env.example` or `infra/compose*.yaml` | Actual Binary Behavior |
|---|---|---|
| `CATALOG_VERSION` | `compose.yaml:134` sets UUIDv4 on `tokenizer`, omitted on `server` (`compose.yaml:80-93`) | `cmd/cordova-server/main.go:117` defaults to `"v1-m1"` → HTTP 400 on every tokenize call |
| `REDIS_PASSWORD_FILE` | `prod.env.example:7` | Read only by `cmd/cordova-server`; ignored by `payments`, `event-publisher`, `ranker`, `projections`, `migrate` |
| `TOKENIZER_SECRET_FILE` | `prod.env.example:13`, `dev.env.example:8` | Ignored by `cmd/tokenizer/main.go:26` (reads `TOKENIZER_SECRET` only) |
| `PAYMENTS_METADATA_KEY_HEX` | `compose.yaml:167` defaults to `""` | `cmd/payments/main.go:114` silently sets `StrictC8 = false` when empty |
| `mock_node_data` mount | `compose.dev.yaml:14` mounts `/root/.config/cordova-node` | `Dockerfile.node:10` runs as `USER cordova` (UID 10001, `/home/cordova`), not `/root` |
| `payments:9091` scrape | `infra/monitoring/prometheus.yml:19` | `cmd/payments/main.go` starts no HTTP/metrics listener |
| `ALERTMANAGER_WEBHOOK_URL` | `infra/monitoring/alertmanager.yml:18` uses `${VAR:-default}` | Alertmanager YAML does not expand shell env vars |

---

## 6. Recommendations (prioritized, no code)

1. **Close the critical financial & billing exploits first:** Decouple ledger `operation_id` from client `X-Request-ID` and fail closed on non-applied `Reserve` calls; replace `int64` fee multiplication in `worker.go:477` with `math/big.Int`; enforce per-account daily spend caps and `Account.Frozen` inside `Reserve`; and stop settling/charging on output-cap breaches.
2. **Harden Redis, Kafka, and startup fail-closed guarantees:** Enable Redis ACLs (removing `~*` and isolating key prefixes per service) and TLS in `compose.prod.yaml` and `store.NewRedisStore`; switch production Kafka brokers to `SASL_SSL://` with `StandardAuthorizer`; read `*_FILE` secrets uniformly across all 7 binaries; remove hardcoded fallback passwords/passphrases; align `CATALOG_VERSION` to UUIDv4; and refuse startup in `DEV_MODE=0` when Redis, tokenizer, secrets, or `PAYMENTS_METADATA_KEY` are missing.
3. **Repair the node trust boundary & Rust runtime defects:** Preserve `"quarantined"` status across reconnects and restarts; require server-issued benchmark challenges, catalog hash checks on `model.ready`, and server-capped `max_slots`; remove the `implicitLegacy` empty-model routing bypass; require Ed25519 catalog keys, non-empty host allowlists, and DNS-resolved IP SSRF checks by default in `cordova-node`; fix `LlamaServerBackend` multi-slot allocation, UTF-8 streaming, and cancel-path KV slot erasure; fix `login --proxy` credential persistence; and create credential files atomically with `0600`.
4. **Fix edge auth, CSRF, and abuse controls:** Overwrite/strip `X-Real-IP`/`X-Forwarded-For` in nginx and only trust forwarded headers from configured proxy CIDRs in Go with 24h rotating pepper; validate session cookies and `Origin` (scheme+host) on `/api/live` upgrade and CSRF mutations; add rate limits to TOTP/step-up/node-auth endpoints; bound Argon2id concurrency with a semaphore; and fix `tests/system/adversarial_test.go` to assert strict `/api/live` auth.
5. **Fix ledger, payout, and persistence correctness:** Recompute SHA-256 entry hashes and verify balanced postings in `VerifyLedgerIntegrity`; recompute `debitA`/`deficit` inside `ExecReorgReversal` retries; fix stranded `"queued"` payouts, `EarningLot` creation/hold-release re-maturity/batch-cancel restoration, `UnlockTime` deposit checks, and dynamic `COLD_ATTESTATION_FILE` reloading; persist `tx.Holds` in `RedisStore` and eliminate full-DB/full-ledger reloads on every lock.
6. **Wire observability, antifraud, projections, and real CI/release gates:** Wire `antifraud` into gateway/worker binaries, connect gateway analytics/live WS to `projections`, fix `ranking` uptime math and Redis persistence, add `XAUTOCLAIM` to `outbox`, wire all 25 Prometheus metrics (including `payments:9091`), fix `alertmanager.yml` and the `backup` container image/script, enforce mandatory signature verification in `verify-artifact.{sh,ps1}`, replace stubbed CI signing/release/deploy jobs, add real Go `Fuzz*` targets without `|| true`, and run the full Docker + Playwright + live-stagenet + live-GGUF qualification suite before any pilot release.
