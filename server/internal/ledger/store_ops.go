package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/types"
	"github.com/redis/go-redis/v9"
)

const maxLedgerHeadRetries = 32

type accLedgerRowTemplate struct {
	ID                   string    `json:"id"`
	AccountID            string    `json:"account_id"`
	Kind                 string    `json:"kind"`
	RequestID            *string   `json:"request_id"`
	AmountPiconero       string    `json:"amount_piconero"`
	BalanceAfterPiconero string    `json:"balance_after_piconero"`
	CreatedAt            time.Time `json:"created_at"`
	ReferenceID          string    `json:"reference_id"`
}

func redisKeys(rs *store.RedisStore) (opPrefix, balPrefix, platKey, keySpendPrefix, ledgerKey, headKey, accLedgerPrefix, outboxKey string) {
	p := rs.KeyPrefix()
	return p + "operation:", p + "balance:", p + "platform-balance", p + "key-spend:", p + "ledger", p + "ledger-head", p + "account-ledger:", p + "outbox:financial"
}

func parseScriptResult(res any) (code int64, msg string, extra string, err error) {
	arr, ok := res.([]any)
	if !ok || len(arr) < 2 {
		return 0, "", "", fmt.Errorf("unexpected lua result: %T %v", res, res)
	}
	c, ok := arr[0].(int64)
	if !ok {
		return 0, "", "", fmt.Errorf("unexpected lua code type: %T", arr[0])
	}
	m, _ := arr[1].(string)
	if len(arr) >= 3 {
		extra, _ = arr[2].(string)
	}
	return c, m, extra, nil
}

func mapLuaError(msg string) error {
	switch msg {
	case "insufficient_funds":
		return ErrInsufficientFunds
	case "insufficient_cash_hot":
		return ErrInsufficientCashHot
	case "spend_cap_exceeded":
		return ErrSpendCapExceeded
	case "account_frozen":
		return ErrAccountFrozen
	case "overflow":
		return ErrOverflow
	case "invalid_amount":
		return ErrInvalidAmount
	case "already_terminal":
		return ErrAlreadyTerminal
	case "billing_circuit_closed":
		return ErrBillingCircuitClosed
	case "budget_exhausted":
		return ErrBudgetExhausted
	case "insufficient_reserved":
		return fmt.Errorf("insufficient reserved balance: %w", ErrInsufficientFunds)
	case "wrong_key_type", "corrupt_balance":
		return fmt.Errorf("%w: %s", ErrCorruptLedger, msg)
	default:
		return errors.New(msg)
	}
}

func getRedisHead(ctx context.Context, rs *store.RedisStore, headKey string) (string, error) {
	head, err := rs.Client().Get(ctx, headKey).Result()
	if errors.Is(err, redis.Nil) || head == "" {
		return genesisHash, nil
	}
	if err != nil {
		return "", err
	}
	return head, nil
}

func latchBillingClosed(rs *store.RedisStore, reason string) {
	bgCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	val := "closed:" + reason
	_ = rs.SetControl(bgCtx, "billing", val)
	_ = rs.SetControl(bgCtx, "payouts", val)
}

func runWithHeadRetry(ctx context.Context, rs *store.RedisStore, headKey string, attemptFn func(prevHead string) (res any, err error)) (bool, error) {
	head, err := getRedisHead(ctx, rs, headKey)
	if err != nil {
		return false, err
	}
	for i := 0; i < maxLedgerHeadRetries; i++ {
		res, execErr := attemptFn(head)
		if execErr != nil {
			// Note: if WAITAOF failed after Lua committed, res may still be non-nil,
			// and execErr is ErrStorageDurability. Trip billing circuit fail-closed.
			if errors.Is(execErr, store.ErrStorageDurability) {
				latchBillingClosed(rs, "waitaof_failure")
			}
			return false, execErr
		}
		code, msg, extra, parseErr := parseScriptResult(res)
		if parseErr != nil {
			return false, parseErr
		}
		switch code {
		case 1:
			return true, nil
		case 0:
			return false, nil
		case -2:
			if extra != "" {
				head = extra
			} else {
				head, err = getRedisHead(ctx, rs, headKey)
				if err != nil {
					return false, err
				}
			}
			continue
		case -3:
			latchBillingClosed(rs, "corrupt_ledger")
			return false, mapLuaError(msg)
		default:
			return false, mapLuaError(msg)
		}
	}
	return false, fmt.Errorf("%w: ledger head retry budget exhausted", store.ErrConflict)
}

func ExecDeposit(ctx context.Context, st store.Store, opID, accountID, refID string, amount types.Money, now time.Time) (bool, error) {
	return ExecDepositWithCursor(ctx, st, opID, accountID, refID, amount, now, "", 0, 0)
}

// ExecDepositWithCursor atomically credits user.available + cash_hot and, when cursorAddr != "" and cursorGen > 0,
// updates the wallet-cursor checkpoint (txid, addr, gen, height) in the same Lua script (PAY-H4).
func ExecDepositWithCursor(ctx context.Context, st store.Store, opID, accountID, refID string, amount types.Money, now time.Time, cursorAddr string, cursorGen int, cursorHeight uint64) (bool, error) {
	rs, ok := st.(*store.RedisStore)
	if !ok {
		var applied bool
		err := st.WithLock(func(tx *store.Tx) error {
			var e error
			applied, e = Deposit(tx, opID, accountID, refID, amount, now)
			if e != nil {
				return e
			}
			if cursorAddr != "" && cursorGen > 0 {
				var cp store.WalletCursor
				if tx.WalletCursor != nil {
					cp = *tx.WalletCursor
				}
				cp.CumulativeCredits = make(map[string]types.Money, len(cp.CumulativeCredits)+1)
				for k, v := range cp.CumulativeCredits {
					cp.CumulativeCredits[k] = v
				}
				if tx.WalletCursor != nil {
					for k, v := range tx.WalletCursor.CumulativeCredits {
						cp.CumulativeCredits[k] = v
					}
				}
				cp.CreditGeneration = make(map[string]int, len(cp.CreditGeneration)+1)
				if tx.WalletCursor != nil {
					for k, v := range tx.WalletCursor.CreditGeneration {
						cp.CreditGeneration[k] = v
					}
				}
				cp.TxHeights = make(map[string]uint64, len(cp.TxHeights)+1)
				if tx.WalletCursor != nil {
					for k, v := range tx.WalletCursor.TxHeights {
						cp.TxHeights[k] = v
					}
				}
				if applied {
					ck := refID + ":" + cursorAddr
					cp.CumulativeCredits[ck] += amount
					cp.CreditGeneration[ck] = cursorGen
					if cursorHeight > 0 {
						cp.TxHeights[ck] = cursorHeight
					}
				}
				tx.WalletCursor = &cp
			}
			return nil
		})
		return applied, err
	}

	if amount <= 0 || amount > MaxMoney {
		return false, ErrInvalidAmount
	}
	var exists bool
	exists, err := rs.AccountExists(ctx, accountID)
	if err != nil {
		return false, err
	}
	if !exists {
		return false, store.ErrNotFound
	}

	opPref, balPref, platKey, _, ledgerKey, headKey, accLedgerPref, outboxKey := redisKeys(rs)
	postings := []store.Posting{
		{Bucket: "cash.hot", DeltaPiconero: fmtSigned(amount)},
		{Bucket: "user.available", AccountID: &accountID, DeltaPiconero: fmtSigned(-amount)},
	}
	postingsJSON, _ := json.Marshal(postings)
	rowJSON, _ := json.Marshal(accLedgerRowTemplate{
		ID:                   uuid.NewString(),
		AccountID:            accountID,
		Kind:                 "deposit",
		AmountPiconero:       fmtSigned(amount),
		BalanceAfterPiconero: "__BALANCE_AFTER__",
		CreatedAt:            now,
		ReferenceID:          refID,
	})
	nowStr := now.UTC().Format(time.RFC3339Nano)
	keys := []string{opPref + opID, balPref + accountID, platKey, ledgerKey, headKey, accLedgerPref + accountID, outboxKey}
	hasCursor := cursorAddr != "" && cursorGen > 0
	if hasCursor {
		keys = append(keys, rs.KeyPrefix()+"wallet-cursor")
	}

	return runWithHeadRetry(ctx, rs, headKey, func(prevHead string) (any, error) {
		entry, err := newEntry(opID, "deposit", nil, nil, nil, refID, prevHead, now, postings)
		if err != nil {
			return nil, err
		}
		args := []any{
			amount.String(), opID, refID, nowStr, prevHead, entry.EntryHash, entry.LedgerID, string(postingsJSON), string(rowJSON),
		}
		if hasCursor {
			args = append(args, refID, cursorAddr, strconv.Itoa(cursorGen), strconv.FormatUint(cursorHeight, 10))
		}
		return rs.EvalFinancialScript(ctx, LuaDepositScript, true, keys, args...)
	})
}

func ExecReserve(ctx context.Context, st store.Store, opID, accountID, apiKeyID, reqID, attemptID string, amount types.Money, now time.Time) (bool, error) {
	return ExecReserveWithPrice(ctx, st, opID, accountID, apiKeyID, reqID, attemptID, "", amount, now)
}

func ExecReserveWithPrice(ctx context.Context, st store.Store, opID, accountID, apiKeyID, reqID, attemptID, priceVersion string, amount types.Money, now time.Time) (bool, error) {
	rs, ok := st.(*store.RedisStore)
	if !ok {
		var applied bool
		err := st.WithLock(func(tx *store.Tx) error {
			var e error
			applied, e = ReserveWithPrice(tx, opID, accountID, apiKeyID, reqID, attemptID, priceVersion, amount, now)
			return e
		})
		return applied, err
	}

	if amount < 0 || amount > MaxMoney {
		return false, ErrInvalidAmount
	}
	hasAPIKey := "0"
	hasKeyCap := "0"
	dailyCap := "0"
	acctDailyCap := DefaultAccountDailySpendCap.String()
	acc, err := rs.GetAccountRaw(ctx, accountID)
	if err != nil {
		return false, err
	}
	if acc.Frozen {
		return false, ErrAccountFrozen
	}
	if acc.DailySpendCapPiconero != nil {
		acctDailyCap = acc.DailySpendCapPiconero.String()
	}
	if apiKeyID != "" {
		k, kErr := rs.GetAPIKeyRaw(ctx, apiKeyID)
		if kErr == nil && k != nil {
			hasAPIKey = "1"
			if k.DailySpendCapPiconero != nil {
				hasKeyCap = "1"
				dailyCap = k.DailySpendCapPiconero.String()
			}
		} else if kErr != nil && !errors.Is(kErr, store.ErrNotFound) {
			return false, kErr
		}
	}

	opPref, balPref, _, keySpendPref, ledgerKey, headKey, _, outboxKey := redisKeys(rs)
	today := now.UTC().Format("2006-01-02")
	acctSpendKey := rs.KeyPrefix() + "spend:" + accountID + ":" + today
	keySpendKey := keySpendPref + "none:" + today
	if hasAPIKey == "1" {
		keySpendKey = keySpendPref + apiKeyID + ":" + today
	}
	postings := []store.Posting{
		{Bucket: "user.available", AccountID: &accountID, DeltaPiconero: fmtSigned(amount)},
		{Bucket: "user.reserved", AccountID: &accountID, DeltaPiconero: fmtSigned(-amount)},
	}
	postingsJSON, _ := json.Marshal(postings)
	nowStr := now.UTC().Format(time.RFC3339Nano)
	keys := []string{opPref + opID, balPref + accountID, keySpendKey, acctSpendKey, ledgerKey, headKey, outboxKey, rs.KeyPrefix() + "control:billing"}

	var pvPtr *string
	if priceVersion != "" {
		pv := priceVersion
		pvPtr = &pv
	}
	return runWithHeadRetry(ctx, rs, headKey, func(prevHead string) (any, error) {
		entry, err := newEntry(opID, "reserve", &reqID, &attemptID, pvPtr, reqID, prevHead, now, postings)
		if err != nil {
			return nil, err
		}
		return rs.EvalFinancialScript(ctx, LuaReserveScript, true, keys,
			amount.String(), opID, reqID, attemptID, nowStr, prevHead, entry.EntryHash, entry.LedgerID, string(postingsJSON), hasKeyCap, dailyCap, hasAPIKey, acctDailyCap, priceVersion)
	})
}

func ExecRefund(ctx context.Context, st store.Store, opID, accountID, apiKeyID, spendDay, reqID, attemptID string, amount types.Money, now time.Time) (bool, error) {
	return ExecRefundWithPrice(ctx, st, opID, accountID, apiKeyID, spendDay, reqID, attemptID, "", amount, now)
}

func ExecRefundWithPrice(ctx context.Context, st store.Store, opID, accountID, apiKeyID, spendDay, reqID, attemptID, priceVersion string, amount types.Money, now time.Time) (bool, error) {
	rs, ok := st.(*store.RedisStore)
	if !ok {
		var applied bool
		err := st.WithLock(func(tx *store.Tx) error {
			var e error
			applied, e = RefundWithKeyAndPrice(tx, opID, accountID, apiKeyID, spendDay, reqID, attemptID, priceVersion, amount, now)
			return e
		})
		return applied, err
	}

	if amount < 0 || amount > MaxMoney {
		return false, ErrInvalidAmount
	}
	accExists, err := rs.AccountExists(ctx, accountID)
	if err != nil {
		return false, err
	}
	if !accExists {
		return false, store.ErrNotFound
	}

	opPref, balPref, _, keySpendPref, ledgerKey, headKey, _, outboxKey := redisKeys(rs)
	if spendDay == "" {
		spendDay = now.UTC().Format("2006-01-02")
	}
	acctSpendKey := rs.KeyPrefix() + "spend:" + accountID + ":" + spendDay
	hasAPIKey := "0"
	keySpendKey := keySpendPref + "none:" + spendDay
	if apiKeyID != "" {
		hasAPIKey = "1"
		keySpendKey = keySpendPref + apiKeyID + ":" + spendDay
	}
	postings := []store.Posting{
		{Bucket: "user.reserved", AccountID: &accountID, DeltaPiconero: fmtSigned(amount)},
		{Bucket: "user.available", AccountID: &accountID, DeltaPiconero: fmtSigned(-amount)},
	}
	postingsJSON, _ := json.Marshal(postings)
	nowStr := now.UTC().Format(time.RFC3339Nano)
	keys := []string{opPref + opID, balPref + accountID, keySpendKey, acctSpendKey, ledgerKey, headKey, outboxKey, rs.KeyPrefix() + "req-terminal:" + reqID + ":" + attemptID}

	var pvPtr *string
	if priceVersion != "" {
		pv := priceVersion
		pvPtr = &pv
	}
	return runWithHeadRetry(ctx, rs, headKey, func(prevHead string) (any, error) {
		entry, err := newEntry(opID, "refund", &reqID, &attemptID, pvPtr, reqID, prevHead, now, postings)
		if err != nil {
			return nil, err
		}
		return rs.EvalFinancialScript(ctx, LuaRefundScript, true, keys,
			amount.String(), opID, reqID, attemptID, nowStr, prevHead, entry.EntryHash, entry.LedgerID, string(postingsJSON), hasAPIKey, priceVersion)
	})
}

func ExecSettle(ctx context.Context, st store.Store, opID, userAccountID, ownerAccountID, apiKeyID, spendDay, reqID, attemptID string, reserved, actualCost, ownerCredit types.Money, now time.Time) (bool, error) {
	return ExecSettleWithPrice(ctx, st, opID, userAccountID, ownerAccountID, apiKeyID, spendDay, reqID, attemptID, "", reserved, actualCost, ownerCredit, now)
}

func ExecSettleWithPrice(ctx context.Context, st store.Store, opID, userAccountID, ownerAccountID, apiKeyID, spendDay, reqID, attemptID, priceVersion string, reserved, actualCost, ownerCredit types.Money, now time.Time) (bool, error) {
	rs, ok := st.(*store.RedisStore)
	if !ok {
		var applied bool
		err := st.WithLock(func(tx *store.Tx) error {
			var e error
			applied, e = SettleForDayWithPrice(tx, opID, userAccountID, ownerAccountID, apiKeyID, spendDay, reqID, attemptID, priceVersion, reserved, actualCost, ownerCredit, now)
			return e
		})
		return applied, err
	}

	if reserved < 0 || reserved > MaxMoney || actualCost < 0 || actualCost > reserved || ownerCredit < 0 || ownerCredit > actualCost {
		return false, ErrInvalidAmount
	}
	userExists, err := rs.AccountExists(ctx, userAccountID)
	if err != nil {
		return false, err
	}
	ownerExists, err := rs.AccountExists(ctx, ownerAccountID)
	if err != nil {
		return false, err
	}
	if !userExists || !ownerExists {
		return false, store.ErrNotFound
	}

	refund := reserved - actualCost
	platformTake := actualCost - ownerCredit
	opPref, balPref, platKey, keySpendPref, ledgerKey, headKey, accLedgerPref, outboxKey := redisKeys(rs)
	if spendDay == "" {
		spendDay = now.UTC().Format("2006-01-02")
	}
	acctSpendKey := rs.KeyPrefix() + "spend:" + userAccountID + ":" + spendDay
	hasAPIKey := "0"
	keySpendKey := keySpendPref + "none:" + spendDay
	if apiKeyID != "" {
		hasAPIKey = "1"
		keySpendKey = keySpendPref + apiKeyID + ":" + spendDay
	}
	sameAccount := "0"
	if userAccountID == ownerAccountID {
		sameAccount = "1"
	}

	postings := []store.Posting{
		{Bucket: "user.reserved", AccountID: &userAccountID, DeltaPiconero: fmtSigned(reserved)},
		{Bucket: "user.available", AccountID: &userAccountID, DeltaPiconero: fmtSigned(-refund)},
		{Bucket: "owner.pending", AccountID: &ownerAccountID, DeltaPiconero: fmtSigned(-ownerCredit)},
		{Bucket: "equity", DeltaPiconero: fmtSigned(-platformTake)},
	}
	postingsJSON, _ := json.Marshal(postings)

	var userRowStr, ownerRowStr string
	if actualCost > 0 {
		b, _ := json.Marshal(accLedgerRowTemplate{
			ID:                   uuid.NewString(),
			AccountID:            userAccountID,
			Kind:                 "inference_charge",
			RequestID:            &reqID,
			AmountPiconero:       fmtSigned(-actualCost),
			BalanceAfterPiconero: "__BALANCE_AFTER__",
			CreatedAt:            now,
			ReferenceID:          reqID,
		})
		userRowStr = string(b)
	}
	if ownerCredit > 0 {
		b, _ := json.Marshal(accLedgerRowTemplate{
			ID:                   uuid.NewString(),
			AccountID:            ownerAccountID,
			Kind:                 "owner_earning",
			RequestID:            &reqID,
			AmountPiconero:       fmtSigned(ownerCredit),
			BalanceAfterPiconero: "__BALANCE_AFTER__",
			CreatedAt:            now,
			ReferenceID:          reqID,
		})
		ownerRowStr = string(b)
	}
	nowStr := now.UTC().Format(time.RFC3339Nano)
	keys := []string{
		opPref + opID,
		balPref + userAccountID,
		balPref + ownerAccountID,
		platKey,
		keySpendKey,
		acctSpendKey,
		ledgerKey,
		headKey,
		accLedgerPref + userAccountID,
		accLedgerPref + ownerAccountID,
		outboxKey,
		rs.KeyPrefix() + "req-terminal:" + reqID + ":" + attemptID,
	}

	var pvPtr *string
	if priceVersion != "" {
		pv := priceVersion
		pvPtr = &pv
	}
	return runWithHeadRetry(ctx, rs, headKey, func(prevHead string) (any, error) {
		entry, err := newEntry(opID, "settle", &reqID, &attemptID, pvPtr, reqID, prevHead, now, postings)
		if err != nil {
			return nil, err
		}
		return rs.EvalFinancialScript(ctx, LuaSettleScript, true, keys,
			reserved.String(), actualCost.String(), ownerCredit.String(), opID, reqID, attemptID, nowStr, prevHead, entry.EntryHash, entry.LedgerID, string(postingsJSON), userRowStr, ownerRowStr, hasAPIKey, sameAccount, priceVersion)
	})
}

func ExecMatureEarnings(ctx context.Context, st store.Store, opID, ownerAccountID string, amount types.Money, now time.Time) (bool, error) {
	rs, ok := st.(*store.RedisStore)
	if !ok {
		var applied bool
		err := st.WithLock(func(tx *store.Tx) error {
			var e error
			applied, e = MatureEarnings(tx, opID, ownerAccountID, amount, now)
			return e
		})
		return applied, err
	}

	if amount <= 0 || amount > MaxMoney {
		return false, ErrInvalidAmount
	}
	opPref, balPref, _, _, ledgerKey, headKey, _, outboxKey := redisKeys(rs)
	postings := []store.Posting{
		{Bucket: "owner.pending", AccountID: &ownerAccountID, DeltaPiconero: fmtSigned(amount)},
		{Bucket: "owner.available", AccountID: &ownerAccountID, DeltaPiconero: fmtSigned(-amount)},
	}
	postingsJSON, _ := json.Marshal(postings)
	nowStr := now.UTC().Format(time.RFC3339Nano)
	keys := []string{opPref + opID, balPref + ownerAccountID, ledgerKey, headKey, outboxKey}

	return runWithHeadRetry(ctx, rs, headKey, func(prevHead string) (any, error) {
		entry, err := newEntry(opID, "mature", nil, nil, nil, ownerAccountID, prevHead, now, postings)
		if err != nil {
			return nil, err
		}
		return rs.EvalFinancialScript(ctx, LuaMatureScript, true, keys,
			amount.String(), opID, ownerAccountID, nowStr, prevHead, entry.EntryHash, entry.LedgerID, string(postingsJSON))
	})
}

func ExecReservePayout(ctx context.Context, st store.Store, opID, ownerAccountID, payoutID string, amount types.Money, now time.Time) (bool, error) {
	rs, ok := st.(*store.RedisStore)
	if !ok {
		var applied bool
		err := st.WithLock(func(tx *store.Tx) error {
			var e error
			applied, e = ReservePayout(tx, opID, ownerAccountID, payoutID, amount, now)
			return e
		})
		return applied, err
	}

	if amount <= 0 || amount > MaxMoney {
		return false, ErrInvalidAmount
	}
	opPref, balPref, _, _, ledgerKey, headKey, _, outboxKey := redisKeys(rs)
	postings := []store.Posting{
		{Bucket: "owner.available", AccountID: &ownerAccountID, DeltaPiconero: fmtSigned(amount)},
		{Bucket: "owner.payout_reserved", AccountID: &ownerAccountID, DeltaPiconero: fmtSigned(-amount)},
	}
	postingsJSON, _ := json.Marshal(postings)
	nowStr := now.UTC().Format(time.RFC3339Nano)
	keys := []string{opPref + opID, balPref + ownerAccountID, ledgerKey, headKey, outboxKey}

	return runWithHeadRetry(ctx, rs, headKey, func(prevHead string) (any, error) {
		entry, err := newEntry(opID, "payout_reserve", nil, nil, nil, payoutID, prevHead, now, postings)
		if err != nil {
			return nil, err
		}
		return rs.EvalFinancialScript(ctx, LuaReservePayoutScript, true, keys,
			amount.String(), opID, payoutID, nowStr, prevHead, entry.EntryHash, entry.LedgerID, string(postingsJSON))
	})
}

func ExecBroadcastPayout(ctx context.Context, st store.Store, opID, ownerAccountID, payoutID string, amount, fee types.Money, now time.Time) (bool, error) {
	rs, ok := st.(*store.RedisStore)
	if !ok {
		var applied bool
		err := st.WithLock(func(tx *store.Tx) error {
			var e error
			applied, e = BroadcastPayout(tx, opID, ownerAccountID, payoutID, amount, fee, now)
			return e
		})
		return applied, err
	}

	if amount <= 0 || fee < 0 || amount > MaxMoney || fee > MaxMoney {
		return false, ErrInvalidAmount
	}
	totalOut, err := addMoney(amount, fee)
	if err != nil {
		return false, err
	}
	opPref, balPref, platKey, _, ledgerKey, headKey, _, outboxKey := redisKeys(rs)
	postings := []store.Posting{
		{Bucket: "owner.payout_reserved", AccountID: &ownerAccountID, DeltaPiconero: fmtSigned(amount)},
		{Bucket: "cash.hot", DeltaPiconero: fmtSigned(-totalOut)},
		{Bucket: "network_fee_expense", DeltaPiconero: fmtSigned(fee)},
	}
	postingsJSON, _ := json.Marshal(postings)
	nowStr := now.UTC().Format(time.RFC3339Nano)
	keys := []string{opPref + opID, balPref + ownerAccountID, platKey, ledgerKey, headKey, outboxKey}

	return runWithHeadRetry(ctx, rs, headKey, func(prevHead string) (any, error) {
		entry, err := newEntry(opID, "payout_broadcast", nil, nil, nil, payoutID, prevHead, now, postings)
		if err != nil {
			return nil, err
		}
		return rs.EvalFinancialScript(ctx, LuaBroadcastPayoutScript, true, keys,
			amount.String(), fee.String(), opID, payoutID, nowStr, prevHead, entry.EntryHash, entry.LedgerID, string(postingsJSON))
	})
}

func parseMoneyField(m map[string]string, field string) (types.Money, error) {
	v, ok := m[field]
	if !ok || v == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, err
	}
	return types.Money(n), nil
}

func GetBalance(ctx context.Context, st store.Store, accountID string) (types.Balance, error) {
	rs, ok := st.(*store.RedisStore)
	if !ok {
		var bal types.Balance
		err := st.WithReadLock(func(tx *store.Tx) error {
			acc, exists := tx.Accounts[accountID]
			if !exists {
				return store.ErrNotFound
			}
			bal = types.Balance{
				AvailablePiconero:         types.ContractMoney(acc.AvailablePiconero),
				ReservedPiconero:          types.ContractMoney(acc.ReservedPiconero),
				EarningsPendingPiconero:   types.ContractMoney(acc.EarningsPendingPiconero),
				EarningsAvailablePiconero: types.ContractMoney(acc.EarningsAvailablePiconero),
				PayoutReservedPiconero:    types.ContractMoney(acc.PayoutReservedPiconero),
				Currency:                  "XMR",
				UpdatedAt:                 types.FormatTS(acc.BalanceUpdatedAt),
			}
			return nil
		})
		return bal, err
	}

	_, balPref, _, _, _, _, _, _ := redisKeys(rs)
	fields, err := rs.Client().HGetAll(ctx, balPref+accountID).Result()
	if err != nil {
		return types.Balance{}, err
	}
	avail, err := parseMoneyField(fields, "available")
	if err != nil {
		return types.Balance{}, err
	}
	res, err := parseMoneyField(fields, "reserved")
	if err != nil {
		return types.Balance{}, err
	}
	pend, err := parseMoneyField(fields, "earnings_pending")
	if err != nil {
		return types.Balance{}, err
	}
	earnAvail, err := parseMoneyField(fields, "earnings_available")
	if err != nil {
		return types.Balance{}, err
	}
	payRes, err := parseMoneyField(fields, "payout_reserved")
	if err != nil {
		return types.Balance{}, err
	}
	upd := fields["updated_at"]
	if upd == "" {
		upd = types.FormatTS(rs.Now())
	} else if t, err := time.Parse(time.RFC3339Nano, upd); err == nil {
		upd = types.FormatTS(t)
	}
	return types.Balance{
		AvailablePiconero:         types.ContractMoney(avail),
		ReservedPiconero:          types.ContractMoney(res),
		EarningsPendingPiconero:   types.ContractMoney(pend),
		EarningsAvailablePiconero: types.ContractMoney(earnAvail),
		PayoutReservedPiconero:    types.ContractMoney(payRes),
		Currency:                  "XMR",
		UpdatedAt:                 upd,
	}, nil
}

func GetAccountLedger(ctx context.Context, st store.Store, accountID string) ([]store.AccountLedgerRow, error) {
	rs, ok := st.(*store.RedisStore)
	if !ok {
		var rows []store.AccountLedgerRow
		err := st.WithReadLock(func(tx *store.Tx) error {
			for i := len(tx.AccountLedger) - 1; i >= 0; i-- {
				if tx.AccountLedger[i].AccountID == accountID {
					rows = append(rows, tx.AccountLedger[i])
				}
			}
			return nil
		})
		return rows, err
	}

	_, _, _, _, _, _, accLedgerPref, _ := redisKeys(rs)
	const pageSize = int64(500)
	key := accLedgerPref + accountID
	var rawRows []string
	for start := int64(0); ; start += pageSize {
		chunk, err := rs.Client().LRange(ctx, key, start, start+pageSize-1).Result()
		if err != nil {
			return nil, err
		}
		rawRows = append(rawRows, chunk...)
		if int64(len(chunk)) < pageSize {
			break
		}
	}
	out := make([]store.AccountLedgerRow, 0, len(rawRows))
	for i := len(rawRows) - 1; i >= 0; i-- {
		var row store.AccountLedgerRow
		if err := json.Unmarshal([]byte(rawRows[i]), &row); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, nil
}

func ExecReconcile(ctx context.Context, st store.Store) (liabilitiesPlusEquity types.Money, cashHotPlusFees types.Money, balanced bool, err error) {
	rs, ok := st.(*store.RedisStore)
	if !ok {
		var l, c types.Money
		var b bool
		err := st.WithReadLock(func(tx *store.Tx) error {
			l, c, b = Reconcile(tx)
			return nil
		})
		return l, c, b, err
	}

	_, balPref, platKey, _, _, _, _, _ := redisKeys(rs)
	res, err := rs.EvalFinancialScript(ctx, LuaReconcileScript, false, []string{platKey}, balPref)
	if err != nil {
		return 0, 0, false, err
	}
	code, msg, extra, parseErr := parseScriptResult(res)
	if parseErr != nil {
		return 0, 0, false, parseErr
	}
	if code < 0 {
		latchBillingClosed(rs, "corrupt_ledger")
		if extra != "" {
			return 0, 0, false, fmt.Errorf("%w: %s (%s)", ErrCorruptLedger, msg, extra)
		}
		return 0, 0, false, fmt.Errorf("%w: %s", ErrCorruptLedger, msg)
	}
	total, err := types.ParseMoney(msg)
	if err != nil {
		return 0, 0, false, fmt.Errorf("%w: invalid reconcile liabilities %q: %v", ErrCorruptLedger, msg, err)
	}
	assetsAndExp, err := types.ParseMoney(extra)
	if err != nil {
		return 0, 0, false, fmt.Errorf("%w: invalid reconcile assets %q: %v", ErrCorruptLedger, extra, err)
	}
	return total, assetsAndExp, code == 1, nil
}

type PlatformBalances struct {
	Equity              types.Money
	CashHot             types.Money
	CashCold            types.Money
	CashInTransit       types.Money
	NetworkFeeExpense   types.Money
	VerificationExpense types.Money
	ChainLossExpense    types.Money
}

func GetPlatformBalances(ctx context.Context, st store.Store) (PlatformBalances, error) {
	if rs, ok := st.(*store.RedisStore); ok && rs != nil {
		_, _, platKey, _, _, _, _, _ := redisKeys(rs)
		f, err := rs.Client().HGetAll(ctx, platKey).Result()
		if err != nil && !errors.Is(err, redis.Nil) {
			return PlatformBalances{}, err
		}
		var out PlatformBalances
		var pErr error
		if out.Equity, pErr = parseMoneyField(f, "equity"); pErr != nil {
			return PlatformBalances{}, pErr
		}
		if out.CashHot, pErr = parseMoneyField(f, "cash_hot"); pErr != nil {
			return PlatformBalances{}, pErr
		}
		if out.CashCold, pErr = parseMoneyField(f, "cash_cold"); pErr != nil {
			return PlatformBalances{}, pErr
		}
		if out.CashInTransit, pErr = parseMoneyField(f, "cash_in_transit"); pErr != nil {
			return PlatformBalances{}, pErr
		}
		if out.NetworkFeeExpense, pErr = parseMoneyField(f, "network_fee_expense"); pErr != nil {
			return PlatformBalances{}, pErr
		}
		if out.VerificationExpense, pErr = parseMoneyField(f, "verification_expense"); pErr != nil {
			return PlatformBalances{}, pErr
		}
		if out.ChainLossExpense, pErr = parseMoneyField(f, "chain_loss_expense"); pErr != nil {
			return PlatformBalances{}, pErr
		}
		return out, nil
	}
	var out PlatformBalances
	err := st.WithReadLock(func(tx *store.Tx) error {
		out = PlatformBalances{
			Equity:              tx.PlatformEquity,
			CashHot:             tx.CashHot,
			CashCold:            tx.CashCold,
			CashInTransit:       tx.CashInTransit,
			NetworkFeeExpense:   tx.NetworkFeeExpense,
			VerificationExpense: tx.VerificationExpense,
			ChainLossExpense:    tx.ChainLossExpense,
		}
		return nil
	})
	return out, err
}

func ExecPayShadow(ctx context.Context, st store.Store, opID, ownerAccountID, refID string, amount types.Money, now time.Time) (bool, error) {
	rs, ok := st.(*store.RedisStore)
	if !ok {
		var applied bool
		err := st.WithLock(func(tx *store.Tx) error {
			var e error
			applied, e = PayShadow(tx, opID, ownerAccountID, refID, amount, now)
			return e
		})
		return applied, err
	}
	if amount <= 0 || amount > MaxMoney {
		return false, ErrInvalidAmount
	}
	exists, err := rs.AccountExists(ctx, ownerAccountID)
	if err != nil {
		return false, err
	}
	if !exists {
		return false, store.ErrNotFound
	}
	opPref, balPref, platKey, _, ledgerKey, headKey, _, outboxKey := redisKeys(rs)
	postings := []store.Posting{
		{Bucket: "verification_expense", DeltaPiconero: fmtSigned(amount)},
		{Bucket: "owner.pending", AccountID: &ownerAccountID, DeltaPiconero: fmtSigned(-amount)},
	}
	postingsJSON, _ := json.Marshal(postings)
	nowStr := now.UTC().Format(time.RFC3339Nano)
	keys := []string{opPref + opID, balPref + ownerAccountID, platKey, ledgerKey, headKey, outboxKey}
	return runWithHeadRetry(ctx, rs, headKey, func(prevHead string) (any, error) {
		entry, err := newEntry(opID, "shadow_pay", nil, nil, nil, refID, prevHead, now, postings)
		if err != nil {
			return nil, err
		}
		return rs.EvalFinancialScript(ctx, LuaPayShadowScript, true, keys,
			amount.String(), opID, refID, nowStr, prevHead, entry.EntryHash, entry.LedgerID, string(postingsJSON))
	})
}

// ExecPayShadowWithBudget pays verified A19 shadow work while atomically enforcing
// the seed + floor(equity/20) budget cap and optional daily cap in Lua (MESH-H5).
func ExecPayShadowWithBudget(ctx context.Context, st store.Store, opID, ownerAccountID, refID string, amount, seedBudget, dailyCap types.Money, now time.Time) (bool, error) {
	rs, ok := st.(*store.RedisStore)
	if !ok {
		var applied bool
		err := st.WithLock(func(tx *store.Tx) error {
			var e error
			applied, e = PayShadowWithBudget(tx, opID, ownerAccountID, refID, amount, seedBudget, now)
			return e
		})
		return applied, err
	}
	if amount <= 0 || amount > MaxMoney || seedBudget < 0 || seedBudget > MaxMoney || dailyCap < 0 || dailyCap > MaxMoney {
		return false, ErrInvalidAmount
	}
	exists, err := rs.AccountExists(ctx, ownerAccountID)
	if err != nil {
		return false, err
	}
	if !exists {
		return false, store.ErrNotFound
	}
	opPref, balPref, platKey, _, ledgerKey, headKey, _, outboxKey := redisKeys(rs)
	postings := []store.Posting{
		{Bucket: "verification_expense", DeltaPiconero: fmtSigned(amount)},
		{Bucket: "owner.pending", AccountID: &ownerAccountID, DeltaPiconero: fmtSigned(-amount)},
	}
	postingsJSON, _ := json.Marshal(postings)
	nowStr := now.UTC().Format(time.RFC3339Nano)
	today := now.UTC().Format("2006-01-02")
	dailyBudgetKey := rs.KeyPrefix() + "verif-budget:" + today
	keys := []string{opPref + opID, balPref + ownerAccountID, platKey, ledgerKey, headKey, outboxKey, dailyBudgetKey}
	return runWithHeadRetry(ctx, rs, headKey, func(prevHead string) (any, error) {
		entry, err := newEntry(opID, "shadow_pay", nil, nil, nil, refID, prevHead, now, postings)
		if err != nil {
			return nil, err
		}
		return rs.EvalFinancialScript(ctx, LuaPayShadowScript, true, keys,
			amount.String(), opID, refID, nowStr, prevHead, entry.EntryHash, entry.LedgerID, string(postingsJSON), seedBudget.String(), dailyCap.String())
	})
}

// ExecHoldEarningsUpTo atomically moves min(requestedAmount, owner.earnings_available)
// from earnings_available to earnings_pending (MESH-H3).
func ExecHoldEarningsUpTo(ctx context.Context, st store.Store, opID, ownerAccountID, refID string, requestedAmount types.Money, now time.Time) (applied bool, heldAmount types.Money, err error) {
	rs, ok := st.(*store.RedisStore)
	if !ok {
		err = st.WithLock(func(tx *store.Tx) error {
			var e error
			applied, heldAmount, e = HoldEarningsUpTo(tx, opID, ownerAccountID, refID, requestedAmount, now)
			return e
		})
		return applied, heldAmount, err
	}
	if requestedAmount <= 0 || requestedAmount > MaxMoney {
		return false, 0, ErrInvalidAmount
	}
	opPref, balPref, _, _, ledgerKey, headKey, _, outboxKey := redisKeys(rs)
	nowStr := now.UTC().Format(time.RFC3339Nano)
	keys := []string{opPref + opID, balPref + ownerAccountID, ledgerKey, headKey, outboxKey}

	head, err := getRedisHead(ctx, rs, headKey)
	if err != nil {
		return false, 0, err
	}
	attemptAmt := requestedAmount
	for i := 0; i < maxLedgerHeadRetries; i++ {
		postings := []store.Posting{
			{Bucket: "owner.available", AccountID: &ownerAccountID, DeltaPiconero: fmtSigned(attemptAmt)},
			{Bucket: "owner.pending", AccountID: &ownerAccountID, DeltaPiconero: fmtSigned(-attemptAmt)},
		}
		postingsJSON, _ := json.Marshal(postings)
		entry, eErr := newEntry(opID, "earnings_hold", nil, nil, nil, refID, head, now, postings)
		if eErr != nil {
			return false, 0, eErr
		}
		res, execErr := rs.EvalFinancialScript(ctx, LuaHoldEarningsScript, true, keys,
			attemptAmt.String(), opID, refID, nowStr, head, entry.EntryHash, entry.LedgerID, string(postingsJSON), "1")
		if execErr != nil {
			if errors.Is(execErr, store.ErrStorageDurability) {
				latchBillingClosed(rs, "waitaof_failure")
			}
			return false, 0, execErr
		}
		code, msg, extra, parseErr := parseScriptResult(res)
		if parseErr != nil {
			return false, 0, parseErr
		}
		switch code {
		case 1:
			amt := attemptAmt
			if extra != "" {
				if parsed, pErr := types.ParseMoney(extra); pErr == nil {
					amt = parsed
				}
			}
			return true, amt, nil
		case 0:
			if msg == "idempotent" && extra != "" {
				if parsed, pErr := types.ParseMoney(extra); pErr == nil {
					return false, parsed, nil
				}
			}
			return false, 0, nil
		case -2:
			if msg == "clamp_amount" && extra != "" {
				clamped, pErr := types.ParseMoney(extra)
				if pErr != nil || clamped <= 0 {
					return false, 0, nil
				}
				attemptAmt = clamped
				continue
			}
			if extra != "" {
				head = extra
			} else {
				head, err = getRedisHead(ctx, rs, headKey)
				if err != nil {
					return false, 0, err
				}
			}
			continue
		case -3:
			latchBillingClosed(rs, "corrupt_ledger")
			return false, 0, mapLuaError(msg)
		default:
			return false, 0, mapLuaError(msg)
		}
	}
	return false, 0, fmt.Errorf("%w: ledger head retry budget exhausted", store.ErrConflict)
}

func ExecHoldEarnings(ctx context.Context, st store.Store, opID, ownerAccountID, refID string, amount types.Money, now time.Time) (bool, error) {
	rs, ok := st.(*store.RedisStore)
	if !ok {
		var applied bool
		err := st.WithLock(func(tx *store.Tx) error {
			var e error
			applied, e = HoldEarnings(tx, opID, ownerAccountID, refID, amount, now)
			return e
		})
		return applied, err
	}
	if amount <= 0 || amount > MaxMoney {
		return false, ErrInvalidAmount
	}
	opPref, balPref, _, _, ledgerKey, headKey, _, outboxKey := redisKeys(rs)
	postings := []store.Posting{
		{Bucket: "owner.available", AccountID: &ownerAccountID, DeltaPiconero: fmtSigned(amount)},
		{Bucket: "owner.pending", AccountID: &ownerAccountID, DeltaPiconero: fmtSigned(-amount)},
	}
	postingsJSON, _ := json.Marshal(postings)
	nowStr := now.UTC().Format(time.RFC3339Nano)
	keys := []string{opPref + opID, balPref + ownerAccountID, ledgerKey, headKey, outboxKey}
	return runWithHeadRetry(ctx, rs, headKey, func(prevHead string) (any, error) {
		entry, err := newEntry(opID, "earnings_hold", nil, nil, nil, refID, prevHead, now, postings)
		if err != nil {
			return nil, err
		}
		return rs.EvalFinancialScript(ctx, LuaHoldEarningsScript, true, keys,
			amount.String(), opID, refID, nowStr, prevHead, entry.EntryHash, entry.LedgerID, string(postingsJSON))
	})
}

func ExecCancelPayoutReserve(ctx context.Context, st store.Store, opID, ownerAccountID, payoutID string, amount types.Money, now time.Time) (bool, error) {
	rs, ok := st.(*store.RedisStore)
	if !ok {
		var applied bool
		err := st.WithLock(func(tx *store.Tx) error {
			var e error
			applied, e = CancelPayoutReserve(tx, opID, ownerAccountID, payoutID, amount, now)
			return e
		})
		return applied, err
	}
	if amount <= 0 || amount > MaxMoney {
		return false, ErrInvalidAmount
	}
	opPref, balPref, _, _, ledgerKey, headKey, _, outboxKey := redisKeys(rs)
	postings := []store.Posting{
		{Bucket: "owner.payout_reserved", AccountID: &ownerAccountID, DeltaPiconero: fmtSigned(amount)},
		{Bucket: "owner.available", AccountID: &ownerAccountID, DeltaPiconero: fmtSigned(-amount)},
	}
	postingsJSON, _ := json.Marshal(postings)
	nowStr := now.UTC().Format(time.RFC3339Nano)
	keys := []string{opPref + opID, balPref + ownerAccountID, ledgerKey, headKey, outboxKey}
	return runWithHeadRetry(ctx, rs, headKey, func(prevHead string) (any, error) {
		entry, err := newEntry(opID, "payout_cancel", nil, nil, nil, payoutID, prevHead, now, postings)
		if err != nil {
			return nil, err
		}
		return rs.EvalFinancialScript(ctx, LuaCancelPayoutReserveScript, true, keys,
			amount.String(), opID, payoutID, nowStr, prevHead, entry.EntryHash, entry.LedgerID, string(postingsJSON))
	})
}

func ExecReorgReversal(ctx context.Context, st store.Store, opID, accountID, refID string, depositD types.Money, now time.Time) (applied bool, deficit types.Money, err error) {
	return ExecReorgReversalWithCursor(ctx, st, opID, accountID, refID, depositD, now, "", 0)
}

// ExecReorgReversalWithCursor atomically reverses depositD and, when cursorAddr != "" and cursorGen > 0,
// updates the wallet-cursor checkpoint (txid, addr, gen) in the same Lua script (PAY-H4).
func ExecReorgReversalWithCursor(ctx context.Context, st store.Store, opID, accountID, refID string, depositD types.Money, now time.Time, cursorAddr string, cursorGen int) (applied bool, deficit types.Money, err error) {
	rs, ok := st.(*store.RedisStore)
	if !ok {
		err = st.WithLock(func(tx *store.Tx) error {
			var e error
			applied, deficit, e = ReorgReversal(tx, opID, accountID, refID, depositD, now)
			if e != nil {
				return e
			}
			if applied && cursorAddr != "" && cursorGen > 0 {
				var cp store.WalletCursor
				if tx.WalletCursor != nil {
					cp = *tx.WalletCursor
				}
				cp.CumulativeCredits = make(map[string]types.Money)
				if tx.WalletCursor != nil {
					for k, v := range tx.WalletCursor.CumulativeCredits {
						cp.CumulativeCredits[k] = v
					}
				}
				cp.CreditGeneration = make(map[string]int)
				if tx.WalletCursor != nil {
					for k, v := range tx.WalletCursor.CreditGeneration {
						cp.CreditGeneration[k] = v
					}
				}
				cp.TxHeights = make(map[string]uint64)
				if tx.WalletCursor != nil {
					for k, v := range tx.WalletCursor.TxHeights {
						cp.TxHeights[k] = v
					}
				}
				ck := refID + ":" + cursorAddr
				if cp.CumulativeCredits[ck] >= depositD {
					cp.CumulativeCredits[ck] -= depositD
				} else {
					cp.CumulativeCredits[ck] = 0
				}
				cp.CreditGeneration[ck] = cursorGen
				tx.WalletCursor = &cp
			}
			return nil
		})
		return applied, deficit, err
	}
	if depositD <= 0 || depositD > MaxMoney {
		return false, 0, ErrInvalidAmount
	}
	exists, err := rs.AccountExists(ctx, accountID)
	if err != nil {
		return false, 0, err
	}
	if !exists {
		return false, 0, store.ErrNotFound
	}

	opPref, balPref, platKey, _, ledgerKey, headKey, _, outboxKey := redisKeys(rs)
	nowStr := now.UTC().Format(time.RFC3339Nano)
	keys := []string{opPref + opID, balPref + accountID, platKey, ledgerKey, headKey, outboxKey}
	hasCursor := cursorAddr != "" && cursorGen > 0
	if hasCursor {
		keys = append(keys, rs.KeyPrefix()+"wallet-cursor")
	}

	var debitA types.Money
	applied, err = runWithHeadRetry(ctx, rs, headKey, func(prevHead string) (any, error) {
		// Recompute debitA and deficit on every CAS attempt against fresh Redis available balance.
		bal, bErr := GetBalance(ctx, rs, accountID)
		if bErr != nil {
			return nil, bErr
		}
		curAvail, pErr := types.ParseMoney(string(bal.AvailablePiconero))
		if pErr != nil {
			return nil, pErr
		}
		debitA = depositD
		if curAvail < depositD {
			debitA = curAvail
		}
		deficit = depositD - debitA
		postings := []store.Posting{
			{Bucket: "cash.hot", DeltaPiconero: fmtSigned(-depositD)},
			{Bucket: "user.available", AccountID: &accountID, DeltaPiconero: fmtSigned(debitA)},
			{Bucket: "chain_loss_expense", DeltaPiconero: fmtSigned(deficit)},
		}
		postingsJSON, _ := json.Marshal(postings)
		entry, eErr := newEntry(opID, "reorg_reversal", nil, nil, nil, refID, prevHead, now, postings)
		if eErr != nil {
			return nil, eErr
		}
		args := []any{
			depositD.String(), debitA.String(), deficit.String(), opID, refID, nowStr, prevHead, entry.EntryHash, entry.LedgerID, string(postingsJSON),
		}
		if hasCursor {
			args = append(args, refID, cursorAddr, strconv.Itoa(cursorGen))
		}
		return rs.EvalFinancialScript(ctx, LuaReorgReversalScript, true, keys, args...)
	})
	if err != nil {
		return false, 0, err
	}
	if applied && deficit > 0 {
		_ = st.WithLock(func(tx *store.Tx) error {
			if acc, ok := tx.Accounts[accountID]; ok {
				acc.Frozen = true
				r := "chain_reorg_deficit"
				acc.FrozenReason = &r
			}
			return nil
		})
	}
	return applied, deficit, nil
}
