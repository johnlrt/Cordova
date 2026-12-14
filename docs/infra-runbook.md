# Cordova Infrastructure Runbook

## 1. Network Topology & Service Isolation

Cordova enforces strict L4/L7 isolation across [`infra/compose.yaml`](file:///home/antigravity/johnlrt/deliciouscow/infra/compose.yaml) (verified by `make network-check`):

- **Public Edge (`edge`):** Only `nginx` (`nginx:1.27.4-alpine@sha256:4ff102c5d78d254a6f0da062b3cf39eaf07f01eec0927fd21e219d0af8bc0591`) exposes ports (`8443` dev / `443` prod). It enforces TLS 1.2/1.3, HSTS, strict `script-src 'self'` CSP, 1 MiB `client_max_body_size`, `proxy_buffering off` / `proxy_request_buffering off` / `proxy_max_temp_file_size 0` / `gzip off` for `/v1/chat/completions`, WebSocket upgrade rules for `/api/node/ws` and `/api/live`, and returns HTTP `404` for `/readyz`, `/ready`, `/metrics`, and `/internal/*`.
- **Tokenization (`tokenization`, `internal: true`):** Isolates `cordova-server` from `cordova-tokenizer` (`X-Internal-Secret`).
- **Data (`data`, `internal: true`):** Isolates `redis` (`redis:7.4.2-alpine@sha256:02419de7...`), `server`, `payments`, `ranker`, `event-publisher`, `projections`, and `backup`.
- **Events (`events`, `internal: true`):** Isolates Apache Kafka `4.0.0` KRaft (`apache/kafka:4.0.0@sha256:3f7b9391...`) with `KAFKA_AUTO_CREATE_TOPICS_ENABLE: "false"` and SCRAM-SHA-256 principals (`infra/kafka/acl-plan.json`).
- **Payments Isolation (`wallet-rpc`, `chain-rpc`, `internal: true`):** `cordova-server` is never attached to `wallet-rpc` or `chain-rpc`. Only `cordova-payments` accesses `monero-wallet-rpc` (`--rpc-login` Digest auth) behind the single-writer OS lock (`PAYMENTS_LOCK_FILE`).
- **Monitoring (`ops`, `internal: true`):** Prometheus (`v3.2.1`) and Alertmanager (`v0.28.1`) scrape internal metrics ports without exposing telemetry publicly.

## 2. Digest Pinning & Container Hardening

All Compose files and Dockerfiles forbid `:latest` and pin images by `@sha256:` matching [`contracts/versions.lock.json`](file:///home/antigravity/johnlrt/deliciouscow/contracts/versions.lock.json). Application containers run non-root (`10001:10001`), `read_only: true`, `tmpfs` `/tmp`, `cap_drop: [ALL]`, `security_opt: ["no-new-privileges:true"]`, and resource limits. Enforce continuously via `make config-check`.

## 3. Off-Host Redis Replica & Safety Circuits

- Deploy off-host replica with [`infra/compose.replica.yaml`](file:///home/antigravity/johnlrt/deliciouscow/infra/compose.replica.yaml), [`infra/redis/replica.conf`](file:///home/antigravity/johnlrt/deliciouscow/infra/redis/replica.conf), and [`infra/redis/acl.template`](file:///home/antigravity/johnlrt/deliciouscow/infra/redis/acl.template).
- Production gateways set `REDIS_REQUIRE_REPLICA=1` (`min-replicas-to-write 1`, `WAIT`/`WAITAOF 1 0`).
- **Safety Circuits (`cv:v1:control:{billing,payouts,inference}`):** Any `WAITAOF` timeout/failure, hash-chain integrity error, or 1-piconero reconciliation discrepancy latches the relevant circuit to `closed:<reason>`. Do not reopen circuits until ledger verification (`VerifyLedgerIntegrity`) and wallet reconciliation (`ReconcileWalletAndLedger`) pass.

## 4. Production Rollback Policy

- Code-only rollbacks are permitted strictly within a compatible `schema_version` (`1`). Always drain `cordova-server` (`SIGINT`/`SIGTERM` -> `/readyz=503`) and stop `cordova-payments` before running upgrades or migrations (`cordova-migrate`).
- Never erase live AOF/wallet volumes to undo a broadcast transaction or schema advancement; close circuits, reconcile, and repair forward. Keep the previous two digest-pinned release manifests.
