# Project Analysis

_Audit date: 2026-12-18 · Commit: 3ee6e3c3e7d37ec78f8ba4f4c452dbf84245b408 · Branch: main_

## 0. Executive Summary

> **Post-remediation update (2026-12-18):** All **41** audit findings (`P0 -> P1 -> P2 -> P3`: `2 Critical`, `23 High`, `13 Medium`, `3 Low`) have been remediated in code, tests, infrastructure configs, scripts, and CI workflows (`39` fixed and locally verified; `2` CI/deploy secret-gated items [`SEC-H12` live SSH `deploy.yml`, `SEC-M5` live `COSIGN_KEY`/registry/multi-OS runners] fixed statically and verified with `actionlint`/`hadolint`). See [`## 7. Remediation Status (2026-12-18)`](#7-remediation-status-2026-12-18) and [`docs/verification.md`](docs/verification.md) for exact post-edit results and externally blocked M0/M6 hardware/daemon gates. _The baseline audit narrative in Sections 0–6 below is preserved verbatim as historical context._

**Verdict: RED** — While the 2026-12-15 remediation pass closed several prior critical issues (client `X-Request-ID` billing bypass, payout `int64` fee-split overflow, and `/api/live` missing cookie auth) and local unit/static checks pass across Go (`82` passed, `0` failed, `14` skipped without live Redis/Kafka/GGUF, `48.4%` total statement coverage), Rust (`33/33` passed, `fmt`/`clippy` clean), Frontend (`14/14` Vitest passed, `svelte-check`/`eslint`/`npm audit` clean), and contracts (`106/106` fixtures, `config-check.sh`, `network-check.sh`, `gosec`, `govulncheck`, `actionlint` clean), this audit identified **41 findings (2 Critical, 23 High, 13 Medium, 3 Low)**. Production Compose (`infra/compose.prod.yaml`) cannot start Kafka broker 1 or authenticate Redis; swallowed `ExecRefund` errors combined with unconditional `ClearActiveRequest` can permanently strand user reservations; both CI integration gates (`smoke-and-edge` and `browser-wcag`) are currently broken; the Rust node can return dirty KV-cache slots on 2s cancel abort and leak raw `llama-server` output; multiple financial/antifraud state transitions (`ReconcileWalletAndLedger`, `VerifyLedgerIntegrity`, `EarningLot`, `CanaryScheduler`, `ranking.Processor`) remain broken; and live GGUF/`llama-server`, live Monero `stagenet`, and 1-hour `load-pilot` qualification remain unverified.

### Top 5 Risks (ranked)
1. **[Critical] `SEC-C1` — Production Compose (`compose.prod.yaml`) cannot start Kafka or authenticate Redis:** `infra/compose.prod.yaml:6-116` omits `REDIS_PASSWORD_FILE` and `KAFKA_TLS_DIR` mounts from Go services and leaves `kafka` broker 1 using a plaintext healthcheck from `infra/compose.yaml:354` against `SASL_SSL://:9092`, deadlocking production startup; `compose.replica.yaml` and `backup/snapshot.sh` also fail against prod Redis TLS/ACL.
2. **[Critical] `LOG-C1` — Swallowed `ExecRefund` errors + unconditional `ClearActiveRequest` permanently leak user reservations:** `server/internal/httpapi/openai_handlers.go:921-925, 951-953, 1150-1158, 1199-1210, 1240-1244` discards `ExecRefund` errors and clears `ActiveRequest` whenever `status != "recovering"`, stranding funds in `user.reserved` across restarts on any Redis/WAITAOF failure.
3. **[High] `SEC-H2` & `SEC-H3` — Rust node cross-request KV-slot leak, proxy bypass, non-loopback `--llama-url`, and prompt/error leakage:** `node/crates/ws-client/src/lib.rs:739-775` and `node/crates/inference/src/lib.rs:209-229, 289-295, 333, 352, 395, 547, 570-598, 1020-1062` abort `gen_fut` after 2s without finishing `erase_slot` (returning dirty KV slots to `free_slots`), honor `HTTP_PROXY` for loopback prompts, allow remote `http://` `--llama-url` without auth or slot-erase, and log/send raw `llama-server` errors and malformed SSE lines over WS.
4. **[High] `SEC-H1` — Auto-triggered interactive wizards fail open into insecure modes:** `server/cmd/cordova-server/main.go:152-193` auto-enters `DEV_MODE=1` (with `DEV_PASSTHROUGH_MESSAGES=1`, `DEV_INSECURE_COOKIES=1`, `MemoryStore`, and `MockWallet`) when env vars are unset; `node/crates/cordova-node/src/main.rs:264-266, 438, 588, 616` silently forces `CORDOVA_FORCE_FILE_CREDENTIALS=1`, `with_dev_unverified_prompt(true)`, and `http://`.
5. **[High] `LOG-H1`–`LOG-H5` & `SEC-H5` — Custodial ledger, payout, and reconciliation state-machine defects:** `ReconcileWalletAndLedger` (`worker/reconcile.go:264-279`) trips `control:payouts` on any incoming unconfirmed deposit (`UncreditedInFlightPiconero == 0`); `VerifyLedgerIntegrity` (`ledger/integrity.go:55`) runs non-atomic unbounded `XRANGE - +`; `WAITAOF`/`corrupt_ledger` only close `control:billing` (`ledger/store_ops.go:88-130`); `EarningLot` never updates on payout (`worker/worker.go:448-482, 711-735`); and `LuaReorgReversalScript` (`ledger/redis_scripts.go:740-743`) stalls deposit scans when `cash_hot < depositD`.

### Top 5 "Quick Wins" (documentation-only; not implemented)
1. Include `Cookie: __Host-cordova_session=...` and `Origin: https://localhost:18443` in the raw Python `/api/live` WebSocket handshake in `scripts/test-edge.sh:147-157` to fix the failing CI `smoke-and-edge` gate.
2. Replace the DOM click on "Credit dev deposit" in `frontend/tests/browser/isolation.spec.ts:51` with an authenticated `ctxA.request.post('/api/dev/deposit', ...)` API call (matching `live.spec.ts:30-41`) to unblock CI `browser-wcag`.
3. Remove automatic wizard activation on empty environment variables in `server/cmd/cordova-server/main.go:152-157` and remove `CORDOVA_FORCE_FILE_CREDENTIALS=1`, `with_dev_unverified_prompt(true)`, and the `http://` default from `node/crates/cordova-node/src/main.rs:264-266, 438, 588, 616`.
4. Add a locked `h.catalogVersion()` reader in `server/internal/ws/ws.go:333-335` (closing the `Hub.catalogVer` data race) and register the cleanup `defer` before sending `welcome` at `server/internal/ws/ws.go:760-826`.
5. Latch `control:payouts` alongside `control:billing` in `latchBillingClosed` (`server/internal/ledger/store_ops.go:88-92`) and add `Dockerfile.nginx` and `Dockerfile.backup` to the Hadolint step in `.github/workflows/ci.yml:26-29`.

---

## 1. Plan Conformance (stage by stage)

Authoritative plan: [`docs/plan/PLAN.md`](file:///c:/AI/deliciouscow/docs/plan/PLAN.md) (`Core 3`, `C1`–`C9`, `A01`–`A19`, `T01`–`T14`, `Quality 1`–`5`, `First-Run 1`–`5`).

| Stage | Status | Evidence (file:line) | Notes |
| --- | --- | --- | --- |
| **M0 — Verify contracts and failure assumptions** | 🟡 Partial | `scripts/contracts-check.sh`, `contracts/versions.lock.json:51-54`, `scripts/config-check.sh`, `scripts/network-check.sh` | Contracts/codegen (`106/106` fixtures, 8 files) and config/network checks pass, but `cordova-chat-small-v1` still has `null` artifact/tokenizer/template hashes (`pending_operator_artifact`), and live GGUF/`llama-server` parity and live Monero stagenet RPC samples remain unverified. |
| **M1 — Build a complete mock-node slice** | ⚠️ Implemented but broken/divergent | `server/internal/httpapi/openai_handlers.go`, `scripts/test-edge.sh:147-157`, `scripts/cordova-dev.ps1:107-459`, `infra/compose.yaml:40-65` | Local Go/Rust/Frontend unit slices run, but `make test-edge` fails CI on `/api/live` (missing `Cookie`/`Origin`), `scripts/cordova-dev.ps1` has severe C1/C2 contract drift, and `compose.yaml` `frontend` service has a UID mismatch (`101:101` vs `100:101`) while `nginx.conf:102` bypasses it. |
| **M2 — Integrate the real node and capacity routing** | ⚠️ Implemented but broken/divergent | `node/crates/*/src/lib.rs`, `server/internal/ws/{ws,control}.go`, `server/internal/router/router.go:744-908`, `server/internal/tokenizer/manager.go:348-650` | Rust 8-crate workspace builds and passes `33/33` tests (`#![forbid(unsafe_code)]`), but has 12 High findings (dirty KV slot on 2s abort, proxy leak, remote `--llama-url`, raw error/SSE leak, dead lease guard, hex vs C1 base64/JSON manifest signature, IPv4-mapped IPv6 SSRF bypass, HWID divergence, uncancelled disconnect tasks, untyped C3 payloads); server `model.state` trusts node `MaxSlots`, `RouteAndClaim` skips `<45s` heartbeat / `<24h` benchmark filters, and `ensureChild` deadlocks on >2s GGUF load. Live `llama-server` + GGUF is `🔍 Unverifiable`. |
| **M3 — Complete request accounting and failure recovery** | ⚠️ Implemented but broken/divergent | `server/internal/httpapi/openai_handlers.go:921-1244`, `server/internal/ledger/{integrity,redis_scripts,store_ops}.go`, `server/internal/store/{redis,migrate}.go`, `server/internal/recovery/recovery.go` | Lua scripts and startup recovery pass unit tests, but swallowed `ExecRefund` errors + `ClearActiveRequest` leak `user.reserved`; non-streaming `clientCancelled` bills undelivered text; `WAITAOF`/`corrupt_ledger` leave `control:payouts` open; `RedisStore` reloads the full DB on every `WithLock`/`WithReadLock`; `VerifyLedgerIntegrity` runs non-atomic `XRANGE - +`; and `MigrateFromLegacy` deletes ledger history. |
| **M4A — Verify rank and fraud controls** | ⚠️ Implemented but broken/divergent | `server/internal/antifraud/{canary,benchmark,holds,shadow}.go`, `server/internal/ranking/rank.go`, `server/internal/events/outbox.go`, `server/cmd/{ranker,projections}/main.go` | `CanaryScheduler.CheckNode` ignores target `nodeID` and pays before verifying; `ShadowSampler` runs post-settlement (`context.WithoutCancel`) with non-UUIDv4 IDs and falls back to `ClaimedOutputTokens`; `BenchmarkTracker` is unwired and trusts self-reported VRAM; `ranking.Processor` corrupts metrics on duplicate offsets and un-quarantines nodes; `OutboxPublisher` never trims streams while `XLen` trips backpressure; Kafka consumers skip failed records. |
| **M4B — Integrate XMR deposits and payouts** | ⚠️ Implemented but broken/divergent | `server/internal/worker/{worker,reconcile}.go`, `server/cmd/payments/main.go:112-143`, `server/internal/ledger/redis_scripts.go:740-743` | Prepare-persist-relay and single-writer `flock` are implemented, but `ReconcileWalletAndLedger` fails on any unconfirmed deposit (`UncreditedInFlightPiconero == 0`) and omits fees; `LuaReorgReversalScript` stalls deposit scans when `cash_hot < depositD`; `EarningLot` never updates on payout; idempotent retries strand lots/payouts; and `COLD_ATTESTATION_FILE` is optional in prod `payments`. Live stagenet `monerod`/`monero-wallet-rpc` is `🔍 Unverifiable`. |
| **M5 — Complete dashboard and release operations** | ⚠️ Implemented but broken/divergent | `frontend/tests/browser/isolation.spec.ts:51`, `frontend/src/lib/live/connection.ts:318-329`, `infra/compose.prod.yaml`, `infra/compose.replica.yaml`, `infra/backup/snapshot.sh`, `.github/workflows/{deploy,images,node-release}.yml` | Frontend unit/lint/check pass (`14/14`), but CI `browser-wcag` fails (`isolation.spec.ts:51`), `LiveConnection` ignores `4001` and lacks 250ms debounce, light-mode `button.del` fails WCAG contrast, prod Compose/replica/backup fail on Redis TLS/ACL and Kafka SASL_SSL, `deploy.yml` references missing `CORDOVA_IMAGE_DIGEST` and unbound `:8080`, and `node-release.yml` omits `llama-server` and macOS testing. |
| **M6 — Qualify the capped production pilot** | 🔍 Unverifiable | `scripts/release-gate.sh`, `tests/system/{adversarial,privacy,load_pilot}_test.go`, `docs/STATUS.md`, `docs/verification.md` | `make release-gate`, `LOAD_DURATION=3600s make load-pilot`, `10m` Go/Rust fuzz soaks, live Redis+Nginx `test-adversarial`, live GGUF/stagenet, `I7` Alertmanager drill, and legal/jurisdiction review have not passed. `MONERO_NETWORK=mainnet` remains strictly blocked. |

### Per-Stage Narrative & Plan Deviations
- **M0:** `contracts/versions.lock.json:51-54` still records `artifact_sha256: null`, `tokenizer_sha256: null`, `template_sha256: null`, and `"verification_status": "pending_operator_artifact"`. Without a real signed GGUF model and synchronized `stagenet` wallet daemon, M0's live tokenizer parity and wallet RPC shape assumptions remain unverified.
- **M1–M3:** Core control-plane flows work in unit tests (`MemoryStore` / fake node), yet production paths diverge sharply on durability (`LOG-C1`, `LOG-H2`, `SEC-H5`), WS/C3 strictness (`SEC-H4`, `SEC-H6`), and edge integration (`scripts/test-edge.sh:147-157`).
- **M4A–M4B:** Antifraud, ranking, projections, and payments suffer from unwired components (`BenchmarkTracker`, `UncreditedInFlightPiconero`), cross-layer state drift (`EarningLot` vs `PayoutRecord` vs ledger Lua), and non-atomic checks (`VerifyLedgerIntegrity`, `ReconcileWalletAndLedger`).
- **M5–M6:** While local `restore-drill` and `TestEndToEndPrivacySentinel` are reported passing in `docs/verification.md:32-33`, the production Compose manifests (`compose.prod.yaml`, `compose.replica.yaml`, `backup/snapshot.sh`) and `.github/workflows/deploy.yml` fail end-to-end under production TLS/ACL/SASL configuration.

### Scope Creep (features in code not in `PLAN.md`)
1. **Out-of-plan Node.js prototype (`mini/`):** `mini/{server.js,node.js,public/*,README.md,test.sh}` remains tracked in git (violating `PLAN.md` Quality 5, which permits prototypes only under `tests/spikes/`). Uses plaintext HTTP, unpeppered SHA-256 hashes, float math, and no CSRF.
2. **Interactive Russian 3-PC setup wizards & UAC firewall mutation:** `server/cmd/cordova-server/wizard.go` (255 lines), `server/cmd/cordova-server/main.go:34-68, 124-125, 152-193`, `console_{windows,other}.go`, and `node/crates/cordova-node/src/main.rs:429-620` + `scripts/start-node.bat`. Violates `PLAN.md` A16 ("Use English docs/UI") and Quality 1 fail-closed startup.
3. **Raw message passthrough & extra dev models:** `DEV_PASSTHROUGH_MESSAGES` (`server/cmd/cordova-server/main.go:163`, `openai_handlers.go:706-709`, `ws/ws.go:554-556`, `node/crates/inference/src/lib.rs:300`) forwards un-tokenized chat messages (`dev_messages`) to nodes; `DEV_EXTRA_MODELS` / `DevCatalog` (`main.go:316-322`) and `tools/cordova-user-test/main.go` reference `deepseek-r1:1.5b`.
4. **Dev deposit endpoint & embedded static server:** `POST /api/dev/deposit` (`server.go:229-231`, `billing_handlers.go:400-447`) and `handleStatic` (`server.go:243-245, 264-303`) are implemented in `cordova-server` (whereas `PLAN.md` Core 2 places static serving in nginx).
5. **Local Windows testbench artifacts (`dist-win-test/`, `exe/`, `release/`):** Gitignored/dockerignored local bundles (`tools/cordova-user-test/`, `dist-win-test/`, `exe/` containing a plaintext `exe/node-config.json` secret).

### Stage-Ordering Violations
- **M5 / Release Candidate (`v1.0.0-rc2`, `node-v1.0.0-rc2`) ahead of M0–M5 gates:** Annotated release tags (`v1.0.0-rc2`, `node-v1.0.0-rc2`), `release/` bundles, and `docs/RELEASE_RC2.md` were created while M0 live GGUF/stagenet spikes, M1 `make test-edge` (`smoke-and-edge`), M2 real `llama-server` verification, M4B live stagenet payments, and M5 `make test-product` (`browser-wcag`) are still failing or unverified (`docs/RELEASE_RC2.md:24-38`).

---

## 2. Test & Static Analysis Results

Executed on `2026-12-18` on Windows 11 host (`go1.27.5 windows/amd64`, Rust/Cargo, Node.js, Python 3.12, Git Bash, Docker Desktop `29.9.3`).

### Summary Table

| Check | Command | Exit | Pass / Fail / Skip | Runtime | Notes |
| --- | --- | --- | --- | --- | --- |
| WSL default `bash` probe | `bash scripts/config-check.sh` | `1` | Blocked (WSL) | `<1s` | `C:\WINDOWS\system32\bash.exe` failed (`execvpe(/bin/bash) failed`); switched to Git Bash. |
| Config check | `"C:\Program Files\Git\bin\bash.exe" -lc "cd /c/AI/deliciouscow && bash scripts/config-check.sh"` | `0` | PASS | `<1s` | `zero :latest, digest pinning, RPC login, Kafka auto-create off, networks/profiles, nginx SSE` |
| Network check | `"C:\Program Files\Git\bin\bash.exe" -lc "cd /c/AI/deliciouscow && bash scripts/network-check.sh"` | `0` | PASS | `<1s` | `nginx-only ports, all backend networks internal:true, wallet isolated from server` |
| Contracts check | `"C:\Program Files\Git\bin\bash.exe" -lc "... && bash scripts/contracts-check.sh"` | `0` | `106/106` fixtures, Go `2/2`, Rust `2/2` | `<2s` | `8` generated files in sync (`0.019s` Go contracts pkg). |
| Go formatting | `gofmt -l server contracts/generated/go` | `0` | Clean (`0` diffs) | `<1s` | — |
| Go static vet | `cd server && go vet ./...` | `0` | Clean | `<2s` | — |
| Go security scan | `cd server && gosec -quiet ./...` | `0` | `0` issues | `~5s` | — |
| Go vuln scan | `cd server && govulncheck ./...` | `0` | `0` vulns | `~6s` | `No vulnerabilities found.` |
| Workflow lint | `actionlint -no-color .github/workflows/*.yml` | `0` | `0` issues | `<1s` | Checked all 7 workflow YAML files. |
| Go unit tests + coverage | `cd server && go test -count=1 -cover ./...` | `0` | `82` PASS, `0` FAIL, `14` SKIP | `27.27s` | `-race` not run on Windows host (`gcc`/cgo absent); **48.4%** total statement coverage. |
| System vet & adversarial | `cd tests/system && go vet ./... && $env:RUN_ADVERSARIAL="1"; go test -count=1 -v -run TestAdversarialThreatMatrix ./...` | `0` | `1` PASS, `0` FAIL | `2.324s` | Caveat: executes against `MemoryStore` + `SimpleEstimator` (not Redis/Nginx). |
| Extra tool vet | `cd tools/cordova-user-test && go vet ./...` | `0` | Clean | `<1s` | — |
| Rust fmt, clippy, tests | `cd node && cargo fmt --check && cargo clippy --workspace --all-targets -- -D warnings && cargo test --workspace --locked` | `0` | `33` PASS, `0` FAIL, `0` ignored | `15.43s` | `clippy` 0 warnings/errors (`3.42s` check). |
| Frontend check, lint, unit, audit | `cd frontend && npm run check && npm run lint && npm test && npm audit --audit-level=high` | `0` | `14` PASS (`5` files), `0` FAIL | `~11s` | `svelte-check` 0 errors/0 warnings; `eslint` 0 errors; `vitest` `356ms`; `npm audit` `0` vulns. |

### WSL `bash` Failure Output
```text
<3>WSL (9 - Relay) ERROR: CreateProcessCommon:881: execvpe(/bin/bash) failed: No such file or directory
EXIT:1
```

### Go Test Coverage & Skipped Tests (`cd server && go test -v -count=1 -coverprofile=... ./...`)
- **Result:** `GO_TESTS: PASS=82 FAIL=0 SKIP=14 EXIT=0` (`total: (statements) 48.4%`).
- **Skipped tests (`14`, requiring `REDIS_ADDR`, `KAFKA_BROKERS`, or `CORDOVA_LIVE_GGUF`):**
  1. `TestRedisOutboxPublisherAckAndDLQ`
  2. `TestFranzGoLiveKafkaRoundTrip`
  3. `TestRealRedisMultiClientConcurrencyAndAbove2Pow53`
  4. `TestRedisGranularC7MigrationAndNoLegacyKey`
  5. `TestRedisConcurrentOverspendAbove2Pow53`
  6. `TestRedisConcurrentSettleVsRefundRace`
  7. `TestRedisWaitAOFFailureTripsBillingCircuit`
  8. `TestRedisUTCMidnightSpendCapRollover`
  9. `TestRedisSSECancelAndQuarantineConservation`
  10. `TestRedisConcurrencyParallelRace`
  11. `TestProjectorUsageAnalyticsPrecisionAndOffsetDedupe`
  12. `TestRestoreDrillSeedAndVerify`
  13. `TestConcurrentSlotRaceAndReaperRedisLua`
  14. `TestLiveGGUFTokenizerOptional`
- **Per-package statement coverage:**
  - `cmd/cordova-server`: `8.2%`
  - `cmd/{event-publisher,migrate,payments,projections,ranker,tokenizer}`: `0.0%`
  - `internal/antifraud`: `73.4%`
  - `internal/auth`: `69.7%`
  - `internal/events`: `29.4%`
  - `internal/httpapi`: `58.4%`
  - `internal/ledger`: `39.1%`
  - `internal/limits`: `67.1%`
  - `internal/observability`: `82.3%`
  - `internal/projections`: `0.0%`
  - `internal/ranking`: `74.3%`
  - `internal/recovery`: `72.7%`
  - `internal/router`: `59.8%`
  - `internal/storage/redis/lua`: `[no test files]`
  - `internal/store`: `40.3%`
  - `internal/tokenizer`: `66.5%`
  - `internal/types`: `0.0%`
  - `internal/wallet`: `76.7%`
  - `internal/worker`: `74.6%`
  - `internal/ws`: `6.1%` (`ServeNodeWS`: `0.0%`, `handleNodeMessage`: `14.9%`, `ServeLiveWS`: `0.0%`, `ServeLiveWSWithSession`: `0.0%`)

### Unrun / Blocked Locally
- Docker-backed integration and qualification suites (`make smoke`, `make test-edge`, `make test-product` Playwright/Axe WCAG, `make restore-drill`, `make test-privacy`, `make load-pilot`, `make release-gate`). Note: `docs/RELEASE_RC2.md:27-31` records that in GitHub Actions (`2026-12-18`), `smoke-and-edge` (`50217723772`), `browser-wcag` (`50217723851`), and tagged `OCI Images` (`50217742558`) failed, and `macos-14` jobs in `Node Release Matrix` (`50217742596`) were cancelled.
- Go `-race` on Windows host (`gcc`/cgo absent); `10m` Go/Rust fuzz soaks; live `llama-server` (`5dbb191752a217f1269217fbaa3cb71b811da5d8`) + signed GGUF (`CORDOVA_LIVE_GGUF`); live synced Monero `stagenet` `monerod` / `monero-wallet-rpc`; live Alertmanager delivery (`I7`).

---

## 3. Logic-Bug Findings

### [CRITICAL] `LOG-C1`: Swallowed `ExecRefund` errors and unconditional `ClearActiveRequest` permanently leak user reservations
- **Location:** `server/internal/httpapi/openai_handlers.go:921-925`, `951-953`, `1150-1158`, `1199-1210`, `1240-1244`
- **Class:** Broken error propagation / financial conservation leak
- **What happens:**
  ```go
  // server/internal/httpapi/openai_handlers.go:1150-1152 (same ignored error at :921, :951, :1156)
  _, _ = ledger.ExecRefund(finCtx, s.Store, fmt.Sprintf("refund:%s:%d", requestID, attemptNum), key.AccountID, key.ID, spendDay, requestID, attemptID, reservation, s.Store.Now())
  s.markUsageTerminal(requestID, "cancelled", 0, 0, startTime)

  // server/internal/httpapi/openai_handlers.go:1199-1210
  if _, rErr := ledger.ExecRefund(finCtx, s.Store, fmt.Sprintf("refund:%s:%d", requestID, attemptNum), key.AccountID, key.ID, spendDay, requestID, attemptID, reservation, s.Store.Now()); rErr == nil {
      _ = store.ClearActiveRequest(finCtx, s.Store, requestID)
  }
  ...
  s.markUsageTerminal(requestID, "refunded", 0, 0, startTime) // calls ClearActiveRequest whenever status != "recovering" (:1240-1244)
  ```
- **Why it's wrong:** Whenever `ExecRefund` fails (e.g., transient Redis error or `WAITAOF` timeout), the handler ignores the error and calls `markUsageTerminal` with `"cancelled"` or `"refunded"`. Because `markUsageTerminal` unconditionally calls `store.ClearActiveRequest` when `status != "recovering"`, the `ActiveRequest` record is deleted even though the refund never committed.
- **Repro / reasoning:** Trigger a Redis timeout or `ErrStorageDurability` during `ExecRefund` on output-tokenization error, settlement arithmetic error, zero-output client cancel, or node failure. `ExecRefund` returns an error, `ClearActiveRequest` still deletes `ActiveRequest`, and `recovery.RunStartupRecovery` (which only scans `ActiveRequest`) never refunds the reservation — permanently locking the funds in `user.reserved` (`PLAN.md` C5 / T11 violation).
- **Fix direction:** Check the `ExecRefund` error on every refund path; on failure (other than already-terminal idempotency), mark the request `"recovering"`, keep `ActiveRequest` intact so startup/background recovery refunds it idempotently, and return `storage_unavailable` rather than `"refunded"` or `"cancelled"`.

### [HIGH] `LOG-H1`: `ReconcileWalletAndLedger` fails on every incoming unconfirmed deposit and omits payout fees in liquidity check
- **Location:** `server/internal/worker/reconcile.go:264-279`; `server/cmd/payments/main.go:112-143`
- **Class:** API contract mismatch / accounting divergence
- **What happens:**
  ```go
  // server/internal/worker/reconcile.go:264-272
  expectedHot := pb.CashHot + cfg.UncreditedInFlightPiconero
  diff := int64(rep.WalletTotalPiconero) - int64(expectedHot)
  rep.DiffPiconero = diff
  if diff != 0 {
      _ = store.SetControl(ctx, st, "payouts", "closed:reconciliation_mismatch")
  ```
- **Why it's wrong:** Monero's `get_balance` returns total wallet balance including incoming deposits with 0–9 confirmations, whereas C8 does not credit `pb.CashHot` until >=10 confirmations. `cmd/payments/main.go` never populates `UncreditedInFlightPiconero` or `EstimatedFeePiconero` (both remain `0`), so `needed := cfg.NextBatchPiconero + cfg.EstimatedFeePiconero` also omits fees (`PLAN.md` C8).
- **Repro / reasoning:** Any user sends an XMR deposit; between 0 and 9 confirmations, `WalletTotalPiconero > pb.CashHot`, `diff != 0`, and the 5-minute or pre-batch `ReconcileWalletAndLedger` call immediately latches `control:payouts = closed:reconciliation_mismatch`, halting all payouts.
- **Fix direction:** Compute `UncreditedInFlightPiconero` dynamically during reconciliation from `get_transfers` (incoming/pool transfers below confirmation/unlock requirements minus pending outgoing transfers already accounted for) and supply a conservative fee estimate (or prepared `FeeList` sum) in `EstimatedFeePiconero`.

### [HIGH] `LOG-H2`: Non-atomic `VerifyLedgerIntegrity` / `ExecReconcile` and unbounded `XRANGE - +` OOM risk
- **Location:** `server/internal/ledger/integrity.go:55`, `107-113`, `153-159`; `server/internal/ledger/store_ops.go:641-709`
- **Class:** Race condition / unbounded scan
- **What happens:**
  ```go
  // server/internal/ledger/integrity.go:55, 107-113
  entries, err := rs.Client().XRange(ctx, ledgerKey, "-", "+").Result()
  ...
  curHead, err := getRedisHead(ctx, rs, headKey)
  if curHead != expectedPrev {
      return fmt.Errorf("%w: ledger-head %s mismatches final stream entry %s", ErrCorruptLedger, curHead, expectedPrev)
  }
  ```
- **Why it's wrong:** `ReconcileWalletAndLedger` invokes `VerifyLedgerIntegrity` every 5 minutes and before every payout batch. First, `XRange("-", "+")` loads the entire 5-year append-only `ledger` stream in a single call. Second, `XRange` -> `GET ledger-head` -> `SCAN balance:*` -> `HGetAll(platform-balance)` -> `ExecReconcile` execute across separate Redis round trips without atomicity.
- **Repro / reasoning:** Any concurrent reservation, settlement, deposit credit, or shadow payment occurring between `XRange` and `getRedisHead` (or mid-`SCAN` in `ExecReconcile`) creates a transient mismatch that `VerifyLedgerIntegrity` flags as `ErrCorruptLedger`, latching `control:payouts = closed:ledger_integrity_failure`.
- **Fix direction:** Verify the hash chain incrementally from a persisted checkpoint stream ID + hash rather than reading `"-"` to `"+"` every cycle, and perform balance/platform conservation reconciliation inside a single Lua script so all buckets are read atomically.

### [HIGH] `LOG-H3`: `LuaReorgReversalScript` spins 32x and fails with `ErrConflict` when `cash_hot < depositD`, stalling deposit scans
- **Location:** `server/internal/ledger/redis_scripts.go:740-743`; `server/internal/ledger/store_ops.go:879-906`; `server/internal/worker/worker.go:1111-1114`
- **Class:** Contradictory check / liveness stall
- **What happens:**
  ```lua
  -- server/internal/ledger/redis_scripts.go:741-743
  if dec_cmp(curAvail, debitA) < 0 or dec_cmp(curCash, depositD) < 0 then
    return {-2, "head_mismatch", curHead}
  end
  ```
- **Why it's wrong:** Returning `-2` (`head_mismatch`) causes `runWithHeadRetry` to retry 32 times and fail with `store.ErrConflict`, aborting `ScanMoneroDepositsWithConfig` before `SaveWalletCursor` can run. Additionally, if `curAvail` increases between the pre-Lua `GetBalance` and script execution, the script still debits the stale `debitA`, overstating `chain_loss_expense` and unnecessarily freezing the account.
- **Repro / reasoning:** If a chain reorg removes deposit `D` after hot funds were swept to cold or paid out (`cash_hot < D`), `ScanMoneroDepositsWithConfig` permanently fails on every cycle, blocking all subsequent deposit confirmations across all users.
- **Fix direction:** Compute `debitA = min(curAvail, depositD)` and `deficit = depositD - debitA` inside the Lua script, return a distinct non-retryable shortfall code (or apply platform equity cover per C5/C8) instead of `-2` when `cash_hot < depositD`, and trip `control:payouts` cleanly without halting deposit scanning.

### [HIGH] `LOG-H4`: Payout reservation crash gap, missing `EarningLot` payout transitions, and idempotent retry stranding
- **Location:** `server/internal/worker/worker.go:361-371`, `448-482`, `711-735`, `886-904`; `server/internal/antifraud/holds.go:102-124`, `141-145`, `241-251`
- **Class:** Non-atomic state transition / idempotency bug
- **What happens:**
  ```go
  // server/internal/worker/worker.go:450-455
  applied, err := ledger.ExecReservePayout(ctx, st, "payout:"+pid+":reserve", pl.accountID, pid, pl.amount, now)
  if err != nil || !applied { continue }
  if err := st.WithLock(func(tx *store.Tx) error {
      tx.Payouts = append(tx.Payouts, store.PayoutRecord{ ID: pid, ..., Status: "queued" })
  ```
  ```go
  // server/internal/worker/worker.go:886-889
  applied, err := ledger.ExecMatureEarnings(ctx, st, matOpID, lot.OwnerAccountID, lot.AmountPiconero, now)
  if err == nil && applied {
      maturedIDs = append(maturedIDs, lot.ID)
  }
  ```
- **Why it's wrong:** (1) A crash or `ErrConflict` between `ExecReservePayout` and `st.WithLock` permanently strands `owner.payout_reserved` without a `PayoutRecord`. (2) `worker.go` never updates `EarningLot.Status` to `"payout_reserved"` or `"paid"` (nor sets `lot.PayoutID`), so `holds.go:117` never matches and paid lots remain `"available"` forever; later holds/releases re-aggregate paid lots (`availHoldAmt`) and reset them to `"pending"` with `HoldGeneration++`, causing premature maturity of unrelated pending funds. (3) Gating `maturedIDs` and `queued` cancellation on `applied == true` means a crash/conflict after Lua commit leaves the lot `"pending"` or the payout `"queued"` forever because subsequent retries return `applied == false, err == nil`.
- **Fix direction:** Persist `"queued"` `PayoutRecord` atomically with `ExecReservePayout` (or before reserve with deterministic slot keys), transition corresponding `EarningLot`s through `"payout_reserved"` and `"paid"`, and advance lot/payout state on `err == nil` regardless of whether `applied` is `true` or an idempotent `false`.

### [HIGH] `LOG-H5`: `RedisStore` full-DB reload per lock and `MigrateFromLegacy` permanent ledger deletion
- **Location:** `server/internal/store/redis.go:197-480`, `768-828`; `server/internal/ledger/store_ops.go:154`, `212`, `281`, `336`, `769`; `server/internal/store/migrate.go:56-94`
- **Class:** Scalability / data-loss bug
- **What happens:** Every `ExecDeposit`, `ExecReserve`, `ExecRefund`, `ExecSettle`, and `ExecPayShadow` invokes `st.WithReadLock`, which triggers `RedisStore.loadTx` and downloads all 15 Redis entity sets (`accounts`, `sessions`, `keys`, `nodes`, `requests`, `idems`, `deposits`, `payouts`, `earning-lots`, `live`, etc.) plus every account's `balance:*` hash. Meanwhile, `MigrateFromLegacy` (`migrate.go:56-94`) writes only what `diffPersistTx` supports (omitting `Ledger`, `AccountLedger`, `Tombstones`, `ReqTerminals`, and `WalletCursor`) and then executes `pipe.Del(ctx, legacyKey)`.
- **Why it's wrong:** Full-DB loads and global `WATCH cv:v1:meta` serialize the entire system into `ErrConflict`/OOM under pilot concurrency, and running `MigrateFromLegacy` permanently erases historical ledger entries, idempotency tombstones, and wallet cursors.
- **Fix direction:** Replace full-DB `WithReadLock` lookups in `ledger/store_ops.go` with targeted single-key Redis reads (`account:<id>`, `key:<id>`, `node:<id>`) and decompose `WithLock` into granular per-entity scripts; migrate all ledger, tombstone, and cursor structures before deleting `legacyKey`.

### [HIGH] `LOG-H6`: Non-streaming `clientCancelled` bills user for undelivered buffered output
- **Location:** `server/internal/httpapi/openai_handlers.go:1139-1166`
- **Class:** Billing invariant violation (A10 / C5)
- **What happens:**
  ```go
  // server/internal/httpapi/openai_handlers.go:1139-1162
  if clientCancelled {
      releaseLease()
      outTok, tokErr := s.Tok.CountOutput(model.ID, finalText.String())
      ...
      if outTok == 0 {
          _, _ = ledger.ExecRefund(...)
      } else {
          ...
          settleApplied, settleErr := ledger.ExecSettle(...)
  ```
- **Why it's wrong:** When `stream=false` (or `!headersSent`), no completion bytes have been delivered to the client. Charging `actualCost` for `finalText` buffered only in server RAM violates `PLAN.md` A10 ("charge verified text already accepted for delivery") and C5 ("zero cost if no output was accepted").
- **Repro / reasoning:** Send a `stream=false` request, wait for the node to emit `delta` chunks into `finalText`, then disconnect the HTTP client before completion; the gateway executes `ExecSettle` and charges the account despite returning zero response bytes.
- **Fix direction:** Set `deliveredOutTok = 0` whenever `!stream || !headersSent` on `clientCancelled`, issuing a full `ExecRefund`.

### [HIGH] `LOG-H7`: Ghost node leak on `welcome` send failure and data race on `Hub.catalogVer`
- **Location:** `server/internal/ws/ws.go:333-335`, `540`, `760-826`, `986`; `server/internal/ws/control.go:155`, `219`, `323`
- **Class:** Resource/state leak & data race
- **What happens:**
  ```go
  // server/internal/ws/ws.go:760-826
  h.nodesMu.Lock()
  old := h.nodes[nc.nodeID]
  h.nodes[nc.nodeID] = nc
  h.nodesMu.Unlock()
  ...
  if err := nc.sendEnvelope(r.Context(), "welcome", env.RequestID, welcomePayload, nil); err != nil {
      nc.close(websocket.StatusInternalError, "welcome failed")
      return // returns BEFORE defer cleanup at line 826
  }
  ```
- **Why it's wrong:** Returning at line 822 skips the cleanup `defer` registered at line 826, leaving a closed `*nodeConn` in `h.nodes` and the node stuck `"online"` in the store/router. Separately, `SetCatalogVersion` writes `h.catalogVer` under `h.nodesMu.Lock()` (`ws.go:333-335`), whereas 6 readers (`ws.go:540, 816, 986`, `control.go:155, 219, 323`) access `h.catalogVer` without locking.
- **Repro / reasoning:** Drop the TCP connection immediately after `hello` so `sendEnvelope("welcome")` fails: the node remains `"online"` until server restart. Calling `SetCatalogVersion` concurrently with `ServeNodeWS` or `StartAttempt` triggers a Go data race.
- **Fix direction:** Register the disconnect cleanup `defer` immediately after storing `nc` in `h.nodes`, and add a `catalogVersion()` helper guarded by `h.nodesMu.RLock()` for all reads.

### [HIGH] `LOG-H8`: `CanaryScheduler.CheckNode` ignores target `nodeID`, pays before verifying, and `BenchmarkTracker` is unwired
- **Location:** `server/internal/antifraud/canary.go:171-241`; `server/internal/antifraud/benchmark.go:53-68`, `111`
- **Class:** Broken targeting / payment-before-verification / dead wiring
- **What happens:**
  ```go
  // server/internal/antifraud/canary.go:171-189
  claim, rErr := s.Router.RouteAndClaim(ctx, router.RouteRequest{
      ModelID: model.ID, RequestID: "canary:" + c.ID, AttemptID: "canary-1", LeaseID: leaseID,
  })
  ...
  nodeID = claim.NodeID
  ```
  `CheckNode` calls `RouteAndClaim` without targeting `nodeID`, overwrites `nodeID = claim.NodeID`, estimates input tokens as `(len(c.Prompt)+3)/4` (`:199`), and executes `ledger.ExecPayShadow` (`:210`) *before* `VerifyCanary(c, out)` (`:227`). Separately, `BenchmarkTracker` (`benchmark.go`) is instantiated only in `antifraud_test.go` and computes `safeCap` from `reportedPeakVRAM`.
- **Why it's wrong:** Violates C5 (`PLAN.md:333`: pay only for *verified* shadow/canary work), T02 (low-ranked/malicious nodes are never tested by `RunOnce`), and C6/A12 (24h benchmarks never run, and capacity trusts self-reported VRAM).
- **Repro / reasoning:** With 2+ nodes online, `RunOnce` schedules canaries for each node, but every `CheckNode` lands on the highest-ranked node and pays it `owner.pending` credit even if `VerifyCanary` fails.
- **Fix direction:** Add a targeted node lease method for `CheckNode`, run `VerifyCanary` before `ExecPayShadow`, pass authoritative input token counts, wire `BenchmarkTracker` into gateway node link/24h lifecycle, and derive demonstrated capacity from `completedSlots * memory_per_slot_bytes`.

### [HIGH] `LOG-H9`: `ranking.Processor` corrupts state on duplicate Kafka deliveries and silently un-quarantines nodes
- **Location:** `server/internal/ranking/rank.go:312`, `345-434`, `438-470`; `server/internal/storage/redis/lua/projections.go:63-69`
- **Class:** State corruption / cache-vs-DB divergence
- **What happens:**
  ```lua
  -- server/internal/storage/redis/lua/projections.go:63-69
  local existingQuar = redis.call('HGET', rankKey, 'quarantined')
  local newRank = ARGV[4]
  local quar = ARGV[8]
  if existingQuar == '1' and quar ~= '0' then
    quar = '1'
    newRank = '0'
  end
  ```
- **Why it's wrong:** (1) `HandleRawEvent` appends to in-memory `m.HeartbeatSamples`/`AttemptSamples`/`LatencySamples` before calling `ApplyNodeRankEventScript`; when Redis rejects a duplicate offset (`code == 0`), `p.state[nodeID]` retains the duplicate sample. (2) `ranking/rank.go:438-470` never sets `rec.Status = "quarantined"` in `tx.Nodes` on `node.quarantined`/`claim_deviation`; on the next event `m.Quarantined` resets to `false` (`quar = "0"`, `rank.go:312`), causing `existingQuar == '1' and quar ~= '0'` to evaluate false and clear quarantine in Redis! (3) Heartbeat samples are appended without per-15s deduplication, and `cmd/ranker/main.go` lacks a 1-minute decay ticker when Kafka is enabled.
- **Repro / reasoning:** Send `node.quarantined` followed by any `node.heartbeat` or `node.request_outcome` for that node: `quar = "0"` clears `rank:<node>.quarantined` back to `0` and restores a non-zero rank.
- **Fix direction:** Commit `p.state[nodeID]` mutations only after `ApplyNodeRankEventScript` returns `code == 1`; preserve `quarantined = 1` in Redis until an explicit `node.hold_released` event and sync `tx.Nodes[id].Status`; deduplicate heartbeats per 15s interval; run a 1-minute periodic rank decay ticker in `cmd/ranker`.

### [HIGH] `LOG-H10`: `OutboxPublisher` never trims streams (`XLen` causes permanent backpressure) and Kafka consumers skip failed records
- **Location:** `server/internal/events/outbox.go:38-56`, `173`; `server/cmd/ranker/main.go:94-102`; `server/cmd/projections/main.go:96-104`; `server/internal/projections/projector.go:56`, `93-95`
- **Class:** Unbounded growth / silent message loss
- **What happens:**
  ```go
  // server/cmd/ranker/main.go:95-99 (identical pattern in cmd/projections/main.go:97-101)
  if _, _, hErr := proc.HandleRawEvent(ctx, rec.Topic, rec.Partition, rec.Offset, rec.Value); hErr != nil {
      log.Printf("ranker handle error (offset NOT committed): %v", hErr)
      break
  }
  ```
- **Why it's wrong:** (1) `OutboxPublisher.processBatch` calls `XAck` without deleting or trimming delivered entries past C7 retention, while `CheckOutboxHeadroom` measures total stream length via `XLen` — eventually locking `control:inference = closed:outbox_backpressure` permanently. (2) In `franz-go`, `PollFetches` advances the consumer's in-memory fetch offset immediately; breaking on error without seeking back to `rec.Offset` causes the next poll to skip the failed record, and committing a later record advances the group offset past it. (3) `Projector` buckets analytics by consumer wall-clock `now` instead of `env.OccurredAt`, and `ApplyUsageProjectionScript` (`storage/redis/lua/projections.go:15-36`) omits `MAX_MONEY` checks.
- **Repro / reasoning:** Accumulate ~2M total outbox events -> inference stops permanently. Inject a transient Redis error during `ranker`/`projections` batch processing -> failed event is skipped permanently on the next poll.
- **Fix direction:** Trim acknowledged outbox entries past C7 retention and compute backpressure from `XPENDING`/`XINFO GROUPS` lag; seek partitions back to `rec.Offset` on consumer `HandleRawEvent` failure; derive `hourBucket` from `env.OccurredAt` and enforce `MAX_MONEY` in `luaStringDecAdd`.

### [HIGH] `LOG-H11`: Tokenizer `ensureChild` 2s recovery deadlock; Rust `ModelManager` dead lease guard, no-op `model.load`, and leaked WS disconnect tasks
- **Location:** `server/internal/tokenizer/manager.go:348-355`, `421-427`, `582-590`, `638-650`; `node/crates/ws-client/src/lib.rs:441-492`, `557-585`, `609-853`, `860-971`; `node/crates/model-manager/src/lib.rs:316-340`, `429`, `576`
- **Class:** Context deadline propagation bug / dead guard / dangling tasks
- **What happens:**
  - In Go `tokenizer/manager.go:582-590`, `Prepare`/`Count` create a 2s `opCtx` and pass it into `ensureChild(opCtx)` -> `spawnChildLocked(ctx)` -> `waitReady(ctx)`. If `llama-server` takes >2s to load GGUF, `opCtx` kills the respawning child 3 times in a loop and fails permanently.
  - In Rust `ws-client`, `inference.start` and `benchmark.start` never call `model_mgr.acquire_lease` / `release_lease`, leaving `ModelManager`'s eviction guard (`r.active_leases.is_empty()` at `model-manager/src/lib.rs:429`) permanently unexercised. Both `model.load` and `model.download` route to `handle_model_download`, which sets `state = Loaded` (`:576`) without loading into `llama-server`, and `ws-client` emits `model.accepted` before duplicate/version validation (`ws-client/src/lib.rs:567-576`).
  - On WS close, error, or protocol failure (`ws-client/src/lib.rs:441-492, 970-971`), `run_one_session_with_options` aborts `writer` and returns without cancelling `active_tasks` (and `benchmark.start` tasks aren't even tracked in `active_tasks`), leaving background tasks holding GPU slots across reconnects.
- **Why it's wrong:** Prevents tokenizer recovery on slow model loads, permits active-model eviction mid-inference, misreports un-loaded models as `loaded`, and leaks `llama-server` slots across WS reconnects.
- **Fix direction:** Run `llama-server` child spawn under a dedicated `startupTO` context decoupled from `opCtx`; acquire/release `model_mgr` leases around every attempt; separate `model.load` into a real `llama-server` load lifecycle; validate commands before `model.accepted`; and cancel/await all inference and benchmark tasks on WS session teardown.

### [MEDIUM] `LOG-M1`: `ownerCredit` computed before clamping `actualCost`, plus misleading reservation failure logs/metrics
- **Location:** `server/internal/httpapi/openai_handlers.go:568-602`, `937-969`, `1154-1162`
- **Class:** Arithmetic ordering / metrics accounting bug
- **What happens:** `outTok > maxTok` is silently clamped instead of failing/refunding, and `actualCost` is clamped to `reservation` *after* `ownerCredit` is computed from the unclamped `actualCost` (allowing `ownerCredit > actualCost`). Pre-acceptance reservation rejections also log stale `lastErrCode = "node_failed"` and increment `RequestsFailed` without `RequestsTotal`.
- **Why it's wrong:** Violates C2/C5 output limit and zero-sum settlement invariants (`platform_take` turns negative) and skews failure metrics/logs.
- **Fix direction:** Fail and refund on `outTok > maxTok` or `actualCost > reservation`, and record the real reservation error code without inflating `RequestsFailed` for pre-acceptance rejections.

### [MEDIUM] `LOG-M2`: `go-redis` 3s `ReadTimeout` collides with 3s `WAITAOF`, `SetControl` splits connections, and silent money parse errors
- **Location:** `server/internal/store/redis.go:44-49`, `145-166`; `server/internal/ledger/ledger.go:817-834`; `server/internal/ledger/store_ops.go:729-735`
- **Class:** Timeout mismatch / swallowed errors
- **What happens:** `BuildRedisOptions` leaves `ReadTimeout` at `go-redis`'s 3s default while `WaitAOF` waits `3000ms`; `SetControl` executes `SET` on a pooled conn and `WAITAOF` on a new `r.client.Conn()`; `Reconcile` (`ledger.go`), `GetPlatformBalances` (`store_ops.go`), and `parseRedisMoney` (`redis.go`) ignore `addMoney`/`ParseMoney` errors and substitute `0`.
- **Why it's wrong:** Slow `WAITAOF` calls trigger client socket timeouts; split connections break C5 fsync semantics; and corrupt values silently pass conservation checks (`0 == 0`).
- **Fix direction:** Set `opts.ReadTimeout = 6 * time.Second`, run `SetControl`'s `SET` and `WAITAOF` on one dedicated connection, and propagate money parsing/overflow errors everywhere.

### [MEDIUM] `LOG-M3`: Unchecked `int64` additions in payout/reconciliation and float64 `RemainingVerificationBudget` (A19)
- **Location:** `server/internal/worker/worker.go:381`, `427`, `475`; `server/internal/worker/reconcile.go:264`, `274`; `server/internal/antifraud/shadow.go:78-92`; `server/cmd/cordova-server/main.go:353-364`
- **Class:** Integer overflow / contract divergence
- **What happens:** Direct `+` on `types.Money` (`int64`) in payout batch totals and `expectedHot`/`needed` can wrap negative; `RemainingVerificationBudget` uses `float64(pb.Equity) * 0.05` instead of daily gross inference revenue (A19), and `cordova-server/main.go` only logs a warning when unfunded instead of blocking readiness.
- **Why it's wrong:** Overflow bypasses `WalletUnlockedPiconero < needed`; using all-time `Equity` float math violates C1/A19.
- **Fix direction:** Use checked money addition in `worker`/`reconcile`, compute UTC-daily 5% revenue budgets in integer arithmetic, and block production readiness when the canary schedule is unfunded.

### [MEDIUM] `LOG-M4`: `ws` live event ordering race, quarantined nodes in `CandidateNodesForModel`, and `RunStartupRecovery` stale slots/nil charge
- **Location:** `server/internal/ws/ws.go:477`, `507`, `1226-1251`, `1336-1385`; `server/internal/recovery/recovery.go:68-73`, `85-94`, `111-118`
- **Class:** Race condition / stale state
- **What happens:** `ServeLiveWSWithSession` registers `lc` in `h.liveClients` before sending `live.ready` (allowing `seq: 1` `live.event` before `live.ready`), and `live.subscribe` sets topics before replaying `LastEventID`; `CandidateNodesForModel` and `ModelAvailability` don't filter `quarantined` or rank-0 nodes; `RunStartupRecovery` clears `n.ActiveSlots` without clearing `n.Models[i].ActiveSlots`, stops reaping silently after 100 iterations, and leaves `ChargedPiconero = nil` on settled-recovery requests.
- **Why it's wrong:** Breaks C4 strict sequence ordering, allows quarantined nodes to appear ready, leaves Tier-1/2 routing blocked after crash recovery, and violates C1 (`ChargedPiconero` null only while recovering).
- **Fix direction:** Send `live.ready` and replay `LastEventID` before registering live delivery; exclude `quarantined`/rank-0 nodes in `Hub`; zero per-model `ActiveSlots`, fail closed on reap cap, and populate `ChargedPiconero` in `RunStartupRecovery`.

### [MEDIUM] `LOG-M5`: `billing_handlers` analytics/usage/address gaps, `metrics` `XLen` lag, and worker shutdown/error-handling bugs
- **Location:** `server/internal/httpapi/billing_handlers.go:154-158`, `467-498`, `595-693`; `server/internal/observability/metrics.go:83-124`; `server/cmd/{cordova-server,event-publisher,projections,tokenizer}/main.go`
- **Class:** API contract mismatch / shutdown race
- **What happens:** `GET /api/usage` ignores `from`/`to`; `handleAnalytics` takes P50/P95 of hourly *averages*, skips `tx.Usage` for all other hours if one hour has a Redis projection, and uses unchecked `int64` `b.Spend`; `handleBillingAddress` returns `503` without triggering lazy allocation; `metrics.go` computes `OutboxLag` via `XLen` and runs full-DB `WithReadLock` on every scrape; `cordova-server` never shuts down `metricsSrv`; `event-publisher` MemoryStore holds `WithReadLock` over Kafka network I/O and advances `lastIdx` on error; `projections` calls `log.Fatalf` in goroutines; and `tokenizer` exits `main()` before `mgr.Close()` finishes.
- **Why it's wrong:** Produces inaccurate analytics/metrics, loses events on error, and leaks child/server shutdowns.
- **Fix direction:** Add `/api/usage` date filtering, fix per-hour analytics aggregation with checked sums, trigger address allocation, measure pending lag via `XPENDING`/`XINFO GROUPS` without full-DB scrapes, and fix shutdown/locking in worker `main()`s.

### [MEDIUM] `LOG-M6`: Rust node queue/shutdown/lifecycle, SOCKS5h URL/timeout, startup disk budget, and Windows portability bugs
- **Location:** `node/crates/ws-client/src/lib.rs:171-202`, `260-279`, `356-370`, `405-420`, `451-491`; `node/crates/inference/src/lib.rs:281`, `424-441`, `558-564`, `784`, `982-1012`; `node/crates/model-manager/src/lib.rs:255-260`, `416-421`; `node/crates/proxy/src/lib.rs:63-68`, `173-258`; `node/crates/hardware/src/lib.rs:77-92`; `node/crates/credentials/src/lib.rs:131-139`, `290-302`; `node/crates/cordova-node/src/main.rs:214-239`, `672-677`
- **Class:** Protocol/resource/portability bugs
- **What happens:** `ws-client` uses a 64-frame unbounded-byte queue (C3 specifies 32 frames / 512 KiB), calls `writer.abort()` before flushing outbound `error` frames, sleeps 50ms instead of draining up to 30s or killing the `llama-server` process group, and ignores `welcome` limits (`connection_expires_at` 24h cap) and `503 Retry-After`. `inference` hardcodes `LLAMA_MAX_SLOTS = 2` (ignoring `--max-concurrency`), reports `active_slots: 0` in heartbeats, and buffers SSE lines without a size cap (O(N²) reallocation). `ModelManager::new` never scans `model_dir` at startup (resetting disk budget to 0). `socks5h_connect` skips percent-decoding URL auth and has no handshake timeouts. `default_model_dir()` ignores Windows `LOCALAPPDATA`/`USERPROFILE`, `probe_total_ram_bytes()` calls removed `wmic`, service templates don't escape `cfg_path`, and `Logout` leaves `proxy-auth.json`/keyring proxy entries behind.
- **Why it's wrong:** Violates C3 queue/drain/lifetime rules, breaks `--max-concurrency`, bypasses disk budgets across restarts, hangs on stalled proxies or special-char passwords, and breaks on Windows 11 24H2+.
- **Fix direction:** Enforce 32-frame/512 KiB queue and flush `error` frames before shutdown; implement 30s drain + process-group kill; honor `welcome` fields and `503 Retry-After`; wire `settings.max_concurrency` and live `active_slots`; scan `model_dir` on startup; cap SSE line buffer; percent-decode/timeout SOCKS5h; fix Windows RAM/path/service-unit escaping and `Logout` cleanup.

### [MEDIUM] `LOG-M7`: Frontend `LiveConnection` ignores close code `4001`, lacks 250ms debounce/`AbortController`, and light theme fails WCAG contrast
- **Location:** `frontend/src/lib/live/connection.ts:318-329`; `frontend/src/routes/dashboard/{+page,billing/+page,nodes/+page,nodes/[id]/+page,analytics/+page,billing/payouts/+page}.svelte`; `frontend/src/app.css:35`, `53`, `309-312`, `361-364`
- **Class:** Protocol state / concurrency / accessibility bug
- **What happens:** `ws.onclose` ignores `ev.code === 4001` (continuing to call `/api/live-ticket` and 30s polls after logout/expiry); dashboard `connectLive` callbacks call `load()` immediately without C4's 250ms debounce or `AbortController` cancellation; and light-theme `button.del` (`#160505` on `#b91c1c`, ~3.0:1) and `.badge.warn` (~4.35:1) fail WCAG 2.2 AA 4.5:1 contrast (`product-a11y.spec.ts:28` switches to dark theme before visiting `/dashboard/keys`).
- **Why it's wrong:** Violates C4 (`PLAN.md:288, 298`) and A16 (`PLAN.md:124`).
- **Fix direction:** Stop reconnects and clear local session on close `4001`; add 250ms trailing debounce + `AbortController` cancellation for live invalidations; adjust light-mode `--bad-ink`/`--warn` colors and run Axe in both themes.

### [LOW] `LOG-L1`: `LedgerEntry.PriceVersion` always `nil` and `live.ready` accepts `session_id: null`
- **Location:** `server/internal/ledger/ledger.go:317`, `370`, `463`; `server/internal/ledger/store_ops.go:256`, `311`, `417`; `frontend/src/lib/live/connection.ts:253`
- **Class:** Contract omission / weak check
- **What happens:** `PriceVersion` is never populated in reserve/refund/settle entries or Redis Lua `XADD ledger`; `connection.ts:253` (`if (frame.session_id && ...)`) accepts `frame.session_id === null` on `live.ready`.
- **Why it's wrong:** Violates C5 (`PLAN.md:335`) and C3/C4 (`PLAN.md:246`).
- **Fix direction:** Thread the snapshotted `price_version` through ledger operations and require a non-null `frame.session_id` matching `readyPayload.session_id`.

### [LOW] `LOG-L2`: Rust `u32` sequence `saturating_add(1)` stalls at `u32::MAX` and wizard loop leaks `ctrl_c` tasks
- **Location:** `node/crates/protocol/src/lib.rs:118`; `node/crates/ws-client/src/lib.rs:380`; `node/crates/cordova-node/src/main.rs:501-505`
- **Class:** Saturation / task leak
- **What happens:** `saturating_add(1)` repeats `u32::MAX` instead of reconnecting; the wizard `loop` spawns a fresh `tokio::signal::ctrl_c()` task on every menu iteration.
- **Why it's wrong:** Violates C3 strictly incrementing `seq` and leaks signal futures on repeated invalid inputs.
- **Fix direction:** Use `checked_add(1)` (triggering reconnect on overflow) and instantiate `ctrl_c` once outside or when entering a run mode.

---

## 4. Security Findings

### [CRITICAL] `SEC-C1`: Production Compose (`compose.prod.yaml`) cannot authenticate Redis or start Kafka broker 1
- **Location:** `infra/compose.prod.yaml:6-77`, `85-89`, `91-116`; `infra/compose.yaml:353-358`
- **Category:** CWE-1188 / CWE-287 (Insecure Configuration / Broken Production Deployment)
- **Attack scenario / failure:**
  ```yaml
  # infra/compose.prod.yaml:11-22 (identical omission in payments, event-publisher, ranker, projections)
      REDIS_USERNAME: "${REDIS_USERNAME_SERVER:-cordova-server}"
      REDIS_TLS_ENABLED: "1"
      REDIS_TLS_CA: "/etc/redis/certs/ca.crt"
      ...
      KAFKA_TLS_CA: "${KAFKA_TLS_CA:-}"
    volumes:
      - ${REDIS_TLS_DIR:?REDIS_TLS_DIR must provide Redis TLS certs}:/etc/redis/certs:ro
  # infra/compose.yaml:354 (inherited un-overridden by compose.prod.yaml:91-116)
    healthcheck:
      test: ["CMD-SHELL", "/opt/kafka/bin/kafka-topics.sh --bootstrap-server localhost:9092 --list >/dev/null 2>&1 || exit 1"]
  ```
- **Impact:** In production (`compose.yaml` + `compose.prod.yaml`), `kafka` broker 1 switches to `SASL_SSL://:9092` (`compose.prod.yaml:93`) but inherits `compose.yaml:354`'s plaintext `--bootstrap-server localhost:9092` healthcheck, failing indefinitely and blocking `server`, `ranker`, `event-publisher`, and `projections` from starting (`depends_on: condition: service_healthy`). Even if bypassed, Go services receive no `REDIS_PASSWORD`/`REDIS_PASSWORD_FILE` (rejected by `redis.prod.conf` + `acl.template`) and no `KAFKA_TLS_DIR` mount to read `KAFKA_TLS_CA`.
- **Remediation direction:** Pass `REDIS_PASSWORD_FILE` (with mounted secrets) and mount `${KAFKA_TLS_DIR}:/etc/kafka/certs:ro` into all Kafka-connected Go services in `compose.prod.yaml`, and override `kafka` broker 1's healthcheck to match `kafka-2`/`kafka-3` (or supply TLS/SASL client properties).

### [HIGH] `SEC-H1`: Auto-triggered interactive wizards silently fail open into `DEV_MODE=1`, plaintext secrets, and `http://`
- **Location:** `server/cmd/cordova-server/main.go:152-193`; `server/cmd/cordova-server/wizard.go:163-167`; `node/crates/cordova-node/src/main.rs:264-266`, `438`, `588`, `616`
- **Category:** CWE-1188 / CWE-755 (Fail-Open Defaults)
- **Attack scenario / failure:**
  ```go
  // server/cmd/cordova-server/main.go:152-157, 186-188
  interactive := *interactiveFlag ||
      (len(os.Args) == 1 &&
          os.Getenv("DEV_MODE") == "" && os.Getenv("REDIS_ADDR") == "" &&
          os.Getenv("TOKENIZER_URL") == "" && os.Getenv("PUBLIC_ORIGIN") == "")
  ...
  devMode = true; devPassthrough = true; insecureCookies = true
  ```
  ```rust
  // node/crates/cordova-node/src/main.rs:438, 588, 616
  std::env::set_var("CORDOVA_FORCE_FILE_CREDENTIALS", "1");
  ...
  .with_dev_unverified_prompt(true);
  ```
- **Impact:** Starting `cordova-server` with no CLI args in an environment missing env vars (and closed stdin, since `promptLine` ignores `io.EOF`) boots `0.0.0.0:8443` in `DEV_MODE=1` (exposing `/api/dev/deposit`, `MemoryStore`, `MockWallet`, insecure cookies, and unverified prompt passthrough) and writes `.dev-keys.json`. Starting `cordova-node` without args disables the OS keyring, writes `node_secret` to plaintext `node-config.json`, enables unverified prompt passthrough, and defaults bare hosts to cleartext `http://`.
- **Remediation direction:** Remove automatic wizard activation on missing env vars/args (require explicit opt-in flags + TTY check, failing closed on EOF) and remove `CORDOVA_FORCE_FILE_CREDENTIALS=1`, `with_dev_unverified_prompt(true)`, and the `http://` default from `cordova-node`.

### [HIGH] `SEC-H2`: Rust 2s cancel/timeout aborts `gen_fut` without erasing KV slot, and `reqwest::Client::new()` honors proxy env vars for loopback prompts
- **Location:** `node/crates/ws-client/src/lib.rs:739-742`, `757-760`, `772-775`; `node/crates/inference/src/lib.rs:289-295`, `333`, `352`, `395`, `547`, `570-598`
- **Category:** CWE-226 / CWE-362 / CWE-200 (Residual Sensitive Data / Prompt Disclosure — T10, C9)
- **Attack scenario:**
  ```rust
  // node/crates/ws-client/src/lib.rs:739-742
  let _ = gen_cancel_tx.send(true);
  if tokio::time::timeout(Duration::from_secs(2), &mut gen_fut).await.is_err() {
      gen_fut.abort();
  }
  ```
  ```rust
  // node/crates/inference/src/lib.rs:333, 352, 395
  client: Client::new(),
  ```
- **Impact:** Because `erase_slot` has a 2s HTTP timeout and fallback child respawn takes 15–60s, aborting `gen_fut` after 2s triggers `SlotGuard::drop` (`inference/src/lib.rs:289-295`), returning the un-erased `slot_id` to `free_slots` so the next request inherits residual KV-cache state (T10). Meanwhile, `reqwest::Client::new()` honors `HTTP_PROXY`/`HTTPS_PROXY`/`ALL_PROXY` and follows redirects, routing loopback prompts out through an external proxy if configured.
- **Remediation direction:** Track `cleaned: bool` on `SlotGuard` (quarantining the backend on drop if `false` instead of freeing the slot), do not abort `gen_fut` mid-cleanup, and construct the loopback client with `.no_proxy()` and `Policy::none()` redirects.

### [HIGH] `SEC-H3`: `--llama-url` allows non-loopback plaintext hosts without auth/slot-erase, and raw `llama-server` errors/SSE lines leak to logs and WS
- **Location:** `node/crates/inference/src/lib.rs:209-229`, `328-345`, `368-373`, `734-739`, `871-877`, `1020-1062`; `node/crates/ws-client/src/lib.rs:820`, `829`; `node/crates/protocol/src/lib.rs:140-152`
- **Category:** CWE-319 / CWE-209 / CWE-532 (Cleartext Transport / Information Exposure — T10, Security 4, C3)
- **Attack scenario:**
  ```rust
  // node/crates/inference/src/lib.rs:368-373, 1023-1025
  api_secret: Mutex::new(None),
  require_slot_erase: false,
  ...
  format!("malformed SSE line from llama-server: {:?}", line)
  ```
- **Impact:** `validate_llama_url` permits remote `http://` hosts (violating `PLAN.md` Core 2 "Loopback only") and disables both API auth and slot erasure in `--llama-url` mode. Separately, malformed SSE lines (which can contain generated output) and raw HTTP error bodies are embedded in `BackendChunk::Error`, printed to `stderr`, and sent in C3 `error` frames (`sanitize_error_message` only truncates, failing to strip native text/content).
- **Remediation direction:** Restrict `validate_llama_url` to loopback addresses, require loopback API auth and `require_slot_erase = true`, and map `llama-server` failures to an allowlist of fixed safe error strings without logging or transmitting raw SSE lines or bodies.

### [HIGH] `SEC-H4`: Broken node trust boundaries (`model.state` slot inflation, duplicate `benchmark.result` slots, C3/A11/C6 violations)
- **Location:** `server/internal/ws/control.go:357-391`, `488-576`; `server/internal/router/router.go:744-827`, `902-908`; `server/internal/ws/ws.go:536-556`, `746-756`, `1073`, `1090-1099`; `server/internal/httpapi/openai_handlers.go:798-806`, `1048-1053`, `1352-1391`; `server/cmd/cordova-server/main.go:373`, `405-408`
- **Category:** CWE-284 / CWE-20 / CWE-841 (Improper Access Control & Input Validation — T01, T05, C3, C6, A11)
- **Attack scenario:**
  ```go
  // server/internal/ws/control.go:372-373, 551-555
  rec.Models[i].ActiveSlots = p.ActiveSlots
  rec.Models[i].MaxSlots = p.MaxSlots
  ...
  for _, sr := range p.Slots {
      if expectedLease, okLease := bench.leaseIDs[sr.SlotIndex]; okLease && expectedLease == sr.LeaseID {
          if bench.slotChunks[sr.SlotIndex] > 0 { verifiedSlots++ ... }
      }
  }
  ```
- **Impact:** A malicious node can (1) inject arbitrary `MaxSlots`/`ModelID` via `model.state` (honored by `ConvertLoadToInference`), bypassing C6/A12 slot calibration; (2) repeat `{slot_index: 0, lease_id: lease0}` N times in `benchmark.result` to fake concurrency N and N× throughput (while `benchmark.delta` skips chunk ordering and `benchmark.result` estimates tokens via bytes/4); (3) reset the 30s first-token timer indefinitely by sending repeated `inference.accepted` frames; (4) bypass `hello` `ProtocolVersions`/`HWIDHash` checks and cancel attempts with empty `lease_id` (`inference.cancelled`/`error`); and (5) manipulate shadow/canary scores via `ClaimedOutputTokens` fallback when output tokenization fails, while `RouteAndClaim` omits `<45s` heartbeat / `<24h` benchmark filters, `triggerBackgroundDownloads` stops after 1 node, `ShadowSampler` runs post-settlement (`context.WithoutCancel`), and WS frames emit non-C3 fields/reasons/IDs.
- **Remediation direction:** Sanitize `model.state` against catalog models and calibrated `MaxSlots`; deduplicate `p.Slots` by `SlotIndex`, enforce `chunk_index` order, and use trusted tokenization in benchmarks; ignore duplicate `accepted` frames; enforce `hello`, `lease_id`, UUIDv4, and C3 field/reason schemas; run shadows concurrently within request lifetime; never fall back to `ClaimedOutputTokens`; and enforce `<45s` heartbeat and `<24h` benchmark filters in `RouteAndClaim`.

### [HIGH] `SEC-H5`: `WAITAOF`/`corrupt_ledger` leaves `control:payouts` open, `WithLock` unfreezes reorg accounts, and Rust respawn cascades
- **Location:** `server/internal/ledger/store_ops.go:88-92`, `104-106`, `128-130`; `server/internal/store/redis.go:684-690`; `node/crates/inference/src/lib.rs:570-598`
- **Category:** CWE-362 / CWE-755 (Fail-Open Custody Controls / Race Condition — C5, T11, T12)
- **Attack scenario:**
  ```go
  // server/internal/store/redis.go:684-690
  if (!existed && acc.Frozen) || (existed && !bytes.Equal(rawBefore, rawAfter)) {
      frozenVal := "0"
      if acc.Frozen { frozenVal = "1" }
      pipe.HSet(ctx, r.k("balance:"+id), "frozen", frozenVal)
  }
  ```
- **Impact:** (1) `latchBillingClosed` only closes `control:billing`, allowing `cordova-payments` to relay payouts during `WAITAOF` storage uncertainty or `corrupt_ledger` (`PLAN.md` C5). (2) Because `LuaReorgReversalScript` sets `balance:<id> frozen = 1` without updating `cv:v1:meta`, any concurrent `WithLock` touching that account succeeds its `WATCH meta` and writes `HSET balance:<id> frozen 0`, silently unfreezing a reorg-deficit account! (3) In Rust `handle_slot_cleanup`, an `erase_slot` failure on slot 0 kills `llama-server` and rotates `api_secret` mid-stream for slot 1, causing slot 1's cleanup to kill the newly respawned child in a cascade.
- **Remediation direction:** Latch both `control:billing` and `control:payouts` on `ErrStorageDurability` and Lua `-3`; never overwrite `frozen` in `diffPersistTx` unless `Frozen` changed in the Go transaction; and track child generation IDs under `respawn_lock` in `LlamaServerBackend` so sibling failures don't kill a freshly spawned child.

### [HIGH] `SEC-H6`: `CatalogManifest` signature mismatch, IPv4-mapped IPv6 SSRF bypass, `compute_hwid_hash` divergence, and untyped C3 payloads
- **Location:** `node/crates/model-manager/src/lib.rs:49-104`; `node/crates/hardware/src/lib.rs:159-170`; `node/crates/credentials/src/lib.rs:372-386`; `node/crates/protocol/src/lib.rs:53`; `node/crates/ws-client/src/lib.rs:327`, `498-517`, `610-711`, `861-868`
- **Category:** CWE-347 / CWE-918 / CWE-20 (Improper Signature Verification / SSRF / Input Validation — C1, C3, T05, T09)
- **Attack scenario:**
  ```rust
  // node/crates/model-manager/src/lib.rs:54, 96-102
  let sig_bytes = hex::decode(m.signature.trim()).context("decode manifest hex signature")?;
  ...
  IpAddr::V6(v6) => {
      v6.is_loopback() || v6.is_unspecified() || v6.is_multicast()
          || (v6.segments()[0] & 0xfe00) == 0xfc00 || (v6.segments()[0] & 0xffc0) == 0xfe80
  }
  ```
- **Impact:** (1) `model-manager` verifies a hex signature over a custom 9-field string omitting `min_memory_bytes`, `memory_per_slot_bytes`, `license_spdx`, and all `model.*` fields instead of C1's base64 signature over canonical JSON excluding `signature`. (2) `is_forbidden_ip` does not unwrap `v6.to_ipv4_mapped()` or block `0.0.0.0/8`/broadcast/NAT64, allowing SSRF to `::ffff:127.0.0.1` or `::ffff:169.254.169.254`. (3) `login` and `hello` compute incompatible 6-field vs 4-field HWID hashes. (4) `ws-client` parses `env.payload` via `serde_json::Value`, ignoring unknown/missing fields, dropping invalid `catalog.snapshot` silently, truncating `u64 as u32` `max_tokens`, and sending `inference.accepted` before verifying model/version/slot/duplicate `attempt_id`.
- **Remediation direction:** Verify base64 Ed25519 over canonical JSON excluding `signature`; unwrap IPv4-mapped IPv6 and block `0.0.0.0/8`/broadcast/NAT64; unify `compute_hwid_hash`; and deserialize all C3 payloads into generated `cordova_contracts` strict structs before sending `inference.accepted`.

### [HIGH] `SEC-H7`: `handleLogin` password/TOTP oracle and unthrottled `/api/node/enrollments/token` lock contention + unpruned secrets
- **Location:** `server/internal/httpapi/auth_handlers.go:50-71`, `261-265`; `server/internal/httpapi/node_handlers.go:181-186`, `297-358`
- **Category:** CWE-204 / CWE-307 / CWE-770 (Auth Oracle / Missing Rate Limit — C2, T14)
- **Attack scenario:**
  ```go
  // server/internal/httpapi/auth_handlers.go:261-265
  if totpEnabled {
      if strings.TrimSpace(req.TOTPCode) == "" {
          writeErr(w, r, contracts.ErrCodeUnauthenticated, "totp code required", types.ErrPtr("totp_code"))
          return
      }
  ```
- **Impact:** Sending login requests without `totp_code` reveals whether a guessed password is valid (and whether TOTP is enabled) without calling `s.Limits.RecordAuthFailure`, bypassing the 5/min auth throttle. Separately, unauthenticated `POST /api/node/enrollments/token` lacks rate limiting and acquires `Store.WithLock` (`WATCH`/`MULTI`/`EXEC` + `WAITAOF`) on every poll, while `pruneTransientAuthStateLocked` never prunes expired enrollments or wipes uncollected `enr.NodeSecretEnc`.
- **Remediation direction:** Return the generic `invalid credentials` 401 with failure accounting when `totp_code` is missing on a TOTP-enabled account; rate-limit `/api/node/enrollments/token`, use `WithReadLock` on miss/pending, and prune expired enrollments/secrets in `pruneTransientAuthStateLocked`.

### [HIGH] `SEC-H8`: Untrusted `X-Forwarded-Proto` and `Host` headers trusted in `serverOrigin` and session cookie `Secure` check
- **Location:** `server/internal/httpapi/server.go:305-360`, `417-432`; `server/internal/httpapi/node_handlers.go:17-26`
- **Category:** CWE-290 / CWE-640 (Header Spoofing — C2)
- **Attack scenario:**
  ```go
  // server/internal/httpapi/node_handlers.go:22-25
  if r.TLS == nil && r.Header.Get("X-Forwarded-Proto") != "https" {
      scheme = "http"
  }
  return scheme + "://" + r.Host
  ```
- **Impact:** Unlike `limits.EphemeralSourceHashAt`, `serverOrigin` and `cookieName`/`setSessionCookie`/`clearSessionCookie` trust `X-Forwarded-Proto` and `r.Host` regardless of `TRUSTED_PROXY_CIDRS`. When `PUBLIC_ORIGIN` is unset, attackers can spoof `Host`/`X-Forwarded-Proto` to poison enrollment `verification_uri` / `server_origin` or downgrade cookie flags in dev-adjacent configs.
- **Remediation direction:** Restrict `X-Forwarded-Proto` trust to peers matching `TRUSTED_PROXY_CIDRS` and mandate `PUBLIC_ORIGIN` outside dev mode.

### [HIGH] `SEC-H9`: `compose.replica.yaml` fails prod Redis TLS/ACL and runs without non-root `user`
- **Location:** `infra/compose.replica.yaml:2-36`
- **Category:** CWE-250 / CWE-319 (Unnecessary Privileges / Broken TLS Replication)
- **Attack scenario:**
  ```yaml
  # infra/compose.replica.yaml:2-35
  redis-replica:
    image: redis:7.4.2-alpine@sha256:02419de7eddf55aa5bcf49efb74e88fa8d931b4d77c07eff8a6b2144472b952
    ...
    volumes:
      - ./redis/replica.conf:/etc/redis/replica.conf:ro
      - ./redis/acl.template:/etc/redis/acl.template:ro
    healthcheck:
      test: ["CMD", "redis-cli", "ping"]
  ```
- **Impact:** Missing `user: "999:999"` causes entrypoint failures under `cap_drop: [ALL]`, mounts raw `acl.template` instead of rendered `users.acl`, omits `--tls-replication yes` and TLS certs required by `redis.prod.conf`, and uses plaintext unauthenticated `redis-cli ping` healthcheck.
- **Remediation direction:** Set `user: "999:999"`, mount `${REDIS_ACL_FILE}` and `${REDIS_TLS_DIR}`, configure TLS port/replication flags, and run authenticated mTLS healthchecks.

### [HIGH] `SEC-H10`: `infra/backup/snapshot.sh` & `compose.yaml` `backup` service fail in prod and expose CLI secrets
- **Location:** `infra/backup/snapshot.sh:40-48`, `154-160`; `infra/compose.yaml:479-511`
- **Category:** CWE-214 / CWE-1188 (Process Argument Secret Exposure / Broken Backup Pipeline — A18, T08)
- **Attack scenario:**
  ```bash
  # infra/backup/snapshot.sh:42-45
  AUTH_ARGS=(-a "$REDIS_PASSWORD" --no-auth-warning)
  ...
  redis-cli -h "$REDIS_HOST" -p "$REDIS_PORT" "${AUTH_ARGS[@]}" --rdb "$WORK_DIR/redis-dump.rdb"
  ```
- **Impact:** `snapshot.sh` lacks `--tls`/`--cacert`/`--cert`/`--key`/`--user` flags needed for `redis.prod.conf` (`port 0`, `tls-auth-clients yes`, `user default off`); `compose.yaml:479-511` omits the entire `environment:` block for `backup` (missing Redis/Wallet/Restic config); and `-a "$REDIS_PASSWORD"` exposes credentials in `/proc/cmdline`.
- **Remediation direction:** Use `REDISCLI_AUTH`, mTLS/ACL flags in `snapshot.sh`, `RESTIC_PASSWORD_FILE` instead of `-e RESTIC_PASSWORD`, and add full `environment:` and volume mounts to `compose.yaml`/`compose.prod.yaml`.

### [HIGH] `SEC-H11`: `frontend` container UID mismatch, prod `.env` drift (`*_FILE` / unwritable `/var/run/cordova`), and `cordova-dev.ps1` contract drift
- **Location:** `infra/Dockerfile.frontend:16-18`; `infra/compose.yaml:40-65`, `84-99`, `168-176`; `infra/environments/prod.env.example:1-26`; `scripts/cordova-dev.ps1:107-459`
- **Category:** CWE-1188 / CWE-281 (Configuration Drift / Privilege Mismatch)
- **Attack scenario:**
  - `Dockerfile.frontend:16-18` chowns `/var/lib/nginx` to `100:101`, but `compose.yaml:44` runs `user: "101:101"` with `read_only: true` and no `/var/lib/nginx/tmp` tmpfs (meanwhile `nginx.conf:102` proxies `/` to `server:8080`, leaving `frontend` unused).
  - `prod.env.example` declares `*_FILE` vars, `PUBLIC_ORIGIN`, `COLD_ATTESTATION_*`, and `PAYMENTS_LOCK_FILE=/var/run/cordova/payments.lock`, none of which are wired in `compose.yaml`/`compose.prod.yaml` (and `/var/run/cordova` is read-only).
  - `scripts/cordova-dev.ps1` uses `privacy_notice_version="v1"` (must be `"privacy-v1"`), omits `Origin:` and required `/api/keys` fields, omits Bearer auth on `/v1/models`, uses obsolete `"cordova-tiny-chat"` and `"available"`, and runs unpinned `alpine/openssl`.
- **Impact:** Production secret files and lock paths fail to wire/write; Windows dev bootstrap/smoke fails; `frontend` container risks failing read-only startup.
- **Remediation direction:** Align `frontend` UID/tmpfs or remove the redundant service; wire all `prod.env.example` `*_FILE` secrets and writable lock paths into Compose; and sync `scripts/cordova-dev.ps1` with `scripts/cordova-dev.sh`.

### [HIGH] `SEC-H12`: Broken CI gates (`scripts/test-edge.sh`, `isolation.spec.ts`) and broken `deploy.yml`
- **Location:** `scripts/test-edge.sh:147-157`; `frontend/tests/browser/isolation.spec.ts:51`; `.github/workflows/deploy.yml:28-29`, `47`, `62-71`
- **Category:** CWE-1188 / Verification Gate Failure
- **Attack scenario:**
  - `scripts/test-edge.sh:147-157` opens a raw Python WS to `/api/live` without `Cookie` or `Origin`, failing CI `smoke-and-edge`.
  - `frontend/tests/browser/isolation.spec.ts:51` clicks `"Credit dev deposit"`, which is omitted from the production bundle (`billing/+page.svelte:21`) built by `test-product.sh:8`, failing CI `browser-wcag`.
  - `.github/workflows/deploy.yml:28-29, 47, 62-71` runs `make release-gate` without installing Go/Rust/Node, omits `DEPLOY_USER` validation, exports unused `CORDOVA_IMAGE_DIGEST` (no `image:` fields in `compose*.yaml`), and curls unpublished host `127.0.0.1:8080`.
- **Impact:** Blocks CI verification on `main` and prevents automated production deployment.
- **Remediation direction:** Pass `Cookie`/`Origin` in `test-edge.sh`; trigger `/api/dev/deposit` via `ctxA.request.post` in `isolation.spec.ts`; and add toolchains, `DEPLOY_USER` check, `image:` digest overrides, and container-exec health probes in `deploy.yml`.

### [MEDIUM] `SEC-M1`: Scrypt KDF memory DoS, auth TOCTOU / nil deref, and raw input reflected in error messages
- **Location:** `server/internal/auth/auth.go:337-351`; `server/internal/httpapi/auth_handlers.go:394-396`, `536-607`, `695-754`, `856-878`; `server/internal/httpapi/openai_handlers.go:203`
- **Category:** CWE-400 / CWE-362 / CWE-209
- **Attack scenario:** Legacy `scrypt.Key` (`32 MiB`) skips `AcquireArgonSlot`; `handleRecover:394` doesn't check `acc == nil`; `handleTOTPSetup`/`handleStepUp` lack CAS checks on `TOTPEnabled`/`TOTPSecret` between `WithReadLock` and `WithLock`; and `handleCreateKey`/`handleChatCompletions` echo raw `p`, `mid`, and `fld` strings in error messages.
- **Impact:** Enables KDF memory exhaustion on legacy accounts, potential nil panic or TOCTOU race across TOTP/recovery, and C2 unsafe error reflection.
- **Remediation direction:** Guard `scrypt.Key` with `AcquireArgonSlot`, check `acc != nil`, re-verify TOTP state inside `WithLock`, and return fixed safe error messages.

### [MEDIUM] `SEC-M2`: Non-atomic dual-key rate limits, unsigned pagination cursors, and minor auth/JWT/scope gaps
- **Location:** `server/internal/limits/limits.go:316-328`, `391-457`, `488-507`, `551-589`, `614-662`; `server/internal/httpapi/billing_handlers.go:40-75`; `server/internal/auth/auth.go:462-469`; `server/internal/httpapi/openai_handlers.go:75`
- **Category:** CWE-307 / CWE-287 / CWE-863
- **Attack scenario:** Two-key limiters (`CheckAuthAttemptRate`, `CheckTOTPActionRate`, `CheckNodeAuthRate`) increment the first key even when the second fails, and in-memory maps never evict expired keys; `paginateSlice` uses unsigned base64 cursors (`"id:"+lastID`); `VerifyNodeJWT` accepts empty `claims.Sub`/`JTI`; and `GET /v1/models` accepts `chat:write` keys lacking `models:read`.
- **Impact:** Allows quota cross-exhaustion, unbounded limiter RAM in memory mode, cursor tampering, and minor scope/JWT laxity.
- **Remediation direction:** Use `dualWindowScript`, prune expired in-memory keys, HMAC-sign pagination cursors, require non-empty `Sub`/`JTI`, and enforce `models:read` on `/v1/models`.

### [MEDIUM] `SEC-M3`: Loopback `--api-key` in CLI args, missing `--log-disable`, `ws://`/`http://` allowed in Rust proxy/login, and `.gguf.part` symlink race
- **Location:** `server/internal/tokenizer/manager.go:386-390`, `440-444`, `607-619`, `733-750`; `node/crates/inference/src/lib.rs:433-434`; `node/crates/proxy/src/lib.rs:274-278`; `node/crates/cordova-node/src/main.rs:129`; `node/crates/model-manager/src/lib.rs:605-606`, `644-681`, `719-724`
- **Category:** CWE-214 / CWE-319 / CWE-59
- **Attack scenario:** Both Go tokenizer and Rust inference pass `--api-key` on the command line (visible in `/proc/<pid>/cmdline`), and Go tokenizer omits `--log-disable` and may fail `eraseSlot` without `--slots`. Rust `connect_ws_stream` permits cleartext `ws://` and `login` defaults to `http://`. Model downloads do not check `.gguf.part` for symlinks, omit HTTP timeouts, and skip `sync_all()` before rename.
- **Impact:** Exposes local loopback secrets, allows cleartext WS credentials/prompts, and permits local `.gguf.part` symlink overwrite or stalled downloads.
- **Remediation direction:** Pass loopback secrets via env/file, add `--log-disable`/`--slots` where required, reject `ws://`/`http://` outside explicit dev flags, check `.gguf.part` symlinks, add HTTP download timeouts, and call `sync_all()`.

### [MEDIUM] `SEC-M4`: Secrets in Compose CLI args, broad `connect-src wss: https:` CSP, hardcoded `server_name localhost`, and swapped Kafka retentions
- **Location:** `infra/compose.yaml:381`; `infra/compose.prod.yaml:86`, `229`; `infra/nginx/headers.conf:6`; `infra/nginx/nginx.conf:10`; `infra/kafka/topics.json:28-40`
- **Category:** CWE-214 / CWE-693 / CWE-1188
- **Attack scenario:** `monero-wallet-rpc --rpc-login` and `redis-cli --pass` leak secrets in container args; CSP `connect-src 'self' wss: https:` allows outbound connections to arbitrary TLS/WSS origins; `nginx.conf` hardcodes `server_name localhost`; and `topics.json` swaps 7d/30d retention between `cordova.account.usage.v1` and `cordova.events.dlq.v1`.
- **Impact:** Weakens secret isolation, browser exfiltration controls, prod hostname matching, and C7 audit retention.
- **Remediation direction:** Use config files/`REDISCLI_AUTH`, narrow CSP to `connect-src 'self'`, template `server_name`, and align `topics.json` retention/partitions with C7.

### [MEDIUM] `SEC-M5`: CI signing/packaging gaps (`images.yml`, `node-release.yml`, `ci.yml`) and edge scripts skipping `Dockerfile.nginx`
- **Location:** `.github/workflows/images.yml:63-68`; `.github/workflows/node-release.yml:31-35`, `59-68`; `.github/workflows/ci.yml:26-29`; `scripts/{test-edge,test-browser-edge,smoke-m1}.sh:40-72`
- **Category:** CWE-345 / CWE-494 (Supply Chain / Release Verification)
- **Attack scenario:** `images.yml` `cosign attest` omits `--key env://COSIGN_KEY` when key-based signing is active; `node-release.yml` omits `llama-server` from release archives and doesn't pass `--target` on `x86_64-apple-darwin`; `ci.yml` skips Hadolint on `Dockerfile.{nginx,backup}`; and edge/smoke scripts run upstream `nginx:1.31.11-alpine` instead of building `infra/Dockerfile.nginx`.
- **Impact:** Breaks signature verification consistency, ships incomplete node bundles, and leaves `Dockerfile.nginx`/`Dockerfile.backup` untested in CI.
- **Remediation direction:** Match `cosign attest` to `cosign sign` key mode, bundle pinned `llama-server`, lint all 5 Dockerfiles, and test `infra/Dockerfile.nginx` directly.

### [MEDIUM] `SEC-M6`: Out-of-plan `mini/` prototype committed in repository
- **Location:** `mini/server.js`, `mini/node.js`, `mini/public/*`, `mini/README.md`, `mini/test.sh`
- **Category:** CWE-489 / CWE-319 / CWE-328
- **Attack scenario:** Tracked in git alongside production code despite lacking TLS, CSRF, Argon2id, peppered keys, and integer accounting.
- **Impact:** Risks accidental execution or deployment (`PLAN.md` Quality 5 violation).
- **Remediation direction:** Remove `mini/` from git or relocate under `tests/spikes/` with explicit non-deployment guards.

### [LOW] `SEC-L1`: Minor secret-hygiene, temp-file, and fail-open edge cases
- **Location:** `node/crates/ws-client/src/lib.rs:42-65`, `132-169`; `node/crates/credentials/src/lib.rs:34-46`, `198-199`; `scripts/start-node.bat:13`; `exe/node-config.json:4`; `server/internal/wallet/wallet.go:139-152`; `server/internal/tokenizer/http.go:78-85`; `server/internal/tokenizer/llamacpp.go:135`; `infra/compose.dev.yaml:14`
- **Category:** CWE-532 / CWE-377 / CWE-287
- **Attack scenario:** `EnrollmentToken`, `ClientOptions`, and `NodeSettings` derive `Debug` (exposing `node_secret`/`proxy_url` on debug print); `write_restricted_file` uses predictable `.json.tmp` without Windows DACL; `poll_enrollment_token` doesn't cap `Retry-After` or `expires_at`; `start-node.bat` falls back to Windows `PATH` (CWD search); local `exe/node-config.json` holds a plaintext secret; `ValidateAddressFormat` accepts 77-byte integrated Monero addresses; `tokenizer.NewHTTPHandler` accepts empty secret; `DevFallbackBackend` emits valid 64-hex zeros; and `compose.dev.yaml` mounts `mock_node_data` at `/root/.config/cordova-node` instead of `/home/cordova/.config/cordova-node`.
- **Impact:** Minor local secret exposure, dev persistence drift, or non-strict helper edge cases.
- **Remediation direction:** Redact secrets in `Debug`, use random temp filenames + Windows ACLs, cap `Retry-After`, tighten `start-node.bat` fallback, reject integrated addresses in `ValidateAddressFormat`, fail closed on empty tokenizer secret, use a non-hex dev marker, and fix `mock_node_data` mount path.

---

## 5. Cross-Cutting Observations

### Architecture & Design Notes
- **`RedisStore` scalability bottleneck (`server/internal/store/redis.go:197-480`):** Every `WithReadLock`/`WithLock` performs a full-DB pipeline load and serializes on `WATCH cv:v1:meta`. Under concurrent pilot traffic (A01: 20 concurrent streams, 100 nodes, 1,000 accounts), financial `Exec*` calls invoking `WithReadLock` will contend and degrade.
- **Split-brain between Lua financial scripts and Go `WithLock` metadata:** Operations like `ExecReservePayout` + `PayoutRecord`, `ExecMatureEarnings` + `EarningLot`, and `ExecRefund` + `ActiveRequest` commit across separate Redis transactions, creating crash windows (`LOG-C1`, `LOG-H4`).
- **Low unit test coverage on critical boundaries:** `server/internal/ws` has **6.1%** statement coverage (`ServeNodeWS` and `ServeLiveWSWithSession` at **0.0%**), `server/internal/projections` has **0.0%** without Redis/Kafka, and `server/cmd/*` binaries average **<2%** (`0.0%` for all 6 worker binaries).
- **Silent pass masks in system tests:** `tests/system/privacy_test.go:173-177, 206-215` ignores `/metrics` fetch errors and doesn't assert `recordCount > 0` across Kafka topics; `tests/system/load_pilot_test.go:264-272` returns `0` when `cordova_reservations_active` is absent; and `adversarial_test.go` / `load_pilot_test.go` default to file-backed `SNAP_PATH` rather than live Redis.

### Documentation Gaps
- **Uncommitted doc edits & non-English docs:** `README.md`, `docs/STATUS.md`, and `docs/verification.md` have uncommitted local modifications, and `docs/RELEASE_RC2.md` is untracked (`git status --short`). Both `README.md` and `docs/RELEASE_RC2.md` (plus `server/cmd/cordova-server/wizard.go` and `node/crates/cordova-node/src/main.rs`) are written in Russian despite `PLAN.md` A16 requiring English UI/docs.
- **Windows dev script mismatch:** `scripts/cordova-dev.ps1` does not match current C1/C2 endpoints documented in `README.md` and `scripts/cordova-dev.sh`.

### Dead Code / TODO Inventory
- **`TODO` / `FIXME` / `XXX` / `HACK` comments:** `0` found across audited Go server packages.
- **Dead / unused code:**
  - `limits.Limiter.CheckAuthRate` (`server/internal/limits/limits.go:382-388`): 0 callers.
  - `router.ParseRetryAfter` (`server/internal/router/router.go:1039-1044`): 0 callers.
  - `ws.Hub.NodeSessionID` (`server/internal/ws/control.go:79-87`): 0 callers.
  - `ws.Hub.ServeLiveWS` (`server/internal/ws/ws.go:1112-1114`): 0 callers (stub superseded by `ServeLiveWSWithSession`).
  - `ws.InferenceStartReq.CatalogVersion` (`server/internal/ws/ws.go:62`): ignored by `StartAttempt` (`ws.go:540`).
  - `ws/ws.go:959-962`: `if p.Hardware.ReportedFreeVRAMBytes >= 0 { latVal = 0 }` — dead/nonsensical condition locking `node.heartbeat` `latency_ms` to `0`.
  - `antifraud.BenchmarkTracker` (`server/internal/antifraud/benchmark.go`): test-only; unwired in server.
  - `model-manager` `acquire_lease` / `release_lease` (`node/crates/model-manager/src/lib.rs:316-340`): never called by `ws-client`.
  - `frontend` container (`infra/compose.yaml:40-65`): unused by `infra/nginx/nginx.conf:102`, which proxies `/` to `server:8080`.

### Env / Config Drift
- `infra/environments/prod.env.example` declares `*_FILE` secrets, `PUBLIC_ORIGIN`, `COLD_ATTESTATION_FILE`, `COLD_ATTESTATION_PUBKEY_HEX`, and `PAYMENTS_LOCK_FILE=/var/run/cordova/payments.lock`, which are unwired or incompatible (`read_only: true` without `/var/run/cordova` tmpfs) in `compose.yaml` / `compose.prod.yaml`.
- `infra/compose.prod.yaml:6-116` omits `REDIS_PASSWORD_FILE`, `KAFKA_TLS_DIR` mounts, and a `SASL_SSL` healthcheck on `kafka` broker 1; `infra/compose.replica.yaml` omits `user: "999:999"`, rendered `users.acl`, and TLS replication flags.
- `infra/kafka/topics.json:28-40` swaps 7d and 30d retention between `cordova.account.usage.v1` and `cordova.events.dlq.v1`.
- `scripts/{test-edge,test-browser-edge,smoke-m1}.sh` test upstream `nginx:1.31.11-alpine` rather than `infra/Dockerfile.nginx`.
- `infra/compose.dev.yaml:14` mounts `mock_node_data` at `/root/.config/cordova-node` even though `infra/Dockerfile.node:10` runs as `USER cordova`.

---

## 6. Recommendations (prioritized, no code)

1. **P0 — Fix CI and production infrastructure blockers (`SEC-C1`, `SEC-H9`, `SEC-H10`, `SEC-H12`):** Wire `REDIS_PASSWORD_FILE`, `KAFKA_TLS_DIR`, and an `SASL_SSL` broker-1 healthcheck in `compose.prod.yaml`; fix `compose.replica.yaml` TLS/ACL/UID and `backup/snapshot.sh` mTLS/env/secrets; add `Cookie`/`Origin` to `scripts/test-edge.sh`; switch `isolation.spec.ts` to API `/api/dev/deposit`; and repair `deploy.yml` toolchains, image digests, and container health checks.
2. **P0 — Eliminate reservation loss (`LOG-C1`):** Check `ExecRefund` errors on every refund path in `openai_handlers.go`, retain `ActiveRequest` and mark `"recovering"` on refund failure, and never clear `ActiveRequest` until a terminal ledger mutation is confirmed.
3. **P1 — Lock down Rust node & Go server trust/privacy boundaries (`SEC-H1`, `SEC-H2`, `SEC-H3`, `SEC-H4`, `SEC-H6`):** Remove auto-triggered `DEV_MODE`/plaintext wizards; ensure `SlotGuard` quarantines instead of freeing un-erased KV slots on 2s cancel abort; enforce `.no_proxy()` and loopback-only `--llama-url` with auth and slot erasure; sanitize `llama-server` errors/SSE lines; enforce C1 `CatalogManifest` signatures, `to_ipv4_mapped()` SSRF checks, unified HWID, strict C3 payload structs, calibrated `MaxSlots` caps, unique benchmark `slot_index`, and non-spoofable `X-Forwarded-Proto`/`Host` and login errors (`SEC-H7`, `SEC-H8`).
4. **P1 — Repair financial conservation, payouts, and antifraud/ranking (`LOG-H1`–`LOG-H9`, `SEC-H5`):** Compute `UncreditedInFlightPiconero` and fees in `ReconcileWalletAndLedger`; make `VerifyLedgerIntegrity`/`ExecReconcile` incremental and atomic; latch `control:payouts` on `WAITAOF`/`corrupt_ledger`; prevent `diffPersistTx` from clearing `frozen`; fix `LuaReorgReversalScript` when `cash_hot < depositD`; tie `EarningLot` and `PayoutRecord` transitions atomically to ledger operations; require `COLD_ATTESTATION_*` in prod `payments`; fix `CanaryScheduler` targeting and verify-before-pay; wire `BenchmarkTracker`; and fix `ranking.Processor` duplicate-offset and quarantine handling.
5. **P2 — Fix scalability, streams, tokenizer recovery, and protocol parity (`LOG-H10`, `LOG-H11`, `LOG-M1`–`LOG-M6`, `SEC-M1`–`SEC-M4`):** Replace full-DB `WithReadLock` lookups in `ledger` with single-key Redis reads; trim delivered `outbox:*` streams and seek Kafka partitions on error; detach tokenizer `ensureChild` startup from the 2s `opCtx`; guard `scrypt` with `AcquireArgonSlot`; enforce C3 queue/drain/process-group rules and `model-manager` leases; and align `nginx` CSP/hostname and Kafka `topics.json`.
6. **P3 — Complete frontend polish, release hygiene, and M0/M6 qualification (`LOG-M7`, `SEC-H11`, `SEC-M5`, `SEC-M6`, `M0`/`M6`):** Handle C4 close `4001` and 250ms debounce/`AbortController`; fix light-theme WCAG button/badge contrast; sync `scripts/cordova-dev.ps1`; update `images.yml` `cosign attest` and `node-release.yml` `llama-server` bundling; remove `mini/`; and complete M0 live GGUF parity, live `stagenet` RPC fault tests, `10m` fuzz soaks, `I7` Alertmanager drill, and 1-hour `load-pilot` before any `mainnet` consideration.

---

## 7. Remediation Status (2026-12-18)

Executed strictly in `P0 -> P1 -> P2 -> P3` order preserving contracts `C1`–`C9` and invariants `A01`–`A19` without manual edits to `contracts/generated/*` or `frontend/src/lib/api/generated/contracts.ts`.

### Complete Finding Disposition (`41/41`: `39` Fixed + `2` Partial Pending External CI/Deploy Secrets)

| ID | Severity | Status | Primary Touched Files | Regression Verification |
| --- | --- | --- | --- | --- |
| `LOG-C1` | Critical | **✅ Fixed** | `server/internal/httpapi/openai_handlers.go` | `httpapi` unit tests verify `ExecRefund` error retains `ActiveRequest`, marks usage `"recovering"`, returns `storage_unavailable`. |
| `SEC-C1` | Critical | **✅ Fixed** | `infra/compose.prod.yaml` | Wired `REDIS_PASSWORD_FILE`, `KAFKA_TLS_DIR` mounts, and `SASL_SSL` broker-1 healthcheck; `config-check.sh` + `network-check.sh` pass. |
| `LOG-H1` | High | **✅ Fixed** | `server/internal/worker/{reconcile.go,worker_test.go}`, `server/internal/ledger/store_ops.go` | `TestP16InFlightReconcileLotLifecycleAndReorgInsufficientCashHot` verifies `UncreditedInFlightPiconero` + fee inclusion. |
| `LOG-H2` | High | **✅ Fixed** | `server/internal/ledger/{integrity.go,redis_scripts.go,redis_integration_test.go}` | `TestRedisP16IncrementalCheckpointAtomicReconcileAndDualCircuit` verifies incremental hash checkpoint & atomic Lua reconcile. |
| `LOG-H3` | High | **✅ Fixed** | `server/internal/ledger/{redis_scripts.go,redis_scripts_test.go}`, `server/internal/worker/worker_test.go` | `TestP16InFlightReconcileLotLifecycleAndReorgInsufficientCashHot` verifies reorg reversal deficit without stalling scans. |
| `LOG-H4` | High | **✅ Fixed** | `server/internal/worker/{worker.go,worker_test.go}` | `TestAllocateBatchFeesNoOverflowAndMultiRecipientPayout`, `TestQueuedPayoutNotStrandedOnLowLiquidityAndResumes`, lot lifecycle test. |
| `LOG-H5` | High | **✅ Fixed** | `server/internal/store/{redis.go,migrate.go,helpers.go}`, `server/internal/ledger/{store_ops.go,redis_integration_test.go}` | `TestRedisP2MigrateFromLegacyHistoryAndTargetedOps` verifies history preservation and targeted Redis key lookups. |
| `LOG-H6` | High | **✅ Fixed** | `server/internal/httpapi/{openai_handlers.go,api_test.go}` | `httpapi` unit tests verify non-stream `clientCancelled` does not bill undelivered buffered output. |
| `LOG-H7` | High | **✅ Fixed** | `server/internal/ws/{ws.go,control.go,ws_test.go}`, `server/cmd/cordova-server/main.go` | `TestServeNodeWSWelcomeFailureCleansGhostAndLiveOrder`, `TestStartAttemptAndBenchmarkNormalizeNilSlicesToEmptyJSONArrays` (`nil` -> `[]`). |
| `LOG-H8` | High | **✅ Fixed** | `server/internal/antifraud/{canary.go,benchmark.go,antifraud_test.go}`, `server/cmd/cordova-server/main.go` | `TestP16CanaryStrictTargetNoPayOnFailAndIntegerBudget`, `TestThroughputAnomalyAndShadowSamplerWiring`, `TestBenchmarkCanaryAndDetectors`. |
| `LOG-H9` | High | **✅ Fixed** | `server/internal/ranking/{rank.go,rank_test.go}`, `server/cmd/ranker/main.go` | `ranking` unit tests verify duplicate-offset rollback & quarantine preservation. |
| `LOG-H10` | High | **✅ Fixed** | `server/internal/events/{outbox.go,kafka.go,outbox_test.go,kafka_test.go}`, `server/cmd/{event-publisher,projections,ranker}/main.go` | `TestOutboxPublisherDeterministicConsumerAndAutoClaim`, `TestRedisOutboxPublisherAckAndDLQ`, `TestFranzGoLiveKafkaRoundTrip` (incl. `AllowRebalance()` fix). |
| `LOG-H11` | High | **✅ Fixed** | `server/internal/tokenizer/manager.go`, `node/crates/{ws-client,model-manager,cordova-node}` | `TestLoadModelPinsFileAndHelperVerification`; `test_ws_client_enforces_model_lease_and_strict_c3_validation`, `test_ws_client_disconnect_cancels_active_task_and_releases_leases`. |
| `SEC-H1` | High | **✅ Fixed** | `server/cmd/cordova-server/{main.go,wizard.go,main_test.go}`, `node/crates/cordova-node/src/main.rs`, `scripts/smoke-m1.sh`, `infra/compose.dev.yaml` | `TestNoAutoInteractiveWizardAndEOFFailsClosed`, `TestValidateStartupConfigFailClosed`; explicit opt-in kept only in dev smoke/Compose harnesses. |
| `SEC-H2` | High | **✅ Fixed** | `node/crates/{ws-client,inference}/src/lib.rs`, `node/crates/cordova-node/tests/llama_backend_integration.rs` | `test_slot_guard_drop_uncleaned_quarantines_and_skips_cascade`, `test_slot_erase_and_cache_prompt_false_enforced`, cancel/timeout integration tests. |
| `SEC-H3` | High | **✅ Fixed** | `node/crates/{inference,protocol,ws-client}/src/lib.rs`, `node/crates/cordova-node/tests/llama_backend_integration.rs` | `validate_llama_url` rejects remote hosts; requires `--llama-api-key` + slot-erase; sanitized errors/SSE verified in `llama_backend_integration.rs`. |
| `SEC-H4` | High | **✅ Fixed** | `server/internal/{ws/{ws,control}.go,router/router.go,antifraud/shadow.go}`, `server/internal/ws/ws_test.go` | `TestWSHardeningModelStateBenchmarkAndAttemptGuards`, `TestLeaseIDChunkIndexAndStrictJSONValidation`, `router_test.go` `<45s`/`<24h` routing guards. |
| `SEC-H5` | High | **✅ Fixed** | `server/internal/ledger/{store_ops.go,redis_integration_test.go}`, `server/internal/store/redis.go`, `server/cmd/payments/main.go`, `node/crates/inference/src/lib.rs` | `TestRedisP16IncrementalCheckpointAtomicReconcileAndDualCircuit` (`control:payouts` latched); `child_generation` guard in Rust `inference`. |
| `SEC-H6` | High | **✅ Fixed** | `node/crates/{model-manager,hardware,ws-client,cordova-node}` | C1 Ed25519 base64/canonical JSON verification, `to_ipv4_mapped()` + NAT64/0.0.0.0/8 SSRF tests, unified HWID, strict C3 payloads in `node_privacy_and_transport.rs`. |
| `SEC-H7` | High | **✅ Fixed** | `server/internal/httpapi/{auth_handlers.go,node_handlers.go,api_test.go}`, `server/internal/limits/limits.go` | `api_test.go` verifies uniform `401` oracle prevention + throttled/pruned `/api/node/enrollments/token`. |
| `SEC-H8` | High | **✅ Fixed** | `server/internal/httpapi/server.go`, `server/internal/limits/{limits.go,limits_test.go}` | `limits_test.go` + `api_test.go` verify `TRUSTED_PROXY_CIDRS` enforcement for `X-Forwarded-Proto`/`Host`. |
| `SEC-H9` | High | **✅ Fixed** | `infra/compose.replica.yaml`, `infra/redis/acl.template` | Added `user: "999:999"`, rendered `users.acl`, and TLS replication flags; `config-check.sh` + `network-check.sh` pass. |
| `SEC-H10` | High | **✅ Fixed** | `infra/backup/{snapshot.sh,restore.sh}`, `infra/compose.yaml`, `infra/compose.prod.yaml` | Added mTLS/ACL, `REDISCLI_AUTH`, `RESTIC_PASSWORD_FILE`, backup volume/env; 5-step Restic restore drill + `shellcheck` pass (see `docs/verification.md` for Windows `id -u` SID note). |
| `SEC-H11` | High | **✅ Fixed** | `infra/Dockerfile.frontend`, `infra/compose.yaml`, `infra/compose.prod.yaml`, `infra/environments/prod.env.example`, `scripts/cordova-dev.ps1` | `frontend` UID `101:101` + `/var/lib/nginx/tmp`, `prod.env.example` `*_FILE` wiring, `cordova-dev.ps1` C1/C2 sync; `hadolint` + `config-check.sh` pass. |
| `SEC-H12` | High | **🟡 Partial (Local fixed; live CI deploy blocked)** | `scripts/test-edge.sh`, `frontend/tests/browser/{isolation,product-a11y}.spec.ts`, `frontend/src/{app.html,routes/+layout.svelte,routes/dashboard/keys/+page.svelte}`, `.github/workflows/deploy.yml` | Local Edge parity (`PASS: test-edge` + `PASS: smoke-m1`), Playwright `12/12` (`chromium`, `firefox`, `webkit` WCAG 2.2 AA), and `actionlint` pass; live `deploy.yml` execution requires remote host SSH/`DEPLOY_*` secrets and `CORDOVA_IMAGE_DIGEST`. |
| `LOG-M1` | Medium | **✅ Fixed** | `server/internal/httpapi/openai_handlers.go`, `server/internal/observability/metrics.go` | Clamped `actualCost` before `ownerCredit` and aligned reservation failure logs/metrics (`httpapi`/`observability` tests pass). |
| `LOG-M2` | Medium | **✅ Fixed** | `server/internal/store/redis.go`, `server/internal/ledger/{store_ops.go,ledger.go}` | Raised `go-redis` `ReadTimeout`, unified `SetControl`, removed silent money parse failures; live-Redis Go tests pass. |
| `LOG-M3` | Medium | **✅ Fixed** | `server/internal/worker/{worker,reconcile}.go`, `server/internal/antifraud/{canary.go,holds.go}` | Integer overflow checks (`math.MaxInt64` guards) and integer A19 budget tracking verified in `worker`/`antifraud` tests. |
| `LOG-M4` | Medium | **✅ Fixed** | `server/internal/ws/ws.go`, `server/internal/recovery/{recovery.go,recovery_test.go}` | `TestServeNodeWSWelcomeFailureCleansGhostAndLiveOrder` and `TestStartupRecoveryAndReadinessGate` pass. |
| `LOG-M5` | Medium | **✅ Fixed** | `server/internal/httpapi/billing_handlers.go`, `server/internal/observability/metrics_test.go`, `server/cmd/{projections,ranker}/main.go` | Analytics/usage/address fixes, `XLen` outbox lag metric test, clean worker shutdown paths verified. |
| `LOG-M6` | Medium | **✅ Fixed** | `node/crates/{ws-client,proxy,model-manager,cordova-node}` | `outbound_queue_enforces_frame_and_byte_caps`, proxy SOCKS5h timeout/URL checks, startup disk budget, and Windows compatibility verified in `cargo test`. |
| `LOG-M7` | Medium | **✅ Fixed** | `frontend/src/lib/live/{connection.ts,debounce.ts,connection.test.ts,debounce.test.ts}`, `frontend/src/{lib/live.ts,state/session.svelte.ts,app.css}`, dashboard routes, `frontend/tests/browser/product-a11y.spec.ts` | `18/18` Vitest (`connection.test.ts`, `debounce.test.ts`) + Playwright `12/12` (Axe WCAG 2.2 AA light & dark themes on Chromium/Firefox/WebKit) pass. |
| `SEC-M1` | Medium | **✅ Fixed** | `server/internal/auth/{auth.go,auth_test.go}`, `server/internal/httpapi/{auth_handlers,billing_handlers,server}.go` | `TestScryptSlotLimitAndRejectEmptyNodeJWTClaims` passes; auth error sanitization & TOCTOU guards added. |
| `SEC-M2` | Medium | **✅ Fixed** | `server/internal/limits/limits.go`, `server/internal/httpapi/{billing_handlers,node_handlers}.go` | Atomic Lua/dual-key rate limits and HMAC-signed cursors verified in `limits` & `httpapi` tests. |
| `SEC-M3` | Medium | **✅ Fixed** | `node/crates/{inference,proxy,model-manager}/src/lib.rs`, `node/crates/cordova-node/src/main.rs` | `CORDOVA_LLAMA_API_KEY` env/file/stdin handoff (no CLI arg), `--log-disable`, strict HTTPS/WSS in proxy/login, hardened GGUF staging verified. |
| `SEC-M4` | Medium | **✅ Fixed** | `infra/nginx/{nginx.conf,headers.conf}`, `infra/kafka/topics.json`, `infra/compose*.yaml` | Tightened CSP, `server_name`, Kafka topic retentions (`30d` usage / `7d` DLQ), and env/secret mounts; `config-check` + `test-edge` parity pass. |
| `SEC-M5` | Medium | **🟡 Partial (Workflows fixed; CI secrets required)** | `.github/workflows/{ci,images,node-release}.yml`, `scripts/{test-edge,test-browser-edge,smoke-m1}.sh` | `actionlint` (7/7), `hadolint` (5/5 Dockerfiles incl. `nginx`/`backup`), `shellcheck`, and `cordova-nginx:local-test` Edge/Playwright/smoke pass; live `cosign` attest/registry push and macOS/aarch64 `node-release` runs remain gated on CI secrets/runners. |
| `SEC-M6` | Medium | **✅ Fixed** | Removed `mini/` (`server.js`, `node.js`, `public/*`, `README.md`, `test.sh`); updated `README.md`, `README.zh-CN.md` | `mini/` directory deleted from git working tree (`git status --short`). |
| `LOG-L1` | Low | **✅ Fixed** | `server/internal/ledger/{ledger,redis_scripts,ledger_test}.go`, `frontend/src/lib/live/{connection.ts,connection.test.ts}` | `LedgerEntry.PriceVersion` propagated; `connection.test.ts` rejects `live.ready` with `session_id: null`. |
| `LOG-L2` | Low | **✅ Fixed** | `node/crates/{ws-client,cordova-node}` | Wrapping/rekeying WS `seq` guard and bounded wizard `ctrl_c` lifecycle in Rust node tests. |
| `SEC-L1` | Low | **✅ Fixed** | `node/crates/{credentials,ws-client}/src/lib.rs`, `scripts/start-node.bat`, `server/internal/wallet/wallet.go`, `server/internal/tokenizer/{http,llamacpp}.go`, `infra/compose.dev.yaml` | Secret-redacted `Debug`, random temp files, bounded `Retry-After`, explicit `CORDOVA_NODE_BIN` in `start-node.bat`, strict Monero address check, non-empty tokenizer secret, `mock-node` path `/home/cordova/.config/cordova-node`. |

### Externally Blocked Gates (unchanged by code remediation)
- **M0 live model & wallet spikes:** `contracts/versions.lock.json` retains `null` hashes (`pending_operator_artifact`) without a signed Qwen2.5-1.5B GGUF + pinned `llama-server` (`5dbb191752a217f1269217fbaa3cb71b811da5d8`), and live `stagenet` `monerod`/`monero-wallet-rpc` are unavailable locally.
- **M6 pilot qualification:** `LOAD_DURATION=3600s make load-pilot`, `>=10m` Go/`cargo-fuzz` soaks, `I7` Alertmanager webhook delivery, live `deploy.yml` / `images.yml` push+signing, legal/jurisdiction review, and `MONERO_NETWORK=mainnet` remain blocked.
- **Linux `-race` post-final-edit re-run:** Alpine CDN (`dl-cdn.alpinelinux.org`) timed out installing `gcc musl-dev` inside Docker after the final 3-line C3 `nil`-slice fix; post-edit Linux live-Redis/Kafka tests ran `113/113` (`CGO_ENABLED=0`), while the prior Linux `-race` pass (`48.12s` across 16 Go packages + `1.61s` live-Redis `TestAdversarialThreatMatrix`) immediately preceded that 3-line slice normalization.
