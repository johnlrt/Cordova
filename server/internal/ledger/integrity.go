package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/types"
	"github.com/redis/go-redis/v9"
)

type ledgerVerifyCheckpoint struct {
	LastID   string `json:"last_id"`
	LastHash string `json:"last_hash"`
}

const ledgerVerifyBatchSize int64 = 500

// LuaLedgerSnapshotScript atomically captures (ledger-head, last stream ID) before VerifyLedgerIntegrity
// iterates the stream so concurrent appends do not trigger a false ErrCorruptLedger.
// KEYS: [1]=headKey, [2]=ledgerKey
var LuaLedgerSnapshotScript = redis.NewScript(`
local head = redis.call("GET", KEYS[1])
if not head or head == "" then head = "` + genesisHash + `" end
local tail = redis.call("XREVRANGE", KEYS[2], "+", "-", "COUNT", 1)
local lastID = ""
if tail and #tail > 0 then
  lastID = tail[1][1]
end
return {head, lastID}
`)

func readRedisLedgerSnapshot(ctx context.Context, rs *store.RedisStore, headKey, ledgerKey string) (head string, lastID string, err error) {
	res, err := LuaLedgerSnapshotScript.Run(ctx, rs.Client(), []string{headKey, ledgerKey}).Result()
	if err != nil {
		return "", "", err
	}
	arr, ok := res.([]any)
	if !ok || len(arr) != 2 {
		return "", "", fmt.Errorf("%w: unexpected ledger snapshot response", ErrCorruptLedger)
	}
	head, _ = arr[0].(string)
	lastID, _ = arr[1].(string)
	if head == "" {
		head = genesisHash
	}
	return head, lastID, nil
}

// VerifyLedgerIntegrity checks (1) genesis-to-head hash chain continuity plus recomputed canonical SHA-256 entry_hash
// and zero-sum balanced postings per entry, (2) non-negative canonical money strings across all account balances &
// platform equity, and (3) exact accounting conservation (liabilities + equity == cash_hot + network_fee_expense).
// On Redis it incrementally verifies from the persisted checkpoint in bounded XRangeN batches and runs atomic LuaReconcileScript.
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

	_, _, _, _, ledgerKey, headKey, _, _ := redisKeys(rs)
	cpKey := rs.KeyPrefix() + "ledger-verify-checkpoint"
	var cp ledgerVerifyCheckpoint
	startID := "-"
	expectedPrev := genesisHash
	verifiedID := ""

	if rawCP, err := rs.Client().Get(ctx, cpKey).Result(); err == nil && rawCP != "" {
		if json.Unmarshal([]byte(rawCP), &cp) == nil && cp.LastID != "" && cp.LastHash != "" {
			anchor, err := rs.Client().XRangeN(ctx, ledgerKey, cp.LastID, cp.LastID, 1).Result()
			if err != nil {
				return err
			}
			if len(anchor) != 1 || anchor[0].Values["entry_hash"] != cp.LastHash {
				return fmt.Errorf("%w: ledger checkpoint anchor %s missing or tampered", ErrCorruptLedger, cp.LastID)
			}
			startID = "(" + cp.LastID
			expectedPrev = cp.LastHash
			verifiedID = cp.LastID
		}
	} else if err != nil && !errors.Is(err, redis.Nil) {
		return err
	}

	snapHead, snapLastID, err := readRedisLedgerSnapshot(ctx, rs, headKey, ledgerKey)
	if err != nil {
		return err
	}

	checkedCount := 0
	for snapLastID != "" {
		entries, err := rs.Client().XRangeN(ctx, ledgerKey, startID, snapLastID, ledgerVerifyBatchSize).Result()
		if err != nil && !errors.Is(err, redis.Nil) {
			return err
		}
		if len(entries) == 0 {
			break
		}
		for _, msg := range entries {
			prev, _ := msg.Values["prev_hash"].(string)
			curr, _ := msg.Values["entry_hash"].(string)
			if prev != expectedPrev {
				return fmt.Errorf("%w: broken redis ledger chain at stream %s (index %d, got prev=%s want=%s)", ErrCorruptLedger, msg.ID, checkedCount, prev, expectedPrev)
			}
			ledgerID, _ := msg.Values["ledger_id"].(string)
			opID, _ := msg.Values["op_id"].(string)
			kind, _ := msg.Values["kind"].(string)
			postingsRaw, _ := msg.Values["postings"].(string)
			tsRaw, _ := msg.Values["ts"].(string)
			var postings []store.Posting
			if err := json.Unmarshal([]byte(postingsRaw), &postings); err != nil {
				return fmt.Errorf("%w: invalid postings JSON at stream %s: %v", ErrCorruptLedger, msg.ID, err)
			}
			ts, err := time.Parse(time.RFC3339Nano, tsRaw)
			if err != nil {
				return fmt.Errorf("%w: invalid timestamp at stream %s: %v", ErrCorruptLedger, msg.ID, err)
			}
			var reqIDPtr, attIDPtr, priceVerPtr *string
			if rStr, hasReq := msg.Values["req_id"].(string); hasReq {
				reqIDPtr = &rStr
			}
			if aStr, hasAtt := msg.Values["attempt_id"].(string); hasAtt {
				attIDPtr = &aStr
			}
			if pvStr, hasPV := msg.Values["price_version"].(string); hasPV && pvStr != "" {
				priceVerPtr = &pvStr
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
				PriceVersion: priceVerPtr,
				CreatedAt:    ts.UTC(),
				Postings:     postings,
				ReferenceID:  refID,
				PreviousHash: prev,
				EntryHash:    curr,
			}
			if err := verifyEntryHashAndPostings(reconstructed); err != nil {
				return fmt.Errorf("%w: redis ledger stream %s: %v", ErrCorruptLedger, msg.ID, err)
			}
			expectedPrev = curr
			verifiedID = msg.ID
			checkedCount++
		}
		if entries[len(entries)-1].ID == snapLastID || int64(len(entries)) < ledgerVerifyBatchSize {
			break
		}
		startID = "(" + entries[len(entries)-1].ID
	}

	if snapHead != expectedPrev {
		return fmt.Errorf("%w: ledger-head %s mismatches snapshot stream entry %s", ErrCorruptLedger, snapHead, expectedPrev)
	}

	l, c, balanced, err := ExecReconcile(ctx, rs)
	if err != nil {
		return err
	}
	if !balanced {
		return fmt.Errorf("%w: redis conservation mismatch liabilities_plus_equity=%d cash_plus_fees=%d", ErrCorruptLedger, l, c)
	}

	if verifiedID != "" && verifiedID != cp.LastID {
		if b, mErr := json.Marshal(ledgerVerifyCheckpoint{LastID: verifiedID, LastHash: expectedPrev}); mErr == nil {
			_ = rs.Client().Set(ctx, cpKey, string(b), 0).Err()
		}
	}
	return nil
}

// Unused import sentinel check
var _ = types.Money(0)
