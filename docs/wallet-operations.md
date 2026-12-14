# Cordova Wallet & Payments Operations Runbook

## 1. Single-Writer & RPC Security Invariants (C8 / B9)

- **OS Exclusive Lock:** `cordova-payments` acquires a non-blocking exclusive `flock` (`LOCK_EX | LOCK_NB`) on `PAYMENTS_LOCK_FILE`. Attempting to start a second writer exits immediately with `ErrWriterLockHeld`. Never deploy replicas of `cordova-payments`.
- **Authenticated RPC:** `monero-wallet-rpc` always runs with `--rpc-login` (RFC 2617/7616 HTTP Digest Authentication over internal `wallet-rpc` network). Never enable `--disable-rpc-login`.
- **Subaddress Allocation & Recovery:** Deposit addresses are labeled by opaque `account_id`. If `create_address` times out, `MoneroRPCWallet.CreateSubaddress` queries `get_address` by label to recover idempotently and invokes `store` before persisting/returning the address.

## 2. Deposit Scanning & Reorg Deficit Handling

- **Confirmation Gate:** Only incoming outputs on owned subaddresses that are unlocked (`!locked`), not double-spent (`!double_spend_seen`), and have `>= 10` confirmations credit `user.available` via `ExecDeposit`. Mempool (`pool`) outputs are never credited.
- **60-Block Overlap & 24h Full Recheck:** `WalletCursor` maintains a 60-block lookback window on incremental polls and forces `min_height=0` full recheck every 24 hours. Multiple outputs to the same subaddress and multiple users in one transaction accumulate deterministically per `(txid, address)`.
- **Chain Reorgs:** If confirmed cumulative receipts drop below `cursor.CumulativeCredits[key]`, `ExecReorgReversal` debits `user.available` down to `0` and books any spent shortfall to `chain_loss_expense` while freezing the account (`Frozen=true`, `FrozenReason="chain_reorg_deficit"`). Any non-zero deficit closes `control:payouts = closed:reorg_deficit`.

## 3. Earnings Maturity & 6-Hour UTC Payouts

- **Maturity:** `EarningLot`s remain `pending` for 24 hours (`>=7 days` when a node has an active fraud hold). `MaturePendingEarnings` only promotes unheld, non-frozen lots after `MaturesAt`.
- **Batch Schedule (00:00, 06:00, 12:00, 18:00 UTC):**
  1. Reserve `owner.available` -> `owner.payout_reserved` (`queued`).
  2. Run `ReconcileWalletAndLedger`.
  3. Call `transfer_split` with `do_not_relay: true, get_tx_metadata: true`.
  4. Encrypt each split tx metadata with AES-256-GCM (`PAYMENTS_METADATA_KEY_HEX`) and persist `prepared` state under Redis `WAITAOF`.
  5. Relay ONLY saved metadata (`relay_tx` -> `broadcast`), then promote to `confirmed` at `10` confirmations.
- **Crash & Ambiguity Triage:**
  - If crashed in `prepared`, restart decrypts saved `TxMetadataEnc` and resumes without calling `transfer_split` again (skipping any split tx already present in `get_transfer_by_txid`).
  - If `transfer_split` returns an ambiguous timeout/error, batch moves to **`unknown`** (`"Under reconciliation"` in UI). **Never** blindly re-prepare or unreserve an `unknown` batch until operator inspects `monero-wallet-rpc` transfers and resolves manually.

## 4. Cold Treasury Attestation & 1-Piconero Reconciliation

- Every 5 minutes and before every payout batch, `ReconcileWalletAndLedger` verifies:
  1. Hash chain integrity (`VerifyLedgerIntegrity`) & 7-field C5 conservation.
  2. Signed Ed25519 offline cold treasury attestation (`COLD_ATTESTATION_FILE`, max age `<= 24h`) matching `platform.cash_cold` and `cash_in_transit`.
  3. Exact hot equality: `wallet_total == cash_hot + uncredited_in_flight`. **Even a 1-piconero mismatch** or stale attestation immediately closes `control:payouts` (`closed:reconciliation_mismatch` / `closed:stale_cold_attestation`).
