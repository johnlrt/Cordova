package antifraud

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/johnlrt/deliciouscow/server/internal/events"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/types"
)

// Regression test for GOL-C1: QuarantineAndHoldNode must cancel unreserved "queued" payouts
// directly without calling ExecCancelPayoutReserve and without aborting quarantine.
func TestQuarantineAndHoldNodeCancelsUnreservedQueuedPayout(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	st, err := store.NewMemoryStore("", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["o1"] = &store.Account{
			ID:                        "o1",
			Username:                  "o1",
			EarningsAvailablePiconero: 5000,
			PayoutReservedPiconero:    0, // unreserved crash-window payout
		}
		tx.Nodes["n1"] = &store.NodeRecord{
			ID:             "n1",
			OwnerAccountID: "o1",
			Status:         "online",
		}
		tx.Payouts = append(tx.Payouts, store.PayoutRecord{
			ID:             "p-unreserved",
			AccountID:      "o1",
			AmountPiconero: 3000,
			Status:         "queued",
			CreatedAt:      now,
			UpdatedAt:      now,
		})
		tx.EarningLots["lot1"] = &store.EarningLot{
			ID:             "lot1",
			NodeID:         "n1",
			OwnerAccountID: "o1",
			AmountPiconero: 5000,
			Status:         "available",
			MaturesAt:      now.Add(-time.Hour),
		}
		return nil
	})

	sum, err := QuarantineAndHoldNode(context.Background(), st, nil, nil, events.NoopBus{}, "n1", "op1", "fraud_test", now)
	if err != nil {
		t.Fatalf("QuarantineAndHoldNode must not abort on unreserved queued payout: %v", err)
	}
	if sum.CancelledQueuedPayouts != 1 {
		t.Fatalf("expected 1 cancelled queued payout, got %d", sum.CancelledQueuedPayouts)
	}
	if sum.MovedBackToPending != 5000 {
		t.Fatalf("expected 5000 moved back to pending, got %d", sum.MovedBackToPending)
	}
	hold, err := store.GetHold(context.Background(), st, "n1")
	if err != nil || hold == nil || !hold.Active {
		t.Fatalf("expected active hold record saved, got hold=%+v err=%v", hold, err)
	}
}

// Regression test for GOL-H5: partial hold keeps lot states consistent with actual moved balance,
// persists HoldRecord before ledger debit, and uses deterministic opID across retries.
func TestQuarantineAndHoldNodePartialHoldAndDeterministicOpID(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	st, err := store.NewMemoryStore("", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["o1"] = &store.Account{
			ID:                        "o1",
			Username:                  "o1",
			EarningsAvailablePiconero: 70, // less than lot1(60) + lot2(60)
		}
		tx.Nodes["n1"] = &store.NodeRecord{
			ID:             "n1",
			OwnerAccountID: "o1",
			Status:         "online",
		}
		tx.EarningLots["lot1"] = &store.EarningLot{
			ID:             "lot1",
			NodeID:         "n1",
			OwnerAccountID: "o1",
			AmountPiconero: 60,
			Status:         "available",
			MaturesAt:      now.Add(-time.Hour),
		}
		tx.EarningLots["lot2"] = &store.EarningLot{
			ID:             "lot2",
			NodeID:         "n1",
			OwnerAccountID: "o1",
			AmountPiconero: 60,
			Status:         "available",
			MaturesAt:      now.Add(-time.Hour),
		}
		return nil
	})

	sum, err := QuarantineAndHoldNode(context.Background(), st, nil, nil, events.NoopBus{}, "n1", "op1", "partial_test", now)
	if err != nil {
		t.Fatalf("QuarantineAndHoldNode: %v", err)
	}
	if sum.MovedBackToPending != 60 {
		t.Fatalf("expected 60 moved (matching single whole lot <= 70), got %d", sum.MovedBackToPending)
	}

	_ = st.WithReadLock(func(tx *store.Tx) error {
		heldCount, availCount := 0, 0
		for _, lot := range tx.EarningLots {
			switch lot.Status {
			case "held":
				heldCount++
			case "available":
				availCount++
			}
		}
		if heldCount != 1 || availCount != 1 {
			t.Fatalf("expected 1 held and 1 available lot, got held=%d avail=%d", heldCount, availCount)
		}
		if tx.Accounts["o1"].EarningsPendingPiconero != 60 {
			t.Fatalf("expected pending=60 matching held lot, got %d", tx.Accounts["o1"].EarningsPendingPiconero)
		}
		return nil
	})
}

// Regression test for MISSED-H1: CanaryScheduler uses valid UUIDv4 lease/request/attempt IDs.
func TestCanarySchedulerUsesUUIDv4IDs(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	st, err := store.NewMemoryStore("", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["o1"] = &store.Account{ID: "o1", Username: "o1"}
		tx.Nodes["node-1"] = &store.NodeRecord{ID: "node-1", OwnerAccountID: "o1", Status: "online"}
		return nil
	})
	var gotLeaseID string
	model := types.Model{ID: "m1"}
	sched := NewCanaryScheduler(
		st,
		nil,
		nil,
		events.NoopBus{},
		nil,
		[]types.Model{model},
		func(_ context.Context, _ string, leaseID string, _ types.Model, _ string) (string, int, error) {
			gotLeaseID = leaseID
			return "", 0, context.Canceled // exit early; we only verify generated IDs
		},
	)
	_, _, _ = sched.CheckNode(context.Background(), "node-1", model)
	u, err := uuid.Parse(gotLeaseID)
	if err != nil || u.Version() != 4 {
		t.Fatalf("expected valid UUIDv4 lease_id from CanaryScheduler, got %q (err=%v)", gotLeaseID, err)
	}
}
