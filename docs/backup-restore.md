# Cordova Backup & Restore Runbook

## 1. Coherent Backup Policy

- **Redis & Financial Ledger Archive:** Coherent streaming RDB exports via `redis-cli --rdb` alongside full `cv:v1:ledger` stream and `cv:v1:ledger-head` verification (`infra/backup/snapshot.sh`). Never copy a mutating multi-part AOF directory blindly. Schedule: every 15 minutes off-host; contiguous ledger exports every minute; retain 5 years per A15.
- **Monero Wallet:** Trigger `store` RPC before copying `/wallet` data directory (`wallet-store.tar`). Maintain offline paper/metal seed backups separately from application hosts.
- **Encryption & Manifest (`manifest.json`):** Every bundle records `snapshot_id`, `created_at`, `schema_version`, `ledger_head`, `ledger_entries`, `wallet_height`, and per-artifact `sha256`. Off-host shipping uses `restic` (`restic/restic:0.17.3@sha256:8f5a62b4...`); when `restic` is absent in test/VM environments, `snapshot.sh` uses AES-256-CBC + PBKDF2 (`openssl enc`).
- **Retention & Alerting:** Keep 48 hours of 15-minute snapshots, 30 daily, and 12 monthly snapshots. Alertmanager fires warning at `>20 min` backup lag and critical at `>60 min` (operators must pause payouts until resolved).

## 2. Mandatory Restore Order

1. **Isolate & Fence:** Close edge/inference/billing/payout circuits (`control:* = closed:incident_restore`), stop running `cordova-server` and `cordova-payments` processes so no overlapping writer touches Redis or Monero RPC.
2. **Decrypt & Verify Manifest:** Run `bash infra/backup/restore.sh <bundle> <target-dir>`. Verify SHA-256 digests of `dump.rdb`, `ledger-stream.raw`, and `wallet-store.tar` match `manifest.json`.
3. **Load Coherent State on Fresh Host:** Stage `dump.rdb` into Redis data dir and start Redis initially with `--appendonly no` so Redis loads `dump.rdb`, then switch to durable AOF (`CONFIG SET appendonly yes` + `BGREWRITEAOF`), matching Redis persistence recovery semantics.
4. **Verify Financial Integrity & Reconcile:**
   - Run schema check (`cordova-migrate` / `EnsureSchemaVersion`).
   - Run `VerifyLedgerIntegrity` (hash chain + non-negative buckets + 7-field C5 conservation).
   - Rebuild Kafka projections by replaying durable outbox streams (`cordova-event-publisher` -> `cordova-ranker` -> `cordova-projections`).
   - Execute `RunStartupRecovery` (idempotent orphan refunds) and `ReconcileWalletAndLedger`. **Never auto-relay restored `prepared` payout batches** until reconciliation and `get_transfer_by_txid` prove their exact chain state.
5. **Reopen Explicitly:** Rotate compromised credentials if revocations occurred after the snapshot timestamp, run `make smoke` / readiness probes, and reopen circuits via audited operator command.

## 3. Drill Verification (`make restore-drill`)

Execute `bash scripts/restore-drill.sh` monthly (automated in CI integration): seeds live `redis:7.4.2-alpine`, captures coherent encrypted snapshot, destroys source container, stages verified restore, verifies `schema_version` + `VerifyLedgerIntegrity` + exact balances, and logs observed `RPO` and `RTO`.
