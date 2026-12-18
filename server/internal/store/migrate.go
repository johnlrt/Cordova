package store

import (
	"context"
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
)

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

		emptySnap := captureSnapshot(newEmptyTx())
		targetSnap := captureSnapshot(&legacyTx)

		if _, err := conn.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			r.diffPersistTx(ctx, pipe, emptySnap, &legacyTx, targetSnap)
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
			const genesisHash = "0000000000000000000000000000000000000000000000000000000000000000"
			lastHash := ""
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
				lastHash = entry.EntryHash
			}
			if lastHash != "" {
				pipe.SetNX(ctx, r.k("ledger-head"), lastHash, 0)
			}
			for _, row := range legacyTx.AccountLedger {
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
	if _, err := conn.Pipelined(ctx, func(pipe redis.Pipeliner) error {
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
