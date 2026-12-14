# Cordova Verification Ledger

> Honest verification policy (`PLAN.md`): every gate is marked `passed` only after running its real acceptance command and inspecting output. External infrastructure not present in the local test environment (such as a live synced Monero stagenet daemon/faucet, real Qwen2.5-1.5B GGUF weights, GPU hardware, or non-Linux native hosts) is recorded explicitly as `unavailable`.

## Pinned Versions & Artifacts
Recorded in [`contracts/versions.lock.json`](file:///home/antigravity/johnlrt/deliciouscow/contracts/versions.lock.json):
- Go: `1.27.3` (via `GOTOOLCHAIN=auto`, host `go1.24.3`)
- Rust: `1.93.0` target (verified on local `rustc 1.100.0` / `cargo 1.100.0`)
- Node.js: `24.12.0` target (verified on local `v22.23.5`)
- Python: `3.12.16` (stdlib-only contract validator & generator)
- Redis: `redis:7.4.2-alpine@sha256:02419de7eddf55aa5bcf49efb74e88fa8d931b4d77c07eff8a6b2144472b6952`
- Kafka: `apache/kafka:4.0.0@sha256:3f7b939115cd4872e9cee9369d80bd69712fde55f9902f46d793f64848dedc75`
- Nginx: `nginx:1.27.4-alpine@sha256:4ff102c5d78d254a6f0da062b3cf39eaf07f01eec0927fd21e219d0af8bc0591`
- Monero: `simple-monero-wallet-rpc:v0.18.3.4@sha256:b139e87dafffbba91ff60a9dd56fe03279a37d6af5352a668cfe37d718304b97`, `simple-monerod:v0.18.3.4@sha256:d0e5c768e38870ccd22a9a07b3ebe4b2d0f12988388bab499cfa45d08273d4b1`
- `llama.cpp` commit pin: `5dbb191752a217f1269217fbaa3cb71b811da5d8`

---

## Phase 1 — M0 Foundations & Contracts

| Check / Spike | Command | Result | Evidence |
| --- | --- | --- | --- |
| Contract schema & fixture check | `make contracts-check` | `passed` | `106/106` fixtures validated (REST, WS C3/C4, Tokenizer C9, Money `95` / `9e18` / `>9e18` / `-0`); zero drift across 8 generated files (`contracts/generated/{go,rust,typescript}` + `frontend/src/lib/api/generated/contracts.ts`). |
| Generated Go & Rust contract tests | `bash scripts/contracts-check.sh` | `passed` | Go `contracts` (`TestMoneyStrictnessAndBounds`, `TestStrictJSONDuplicateKeys`) + Rust `cordova-contracts` (`test_money_bounds`, `test_duplicate_key_rejection`) passed. |
| Drift-failure enforcement | Mutated generated TS + `make contracts-check` | `passed` | Non-zero exit (`DRIFT_DETECTION_VERIFIED`), cleanly reverted and re-verified. |
| Real Redis 7.4.2 Lua `>2^53` + `WAITAOF` | `make verify-foundations` | `passed` | Ephemeral `redis:7.4.2-alpine` AOF container: `TestRealRedisMultiClientConcurrencyAndAbove2Pow53` passed (`9007199254740993` exact string math, `WAITAOF 1 0 3000`, Stream hash-chain). |
| Kafka 4.0.0 KRaft live broker probe | `make verify-foundations` | `unavailable` (deferred to Phase 5) | Unit wire test passed (`TestKafkaBusProduceWire`); live Kafka 4.0.0 container test scheduled in Phase 5 after `franz-go` migration. |
| Tokenizer / template live GGUF parity | `make verify-foundations` | `unavailable` (live GGUF); `passed` (unit) | `internal/tokenizer` C9 client & pin validation passed (`TestHelperClientC9`, `TestParseModelPinsValidation`); live `llama-server` + signed Qwen2.5-1.5B GGUF weights not present on VM. |
| Monero stagenet live wallet RPC | `make verify-foundations` | `unavailable` (live stagenet); `passed` (mock RPC) | `internal/wallet` & `internal/worker` tests passed against mock JSON-RPC; live synced stagenet `monerod`/`wallet-rpc` unavailable in offline test env. |

---

## Phase 2 — M1 Gateway, Live WS, Frontend & Edge

| Check | Command | Result | Evidence |
| --- | --- | --- | --- |
| Full-stack TLS smoke | `make smoke` (`scripts/smoke-m1.sh`) | `passed` | Nginx TLS + Go `cordova-server` (`ExecSettle` / no in-process `payments` worker) + Rust `cordova-node` (`CORDOVA_CA_CERT` TLS + immediate heartbeat) + Svelte static build completed `/v1/chat/completions` streaming and non-streaming. |
| Nginx TLS / CSP / isolation edge checks | `make test-edge` (`scripts/test-edge.sh`) | `passed` | `nginx -t` valid on `nginx:1.27.4-alpine@sha256:4ff102c5...`, TLS 1.2/1.3 accepted, TLS 1.1 rejected, HSTS + `script-src 'self'` CSP with 0 inline `<script>`, 404 on `/readyz`/`/ready`/`/metrics`/`/internal/*`, C4 `/api/live` WS upgrade, HTTP 413 on >1 MiB body, log leak check clean. |
| Compose network isolation check | `make network-check` (`scripts/network-check.sh`) | `passed` | Public port exposure restricted exclusively to `nginx`; all internal networks `internal: true`; wallet network isolated from `cordova-server`. |
| Playwright browser E2E + Axe over nginx TLS | `bash scripts/test-browser-edge.sh` | `passed` | `3 passed (11.0s)` against `https://127.0.0.1:8443` (`auth.spec.ts` 4.8s with zero critical/serious Axe WCAG 2 AA violations, `isolation.spec.ts` 3.1s cross-account check, `live.spec.ts` 1.6s C4 WS invalidation, hidden-tab pause/resume, `SecretReveal` wipe). |
| Go backend race suite | `(cd server && go test -race ./...)` | `passed` (1 Redis env skip) | `cmd/cordova-server`, `internal/auth`, `internal/events`, `internal/httpapi`, `internal/ledger`, `internal/store`, `internal/tokenizer`, `internal/wallet`, `internal/worker` all passed (`TestRealRedisMultiClientConcurrencyAndAbove2Pow53` skipped without `REDIS_ADDR`, verified separately via `make verify-foundations` and scheduled for Phase 4). |
| Rust node unit & integration tests | `(cd node && cargo test --locked)` | `passed` | 4 unit tests + 11 integration tests passed (`llama_backend_integration`, CA cert TLS client, initial heartbeat), 0 compiler warnings. |
| Frontend static/lint/unit/audit suite | `(cd frontend && npm run check && npm run lint && npm test && npm audit --audit-level=high)` | `passed` | `svelte-check` 0 errors / 0 warnings; `eslint` passed; Vitest `5/5` test files (`12/12` tests) passed; `npm audit --audit-level=high` found `0 vulnerabilities`. |

---

## Phase 3 — M2 Trusted Tokenizer, Rust Workspace & 5-Tier Routing

| Check | Command | Result | Evidence |
| --- | --- | --- | --- |
| C9 tokenizer helper parity & isolation | `make test-tokenizer-parity` | `passed` (fake llama-server); `unavailable` (live GGUF/llama-server binary) | `server/internal/tokenizer` (`TestHelperClientC9`, `TestHelperClientVerifiedTokenization`, `TestTokenizerC9ParityAndWholeTextCounting`, `TestTokenizerC9ConcurrencyQueueAndSlotEraseRestart`, `TestTokenizerC9StrictValidationAndAuth`, `TestParseModelPinsValidation`, `TestLoadModelPinsFileAndHelperVerification`) passed: BPE chunk-boundary invariance, `parse_special=false`, max 2 concurrent/queue=100/500ms overload `503 + Retry-After: 1`, forced child PID restart on failed slot erase, SHA-256 tamper guard. `TestLiveGGUFTokenizerOptional` skipped because real `llama-server` and signed GGUF weights are not installed on VM. |
| 8-crate Rust workspace lint, tests & release build | `cd node && cargo fmt --check && cargo clippy --workspace --all-targets -- -D warnings && cargo test --workspace --locked && cargo build --release --locked -p cordova-node` | `passed` (Linux host); `unavailable` (GPU / Windows / macOS runners) | All 8 `#![forbid(unsafe_code)]` crates cleanly formatted and linted with `-D warnings`; `27/27` tests passed (`cordova-node` 4 unit + 11 `llama_backend_integration` + 2 `node_privacy_and_transport`, `credentials` 3, `hardware` 1, `inference` 1, `model-manager` 2, `protocol` 2, `proxy` 2); release `cordova-node` built. Non-Linux hosts and real CUDA/Metal/Vulkan GPUs unavailable on VM. |
| Node transport, proxy & C3 error checks | `make test-node-transport` | `passed` | `protocol`, `credentials`, `proxy` (fail-closed SOCKS5h `ATYP=0x03`), `hardware`, `ws-client`, and `test_node_ws_error_never_emits_complete_and_benchmark_and_drain` passed. |
| Model manager & llama runner checks | `make test-model-runner` | `passed` (fake runner); `unavailable` (live `llama-server`) | Ed25519 manifest signatures, SSRF/redirect/symlink/traversal guards, HTTP 206 resume + SHA-256 verification, active-lease eviction protection, `cache_prompt: false`, `--cache-reuse 0`, `--no-webui`, per-process `--api-key`, slot erase/respawn quarantine, and 11 `llama_backend_integration` tests passed. |
| Node content-free privacy sentinel | `make test-node-privacy` | `passed` | `test_node_privacy_no_sentinel_written_to_disk_or_config` passed (high-entropy UTF-8 sentinel absent from logs, config, and disk). |
| C6 5-tier routing & Redis Lua leases | `make test-node-routing` | `passed` | `6/6` router tests passed (`TestC6TiersPriorityRankAndOwnerExclusions`, `TestEquivalentBinRandomizationSpread`, `TestTier3OnDiskQueryLoadAndRollbackOnTimeout`, `TestTier4BackgroundDownloadDedupAndTier5NoCapacityHTTP`, `TestConcurrentSlotRaceAndReaperMemory`, `TestConcurrentSlotRaceAndReaperRedisLua` against ephemeral `redis:7.4.2-alpine`). |
| Full Go server race suite + M2 smoke + contracts | `make smoke && make contracts-check && (cd server && go test -count=1 -race ./...)` | `passed` | `smoke-m1.sh` passed over nginx TLS with new Rust workspace binary & C6 router; `contracts-check` `106/106` fixtures synced; all Go packages passed with `-count=1 -race`. |

---

## Phase 4 — M3 Granular Redis Schema C7, A08 Limits & B7 Startup Recovery

| Check | Command | Result | Evidence |
| --- | --- | --- | --- |
| Build gateway, tokenizer & migration CLI | `(cd server && make build)` | `passed` | Built `cordova-server`, `cordova-tokenizer`, and `cordova-migrate` binaries cleanly. |
| Granular C7 Redis, A08 limits & B7 crash recovery against real Redis | `make test-ledger-recovery` (`scripts/test-ledger-recovery.sh`) | `passed` | Ephemeral `redis:7.4.2-alpine@sha256:02419de7eddf55aa5bcf49efb74e88fa8d931b4d77c07eff8a6b2144472b6952` with AOF (`--appendonly yes --appendfsync everysec`): `internal/store` (`1/1`), `internal/ledger` (`15/15` incl. `TestRedisGranularC7MigrationAndNoLegacyKey`, zero `cordova:v1:state` legacy key check, `TestRedisConcurrentOverspendAbove2Pow53` 5/15 20-racer overspend, `TestRedisConcurrentSettleVsRefundRace` `ErrAlreadyTerminal`, `TestRedisWaitAOFFailureTripsBillingCircuit` `ErrStorageDurability` -> `closed:waitaof_failure` -> `ErrBillingCircuitClosed`, `TestRedisUTCMidnightSpendCapRollover`, `TestRedisSSECancelAndQuarantineConservation`), `internal/limits` (`2/2` incl. 60/min key rate, 2/key & 10/acct semaphore race, 5/min auth failures, 10/min & 5/100/day enrollment caps, T04 circuit), `internal/recovery` (`1/1` `/readyz` 503->200 gating, idempotent orphan refund, settled-op exclusion, node fencing, hash-chain corruption latching `closed:integrity_failure`), plus full `go test -count=1 -race ./...` passed. |
| Full-stack M3 smoke | `make smoke` | `passed` | Nginx TLS edge + recovered `cordova-server` (Limits/circuits/startup recovery active) + `cordova-node` completed streaming/non-streaming requests cleanly. |

---

## Phase 5 — M4A Kafka/Ranking/Antifraud & M4B Monero Payments

| Check | Command | Result | Evidence |
| --- | --- | --- | --- |
| M4A Kafka outbox, C6 rank, projections & antifraud | `make test-rank-fraud` (`scripts/test-rank-fraud.sh`) | `passed` | Live `redis:7.4.2-alpine` + `apache/kafka:4.0.0@sha256:3f7b939115cd4872e9cee9369d80bd69712fde55f9902f46d793f64848dedc75` KRaft: `internal/events` (`3/3`, `franz-go` idempotent `acks=all`, Stream `XACK`-after-ack, metadata-only DLQ, content/secret key rejection), `internal/ranking` (`2/2`, exact C6 `0..100` / provisional `10` / quarantine `0`, replay/out-of-order ignore), `internal/projections` (`1/1`, decimal-string Lua `analytics:<acc>:<hour>` + `live:<acc>`), `internal/antifraud` (`2/2`, 20%-headroom benchmark/2-fail disq, canary, A19 `1e9+5%` 1% foreign-owner shadow tolerance + hold reversal to `pending`). |
| M4B single-writer `flock`, Digest RPC, reorg & split crash recovery | `make test-payment-faults` (`scripts/test-payment-faults.sh`) | `passed` | Ephemeral `redis:7.4.2-alpine` AOF + stateful HTTP Digest mock wallet RPC: `internal/wallet` (`3/3`, `create_address` timeout recovery via `get_address` + `store`, Digest HTTP 401/auth), `internal/worker` (`6/6`, OS `flock` dual-writer exclusion, 2 users/1 tx + multi-output subaddress + 60-block overlap + pool/9-conf skip + reorg reversal `chain_loss_expense` & freeze, 24h/hold maturity exclusion, crash after `PreparePayout` WAITAOF relaying encrypted `gcm1:` metadata without duplicate `transfer_split`, split[0] partial-relay crash recovery via `get_transfer_by_txid`, `unknown` on lost prepare, 1-piconero reconciliation mismatch & >24h cold attestation closing `control:payouts`). |
| Monero stagenet live wallet RPC | `make test-payments-stagenet` (`scripts/test-payments-stagenet.sh`) | `unavailable` (live daemon); `passed` (offline RPC contract) | `MONERO_STAGENET_RPC` / synced stagenet `monerod` unavailable on VM; offline Digest HTTP RPC + Cryptonote subaddress + `transfer_split`/`relay_tx` suite (`internal/wallet` `3/3`) passed. |
| All 7 server/worker binaries build + Go full `-race` suite | `(cd server && make build && go test -count=1 -race ./...)` | `passed` | Built all 7 binaries (`cordova-server`, `tokenizer`, `migrate`, `event-publisher`, `ranker`, `projections`, `payments`); all test packages passed with `-count=1 -race`. |

---

## Phase 6 — M5 Infrastructure Hardening, Backups, CI/CD & M6 Qualification

| Check | Command | Result | Evidence |
| --- | --- | --- | --- |
| Compose overlay & config hardening validation | `make config-check`, `make network-check`, `docker compose -f infra/compose.yaml -f infra/compose.prod.yaml --profile payments --profile ops config`, `docker compose -f infra/compose.yaml -f infra/compose.test.yaml config`, `docker compose -f infra/compose.replica.yaml config` | `passed` | Zero `:latest` tags; `@sha256:` digest pinning across all Compose/Dockerfiles; `llama.cpp` commit parity between `versions.lock.json` and `infra/release/node-matrix.json`; Monero RPC login enforced; Kafka auto-create disabled; `nginx`-only public exposure; all 3 Compose overlays (`prod`, `test`, `replica`) rendered cleanly. |
| Coherent encrypted backup & scratch restore drill | `make restore-drill` (`scripts/restore-drill.sh`) | `passed` (`openssl-aes-256-cbc-pbkdf2`); `unavailable` (`restic` binary) | Seeded C7 financial ledger on source `redis:7.4.2-alpine`, captured coherent RDB/AOF + manifest SHA-256 + encrypted archive, destroyed source, restored into fresh Redis container, verified `EnsureSchemaVersion`, `VerifyLedgerIntegrity`, and exact balances (`observed_rto=3s`, `rpo=0_ops_from_coherent_snapshot`, `ledger_entries=4`, `head=5e4c6553ce2cdeb39c0a6f6c9ecac0cb8d21ea5d331bc20f045e0723701891f1`). |
| Frontend WCAG 2.2 AA product qualification | `make test-product` (`scripts/test-product.sh`) | `passed` (Chromium); `unavailable` (Firefox/WebKit) | `svelte-check` 0 errors / 0 warnings; `eslint` 0 errors; Vitest `5/5` files (`12/12` tests); production build with strict CSP externalizer; Playwright + Axe WCAG 2.2 AA over nginx TLS (`4/4` passed in `18.4s`: `auth.spec.ts`, `isolation.spec.ts`, `live.spec.ts`, `product-a11y.spec.ts` covering WCAG 2.2 AA, 360px mobile layout, single keyboard skip-link, dialog focus restore, billing QR, and analytics table equivalent). |
| End-to-end UTF-8 privacy sentinel audit | `make test-privacy` (`scripts/test-privacy.sh`) | `passed` | `TestEndToEndPrivacySentinel` (`11.60s`): high-entropy UTF-8 sentinel absent from `cordova-server` & `cordova-event-publisher` logs, live `redis:7.4.2-alpine`, live `apache/kafka:4.0.0`, `/metrics`, disk, and encrypted backup archive. |
| 100-socket / 20-stream pilot load & churn | `make load-pilot` (`scripts/load-pilot.sh`) | `passed` (15s soak); `unavailable` (full `3600s` soak) | `TestLoadPilot100SocketsAnd20Streams` (`18.03s`): `duration=15s sockets=100 streams=20 completed=670 errors=0 churn_events=2 first_chunk_p95=130.47ms`. Full 1-hour sustained soak requires `LOAD_DURATION=3600s`. |
| Adversarial threat-matrix qualification | `make test-adversarial` (`scripts/test-adversarial.sh`) | `passed` | `TestAdversarialThreatMatrix` (`1.65s`): T05 cross-account key delete `404` without cancelling target requests (fixed IDOR/DoS in `handleDeleteKey`) and cross-account `GET /api/nodes/{id}` `404`, missing CSRF `403`, unauth `401`, T07 duplicate JSON keys / unknown fields `400` and `>1 MiB` `413`, T06 replayed node JTI `401` and forged C4 ticket `unauthenticated`, T01 claim-inflation hard assertion (`status=="quarantined"` and `rank==0`), T14 per-key concurrency cap `429`, revoked key `401`. |
| Full M0–M6 release gate | `make release-gate` (`scripts/release-gate.sh`) | `passed` (`19/19` runnable gates) | Exit code `0` with `==> ALL RUNNABLE GATES PASSED`: `config-check`, `contracts-check` (`106/106` + Go/Rust `2/2` contract tests), `network-check`, `unit-tests-and-lints` (`make test`: Go vet/race/build, Rust fmt/clippy `-D warnings`/`27/27`, Frontend check/lint/Vitest `12/12`), `test-tokenizer-parity`, `test-node-transport` (`9/9`), `test-model-runner` (`14/14`), `test-node-privacy` (`1/1`), `test-node-routing` (`6/6`), `test-ledger-recovery`, `test-rank-fraud`, `test-payment-faults`, `test-payments-stagenet` (offline RPC `3/3`), `restore-drill`, `test-edge`, `test-product` (`4/4`), `test-privacy` (`1/1`), `load-pilot` (15s), `test-adversarial` (`1/1`). |
| CI workflows & operational runbooks | `.github/workflows/*.yml`, `docs/*.md` | `passed` (structure & SHA-pinning); `unavailable` (CI scanner CLIs & non-Linux runners on VM) | All 7 GitHub Actions workflows (`ci.yml`, `integration.yml`, `audit.yml`, `fuzz.yml`, `images.yml`, `deploy.yml`, `node-release.yml`) SHA-pinned (`@[0-9a-f]{40}`); all 7 operational runbooks (`infra-runbook.md`, `backup-restore.md`, `wallet-operations.md`, `release-node.md`, `backend-runbook.md`, `node-setup.md`, `dependencies.md`) created with verbatim `privacy-v1` disclosure. |

### Honest `unavailable` Capabilities on Local VM (from `make release-gate`)
- **CI-only / absent host scanner & packaging CLIs:** `restic`, `shellcheck`, `hadolint`, `actionlint`, `gosec`, `govulncheck`, `trivy`, `cosign`, `syft`, `cargo-audit` (wired into SHA-pinned GitHub Actions workflows, not installed on this VM).
- **External infrastructure & hardware:** live synced Monero stagenet daemon (`MONERO_STAGENET_RPC`), live Qwen2.5-1.5B GGUF weights / `llama-server` / GPU hardware (`CORDOVA_LIVE_GGUF`), native Firefox & WebKit browsers, Windows x86_64 / macOS / Linux aarch64 release runners, and full `3600s` sustained pilot soak (shortened `15s` soak executed by default via `LOAD_DURATION=15s`).
