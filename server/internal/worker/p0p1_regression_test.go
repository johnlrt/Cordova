package worker_test

import (
	"context"
	"crypto/rand"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/johnlrt/deliciouscow/server/internal/ledger"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/types"
	"github.com/johnlrt/deliciouscow/server/internal/wallet"
	"github.com/johnlrt/deliciouscow/server/internal/worker"
)

type failingReadStore struct {
	store.Store
	failRead atomic.Bool
}

func (f *failingReadStore) WithReadLock(fn func(tx *store.Tx) error) error {
	if f.failRead.Load() {
		return errors.New("injected read lock failure")
	}
	return f.Store.WithReadLock(fn)
}

type cursorTrackingStore struct {
	store.Store
	cursorSaves atomic.Int32
}

func (c *cursorTrackingStore) WithLock(fn func(tx *store.Tx) error) error {
	return c.Store.WithLock(func(tx *store.Tx) error {
		before := tx.WalletCursor
		err := fn(tx)
		if err == nil && tx.WalletCursor != before {
			c.cursorSaves.Add(1)
		}
		return err
	})
}

type stubRPC struct {
	wallet.RPCClient
	height      uint64
	balTotal    uint64
	balUnlocked uint64
	transfers   *wallet.TransfersResult
	trErr       error
	relayCalls  atomic.Int32
	prepRes     *wallet.PreparedSplit
	prepErr     error
	network     string
	confs       int
	minPayout   types.Money
}

func (s *stubRPC) Network() string                    { return s.network }
func (s *stubRPC) ConfirmationsRequired() int         { return s.confs }
func (s *stubRPC) MinimumPayoutPiconero() types.Money { return s.minPayout }
func (s *stubRPC) ValidateAddress(string) bool        { return true }
func (s *stubRPC) ValidateAddressRPC(context.Context, string) (bool, bool, bool, string, error) {
	return true, false, true, "stagenet", nil
}
func (s *stubRPC) GetHeight(context.Context) (uint64, error) { return s.height, nil }
func (s *stubRPC) GetBalance(context.Context) (uint64, uint64, error) {
	return s.balTotal, s.balUnlocked, nil
}
func (s *stubRPC) GetTransfers(context.Context, uint64) (*wallet.TransfersResult, error) {
	if s.trErr != nil {
		return nil, s.trErr
	}
	if s.transfers == nil {
		return &wallet.TransfersResult{}, nil
	}
	return s.transfers, nil
}
func (s *stubRPC) PreparePayout(context.Context, []map[string]any) (*wallet.PreparedSplit, error) {
	if s.prepErr != nil {
		return nil, s.prepErr
	}
	return s.prepRes, nil
}
func (s *stubRPC) RelayTx(context.Context, string) (string, error) {
	s.relayCalls.Add(1)
	return "txhash-relayed", nil
}
func (s *stubRPC) GetTransferByTxID(context.Context, string) ([]wallet.TransferInfo, error) {
	return nil, nil
}

// Regression test for GOL-C1: queued payout left unreserved after crash is reserved before prepare/relay,
// or cancelled cleanly if earnings are insufficient or account is held.
func TestQueuedPayoutCrashResumeReservesBeforePrepare(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	st, err := store.NewMemoryStore("", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	payAddr := "55testaddr"
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.CashHot = 200_000_000_000
		tx.PlatformEquity = 100_000_000_000
		tx.Accounts["o1"] = &store.Account{
			ID:                        "o1",
			Username:                  "o1",
			EarningsAvailablePiconero: 100_000_000_000,
			PayoutAddress:             &payAddr,
			CreatedAt:                 now.Add(-48 * time.Hour),
		}
		tx.Accounts["o2"] = &store.Account{
			ID:                        "o2",
			Username:                  "o2",
			EarningsAvailablePiconero: 10, // insufficient for queued 50e9
			PayoutAddress:             &payAddr,
			CreatedAt:                 now.Add(-48 * time.Hour),
		}
		tx.Payouts = append(tx.Payouts,
			store.PayoutRecord{
				ID:             "q-ok",
				AccountID:      "o1",
				AmountPiconero: 50_000_000_000,
				Status:         "queued",
				Destinations:   []store.PayoutDest{{AccountID: "o1", Address: payAddr, AmountPiconero: 50_000_000_000}},
				CreatedAt:      now.Add(-time.Minute),
				UpdatedAt:      now.Add(-time.Minute),
			},
			store.PayoutRecord{
				ID:             "q-insuff",
				AccountID:      "o2",
				AmountPiconero: 50_000_000_000,
				Status:         "queued",
				Destinations:   []store.PayoutDest{{AccountID: "o2", Address: payAddr, AmountPiconero: 50_000_000_000}},
				CreatedAt:      now.Add(-time.Minute),
				UpdatedAt:      now.Add(-time.Minute),
			},
		)
		return nil
	})

	metaKey := make([]byte, 32)
	_, _ = rand.Read(metaKey)
	rpc := &stubRPC{
		network:     "stagenet",
		confs:       10,
		minPayout:   1_000_000_000,
		height:      100,
		balTotal:    200_000_000_000,
		balUnlocked: 200_000_000_000,
		prepRes: &wallet.PreparedSplit{
			TxMetadataList: []string{"deadbeef"},
			TxHashList:     []string{"tx-q-ok"},
			FeeList:        []uint64{1000},
		},
	}

	if err := worker.ProcessPayoutsWithConfig(context.Background(), st, rpc, worker.Config{
		TxMetadataKey:     metaKey,
		TxMetadataKeyID:   "k1",
		BypassBatchWindow: true,
		StrictC8:          false,
	}); err != nil {
		t.Fatalf("ProcessPayoutsWithConfig: %v", err)
	}

	_ = st.WithReadLock(func(tx *store.Tx) error {
		statusByID := map[string]string{}
		for _, p := range tx.Payouts {
			statusByID[p.ID] = p.Status
		}
		if statusByID["q-ok"] != "broadcast" {
			t.Fatalf("expected q-ok broadcast, got %q", statusByID["q-ok"])
		}
		if statusByID["q-insuff"] != "cancelled" {
			t.Fatalf("expected q-insuff cancelled, got %q", statusByID["q-insuff"])
		}
		if _, ok := tx.Tombstones["payout:q-ok:reserve"]; !ok {
			t.Fatal("expected reserve tombstone for q-ok")
		}
		return nil
	})
}

// Regression test for GOL-C2: WithReadLock error during deposit scan must abort immediately
// without running Pass 2 reversals, freezing accounts, or saving cursor.
func TestScanMoneroDepositsAbortsOnWithReadLockError(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	base, err := store.NewMemoryStore("", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	depAddr := "55depaddr"
	_ = base.WithLock(func(tx *store.Tx) error {
		tx.Accounts["u1"] = &store.Account{
			ID:             "u1",
			Username:       "u1",
			DepositAddress: depAddr,
		}
		tx.Deposits = append(tx.Deposits, store.DepositRecord{
			ID:             "d1",
			AccountID:      "u1",
			TxID:           "tx1",
			AmountPiconero: 5000,
			Status:         "credited",
		})
		return nil
	})
	if _, err := ledger.ExecDeposit(ctx, base, "dep-tx1", "u1", "tx1", 5000, now); err != nil {
		t.Fatal(err)
	}
	_ = store.SaveWalletCursor(ctx, base, &store.WalletCursor{
		LastHeight:        100,
		CumulativeCredits: map[string]types.Money{"tx1:" + depAddr: 5000},
		CreditGeneration:  map[string]int{"tx1:" + depAddr: 1},
		TxHeights:         map[string]uint64{"tx1:" + depAddr: 100},
	})

	wrapped := &failingReadStore{Store: base}
	wrapped.failRead.Store(true)

	rpc := &stubRPC{
		network: "stagenet",
		confs:   10,
		height:  110,
		transfers: &wallet.TransfersResult{
			In: []wallet.IncomingTransfer{{TxID: "tx1", Address: depAddr, Amount: 5000, Confirmations: 10, Height: 100}},
		},
	}

	if err := worker.ScanMoneroDepositsWithConfig(ctx, wrapped, rpc, worker.Config{StrictC8: true}); err == nil {
		t.Fatal("expected error when WithReadLock fails")
	}

	// Verify no reorg reversal occurred and account is NOT frozen.
	_ = base.WithReadLock(func(tx *store.Tx) error {
		if tx.Accounts["u1"].Frozen {
			t.Fatal("account u1 must not be frozen when WithReadLock fails")
		}
		if tx.Accounts["u1"].AvailablePiconero != 5000 {
			t.Fatalf("expected balance untouched (5000), got %d", tx.Accounts["u1"].AvailablePiconero)
		}
		for opID := range tx.Tombstones {
			if len(opID) >= 6 && opID[:6] == "reorg:" {
				t.Fatalf("unexpected reorg reversal tombstone %q", opID)
			}
		}
		return nil
	})
}

// Regression test for GOL-H2: ReconcileWalletAndLedger propagates GetTransfers RPC errors.
func TestReconcilePropagatesGetTransfersError(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	st, err := store.NewMemoryStore("", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	rpc := &stubRPC{
		network:  "stagenet",
		confs:    10,
		balTotal: 0,
		trErr:    errors.New("rpc timeout"),
	}
	if _, err := worker.ReconcileWalletAndLedger(context.Background(), st, rpc, worker.ReconcileConfig{}); err == nil {
		t.Fatal("expected ReconcileWalletAndLedger to propagate GetTransfers error")
	}
}

// Regression test for GOL-H2: relay checks ledger CashHot >= batchAmount + fee BEFORE RelayTx.
func TestRelayPreparedChecksCashHotBeforeRelay(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	st, err := store.NewMemoryStore("", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	payAddr := "55testaddr"
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.CashHot = 40_000_000_000 // LESS than payout 50e9 + fee 1000
		tx.Accounts["o1"] = &store.Account{
			ID:                        "o1",
			Username:                  "o1",
			EarningsAvailablePiconero: 50_000_000_000,
			PayoutAddress:             &payAddr,
			CreatedAt:                 now.Add(-48 * time.Hour),
		}
		return nil
	})
	rpc := &stubRPC{
		network:     "stagenet",
		confs:       10,
		minPayout:   1_000_000_000,
		height:      100,
		balTotal:    60_000_000_000,
		balUnlocked: 60_000_000_000,
		prepRes: &wallet.PreparedSplit{
			TxMetadataList: []string{"deadbeef"},
			TxHashList:     []string{"tx-low-hot"},
			FeeList:        []uint64{1000},
		},
	}
	err = worker.ProcessPayoutsWithConfig(context.Background(), st, rpc, worker.Config{
		BypassBatchWindow: true,
		StrictC8:          false,
	})
	if !errors.Is(err, worker.ErrInsufficientHotLiquidity) {
		t.Fatalf("expected ErrInsufficientHotLiquidity, got %v", err)
	}
	if rpc.relayCalls.Load() != 0 {
		t.Fatalf("expected 0 RelayTx calls when CashHot < needed, got %d", rpc.relayCalls.Load())
	}
}

// Regression test for GOL-H6: WalletCursor is saved immediately after each deposit/reversal mutation.
func TestScanMoneroDepositsPersistsCursorPerMutation(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	base, err := store.NewMemoryStore("", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	depAddr := "55depaddr"
	_ = base.WithLock(func(tx *store.Tx) error {
		tx.Accounts["u1"] = &store.Account{ID: "u1", Username: "u1", DepositAddress: depAddr}
		return nil
	})

	wrapped := &cursorTrackingStore{Store: base}
	rpc := &stubRPC{
		network: "stagenet",
		confs:   10,
		height:  110,
		transfers: &wallet.TransfersResult{
			In: []wallet.IncomingTransfer{
				{TxID: "tx1", Address: depAddr, Amount: 1000, Confirmations: 10, Height: 100},
				{TxID: "tx2", Address: depAddr, Amount: 2000, Confirmations: 10, Height: 101},
			},
		},
	}

	if err := worker.ScanMoneroDepositsWithConfig(context.Background(), wrapped, rpc, worker.Config{StrictC8: true}); err != nil {
		t.Fatalf("ScanMoneroDepositsWithConfig: %v", err)
	}
	// Expect at least 3 saves: after tx1 credit, after tx2 credit, and final cursor save.
	if got := wrapped.cursorSaves.Load(); got < 3 {
		t.Fatalf("expected >= 3 WalletCursor saves (per-mutation + final), got %d", got)
	}
}
