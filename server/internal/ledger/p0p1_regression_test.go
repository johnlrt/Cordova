package ledger

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/johnlrt/deliciouscow/server/internal/store"
)

// Regression test for GOL-H1: VerifyLedgerIntegrity uses atomic Lua snapshot script.
func TestLedgerSnapshotScriptAndTamperDetection(t *testing.T) {
	src := LuaLedgerSnapshotScript.Hash()
	if src == "" {
		t.Fatal("expected non-empty LuaLedgerSnapshotScript hash")
	}

	st, err := store.NewMemoryStore("", func() time.Time { return time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC) })
	if err != nil {
		t.Fatalf("NewMemoryStore: %v", err)
	}
	ctx := context.Background()
	if err := st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["u1"] = &store.Account{ID: "u1", Username: "u1"}
		return nil
	}); err != nil {
		t.Fatalf("seed account: %v", err)
	}
	if _, err := ExecDeposit(ctx, st, "dep-1", "u1", "tx1", 1000, st.Now()); err != nil {
		t.Fatalf("ExecDeposit: %v", err)
	}
	if err := VerifyLedgerIntegrity(ctx, st); err != nil {
		t.Fatalf("expected valid ledger, got %v", err)
	}

	// Tamper with entry hash -> ErrCorruptLedger.
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Ledger[0].EntryHash = strings.Repeat("f", 64)
		return nil
	})
	if err := VerifyLedgerIntegrity(ctx, st); !errors.Is(err, ErrCorruptLedger) {
		t.Fatalf("expected ErrCorruptLedger on tampered entry, got %v", err)
	}
}
