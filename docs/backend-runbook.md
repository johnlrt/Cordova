# Cordova Backend Control Plane & Worker Runbook

## 1. Startup Recovery & Readiness Gating (B7)

1. `cordova-server` starts with `/readyz` returning HTTP `503` (`SetReady(false)`).
2. Schema guard verifies `cv:v1:schema_version == 1` (`AUTO_MIGRATE=1` or prior `cordova-migrate`).
3. `recovery.RunStartupRecovery` fences previously connected node sessions offline, reaps stale `lease:*` entries, inspects `requests:active` + `operation:*` tombstones, idempotently refunds orphaned unsettled reservations (skipping already-settled/refunded requests), and runs `VerifyLedgerIntegrity`.
4. Only after startup recovery passes without error does `/readyz` flip to HTTP `200`. Ledger tampering/corruption immediately latches `cv:v1:control:billing = closed:integrity_failure`.

## 2. Granular C7 Redis Schema & Ledger Conservation (C5)

- Production state uses granular keys `cv:v1:{account,session,key,node,lease,request,balance,platform-balance,ledger,ledger-head,outbox:*,live:*,control:*}` (`noeviction` + `appendonly yes` + `WAITAOF 1 0 3000`).
- Every financial posting operates with integer-string arithmetic in Redis Lua (zero `tonumber` on money; safe beyond $2^{53}$ up to $9 \times 10^{18}$ piconero).
- Any `WAITAOF` failure on settlement/refund automatically closes `control:billing = closed:waitaof_failure`.

## 3. Trusted C9 Tokenizer (`cordova-tokenizer`)

- Gateway counts request input tokens and authoritative streamed response tokens via whole-text retokenization (`add_special=false`, `parse_special=false`) on `cordova-tokenizer`, which supervises an isolated `llama.cpp` process with `--cache-reuse 0` and per-process secret (`X-Internal-Secret`).
- Concurrency cap `2/model`, bounded queue `100 / 500ms` (`503 + Retry-After: 1` when overloaded), slot erase failure forces child restart.

## 4. Routing, Outbox, Ranker, Projections & Antifraud (C6 / C7 / B8)

- **C6 5-Tier Routing:** Idle loaded -> busy with free slot -> `on_disk` synchronous `model.query`/`model.load` (<=10s) -> background `model.download` + `503 model_warming` -> `503 no_capacity`. Equivalent-rank nodes (`|Δrank| <= 2`, `|Δp50| <= 50ms`) randomize ties.
- **Kafka 4.0 Pipeline (`cordova-event-publisher`, `cordova-ranker`, `cordova-projections`):** Outbox Streams `XACK` only after Kafka `acks=all` broker ack; poisoned/non-compliant payloads route metadata-only to `cordova.events.dlq.v1`.
- **Antifraud & Holds:** Enrollment/24h benchmarks cap `MaxSlots` with 20% VRAM headroom (2 successive `<2 tok/s` failures disqualify a model); property canaries + 1% foreign-owner shadow sampling funded via A19 (`1e9 + 5% equity`) tolerate legitimate stochastic divergence & Tor latency; T01 (>2% claim deviation) / T03 anomalies quarantine the node (`rank = 0`), return unsettled `EarningLot`s to `pending`, and require audited operator intervention (`ReleaseNodeHold`) for false-positive clearance.
