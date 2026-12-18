package ledger_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/johnlrt/deliciouscow/server/internal/ledger"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/types"
)

func TestLedgerConservationAndIdempotency(t *testing.T) {
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	st, err := store.NewMemoryStore("", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}

	err = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["u1"] = &store.Account{ID: "u1", Username: "alice", BalanceUpdatedAt: now}
		tx.Accounts["o1"] = &store.Account{ID: "o1", Username: "bob", BalanceUpdatedAt: now}

		// Deposit 10000
		applied, err := ledger.Deposit(tx, "deposit:d1:1", "u1", "tx1", 10000, now)
		if err != nil || !applied {
			t.Fatalf("deposit failed: applied=%v err=%v", applied, err)
		}
		// Idempotent replay
		applied2, err := ledger.Deposit(tx, "deposit:d1:1", "u1", "tx1", 10000, now)
		if err != nil || applied2 {
			t.Fatalf("expected idempotent no-op, got applied=%v err=%v", applied2, err)
		}
		if tx.Accounts["u1"].AvailablePiconero != 10000 {
			t.Fatalf("expected 10000, got %d", tx.Accounts["u1"].AvailablePiconero)
		}

		// Reserve 3000
		if _, err := ledger.Reserve(tx, "reserve:r1:1", "u1", "", "r1", "a1", 3000, now); err != nil {
			t.Fatal(err)
		}
		if tx.Accounts["u1"].AvailablePiconero != 7000 || tx.Accounts["u1"].ReservedPiconero != 3000 {
			t.Fatalf("unexpected balances after reserve: %+v", tx.Accounts["u1"])
		}

		// Settle actual=1000, owner=800
		if _, err := ledger.Settle(tx, "settle:r1", "u1", "o1", "", "r1", "a1", 3000, 1000, 800, now); err != nil {
			t.Fatal(err)
		}
		if tx.Accounts["u1"].AvailablePiconero != 9000 || tx.Accounts["u1"].ReservedPiconero != 0 {
			t.Fatalf("unexpected user balance after settle: %+v", tx.Accounts["u1"])
		}
		if tx.Accounts["o1"].EarningsPendingPiconero != 800 {
			t.Fatalf("unexpected owner earnings: %d", tx.Accounts["o1"].EarningsPendingPiconero)
		}
		if tx.PlatformEquity != 200 {
			t.Fatalf("unexpected platform equity: %d", tx.PlatformEquity)
		}

		// Conservation check: sum of all postings in every ledger entry == 0
		for i, e := range tx.Ledger {
			var sum int64
			for _, p := range e.Postings {
				v, _ := strconv.ParseInt(p.DeltaPiconero, 10, 64)
				sum += v
			}
			if sum != 0 {
				t.Fatalf("entry %d unbalanced: %d", i, sum)
			}
			if i > 0 && e.PreviousHash != tx.Ledger[i-1].EntryHash {
				t.Fatalf("broken hash chain at %d", i)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestLedgerSpendCapAndInsufficientFunds(t *testing.T) {
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	st, _ := store.NewMemoryStore("", func() time.Time { return now })
	capVal := types.Money(500)
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["u1"] = &store.Account{ID: "u1", AvailablePiconero: 1000, BalanceUpdatedAt: now}
		tx.APIKeys["k1"] = &store.APIKeyRecord{ID: "k1", AccountID: "u1", DailySpendCapPiconero: &capVal}
		if _, err := ledger.Reserve(tx, "reserve:r1:1", "u1", "k1", "r1", "a1", 600, now); err != ledger.ErrSpendCapExceeded {
			t.Fatalf("expected ErrSpendCapExceeded, got %v", err)
		}
		if _, err := ledger.Reserve(tx, "reserve:r2:1", "u1", "", "r2", "a1", 1200, now); err != ledger.ErrInsufficientFunds {
			t.Fatalf("expected ErrInsufficientFunds, got %v", err)
		}
		return nil
	})
}

func TestLedgerAbove2Pow53AndOverflow(t *testing.T) {
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	st, _ := store.NewMemoryStore("", func() time.Time { return now })
	ctx := context.Background()

	_ = st.WithLock(func(tx *store.Tx) error {
		whaleCap := ledger.MaxMoney
		tx.Accounts["u1"] = &store.Account{ID: "u1", Username: "whale", DailySpendCapPiconero: &whaleCap, BalanceUpdatedAt: now}
		tx.Accounts["o1"] = &store.Account{ID: "o1", Username: "owner", BalanceUpdatedAt: now}
		return nil
	})

	// 2^53 + 1 = 9,007,199,254,740,993 (would lose 1 piconero under IEEE-754 float64)
	const above2Pow53 types.Money = 9_007_199_254_740_993
	if _, err := ledger.ExecDeposit(ctx, st, "dep:whale:1", "u1", "txw1", above2Pow53, now); err != nil {
		t.Fatalf("deposit above 2^53 failed: %v", err)
	}
	// Reserve odd 1-piconero amount above 2^53
	const resAmt types.Money = 9_007_199_254_740_991
	if _, err := ledger.ExecReserve(ctx, st, "res:whale:1", "u1", "", "rw1", "aw1", resAmt, now); err != nil {
		t.Fatalf("reserve above 2^53 failed: %v", err)
	}
	bal, err := ledger.GetBalance(ctx, st, "u1")
	if err != nil {
		t.Fatal(err)
	}
	if bal.AvailablePiconero != "2" || bal.ReservedPiconero != types.ContractMoney(resAmt) {
		t.Fatalf("precision loss above 2^53: avail=%s reserved=%s", bal.AvailablePiconero, bal.ReservedPiconero)
	}

	// Settle with odd 1-piconero cost
	if _, err := ledger.ExecSettle(ctx, st, "settle:rw1", "u1", "o1", "", "2026-11-18", "rw1", "aw1", resAmt, 8_000_000_000_000_001, 6_400_000_000_000_000, now); err != nil {
		t.Fatalf("settle above 2^53 failed: %v", err)
	}

	// ComputeSettlement near MaxMoney must not overflow int64
	actual, ownerCredit, platTake, err := ledger.ComputeSettlement(1_000_000, 1_000_000, 4_000_000_000_000_000_000, 4_000_000_000_000_000_000, 8000)
	if err != nil {
		t.Fatalf("ComputeSettlement near MaxMoney failed: %v", err)
	}
	if actual != 8_000_000_000_000_000_000 || ownerCredit != 6_400_000_000_000_000_000 || platTake != 1_600_000_000_000_000_000 {
		t.Fatalf("unexpected large settlement: actual=%d owner=%d plat=%d", actual, ownerCredit, platTake)
	}

	// Overflow checks
	if _, err := ledger.ExecDeposit(ctx, st, "dep:overflow:1", "u1", "txov1", ledger.MaxMoney, now); !errors.Is(err, ledger.ErrOverflow) {
		t.Fatalf("expected ErrOverflow on deposit exceeding MaxMoney, got %v", err)
	}
	if _, err := ledger.ExecDeposit(ctx, st, "dep:overflow:2", "u1", "txov2", types.Money(math.MaxInt64), now); !errors.Is(err, ledger.ErrInvalidAmount) {
		t.Fatalf("expected ErrInvalidAmount above MaxMoney, got %v", err)
	}
	if _, _, err := ledger.ComputeReservation(1_000_000, 1_000_000, ledger.MaxMoney, ledger.MaxMoney); !errors.Is(err, ledger.ErrOverflow) {
		t.Fatalf("expected ErrOverflow in ComputeReservation, got %v", err)
	}

	l, c, balanced, err := ledger.ExecReconcile(ctx, st)
	if err != nil || !balanced {
		t.Fatalf("reconcile failed: l=%d c=%d balanced=%v err=%v", l, c, balanced, err)
	}
}

func TestConcurrentReserveAndSpendCap(t *testing.T) {
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	st, _ := store.NewMemoryStore("", func() time.Time { return now })
	ctx := context.Background()
	capVal := types.Money(5000)

	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["u1"] = &store.Account{ID: "u1", AvailablePiconero: 10000, BalanceUpdatedAt: now}
		tx.CashHot = 10000
		tx.APIKeys["k1"] = &store.APIKeyRecord{ID: "k1", AccountID: "u1", DailySpendCapPiconero: &capVal}
		return nil
	})

	const workers = 16
	const reqAmount = types.Money(1000)
	var succeeded atomic.Int32
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			opID := fmt.Sprintf("reserve:conc-%d:1", idx)
			reqID := fmt.Sprintf("req-%d", idx)
			ok, err := ledger.ExecReserve(ctx, st, opID, "u1", "k1", reqID, "a1", reqAmount, now)
			if err == nil && ok {
				succeeded.Add(1)
			}
		}(i)
	}
	wg.Wait()

	if got := succeeded.Load(); got != 5 {
		t.Fatalf("expected exactly 5 reservations within 5000 cap, got %d", got)
	}
	bal, _ := ledger.GetBalance(ctx, st, "u1")
	if bal.ReservedPiconero != "5000" || bal.AvailablePiconero != "5000" {
		t.Fatalf("unexpected balances after concurrent reserve: %+v", bal)
	}
	l, c, balanced, err := ledger.ExecReconcile(ctx, st)
	if err != nil || !balanced {
		t.Fatalf("reconcile failed: l=%d c=%d balanced=%v err=%v", l, c, balanced, err)
	}
}

func TestConcurrentWorkersDepositMaturityPayout(t *testing.T) {
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	st, _ := store.NewMemoryStore("", func() time.Time { return now })
	ctx := context.Background()

	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["u1"] = &store.Account{ID: "u1", BalanceUpdatedAt: now}
		tx.Accounts["o1"] = &store.Account{ID: "o1", EarningsPendingPiconero: 10000, BalanceUpdatedAt: now}
		tx.CashHot = 10000
		return nil
	})

	// Simulate 2 workers racing to credit the exact same deposit opID
	var depApplied atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			applied, err := ledger.ExecDeposit(ctx, st, "deposit:tx1:addr1:1", "u1", "tx1", 5000, now)
			if err == nil && applied {
				depApplied.Add(1)
			}
		}()
	}
	wg.Wait()
	if depApplied.Load() != 1 {
		t.Fatalf("expected exactly 1 deposit credit, got %d", depApplied.Load())
	}

	// Simulate 2 workers racing to mature o1's pending earnings with different opIDs
	var matApplied atomic.Int32
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			applied, err := ledger.ExecMatureEarnings(ctx, st, fmt.Sprintf("mature:o1:%d", idx), "o1", 10000, now)
			if err == nil && applied {
				matApplied.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if matApplied.Load() != 1 {
		t.Fatalf("expected exactly 1 maturity, got %d", matApplied.Load())
	}

	// Reserve & broadcast payout with network fee
	if _, err := ledger.ExecReservePayout(ctx, st, "payout:p1:reserve", "o1", "p1", 10000, now); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.ExecBroadcastPayout(ctx, st, "payout:p1:broadcast", "o1", "p1", 10000, 150, now); err != nil {
		t.Fatal(err)
	}
	l, c, balanced, err := ledger.ExecReconcile(ctx, st)
	if err != nil || !balanced {
		t.Fatalf("reconcile after payout+fee failed: l=%d c=%d balanced=%v err=%v", l, c, balanced, err)
	}
}

func TestFailureAndRecoveryLifecycle(t *testing.T) {
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	st, _ := store.NewMemoryStore("", func() time.Time { return now })
	ctx := context.Background()
	capVal := types.Money(1000)

	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["u1"] = &store.Account{ID: "u1", AvailablePiconero: 2000, BalanceUpdatedAt: now}
		tx.Accounts["o1"] = &store.Account{ID: "o1", BalanceUpdatedAt: now}
		tx.CashHot = 2000
		tx.APIKeys["k1"] = &store.APIKeyRecord{ID: "k1", AccountID: "u1", DailySpendCapPiconero: &capVal}
		return nil
	})

	// Reserve 1000 (consumes full daily cap)
	if _, err := ledger.ExecReserve(ctx, st, "reserve:req1:1", "u1", "k1", "req1", "att1", 1000, now); err != nil {
		t.Fatal(err)
	}
	// Another request is blocked by daily cap
	if _, err := ledger.ExecReserve(ctx, st, "reserve:req2:1", "u1", "k1", "req2", "att2", 500, now); !errors.Is(err, ledger.ErrSpendCapExceeded) {
		t.Fatalf("expected ErrSpendCapExceeded while req1 reserved, got %v", err)
	}
	// Simulate crash/failure recovery: refund req1 with deterministic opID
	applied, err := ledger.ExecRefund(ctx, st, "refund:req1:1", "u1", "k1", "2026-11-18", "req1", "att1", 1000, now)
	if err != nil || !applied {
		t.Fatalf("refund failed: applied=%v err=%v", applied, err)
	}
	// Replay of same recovery refund must be idempotent no-op
	applied2, err := ledger.ExecRefund(ctx, st, "refund:req1:1", "u1", "k1", "2026-11-18", "req1", "att1", 1000, now)
	if err != nil || applied2 {
		t.Fatalf("expected idempotent no-op on replay, got applied=%v err=%v", applied2, err)
	}
	// Now req2 can reserve because refund released the daily cap
	if _, err := ledger.ExecReserve(ctx, st, "reserve:req2:1", "u1", "k1", "req2", "att2", 500, now); err != nil {
		t.Fatalf("expected req2 reserve to succeed after refund, got %v", err)
	}
	// Settle req2 for 300
	if _, err := ledger.ExecSettle(ctx, st, "settle:req2", "u1", "o1", "k1", "2026-11-18", "req2", "att2", 500, 300, 240, now); err != nil {
		t.Fatal(err)
	}
	bal, _ := ledger.GetBalance(ctx, st, "u1")
	if bal.AvailablePiconero != "1700" || bal.ReservedPiconero != "0" {
		t.Fatalf("unexpected user balance after recovery+settle: %+v", bal)
	}
	l, c, balanced, err := ledger.ExecReconcile(ctx, st)
	if err != nil || !balanced {
		t.Fatalf("reconcile failed: l=%d c=%d balanced=%v err=%v", l, c, balanced, err)
	}
}

func TestAccountDailySpendCapAndFrozenAccount(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	st, _ := store.NewMemoryStore("", func() time.Time { return now })
	ctx := context.Background()

	keyCap := types.Money(700_000_000_000)
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["u1"] = &store.Account{ID: "u1", Username: "alice", BalanceUpdatedAt: now}
		tx.Accounts["o1"] = &store.Account{ID: "o1", Username: "owner", BalanceUpdatedAt: now}
		tx.APIKeys["k1"] = &store.APIKeyRecord{ID: "k1", AccountID: "u1", DailySpendCapPiconero: &keyCap}
		tx.APIKeys["k2"] = &store.APIKeyRecord{ID: "k2", AccountID: "u1", DailySpendCapPiconero: &keyCap}
		return nil
	})
	if _, err := ledger.ExecDeposit(ctx, st, "dep-cap", "u1", "txc", 5_000_000_000_000, now); err != nil {
		t.Fatal(err)
	}

	// k1 spends 600B (< keyCap 700B, < default account cap 1e12).
	if _, err := ledger.ExecReserve(ctx, st, "res-k1", "u1", "k1", "req-k1", "att1", 600_000_000_000, now); err != nil {
		t.Fatalf("k1 reserve failed: %v", err)
	}
	// k2 tries 500B (< keyCap 700B, but total 1.1e12 > DefaultAccountDailySpendCap 1e12) -> must fail.
	if _, err := ledger.ExecReserve(ctx, st, "res-k2-over", "u1", "k2", "req-k2", "att1", 500_000_000_000, now); !errors.Is(err, ledger.ErrSpendCapExceeded) {
		t.Fatalf("expected ErrSpendCapExceeded across multiple keys hitting account cap, got %v", err)
	}
	// Refunding 200B from k1 restores account cap headroom, allowing k2 500B (600B - 200B + 500B = 900B <= 1e12).
	if _, err := ledger.ExecRefund(ctx, st, "ref-k1", "u1", "k1", "2026-12-15", "req-k1", "att1", 200_000_000_000, now); err != nil {
		t.Fatalf("refund failed: %v", err)
	}
	if _, err := ledger.ExecReserve(ctx, st, "res-k2-ok", "u1", "k2", "req-k2b", "att1", 500_000_000_000, now); err != nil {
		t.Fatalf("expected k2 reserve to succeed after refund restored account headroom, got %v", err)
	}

	// Freezing account u1 must block new reserves even when available balance & cap remain.
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["u1"].Frozen = true
		return nil
	})
	if _, err := ledger.ExecReserve(ctx, st, "res-frozen", "u1", "k2", "req-f", "att1", 1000, now); !errors.Is(err, ledger.ErrAccountFrozen) {
		t.Fatalf("expected ErrAccountFrozen for frozen account, got %v", err)
	}
}

func TestVerifyLedgerIntegrityDetectsTamperingAndReorgSplit(t *testing.T) {
	// Use non-UTC local clock to verify canonical hash normalization matches UTC RFC3339Nano.
	loc := time.FixedZone("UTC+4", 4*3600)
	now := time.Date(2026, 12, 15, 16, 0, 0, 123456789, loc)
	st, _ := store.NewMemoryStore("", func() time.Time { return now })
	ctx := context.Background()

	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["u1"] = &store.Account{ID: "u1", Username: "alice", BalanceUpdatedAt: now}
		return nil
	})
	if _, err := ledger.ExecDeposit(ctx, st, "dep-int-1", "u1", "tx1", 10_000, now); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.ExecReserve(ctx, st, "res-int-1", "u1", "", "req-1", "att1", 4_000, now); err != nil {
		t.Fatal(err)
	}
	applied, deficit, err := ledger.ExecReorgReversal(ctx, st, "reorg-1", "u1", "tx1", 10_000, now)
	if err != nil || !applied || deficit != 4_000 {
		t.Fatalf("expected reorg deficit 4000 (available 6000), got applied=%v deficit=%d err=%v", applied, deficit, err)
	}
	if err := ledger.VerifyLedgerIntegrity(ctx, st); err != nil {
		t.Fatalf("valid ledger must pass VerifyLedgerIntegrity: %v", err)
	}

	// Mutating posting amount while keeping prev_hash/entry_hash intact must be caught!
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Ledger[0].Postings[0].DeltaPiconero = "99999"
		return nil
	})
	if err := ledger.VerifyLedgerIntegrity(ctx, st); !errors.Is(err, ledger.ErrCorruptLedger) {
		t.Fatalf("expected ErrCorruptLedger after tampering posting delta, got %v", err)
	}
}

func TestSettleForDayDoesNotClobberNextDaySpend(t *testing.T) {
	day1 := time.Date(2026, 12, 15, 23, 59, 55, 0, time.UTC)
	day2 := day1.Add(15 * time.Second)
	st, _ := store.NewMemoryStore("", func() time.Time { return day2 })
	ctx := context.Background()

	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["u1"] = &store.Account{ID: "u1", Username: "alice", BalanceUpdatedAt: day1}
		tx.Accounts["o1"] = &store.Account{ID: "o1", Username: "owner", BalanceUpdatedAt: day1}
		tx.APIKeys["k1"] = &store.APIKeyRecord{ID: "k1", AccountID: "u1", CreatedAt: day1}
		return nil
	})
	if _, err := ledger.ExecDeposit(ctx, st, "dep-mid", "u1", "tx1", 100_000, day1); err != nil {
		t.Fatal(err)
	}
	// Reserve on Day 1
	if _, err := ledger.ExecReserve(ctx, st, "res-d1", "u1", "k1", "req-d1", "att1", 10_000, day1); err != nil {
		t.Fatal(err)
	}
	// Reserve on Day 2 (advances key & account DailySpentDate to 2026-12-16)
	if _, err := ledger.ExecReserve(ctx, st, "res-d2", "u1", "k1", "req-d2", "att1", 5_000, day2); err != nil {
		t.Fatal(err)
	}
	// Late settle of Day 1 request during Day 2 MUST NOT clobber Day 2's 5000 spend or DailySpentDate.
	if _, err := ledger.ExecSettle(ctx, st, "set-d1", "u1", "o1", "k1", "2026-12-15", "req-d1", "att1", 10_000, 4_000, 3_200, day2); err != nil {
		t.Fatal(err)
	}
	_ = st.WithReadLock(func(tx *store.Tx) error {
		k := tx.APIKeys["k1"]
		if k.DailySpentDate != "2026-12-16" || k.DailySpentPiconero != 5_000 {
			t.Fatalf("Day 1 settle clobbered Day 2 key spend: date=%q spent=%d", k.DailySpentDate, k.DailySpentPiconero)
		}
		acc := tx.Accounts["u1"]
		if acc.DailySpentDate != "2026-12-16" || acc.DailySpentPiconero != 5_000 {
			t.Fatalf("Day 1 settle clobbered Day 2 account spend: date=%q spent=%d", acc.DailySpentDate, acc.DailySpentPiconero)
		}
		return nil
	})
}

func TestP16PriceVersionReorgCashHotAndReconcileOverflow(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	st, _ := store.NewMemoryStore("", func() time.Time { return now })
	ctx := context.Background()

	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["u1"] = &store.Account{ID: "u1", Username: "u1", BalanceUpdatedAt: now}
		tx.Accounts["o1"] = &store.Account{ID: "o1", Username: "o1", BalanceUpdatedAt: now}
		return nil
	})
	if _, err := ledger.ExecDeposit(ctx, st, "dep-p16", "u1", "tx1", 10_000, now); err != nil {
		t.Fatal(err)
	}
	// Reserve & settle with explicit PriceVersion (LOG-L1).
	if _, err := ledger.ExecReserveWithPrice(ctx, st, "res-p16", "u1", "", "req-p16", "att1", "price-v2", 4_000, now); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.ExecSettleWithPrice(ctx, st, "set-p16", "u1", "o1", "", "2026-12-18", "req-p16", "att1", "price-v2", 4_000, 1_000, 800, now); err != nil {
		t.Fatal(err)
	}
	_ = st.WithReadLock(func(tx *store.Tx) error {
		if n := len(tx.Ledger); n < 3 || tx.Ledger[1].PriceVersion == nil || *tx.Ledger[1].PriceVersion != "price-v2" || tx.Ledger[2].PriceVersion == nil || *tx.Ledger[2].PriceVersion != "price-v2" {
			t.Fatalf("expected PriceVersion=price-v2 on reserve & settle entries, got %+v", tx.Ledger)
		}
		return nil
	})
	if err := ledger.VerifyLedgerIntegrity(ctx, st); err != nil {
		t.Fatalf("VerifyLedgerIntegrity with PriceVersion failed: %v", err)
	}

	// Drain CashHot below reversal depositD -> must return ErrInsufficientCashHot (LOG-H3).
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.CashHot = 500
		return nil
	})
	if _, _, err := ledger.ExecReorgReversal(ctx, st, "reorg-p16", "u1", "tx1", 2_000, now); !errors.Is(err, ledger.ErrInsufficientCashHot) {
		t.Fatalf("expected ErrInsufficientCashHot when CashHot < depositD, got %v", err)
	}
}
