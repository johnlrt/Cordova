package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

var (
	ErrSchemaMissing  = errors.New("redis schema_version missing; run cordova-migrate")
	ErrSchemaMismatch = errors.New("redis schema_version mismatch")
	ErrMigrationLock  = errors.New("redis migration lock is already held")
)

var releaseMigrationLockScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then
  return redis.call("DEL", KEYS[1])
end
return 0
`)

const migrationLockTTL = 60 * time.Second

func (r *RedisStore) acquireMigrationLock(ctx context.Context) (func(), error) {
	var tokBytes [16]byte
	if _, err := rand.Read(tokBytes[:]); err != nil {
		return nil, err
	}
	tok := hex.EncodeToString(tokBytes[:])
	lockKey := r.k("migrate:lock")
	ok, err := r.client.SetNX(ctx, lockKey, tok, migrationLockTTL).Result()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrMigrationLock
	}
	return func() {
		relCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = releaseMigrationLockScript.Run(relCtx, r.client, []string{lockKey}, tok).Err()
	}, nil
}

func (r *RedisStore) EnsureSchemaVersion(ctx context.Context, expected int) error {
	val, err := r.client.Get(ctx, r.k("schema_version")).Result()
	if errors.Is(err, redis.Nil) {
		return ErrSchemaMissing
	}
	if err != nil {
		return err
	}
	got, err := strconv.Atoi(val)
	if err != nil || got != expected {
		return fmt.Errorf("%w: got %q want %d", ErrSchemaMismatch, val, expected)
	}
	return nil
}

// MigrateFromLegacy initializes granular C7 keys (cv:v1:*) or idempotently migrates
// data from legacyKey ("cordova:v1:state") into granular C7 keys, enforcing WAITAOF.
// Returns (true, nil) if migration or initialization occurred, (false, nil) if already at SchemaVersion.
func (r *RedisStore) MigrateFromLegacy(ctx context.Context, legacyKey string) (bool, error) {
	if legacyKey == "" {
		legacyKey = LegacyStateKey
	}

	// Fast path if already at SchemaVersion
	if err := r.EnsureSchemaVersion(ctx, SchemaVersion); err == nil {
		return false, nil
	} else if !errors.Is(err, ErrSchemaMissing) {
		return false, err
	}

	releaseLock, err := r.acquireMigrationLock(ctx)
	if err != nil {
		return false, err
	}
	defer releaseLock()

	// Re-check schema version under distributed lock so concurrent migrators are idempotent.
	if err := r.EnsureSchemaVersion(ctx, SchemaVersion); err == nil {
		return false, nil
	} else if !errors.Is(err, ErrSchemaMissing) {
		return false, err
	}

	rawLegacy, err := r.client.Get(ctx, legacyKey).Bytes()
	if err != nil && !errors.Is(err, redis.Nil) {
		return false, err
	}

	conn := r.client.Conn()
	defer conn.Close()

	if len(rawLegacy) > 0 {
		var legacyTx Tx
		if err := json.Unmarshal(rawLegacy, &legacyTx); err != nil {
			return false, fmt.Errorf("decode legacy state %s: %w", legacyKey, err)
		}
		(&MemoryStore{}).ensureMaps(&legacyTx)

		// Pre-check existing stream / list lengths so retries after partial failure never duplicate rows.
		existingLedgerLen, err := r.client.XLen(ctx, r.k("ledger")).Result()
		if err != nil {
			return false, err
		}
		acctLedgerLens := make(map[string]int64)
		for _, row := range legacyTx.AccountLedger {
			if _, checked := acctLedgerLens[row.AccountID]; checked {
				continue
			}
			n, lErr := r.client.LLen(ctx, r.k("account-ledger:"+row.AccountID)).Result()
			if lErr != nil {
				return false, lErr
			}
			acctLedgerLens[row.AccountID] = n
		}

		emptySnap := captureSnapshot(newEmptyTx())
		targetSnap := captureSnapshot(&legacyTx)

		// Compute expected counts per account-ledger list before migrating.
		expectedAcctLedger := make(map[string]int64)
		for _, row := range legacyTx.AccountLedger {
			expectedAcctLedger[row.AccountID]++
		}

		const genesisHash = "0000000000000000000000000000000000000000000000000000000000000000"
		lastHash := ""
		if len(legacyTx.Ledger) > 0 {
			lastHash = legacyTx.Ledger[len(legacyTx.Ledger)-1].EntryHash
		}

		if _, err := conn.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
			r.diffPersistTx(ctx, pipe, emptySnap, &legacyTx, targetSnap)
			// Migrate DailySpentPiconero counters to Redis spend:<account>:<date> and key-spend:<key>:<date>.
			for accID, acc := range legacyTx.Accounts {
				if acc != nil && acc.DailySpentPiconero > 0 && acc.DailySpentDate != "" {
					pipe.SetNX(ctx, r.k("spend:"+accID+":"+acc.DailySpentDate), acc.DailySpentPiconero.String(), 0)
				}
			}
			for keyID, k := range legacyTx.APIKeys {
				if k != nil && k.DailySpentPiconero > 0 && k.DailySpentDate != "" {
					pipe.SetNX(ctx, r.k("key-spend:"+keyID+":"+k.DailySpentDate), k.DailySpentPiconero.String(), 0)
				}
			}
			if legacyTx.PlatformEquity > 0 || legacyTx.CashHot > 0 || legacyTx.CashCold > 0 || legacyTx.CashInTransit > 0 || legacyTx.NetworkFeeExpense > 0 || legacyTx.VerificationExpense > 0 || legacyTx.ChainLossExpense > 0 {
				pipe.HSetNX(ctx, r.k("platform-balance"), "equity", legacyTx.PlatformEquity.String())
				pipe.HSetNX(ctx, r.k("platform-balance"), "cash_hot", legacyTx.CashHot.String())
				pipe.HSetNX(ctx, r.k("platform-balance"), "cash_cold", legacyTx.CashCold.String())
				pipe.HSetNX(ctx, r.k("platform-balance"), "cash_in_transit", legacyTx.CashInTransit.String())
				pipe.HSetNX(ctx, r.k("platform-balance"), "network_fee_expense", legacyTx.NetworkFeeExpense.String())
				pipe.HSetNX(ctx, r.k("platform-balance"), "verification_expense", legacyTx.VerificationExpense.String())
				pipe.HSetNX(ctx, r.k("platform-balance"), "chain_loss_expense", legacyTx.ChainLossExpense.String())
			}
			for _, dom := range []string{"billing", "payouts", "inference"} {
				v := legacyTx.Controls[dom]
				if v == "" {
					v = "open"
				}
				pipe.SetNX(ctx, r.k("control:"+dom), v, 0)
			}
			// Preserve full legacy ledger, account ledger rows, operation tombstones, terminal markers, and wallet cursor (LOG-H5).
			if existingLedgerLen == 0 {
				for _, entry := range legacyTx.Ledger {
					prev := entry.PreviousHash
					if prev == "" {
						prev = genesisHash
					}
					postingsJSON, mErr := json.Marshal(entry.Postings)
					if mErr != nil {
						return mErr
					}
					vals := map[string]any{
						"ledger_id":  entry.LedgerID,
						"op_id":      entry.OperationID,
						"kind":       entry.Kind,
						"postings":   string(postingsJSON),
						"ref_id":     entry.ReferenceID,
						"prev_hash":  prev,
						"entry_hash": entry.EntryHash,
						"ts":         entry.CreatedAt.UTC().Format(time.RFC3339Nano),
					}
					if entry.RequestID != nil {
						vals["req_id"] = *entry.RequestID
					}
					if entry.AttemptID != nil {
						vals["attempt_id"] = *entry.AttemptID
					}
					if entry.PriceVersion != nil && *entry.PriceVersion != "" {
						vals["price_version"] = *entry.PriceVersion
					}
					pipe.XAdd(ctx, &redis.XAddArgs{
						Stream: r.k("ledger"),
						Values: vals,
					})
				}
			}
			if lastHash != "" {
				pipe.SetNX(ctx, r.k("ledger-head"), lastHash, 0)
			}
			for _, row := range legacyTx.AccountLedger {
				if acctLedgerLens[row.AccountID] > 0 {
					continue
				}
				rb, mErr := json.Marshal(row)
				if mErr != nil {
					return mErr
				}
				pipe.RPush(ctx, r.k("account-ledger:"+row.AccountID), string(rb))
			}
			for opID, tomb := range legacyTx.Tombstones {
				if tomb == nil {
					continue
				}
				succStr := "0"
				if tomb.Success {
					succStr = "1"
				}
				pipe.HSet(ctx, r.k("operation:"+opID),
					"op_id", tomb.OperationID,
					"kind", tomb.Kind,
					"success", succStr,
					"amount", tomb.Amount.String(),
					"error_code", tomb.ErrorCode,
					"created_at", tomb.CreatedAt.UTC().Format(time.RFC3339Nano),
				)
			}
			for termKey, opID := range legacyTx.ReqTerminals {
				pipe.SetNX(ctx, r.k("req-terminal:"+termKey), opID, 0)
			}
			if legacyTx.WalletCursor != nil {
				wb, mErr := json.Marshal(legacyTx.WalletCursor)
				if mErr != nil {
					return mErr
				}
				pipe.SetNX(ctx, r.k("wallet-cursor"), string(wb), 0)
			}
			return nil
		}); err != nil {
			return false, err
		}
		if err := r.waitAOFOnConn(ctx, conn); err != nil {
			return false, err
		}

		// Verify migrated record counts and ledger-head match completely BEFORE deleting legacyKey (PAY-H5).
		if err := r.verifyLegacyMigration(ctx, conn, &legacyTx, lastHash, expectedAcctLedger); err != nil {
			return false, fmt.Errorf("migration verification failed (legacy key %s preserved): %w", legacyKey, err)
		}

		if _, err := conn.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
			pipe.Set(ctx, r.k("schema_version"), strconv.Itoa(SchemaVersion), 0)
			pipe.Del(ctx, legacyKey)
			return nil
		}); err != nil {
			return false, err
		}
		if err := r.waitAOFOnConn(ctx, conn); err != nil {
			return false, err
		}
		return true, nil
	}

	// Fresh initialization
	if _, err := conn.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
		pipe.SetNX(ctx, r.k("control:billing"), "open", 0)
		pipe.SetNX(ctx, r.k("control:payouts"), "open", 0)
		pipe.SetNX(ctx, r.k("control:inference"), "open", 0)
		pipe.HSetNX(ctx, r.k("meta"), "seq", "1")
		pipe.HSetNX(ctx, r.k("meta"), "live_seq", "0")
		pipe.Set(ctx, r.k("schema_version"), strconv.Itoa(SchemaVersion), 0)
		return nil
	}); err != nil {
		return false, err
	}
	if err := r.waitAOFOnConn(ctx, conn); err != nil {
		return false, err
	}
	return true, nil
}

func (r *RedisStore) verifyLegacyMigration(ctx context.Context, conn *redis.Conn, legacyTx *Tx, expectedHead string, expectedAcctLedger map[string]int64) error {
	var (
		ledgerLenCmd *redis.IntCmd
		headCmd      *redis.StringCmd
		accCntCmd    *redis.IntCmd
		nodeCntCmd   *redis.IntCmd
		keyCntCmd    *redis.IntCmd
		lotCntCmd    *redis.IntCmd
		holdCntCmd   *redis.IntCmd
		depCntCmd    *redis.IntCmd
		payCntCmd    *redis.IntCmd
		reqCntCmd    *redis.IntCmd
		acctLedCmds  = make(map[string]*redis.IntCmd, len(expectedAcctLedger))
	)
	if _, err := conn.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		ledgerLenCmd = pipe.XLen(ctx, r.k("ledger"))
		headCmd = pipe.Get(ctx, r.k("ledger-head"))
		accCntCmd = pipe.SCard(ctx, r.k("accounts:idx"))
		nodeCntCmd = pipe.SCard(ctx, r.k("nodes:idx"))
		keyCntCmd = pipe.SCard(ctx, r.k("keys:idx"))
		lotCntCmd = pipe.SCard(ctx, r.k("earning-lots:idx"))
		holdCntCmd = pipe.SCard(ctx, r.k("holds:idx"))
		depCntCmd = pipe.LLen(ctx, r.k("deposits:idx"))
		payCntCmd = pipe.LLen(ctx, r.k("payouts:idx"))
		reqCntCmd = pipe.LLen(ctx, r.k("requests:idx"))
		for accID := range expectedAcctLedger {
			acctLedCmds[accID] = pipe.LLen(ctx, r.k("account-ledger:"+accID))
		}
		return nil
	}); err != nil && !errors.Is(err, redis.Nil) {
		return err
	}

	if expectedLen := int64(len(legacyTx.Ledger)); expectedLen > 0 && ledgerLenCmd.Val() != expectedLen {
		return fmt.Errorf("ledger count mismatch: got %d want %d", ledgerLenCmd.Val(), expectedLen)
	}
	if expectedHead != "" {
		gotHead, hErr := headCmd.Result()
		if hErr != nil {
			return fmt.Errorf("read ledger-head: %w", hErr)
		}
		if gotHead != expectedHead {
			return fmt.Errorf("ledger-head mismatch: got %q want %q", gotHead, expectedHead)
		}
	}
	checks := []struct {
		name string
		got  int64
		want int64
	}{
		{"accounts", accCntCmd.Val(), int64(len(legacyTx.Accounts))},
		{"nodes", nodeCntCmd.Val(), int64(len(legacyTx.Nodes))},
		{"api_keys", keyCntCmd.Val(), int64(len(legacyTx.APIKeys))},
		{"earning_lots", lotCntCmd.Val(), int64(len(legacyTx.EarningLots))},
		{"holds", holdCntCmd.Val(), int64(len(legacyTx.Holds))},
		{"deposits", depCntCmd.Val(), int64(len(legacyTx.Deposits))},
		{"payouts", payCntCmd.Val(), int64(len(legacyTx.Payouts))},
		{"requests", reqCntCmd.Val(), int64(len(legacyTx.Usage))},
	}
	for _, c := range checks {
		if c.got != c.want {
			return fmt.Errorf("%s count mismatch: got %d want %d", c.name, c.got, c.want)
		}
	}
	for accID, want := range expectedAcctLedger {
		if got := acctLedCmds[accID].Val(); got != want {
			return fmt.Errorf("account-ledger:%s count mismatch: got %d want %d", accID, got, want)
		}
	}
	return nil
}
