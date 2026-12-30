package ledger

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/types"
)

const (
	MaxMoney                    types.Money = 9_000_000_000_000_000_000
	DefaultAccountDailySpendCap types.Money = 1_000_000_000_000
)

var (
	ErrInsufficientFunds    = errors.New("insufficient_funds")
	ErrInsufficientCashHot  = errors.New("insufficient_cash_hot")
	ErrSpendCapExceeded     = errors.New("spend_cap_exceeded")
	ErrAccountFrozen        = errors.New("account_frozen")
	ErrOverflow             = errors.New("arithmetic overflow")
	ErrAlreadyTerminal      = errors.New("already_terminal")
	ErrBillingCircuitClosed = errors.New("billing_circuit_closed")
	ErrCorruptLedger        = errors.New("corrupt_ledger")
	ErrInvalidAmount        = errors.New("invalid amount")
	ErrBudgetExhausted      = errors.New("a19 verification budget exhausted")
)

func addMoney(a, b types.Money) (types.Money, error) {
	if a < 0 || b < 0 || a > MaxMoney || b > MaxMoney {
		return 0, ErrInvalidAmount
	}
	if a > MaxMoney-b {
		return 0, ErrOverflow
	}
	return a + b, nil
}

func subMoney(a, b types.Money) (types.Money, error) {
	if a < 0 || b < 0 || a > MaxMoney || b > MaxMoney {
		return 0, ErrInvalidAmount
	}
	if a < b {
		return 0, ErrInsufficientFunds
	}
	return a - b, nil
}

func CeilDivMul(tokens int, ratePer1M types.Money) (types.Money, error) {
	if tokens < 0 || ratePer1M < 0 || ratePer1M > MaxMoney {
		return 0, ErrInvalidAmount
	}
	if tokens == 0 || ratePer1M == 0 {
		return 0, nil
	}
	prod := new(big.Int).Mul(big.NewInt(int64(tokens)), big.NewInt(int64(ratePer1M)))
	prod.Add(prod, big.NewInt(999999))
	prod.Div(prod, big.NewInt(1000000))
	if !prod.IsInt64() {
		return 0, ErrOverflow
	}
	res := types.Money(prod.Int64())
	if res > MaxMoney {
		return 0, ErrOverflow
	}
	return res, nil
}

func ComputeReservation(inputTokens, maxOutputTokens int, ri, ro types.Money) (inputCost, reservation types.Money, err error) {
	inputCost, err = CeilDivMul(inputTokens, ri)
	if err != nil {
		return 0, 0, err
	}
	maxOutCost, err := CeilDivMul(maxOutputTokens, ro)
	if err != nil {
		return 0, 0, err
	}
	total, err := addMoney(inputCost, maxOutCost)
	if err != nil {
		return 0, 0, err
	}
	return inputCost, total, nil
}

func ComputeSettlement(inputTokens, outputTokens int, ri, ro types.Money, ownerShareBPS int) (actualCost, ownerCredit, platformTake types.Money, err error) {
	inCost, err := CeilDivMul(inputTokens, ri)
	if err != nil {
		return 0, 0, 0, err
	}
	outCost, err := CeilDivMul(outputTokens, ro)
	if err != nil {
		return 0, 0, 0, err
	}
	actualCost, err = addMoney(inCost, outCost)
	if err != nil {
		return 0, 0, 0, err
	}
	if ownerShareBPS < 0 || ownerShareBPS > 10000 {
		return 0, 0, 0, ErrInvalidAmount
	}
	// actualCost <= MaxMoney (9e18); 9e18 * 10000 overflows int64, so split via quotient/remainder.
	q := int64(actualCost) / 10000
	rem := int64(actualCost) % 10000
	ownerCredit = types.Money(q*int64(ownerShareBPS) + (rem*int64(ownerShareBPS))/10000)
	platformTake = actualCost - ownerCredit
	return actualCost, ownerCredit, platformTake, nil
}

func verifyEntryHashAndPostings(entry store.LedgerEntry) error {
	if len(entry.Postings) == 0 {
		return fmt.Errorf("%w: entry %s has no postings", ErrCorruptLedger, entry.LedgerID)
	}
	sum := new(big.Int)
	val := new(big.Int)
	for _, p := range entry.Postings {
		if _, ok := val.SetString(p.DeltaPiconero, 10); !ok {
			return fmt.Errorf("%w: entry %s invalid posting delta %q", ErrCorruptLedger, entry.LedgerID, p.DeltaPiconero)
		}
		sum.Add(sum, val)
	}
	if sum.Sign() != 0 {
		return fmt.Errorf("%w: entry %s postings unbalanced (sum=%s)", ErrCorruptLedger, entry.LedgerID, sum.String())
	}
	if entry.EntryHash == "" {
		return fmt.Errorf("%w: entry %s has empty entry_hash", ErrCorruptLedger, entry.LedgerID)
	}
	expectedHash := entry.EntryHash
	cp := entry
	cp.EntryHash = ""
	cp.CreatedAt = entry.CreatedAt.UTC()
	if cp.PreviousHash == "" {
		cp.PreviousHash = genesisHash
	}
	canonical, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	h := sha256.Sum256(canonical)
	gotHash := hex.EncodeToString(h[:])
	if gotHash != expectedHash {
		return fmt.Errorf("%w: entry %s hash mismatch (got=%s want=%s)", ErrCorruptLedger, entry.LedgerID, expectedHash, gotHash)
	}
	return nil
}

func newEntry(opID, kind string, reqID, attemptID, priceVer *string, refID, prevHash string, now time.Time, postings []store.Posting) (store.LedgerEntry, error) {
	var sum int64
	for _, p := range postings {
		v, err := strconv.ParseInt(p.DeltaPiconero, 10, 64)
		if err != nil {
			return store.LedgerEntry{}, err
		}
		if (v > 0 && sum > math.MaxInt64-v) || (v < 0 && sum < math.MinInt64-v) {
			return store.LedgerEntry{}, ErrOverflow
		}
		sum += v
	}
	if sum != 0 {
		return store.LedgerEntry{}, fmt.Errorf("unbalanced postings: sum=%d", sum)
	}
	if prevHash == "" {
		prevHash = "0000000000000000000000000000000000000000000000000000000000000000"
	}
	entry := store.LedgerEntry{
		LedgerID:     uuid.NewString(),
		OperationID:  opID,
		Kind:         kind,
		RequestID:    reqID,
		AttemptID:    attemptID,
		PriceVersion: priceVer,
		CreatedAt:    now.UTC(),
		Postings:     postings,
		ReferenceID:  refID,
		PreviousHash: prevHash,
	}
	canonical, err := json.Marshal(entry)
	if err != nil {
		return store.LedgerEntry{}, err
	}
	h := sha256.Sum256(canonical)
	entry.EntryHash = hex.EncodeToString(h[:])
	return entry, nil
}

func appendEntry(tx *store.Tx, opID, kind string, reqID, attemptID, priceVer *string, refID string, now time.Time, postings []store.Posting) error {
	prevHash := "0000000000000000000000000000000000000000000000000000000000000000"
	if n := len(tx.Ledger); n > 0 {
		prevHash = tx.Ledger[n-1].EntryHash
	}
	entry, err := newEntry(opID, kind, reqID, attemptID, priceVer, refID, prevHash, now, postings)
	if err != nil {
		return err
	}
	tx.Ledger = append(tx.Ledger, entry)
	return nil
}

func fmtSigned(v types.Money) string {
	return strconv.FormatInt(int64(v), 10)
}

func Deposit(tx *store.Tx, opID, accountID, refID string, amount types.Money, now time.Time) (bool, error) {
	if t, ok := tx.Tombstones[opID]; ok {
		return false, mapTombstoneErr(t)
	}
	if amount <= 0 || amount > MaxMoney {
		return false, ErrInvalidAmount
	}
	acc, ok := tx.Accounts[accountID]
	if !ok {
		return false, store.ErrNotFound
	}
	newAvail, err := addMoney(acc.AvailablePiconero, amount)
	if err != nil {
		return false, err
	}
	newCash, err := addMoney(tx.CashHot, amount)
	if err != nil {
		return false, err
	}

	postings := []store.Posting{
		{Bucket: "cash.hot", DeltaPiconero: fmtSigned(amount)},
		{Bucket: "user.available", AccountID: &accountID, DeltaPiconero: fmtSigned(-amount)},
	}
	if err := appendEntry(tx, opID, "deposit", nil, nil, nil, refID, now, postings); err != nil {
		return false, err
	}
	acc.AvailablePiconero = newAvail
	acc.BalanceUpdatedAt = now
	tx.CashHot = newCash

	tx.AccountLedger = append(tx.AccountLedger, store.AccountLedgerRow{
		ID:                   uuid.NewString(),
		AccountID:            accountID,
		Kind:                 "deposit",
		AmountPiconero:       fmtSigned(amount),
		BalanceAfterPiconero: acc.AvailablePiconero,
		CreatedAt:            now,
		ReferenceID:          refID,
	})
	tx.Tombstones[opID] = &store.OperationTombstone{OperationID: opID, Kind: "deposit", Success: true, Amount: amount, CreatedAt: now}
	store.EmitEventLocked(tx, accountID, "billing", accountID)
	return true, nil
}

func Reserve(tx *store.Tx, opID, accountID, apiKeyID, reqID, attemptID string, amount types.Money, now time.Time) (bool, error) {
	return ReserveWithPrice(tx, opID, accountID, apiKeyID, reqID, attemptID, "", amount, now)
}

func ReserveWithPrice(tx *store.Tx, opID, accountID, apiKeyID, reqID, attemptID, priceVersion string, amount types.Money, now time.Time) (bool, error) {
	if t, ok := tx.Tombstones[opID]; ok {
		return false, mapTombstoneErr(t)
	}
	if store.IsControlClosed(tx.Controls["billing"]) {
		return false, ErrBillingCircuitClosed
	}
	if amount < 0 || amount > MaxMoney {
		return false, ErrInvalidAmount
	}
	acc, ok := tx.Accounts[accountID]
	if !ok {
		return false, store.ErrNotFound
	}
	if acc.Frozen {
		return false, ErrAccountFrozen
	}
	newAvail, err := subMoney(acc.AvailablePiconero, amount)
	if err != nil {
		return false, ErrInsufficientFunds
	}
	newRes, err := addMoney(acc.ReservedPiconero, amount)
	if err != nil {
		return false, err
	}
	today := now.UTC().Format("2006-01-02")
	acctCap := DefaultAccountDailySpendCap
	if acc.DailySpendCapPiconero != nil {
		acctCap = *acc.DailySpendCapPiconero
	}
	acctSpent := acc.DailySpentPiconero
	if acc.DailySpentDate != today {
		acctSpent = 0
	}
	newAcctSpent, err := addMoney(acctSpent, amount)
	if err != nil {
		return false, err
	}
	if newAcctSpent > acctCap {
		return false, ErrSpendCapExceeded
	}
	var keyRec *store.APIKeyRecord
	var newKeySpent types.Money
	if apiKeyID != "" {
		if k, exists := tx.APIKeys[apiKeyID]; exists {
			keyRec = k
			spent := k.DailySpentPiconero
			if k.DailySpentDate != today {
				spent = 0
			}
			newKeySpent, err = addMoney(spent, amount)
			if err != nil {
				return false, err
			}
			if k.DailySpendCapPiconero != nil && newKeySpent > *k.DailySpendCapPiconero {
				return false, ErrSpendCapExceeded
			}
		}
	}

	postings := []store.Posting{
		{Bucket: "user.available", AccountID: &accountID, DeltaPiconero: fmtSigned(amount)},
		{Bucket: "user.reserved", AccountID: &accountID, DeltaPiconero: fmtSigned(-amount)},
	}
	var pvPtr *string
	if priceVersion != "" {
		pv := priceVersion
		pvPtr = &pv
	}
	if err := appendEntry(tx, opID, "reserve", &reqID, &attemptID, pvPtr, reqID, now, postings); err != nil {
		return false, err
	}
	acc.AvailablePiconero = newAvail
	acc.ReservedPiconero = newRes
	acc.DailySpentDate = today
	acc.DailySpentPiconero = newAcctSpent
	acc.BalanceUpdatedAt = now
	if keyRec != nil {
		keyRec.DailySpentDate = today
		keyRec.DailySpentPiconero = newKeySpent
	}
	tx.Tombstones[opID] = &store.OperationTombstone{OperationID: opID, Kind: "reserve", Success: true, Amount: amount, CreatedAt: now}
	return true, nil
}

func Refund(tx *store.Tx, opID, accountID, reqID, attemptID string, amount types.Money, now time.Time) (bool, error) {
	return RefundWithKey(tx, opID, accountID, "", "", reqID, attemptID, amount, now)
}

func RefundWithKey(tx *store.Tx, opID, accountID, apiKeyID, spendDay, reqID, attemptID string, amount types.Money, now time.Time) (bool, error) {
	return RefundWithKeyAndPrice(tx, opID, accountID, apiKeyID, spendDay, reqID, attemptID, "", amount, now)
}

func RefundWithKeyAndPrice(tx *store.Tx, opID, accountID, apiKeyID, spendDay, reqID, attemptID, priceVersion string, amount types.Money, now time.Time) (bool, error) {
	if t, ok := tx.Tombstones[opID]; ok {
		return false, mapTombstoneErr(t)
	}
	reqTermKey := reqID + ":" + attemptID
	if reqID != "" {
		if curTerm, exists := tx.ReqTerminals[reqTermKey]; exists && curTerm != opID {
			return false, ErrAlreadyTerminal
		}
	}
	if amount < 0 || amount > MaxMoney {
		return false, ErrInvalidAmount
	}
	acc, ok := tx.Accounts[accountID]
	if !ok {
		return false, store.ErrNotFound
	}
	if acc.ReservedPiconero < amount {
		return false, fmt.Errorf("reserved %d < refund %d", acc.ReservedPiconero, amount)
	}
	newRes, err := subMoney(acc.ReservedPiconero, amount)
	if err != nil {
		return false, err
	}
	newAvail, err := addMoney(acc.AvailablePiconero, amount)
	if err != nil {
		return false, err
	}

	postings := []store.Posting{
		{Bucket: "user.reserved", AccountID: &accountID, DeltaPiconero: fmtSigned(amount)},
		{Bucket: "user.available", AccountID: &accountID, DeltaPiconero: fmtSigned(-amount)},
	}
	var pvPtr *string
	if priceVersion != "" {
		pv := priceVersion
		pvPtr = &pv
	}
	if err := appendEntry(tx, opID, "refund", &reqID, &attemptID, pvPtr, reqID, now, postings); err != nil {
		return false, err
	}
	acc.ReservedPiconero = newRes
	acc.AvailablePiconero = newAvail
	acc.BalanceUpdatedAt = now
	day := spendDay
	if day == "" {
		day = now.UTC().Format("2006-01-02")
	}
	if acc.DailySpentDate == day {
		if acc.DailySpentPiconero >= amount {
			acc.DailySpentPiconero -= amount
		} else {
			acc.DailySpentPiconero = 0
		}
	}
	if apiKeyID != "" {
		if k, exists := tx.APIKeys[apiKeyID]; exists {
			if k.DailySpentDate == day {
				if k.DailySpentPiconero >= amount {
					k.DailySpentPiconero -= amount
				} else {
					k.DailySpentPiconero = 0
				}
			}
		}
	}
	tx.Tombstones[opID] = &store.OperationTombstone{OperationID: opID, Kind: "refund", Success: true, Amount: amount, CreatedAt: now}
	if reqID != "" {
		if tx.ReqTerminals == nil {
			tx.ReqTerminals = make(map[string]string)
		}
		tx.ReqTerminals[reqTermKey] = opID
	}
	store.EmitEventLocked(tx, accountID, "billing", accountID)
	return true, nil
}

func Settle(tx *store.Tx, opID, userAccountID, ownerAccountID, apiKeyID, reqID, attemptID string, reserved, actualCost, ownerCredit types.Money, now time.Time) (bool, error) {
	return SettleForDay(tx, opID, userAccountID, ownerAccountID, apiKeyID, now.UTC().Format("2006-01-02"), reqID, attemptID, reserved, actualCost, ownerCredit, now)
}

func SettleForDay(tx *store.Tx, opID, userAccountID, ownerAccountID, apiKeyID, spendDay, reqID, attemptID string, reserved, actualCost, ownerCredit types.Money, now time.Time) (bool, error) {
	return SettleForDayWithPrice(tx, opID, userAccountID, ownerAccountID, apiKeyID, spendDay, reqID, attemptID, "", reserved, actualCost, ownerCredit, now)
}

func SettleForDayWithPrice(tx *store.Tx, opID, userAccountID, ownerAccountID, apiKeyID, spendDay, reqID, attemptID, priceVersion string, reserved, actualCost, ownerCredit types.Money, now time.Time) (bool, error) {
	if t, ok := tx.Tombstones[opID]; ok {
		return false, mapTombstoneErr(t)
	}
	reqTermKey := reqID + ":" + attemptID
	if reqID != "" {
		if curTerm, exists := tx.ReqTerminals[reqTermKey]; exists && curTerm != opID {
			return false, ErrAlreadyTerminal
		}
	}
	if reserved < 0 || reserved > MaxMoney || actualCost < 0 || actualCost > reserved || ownerCredit < 0 || ownerCredit > actualCost {
		return false, ErrInvalidAmount
	}
	userAcc, ok := tx.Accounts[userAccountID]
	if !ok {
		return false, store.ErrNotFound
	}
	ownerAcc, ok := tx.Accounts[ownerAccountID]
	if !ok {
		return false, store.ErrNotFound
	}
	if userAcc.ReservedPiconero < reserved {
		return false, fmt.Errorf("reserved %d < settle %d", userAcc.ReservedPiconero, reserved)
	}
	refund := reserved - actualCost
	platformTake := actualCost - ownerCredit

	newUserRes, err := subMoney(userAcc.ReservedPiconero, reserved)
	if err != nil {
		return false, err
	}
	newUserAvail, err := addMoney(userAcc.AvailablePiconero, refund)
	if err != nil {
		return false, err
	}
	newOwnerPending, err := addMoney(ownerAcc.EarningsPendingPiconero, ownerCredit)
	if err != nil {
		return false, err
	}
	newEquity, err := addMoney(tx.PlatformEquity, platformTake)
	if err != nil {
		return false, err
	}

	postings := []store.Posting{
		{Bucket: "user.reserved", AccountID: &userAccountID, DeltaPiconero: fmtSigned(reserved)},
		{Bucket: "user.available", AccountID: &userAccountID, DeltaPiconero: fmtSigned(-refund)},
		{Bucket: "owner.pending", AccountID: &ownerAccountID, DeltaPiconero: fmtSigned(-ownerCredit)},
		{Bucket: "equity", DeltaPiconero: fmtSigned(-platformTake)},
	}
	var pvPtr *string
	if priceVersion != "" {
		pv := priceVersion
		pvPtr = &pv
	}
	if err := appendEntry(tx, opID, "settle", &reqID, &attemptID, pvPtr, reqID, now, postings); err != nil {
		return false, err
	}

	userAcc.ReservedPiconero = newUserRes
	userAcc.AvailablePiconero = newUserAvail
	userAcc.BalanceUpdatedAt = now
	ownerAcc.EarningsPendingPiconero = newOwnerPending
	ownerAcc.BalanceUpdatedAt = now
	tx.PlatformEquity = newEquity

	day := spendDay
	if day == "" {
		day = now.UTC().Format("2006-01-02")
	}
	if userAcc.DailySpentDate == "" || userAcc.DailySpentDate < day {
		userAcc.DailySpentDate = day
		userAcc.DailySpentPiconero = actualCost
	} else if userAcc.DailySpentDate == day {
		if userAcc.DailySpentPiconero >= reserved {
			userAcc.DailySpentPiconero -= reserved
		} else {
			userAcc.DailySpentPiconero = 0
		}
		if updated, err := addMoney(userAcc.DailySpentPiconero, actualCost); err == nil {
			userAcc.DailySpentPiconero = updated
		}
	}
	if apiKeyID != "" {
		if k, exists := tx.APIKeys[apiKeyID]; exists {
			if k.DailySpentDate == "" || k.DailySpentDate < day {
				k.DailySpentDate = day
				k.DailySpentPiconero = actualCost
			} else if k.DailySpentDate == day {
				if k.DailySpentPiconero >= reserved {
					k.DailySpentPiconero -= reserved
				} else {
					k.DailySpentPiconero = 0
				}
				if updated, err := addMoney(k.DailySpentPiconero, actualCost); err == nil {
					k.DailySpentPiconero = updated
				}
			}
		}
	}

	if actualCost > 0 {
		tx.AccountLedger = append(tx.AccountLedger, store.AccountLedgerRow{
			ID:                   uuid.NewString(),
			AccountID:            userAccountID,
			Kind:                 "inference_charge",
			RequestID:            &reqID,
			AmountPiconero:       fmtSigned(-actualCost),
			BalanceAfterPiconero: userAcc.AvailablePiconero,
			CreatedAt:            now,
			ReferenceID:          reqID,
		})
	}
	if ownerCredit > 0 {
		tx.AccountLedger = append(tx.AccountLedger, store.AccountLedgerRow{
			ID:                   uuid.NewString(),
			AccountID:            ownerAccountID,
			Kind:                 "owner_earning",
			RequestID:            &reqID,
			AmountPiconero:       fmtSigned(ownerCredit),
			BalanceAfterPiconero: ownerAcc.EarningsPendingPiconero,
			CreatedAt:            now,
			ReferenceID:          reqID,
		})
	}
	tx.Tombstones[opID] = &store.OperationTombstone{OperationID: opID, Kind: "settle", Success: true, Amount: actualCost, CreatedAt: now}
	if reqID != "" {
		if tx.ReqTerminals == nil {
			tx.ReqTerminals = make(map[string]string)
		}
		tx.ReqTerminals[reqTermKey] = opID
	}
	store.EmitEventLocked(tx, userAccountID, "billing", userAccountID)
	if ownerAccountID != userAccountID {
		store.EmitEventLocked(tx, ownerAccountID, "billing", ownerAccountID)
	}
	return true, nil
}

func MatureEarnings(tx *store.Tx, opID, ownerAccountID string, amount types.Money, now time.Time) (bool, error) {
	if t, ok := tx.Tombstones[opID]; ok {
		return false, mapTombstoneErr(t)
	}
	acc, ok := tx.Accounts[ownerAccountID]
	if !ok {
		return false, store.ErrNotFound
	}
	if amount <= 0 || amount > MaxMoney || acc.EarningsPendingPiconero < amount {
		return false, ErrInvalidAmount
	}
	newPending, err := subMoney(acc.EarningsPendingPiconero, amount)
	if err != nil {
		return false, err
	}
	newAvail, err := addMoney(acc.EarningsAvailablePiconero, amount)
	if err != nil {
		return false, err
	}
	postings := []store.Posting{
		{Bucket: "owner.pending", AccountID: &ownerAccountID, DeltaPiconero: fmtSigned(amount)},
		{Bucket: "owner.available", AccountID: &ownerAccountID, DeltaPiconero: fmtSigned(-amount)},
	}
	if err := appendEntry(tx, opID, "mature", nil, nil, nil, ownerAccountID, now, postings); err != nil {
		return false, err
	}
	acc.EarningsPendingPiconero = newPending
	acc.EarningsAvailablePiconero = newAvail
	acc.BalanceUpdatedAt = now
	tx.Tombstones[opID] = &store.OperationTombstone{OperationID: opID, Kind: "mature", Success: true, Amount: amount, CreatedAt: now}
	return true, nil
}

func ReservePayout(tx *store.Tx, opID, ownerAccountID, payoutID string, amount types.Money, now time.Time) (bool, error) {
	if t, ok := tx.Tombstones[opID]; ok {
		return false, mapTombstoneErr(t)
	}
	acc, ok := tx.Accounts[ownerAccountID]
	if !ok {
		return false, store.ErrNotFound
	}
	if amount <= 0 || amount > MaxMoney || acc.EarningsAvailablePiconero < amount {
		return false, ErrInvalidAmount
	}
	newAvail, err := subMoney(acc.EarningsAvailablePiconero, amount)
	if err != nil {
		return false, err
	}
	newRes, err := addMoney(acc.PayoutReservedPiconero, amount)
	if err != nil {
		return false, err
	}
	postings := []store.Posting{
		{Bucket: "owner.available", AccountID: &ownerAccountID, DeltaPiconero: fmtSigned(amount)},
		{Bucket: "owner.payout_reserved", AccountID: &ownerAccountID, DeltaPiconero: fmtSigned(-amount)},
	}
	if err := appendEntry(tx, opID, "payout_reserve", nil, nil, nil, payoutID, now, postings); err != nil {
		return false, err
	}
	acc.EarningsAvailablePiconero = newAvail
	acc.PayoutReservedPiconero = newRes
	acc.BalanceUpdatedAt = now
	tx.Tombstones[opID] = &store.OperationTombstone{OperationID: opID, Kind: "payout_reserve", Success: true, Amount: amount, CreatedAt: now}
	store.EmitEventLocked(tx, ownerAccountID, "billing", payoutID)
	return true, nil
}

func BroadcastPayout(tx *store.Tx, opID, ownerAccountID, payoutID string, amount, fee types.Money, now time.Time) (bool, error) {
	if t, ok := tx.Tombstones[opID]; ok {
		return false, mapTombstoneErr(t)
	}
	acc, ok := tx.Accounts[ownerAccountID]
	if !ok {
		return false, store.ErrNotFound
	}
	if amount <= 0 || fee < 0 || amount > MaxMoney || fee > MaxMoney || acc.PayoutReservedPiconero < amount {
		return false, ErrInvalidAmount
	}
	totalOut, err := addMoney(amount, fee)
	if err != nil {
		return false, err
	}
	newRes, err := subMoney(acc.PayoutReservedPiconero, amount)
	if err != nil {
		return false, err
	}
	newCash, err := subMoney(tx.CashHot, totalOut)
	if err != nil {
		return false, err
	}
	newFeeExp, err := addMoney(tx.NetworkFeeExpense, fee)
	if err != nil {
		return false, err
	}
	postings := []store.Posting{
		{Bucket: "owner.payout_reserved", AccountID: &ownerAccountID, DeltaPiconero: fmtSigned(amount)},
		{Bucket: "cash.hot", DeltaPiconero: fmtSigned(-totalOut)},
		{Bucket: "network_fee_expense", DeltaPiconero: fmtSigned(fee)},
	}
	if err := appendEntry(tx, opID, "payout_broadcast", nil, nil, nil, payoutID, now, postings); err != nil {
		return false, err
	}
	acc.PayoutReservedPiconero = newRes
	acc.BalanceUpdatedAt = now
	tx.CashHot = newCash
	tx.NetworkFeeExpense = newFeeExp
	tx.Tombstones[opID] = &store.OperationTombstone{OperationID: opID, Kind: "payout_broadcast", Success: true, Amount: amount, CreatedAt: now}
	store.EmitEventLocked(tx, ownerAccountID, "billing", payoutID)
	return true, nil
}

// PayShadow records A19 shadow verification compensation: verification_expense +V, owner.pending -V.
func PayShadow(tx *store.Tx, opID, ownerAccountID, refID string, amount types.Money, now time.Time) (bool, error) {
	if t, ok := tx.Tombstones[opID]; ok {
		return false, mapTombstoneErr(t)
	}
	acc, ok := tx.Accounts[ownerAccountID]
	if !ok {
		return false, store.ErrNotFound
	}
	if amount <= 0 || amount > MaxMoney {
		return false, ErrInvalidAmount
	}
	newPending, err := addMoney(acc.EarningsPendingPiconero, amount)
	if err != nil {
		return false, err
	}
	newVerExp, err := addMoney(tx.VerificationExpense, amount)
	if err != nil {
		return false, err
	}
	postings := []store.Posting{
		{Bucket: "verification_expense", DeltaPiconero: fmtSigned(amount)},
		{Bucket: "owner.pending", AccountID: &ownerAccountID, DeltaPiconero: fmtSigned(-amount)},
	}
	if err := appendEntry(tx, opID, "shadow_pay", nil, nil, nil, refID, now, postings); err != nil {
		return false, err
	}
	acc.EarningsPendingPiconero = newPending
	acc.BalanceUpdatedAt = now
	tx.VerificationExpense = newVerExp
	tx.Tombstones[opID] = &store.OperationTombstone{OperationID: opID, Kind: "shadow_pay", Success: true, Amount: amount, CreatedAt: now}
	store.EmitEventLocked(tx, ownerAccountID, "billing", refID)
	return true, nil
}

// PayShadowWithBudget atomically enforces the A19 verification budget cap
// (verification_expense + amount <= seedBudget + floor(equity / 20)) before calling PayShadow.
func PayShadowWithBudget(tx *store.Tx, opID, ownerAccountID, refID string, amount, seedBudget types.Money, now time.Time) (bool, error) {
	if t, ok := tx.Tombstones[opID]; ok {
		return false, mapTombstoneErr(t)
	}
	if amount <= 0 || amount > MaxMoney || seedBudget < 0 || seedBudget > MaxMoney {
		return false, ErrInvalidAmount
	}
	eqShare := tx.PlatformEquity / 20
	totalBudget, err := addMoney(seedBudget, eqShare)
	if err != nil {
		if errors.Is(err, ErrOverflow) {
			totalBudget = MaxMoney
		} else {
			return false, err
		}
	}
	newVerExp, err := addMoney(tx.VerificationExpense, amount)
	if err != nil || newVerExp > totalBudget {
		return false, ErrBudgetExhausted
	}
	return PayShadow(tx, opID, ownerAccountID, refID, amount, now)
}

// HoldEarningsUpTo atomically moves min(requestedAmount, owner.earnings_available) from
// owner.available back into owner.pending under an anti-fraud hold (C5).
func HoldEarningsUpTo(tx *store.Tx, opID, ownerAccountID, refID string, requestedAmount types.Money, now time.Time) (bool, types.Money, error) {
	if t, ok := tx.Tombstones[opID]; ok {
		return false, t.Amount, mapTombstoneErr(t)
	}
	acc, ok := tx.Accounts[ownerAccountID]
	if !ok {
		return false, 0, store.ErrNotFound
	}
	if requestedAmount <= 0 || requestedAmount > MaxMoney {
		return false, 0, ErrInvalidAmount
	}
	amt := requestedAmount
	if acc.EarningsAvailablePiconero == 0 {
		return false, 0, nil
	}
	if acc.EarningsAvailablePiconero < amt {
		amt = acc.EarningsAvailablePiconero
	}
	applied, err := HoldEarnings(tx, opID, ownerAccountID, refID, amt, now)
	if err != nil {
		return false, 0, err
	}
	return applied, amt, nil
}

// HoldEarnings moves matured owner.available back into owner.pending under an anti-fraud hold (C5).
func HoldEarnings(tx *store.Tx, opID, ownerAccountID, refID string, amount types.Money, now time.Time) (bool, error) {
	if t, ok := tx.Tombstones[opID]; ok {
		return false, mapTombstoneErr(t)
	}
	acc, ok := tx.Accounts[ownerAccountID]
	if !ok {
		return false, store.ErrNotFound
	}
	if amount <= 0 || amount > MaxMoney {
		return false, ErrInvalidAmount
	}
	newAvail, err := subMoney(acc.EarningsAvailablePiconero, amount)
	if err != nil {
		return false, err
	}
	newPending, err := addMoney(acc.EarningsPendingPiconero, amount)
	if err != nil {
		return false, err
	}
	postings := []store.Posting{
		{Bucket: "owner.available", AccountID: &ownerAccountID, DeltaPiconero: fmtSigned(amount)},
		{Bucket: "owner.pending", AccountID: &ownerAccountID, DeltaPiconero: fmtSigned(-amount)},
	}
	if err := appendEntry(tx, opID, "earnings_hold", nil, nil, nil, refID, now, postings); err != nil {
		return false, err
	}
	acc.EarningsAvailablePiconero = newAvail
	acc.EarningsPendingPiconero = newPending
	acc.BalanceUpdatedAt = now
	tx.Tombstones[opID] = &store.OperationTombstone{OperationID: opID, Kind: "earnings_hold", Success: true, Amount: amount, CreatedAt: now}
	store.EmitEventLocked(tx, ownerAccountID, "billing", refID)
	return true, nil
}

// CancelPayoutReserve returns unrelayed queued payout funds from payout_reserved -> earnings_available.
func CancelPayoutReserve(tx *store.Tx, opID, ownerAccountID, payoutID string, amount types.Money, now time.Time) (bool, error) {
	if t, ok := tx.Tombstones[opID]; ok {
		return false, mapTombstoneErr(t)
	}
	acc, ok := tx.Accounts[ownerAccountID]
	if !ok {
		return false, store.ErrNotFound
	}
	if amount <= 0 || amount > MaxMoney {
		return false, ErrInvalidAmount
	}
	newRes, err := subMoney(acc.PayoutReservedPiconero, amount)
	if err != nil {
		return false, err
	}
	newAvail, err := addMoney(acc.EarningsAvailablePiconero, amount)
	if err != nil {
		return false, err
	}
	postings := []store.Posting{
		{Bucket: "owner.payout_reserved", AccountID: &ownerAccountID, DeltaPiconero: fmtSigned(amount)},
		{Bucket: "owner.available", AccountID: &ownerAccountID, DeltaPiconero: fmtSigned(-amount)},
	}
	if err := appendEntry(tx, opID, "payout_cancel", nil, nil, nil, payoutID, now, postings); err != nil {
		return false, err
	}
	acc.PayoutReservedPiconero = newRes
	acc.EarningsAvailablePiconero = newAvail
	acc.BalanceUpdatedAt = now
	tx.Tombstones[opID] = &store.OperationTombstone{OperationID: opID, Kind: "payout_cancel", Success: true, Amount: amount, CreatedAt: now}
	store.EmitEventLocked(tx, ownerAccountID, "billing", payoutID)
	return true, nil
}

// ReorgReversal reverses depositD after a chain reorg or amount drop without ever forcing user.available < 0.
func ReorgReversal(tx *store.Tx, opID, accountID, refID string, depositD types.Money, now time.Time) (applied bool, deficit types.Money, err error) {
	if t, ok := tx.Tombstones[opID]; ok {
		return false, 0, mapTombstoneErr(t)
	}
	acc, ok := tx.Accounts[accountID]
	if !ok {
		return false, 0, store.ErrNotFound
	}
	if depositD <= 0 || depositD > MaxMoney {
		return false, 0, ErrInvalidAmount
	}
	availDebit := depositD
	if acc.AvailablePiconero < depositD {
		availDebit = acc.AvailablePiconero
	}
	deficit = depositD - availDebit

	newAvail, err := subMoney(acc.AvailablePiconero, availDebit)
	if err != nil {
		return false, 0, err
	}
	newCash, err := subMoney(tx.CashHot, depositD)
	if err != nil {
		if errors.Is(err, ErrInsufficientFunds) {
			return false, 0, ErrInsufficientCashHot
		}
		return false, 0, err
	}
	newLoss, err := addMoney(tx.ChainLossExpense, deficit)
	if err != nil {
		return false, 0, err
	}
	postings := []store.Posting{
		{Bucket: "cash.hot", DeltaPiconero: fmtSigned(-depositD)},
		{Bucket: "user.available", AccountID: &accountID, DeltaPiconero: fmtSigned(availDebit)},
		{Bucket: "chain_loss_expense", DeltaPiconero: fmtSigned(deficit)},
	}
	if err := appendEntry(tx, opID, "reorg_reversal", nil, nil, nil, refID, now, postings); err != nil {
		return false, 0, err
	}
	acc.AvailablePiconero = newAvail
	acc.BalanceUpdatedAt = now
	if deficit > 0 {
		acc.Frozen = true
		r := "chain_reorg_deficit"
		acc.FrozenReason = &r
	}
	tx.CashHot = newCash
	tx.ChainLossExpense = newLoss
	tx.Tombstones[opID] = &store.OperationTombstone{OperationID: opID, Kind: "reorg_reversal", Success: true, Amount: depositD, CreatedAt: now}
	store.EmitEventLocked(tx, accountID, "billing", refID)
	return true, deficit, nil
}

// Reconcile checks C5/C8 invariant:
// cash_hot + cash_cold + cash_in_transit + network_fee_expense + verification_expense + chain_loss_expense == sum(all user/owner liabilities) + platform_equity.
func Reconcile(tx *store.Tx) (liabilitiesPlusEquity types.Money, assetsPlusExpenses types.Money, balanced bool) {
	var total types.Money
	var err error
	for _, acc := range tx.Accounts {
		if total, err = addMoney(total, acc.AvailablePiconero); err != nil {
			return 0, 0, false
		}
		if total, err = addMoney(total, acc.ReservedPiconero); err != nil {
			return 0, 0, false
		}
		if total, err = addMoney(total, acc.EarningsPendingPiconero); err != nil {
			return 0, 0, false
		}
		if total, err = addMoney(total, acc.EarningsAvailablePiconero); err != nil {
			return 0, 0, false
		}
		if total, err = addMoney(total, acc.PayoutReservedPiconero); err != nil {
			return 0, 0, false
		}
	}
	if total, err = addMoney(total, tx.PlatformEquity); err != nil {
		return 0, 0, false
	}
	ae := tx.CashHot
	for _, component := range []types.Money{
		tx.CashCold,
		tx.CashInTransit,
		tx.NetworkFeeExpense,
		tx.VerificationExpense,
		tx.ChainLossExpense,
	} {
		if ae, err = addMoney(ae, component); err != nil {
			return 0, 0, false
		}
	}
	return total, ae, total == ae
}

func mapTombstoneErr(t *store.OperationTombstone) error {
	if t.Success {
		return nil
	}
	return errors.New(t.ErrorCode)
}
