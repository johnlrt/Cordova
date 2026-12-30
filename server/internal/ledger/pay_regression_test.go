package ledger

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/johnlrt/deliciouscow/server/internal/store"
)

func TestPAYH4_LuaCursorHelpersAndBackwardCompat(t *testing.T) {
	depSrc := reflect.ValueOf(LuaDepositScript).Elem().FieldByName("src").String()
	if !strings.Contains(depSrc, "update_wallet_cursor") || !strings.Contains(depSrc, "KEYS[8]") {
		t.Fatal("LuaDepositScript missing optional atomic wallet-cursor update")
	}
	reorgSrc := reflect.ValueOf(LuaReorgReversalScript).Elem().FieldByName("src").String()
	if !strings.Contains(reorgSrc, "update_wallet_cursor") || !strings.Contains(reorgSrc, "KEYS[7]") {
		t.Fatal("LuaReorgReversalScript missing optional atomic wallet-cursor update")
	}

	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	st, err := store.NewMemoryStore("", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["u1"] = &store.Account{ID: "u1", Username: "u1", CreatedAt: now}
		return nil
	})
	applied, err := ExecDepositWithCursor(context.Background(), st, "dep-1", "u1", "tx1", 5000, now, "addr1", 1, 42)
	if err != nil || !applied {
		t.Fatalf("ExecDepositWithCursor failed: applied=%v err=%v", applied, err)
	}
	cur, err := store.GetWalletCursor(context.Background(), st)
	if err != nil {
		t.Fatal(err)
	}
	if cur.CumulativeCredits["tx1:addr1"] != 5000 || cur.CreditGeneration["tx1:addr1"] != 1 || cur.TxHeights["tx1:addr1"] != 42 {
		t.Fatalf("unexpected cursor after ExecDepositWithCursor: %+v", cur)
	}
	applied, deficit, err := ExecReorgReversalWithCursor(context.Background(), st, "reorg-1", "u1", "tx1", 5000, now, "addr1", 2)
	if err != nil || !applied || deficit != 0 {
		t.Fatalf("ExecReorgReversalWithCursor failed: applied=%v deficit=%d err=%v", applied, deficit, err)
	}
	cur, err = store.GetWalletCursor(context.Background(), st)
	if err != nil {
		t.Fatal(err)
	}
	if cur.CumulativeCredits["tx1:addr1"] != 0 || cur.CreditGeneration["tx1:addr1"] != 2 {
		t.Fatalf("unexpected cursor after ExecReorgReversalWithCursor: %+v", cur)
	}
}

func TestMESHH3_HoldEarningsUpTo(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	st, err := store.NewMemoryStore("", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["o1"] = &store.Account{ID: "o1", Username: "o1", EarningsAvailablePiconero: 300, CreatedAt: now}
		return nil
	})
	applied, held, err := ExecHoldEarningsUpTo(context.Background(), st, "hold-1", "o1", "n1", 500, now)
	if err != nil || !applied || held != 300 {
		t.Fatalf("expected clamped hold (true, 300, nil), got (%v, %d, %v)", applied, held, err)
	}
	// Idempotent replay returns exact prior held amount.
	applied2, held2, err := ExecHoldEarningsUpTo(context.Background(), st, "hold-1", "o1", "n1", 500, now)
	if err != nil || applied2 || held2 != 300 {
		t.Fatalf("expected idempotent replay (false, 300, nil), got (%v, %d, %v)", applied2, held2, err)
	}
	// No available left returns (false, 0, nil).
	applied3, held3, err := ExecHoldEarningsUpTo(context.Background(), st, "hold-2", "o1", "n1", 100, now)
	if err != nil || applied3 || held3 != 0 {
		t.Fatalf("expected no-available (false, 0, nil), got (%v, %d, %v)", applied3, held3, err)
	}
}

func TestMESHH5_PayShadowWithBudget(t *testing.T) {
	src := reflect.ValueOf(LuaPayShadowScript).Elem().FieldByName("src").String()
	if !strings.Contains(src, "budget_exhausted") || !strings.Contains(src, "dec_div_int") || !strings.Contains(src, "KEYS[7]") {
		t.Fatal("LuaPayShadowScript missing atomic budget cap enforcement")
	}
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	st, err := store.NewMemoryStore("", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["o1"] = &store.Account{ID: "o1", Username: "o1", CreatedAt: now}
		tx.PlatformEquity = 1000 // floor(1000/20) = 50 -> total budget = 100 + 50 = 150
		return nil
	})
	ok, err := ExecPayShadowWithBudget(context.Background(), st, "sh-1", "o1", "req-1", 100, 100, 0, now)
	if err != nil || !ok {
		t.Fatalf("expected first shadow pay to succeed, got ok=%v err=%v", ok, err)
	}
	ok, err = ExecPayShadowWithBudget(context.Background(), st, "sh-2", "o1", "req-2", 60, 100, 0, now)
	if !errors.Is(err, ErrBudgetExhausted) || ok {
		t.Fatalf("expected ErrBudgetExhausted on over-budget pay, got ok=%v err=%v", ok, err)
	}
}
