package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/types"
	"github.com/redis/go-redis/v9"
)

// VerifyLedgerIntegrity checks (1) genesis-to-head hash chain continuity plus recomputed canonical SHA-256 entry_hash
// and zero-sum balanced postings per entry, (2) non-negative canonical money strings across all account balances &
// platform equity, and (3) exact accounting conservation (liabilities + equity == cash_hot + network_fee_expense).
func VerifyLedgerIntegrity(ctx context.Context, st store.Store) error {
	rs, ok := st.(*store.RedisStore)
	if !ok {
		var checkErr error
		if err := st.WithReadLock(func(tx *store.Tx) error {
			prev := genesisHash
			for i, entry := range tx.Ledger {
				if entry.PreviousHash != prev {
					checkErr = fmt.Errorf("%w: broken memory ledger chain at index %d (got prev=%s want=%s)", ErrCorruptLedger, i, entry.PreviousHash, prev)
					return nil
				}
				if err := verifyEntryHashAndPostings(entry); err != nil {
					checkErr = fmt.Errorf("%w: memory ledger index %d: %v", ErrCorruptLedger, i, err)
					return nil
				}
				prev = entry.EntryHash
			}
			for id, acc := range tx.Accounts {
				if acc.AvailablePiconero < 0 || acc.ReservedPiconero < 0 || acc.EarningsPendingPiconero < 0 || acc.EarningsAvailablePiconero < 0 || acc.PayoutReservedPiconero < 0 {
					checkErr = fmt.Errorf("%w: negative bucket on account %s", ErrCorruptLedger, id)
					return nil
				}
			}
			l, c, balanced := Reconcile(tx)
			if !balanced {
				checkErr = fmt.Errorf("%w: conservation mismatch liabilities_plus_equity=%d cash_plus_fees=%d", ErrCorruptLedger, l, c)
				return nil
			}
			return nil
		}); err != nil {
			return err
		}
		return checkErr
	}

	_, balPref, platKey, _, ledgerKey, headKey, _, _ := redisKeys(rs)
	entries, err := rs.Client().XRange(ctx, ledgerKey, "-", "+").Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		return err
	}
	expectedPrev := genesisHash
	for i, msg := range entries {
		prev, _ := msg.Values["prev_hash"].(string)
		curr, _ := msg.Values["entry_hash"].(string)
		if prev != expectedPrev {
			return fmt.Errorf("%w: broken redis ledger chain at index %d (got prev=%s want=%s)", ErrCorruptLedger, i, prev, expectedPrev)
		}
		ledgerID, _ := msg.Values["ledger_id"].(string)
		opID, _ := msg.Values["op_id"].(string)
		kind, _ := msg.Values["kind"].(string)
		postingsRaw, _ := msg.Values["postings"].(string)
		tsRaw, _ := msg.Values["ts"].(string)
		var postings []store.Posting
		if err := json.Unmarshal([]byte(postingsRaw), &postings); err != nil {
			return fmt.Errorf("%w: invalid postings JSON at index %d: %v", ErrCorruptLedger, i, err)
		}
		ts, err := time.Parse(time.RFC3339Nano, tsRaw)
		if err != nil {
			return fmt.Errorf("%w: invalid timestamp at index %d: %v", ErrCorruptLedger, i, err)
		}
		var reqIDPtr, attIDPtr *string
		if rStr, hasReq := msg.Values["req_id"].(string); hasReq {
			reqIDPtr = &rStr
		}
		if aStr, hasAtt := msg.Values["attempt_id"].(string); hasAtt {
			attIDPtr = &aStr
		}
		refID, hasRef := msg.Values["ref_id"].(string)
		if !hasRef && reqIDPtr != nil {
			refID = *reqIDPtr
		}
		reconstructed := store.LedgerEntry{
			LedgerID:     ledgerID,
			OperationID:  opID,
			Kind:         kind,
			RequestID:    reqIDPtr,
			AttemptID:    attIDPtr,
			CreatedAt:    ts.UTC(),
			Postings:     postings,
			ReferenceID:  refID,
			PreviousHash: prev,
			EntryHash:    curr,
		}
		if err := verifyEntryHashAndPostings(reconstructed); err != nil {
			return fmt.Errorf("%w: redis ledger index %d: %v", ErrCorruptLedger, i, err)
		}
		expectedPrev = curr
	}
	curHead, err := getRedisHead(ctx, rs, headKey)
	if err != nil {
		return err
	}
	if curHead != expectedPrev {
		return fmt.Errorf("%w: ledger-head %s mismatches final stream entry %s", ErrCorruptLedger, curHead, expectedPrev)
	}

	var cursor uint64
	for {
		keys, next, err := rs.Client().Scan(ctx, cursor, balPref+"*", 200).Result()
		if err != nil {
			return err
		}
		for _, k := range keys {
			if !strings.HasPrefix(k, balPref) {
				continue
			}
			fields, err := rs.Client().HGetAll(ctx, k).Result()
			if err != nil {
				return err
			}
			for _, f := range []string{"available", "reserved", "earnings_pending", "earnings_available", "payout_reserved"} {
				v, err := parseMoneyField(fields, f)
				if err != nil || v < 0 || v > MaxMoney {
					return fmt.Errorf("%w: invalid bucket %s.%s=%q", ErrCorruptLedger, k, f, fields[f])
				}
			}
		}
		cursor = next
		if cursor == 0 {
			break
		}
	}

	platFields, err := rs.Client().HGetAll(ctx, platKey).Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		return err
	}
	for _, f := range []string{"equity", "cash_hot", "cash_cold", "cash_in_transit", "network_fee_expense", "verification_expense", "chain_loss_expense"} {
		v, err := parseMoneyField(platFields, f)
		if err != nil || v < 0 || v > MaxMoney {
			return fmt.Errorf("%w: invalid platform bucket %s=%q", ErrCorruptLedger, f, platFields[f])
		}
	}

	l, c, balanced, err := ExecReconcile(ctx, rs)
	if err != nil {
		return err
	}
	if !balanced {
		return fmt.Errorf("%w: redis conservation mismatch liabilities_plus_equity=%d cash_plus_fees=%d", ErrCorruptLedger, l, c)
	}
	return nil
}

// Unused import sentinel check
var _ = types.Money(0)
