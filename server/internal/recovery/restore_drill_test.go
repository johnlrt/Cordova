package recovery_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/johnlrt/deliciouscow/server/internal/ledger"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/redis/go-redis/v9"
)

func TestRestoreDrillSeedAndVerify(t *testing.T) {
	seedAddr := os.Getenv("RESTORE_DRILL_SEED_ADDR")
	verifyAddr := os.Getenv("RESTORE_DRILL_VERIFY_ADDR")
	if seedAddr == "" && verifyAddr == "" {
		t.Skip("set RESTORE_DRILL_SEED_ADDR or RESTORE_DRILL_VERIFY_ADDR to execute restore drill phases")
	}

	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)
	ctx := context.Background()

	if seedAddr != "" {
		rdb := redis.NewClient(&redis.Options{Addr: seedAddr})
		defer rdb.Close()
		rs := store.NewRedisStoreFromClient(rdb, "cv:v1:", false, func() time.Time { return now })
		if _, err := rs.MigrateFromLegacy(ctx, ""); err != nil {
			t.Fatalf("MigrateFromLegacy: %v", err)
		}
		_ = rs.WithLock(func(tx *store.Tx) error {
			tx.Accounts["u-drill"] = &store.Account{ID: "u-drill", Username: "u-drill", BalanceUpdatedAt: now}
			tx.Accounts["o-drill"] = &store.Account{ID: "o-drill", Username: "o-drill", BalanceUpdatedAt: now}
			return nil
		})
		if _, err := ledger.ExecDeposit(ctx, rs, "drill-dep-1", "u-drill", "drill-tx-1", 10_000_000_000, now); err != nil {
			t.Fatal(err)
		}
		if _, err := ledger.ExecReserve(ctx, rs, "drill-res-1", "u-drill", "", "drill-req-1", "a1", 2_000_000_000, now); err != nil {
			t.Fatal(err)
		}
		if _, err := ledger.ExecSettle(ctx, rs, "drill-set-1", "u-drill", "o-drill", "", "2026-12-14", "drill-req-1", "a1", 2_000_000_000, 2_000_000_000, 1_600_000_000, now); err != nil {
			t.Fatal(err)
		}
		if _, err := ledger.ExecMatureEarnings(ctx, rs, "drill-mat-1", "o-drill", 1_600_000_000, now.Add(25*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if err := ledger.VerifyLedgerIntegrity(ctx, rs); err != nil {
			t.Fatalf("seed VerifyLedgerIntegrity: %v", err)
		}
		// Trigger BGSAVE/RDB persistence barrier
		_ = rdb.Save(ctx).Err()
		head, _ := rdb.Get(ctx, "cv:v1:ledger-head").Result()
		t.Logf("seeded restore drill state cleanly ledger_head=%s", head)
	}

	if verifyAddr != "" {
		rdb := redis.NewClient(&redis.Options{Addr: verifyAddr})
		defer rdb.Close()
		rs := store.NewRedisStoreFromClient(rdb, "cv:v1:", false, func() time.Time { return now })
		if err := rs.EnsureSchemaVersion(ctx, store.SchemaVersion); err != nil {
			t.Fatalf("post-restore EnsureSchemaVersion: %v", err)
		}
		if err := ledger.VerifyLedgerIntegrity(ctx, rs); err != nil {
			t.Fatalf("post-restore VerifyLedgerIntegrity failed: %v", err)
		}
		uBal, err := ledger.GetBalance(ctx, rs, "u-drill")
		if err != nil || uBal.AvailablePiconero != "8000000000" {
			t.Fatalf("post-restore user balance mismatch: %+v err=%v", uBal, err)
		}
		oBal, err := ledger.GetBalance(ctx, rs, "o-drill")
		if err != nil || oBal.EarningsAvailablePiconero != "1600000000" {
			t.Fatalf("post-restore owner earnings mismatch: %+v err=%v", oBal, err)
		}
		pb, err := ledger.GetPlatformBalances(ctx, rs)
		if err != nil || pb.Equity != 400_000_000 || pb.CashHot != 10_000_000_000 {
			t.Fatalf("post-restore platform balances mismatch: %+v err=%v", pb, err)
		}
	}
}
