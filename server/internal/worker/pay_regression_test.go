package worker

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/types"
	"github.com/johnlrt/deliciouscow/server/internal/wallet"
)

type failingHoldStore struct {
	*store.MemoryStore
	failAfter atomic.Int32
	calls     atomic.Int32
	err       error
}

func (f *failingHoldStore) WithReadLock(fn func(tx *store.Tx) error) error {
	n := f.calls.Add(1)
	if target := f.failAfter.Load(); target > 0 && n == target {
		return f.err
	}
	return f.MemoryStore.WithReadLock(fn)
}

type fakeLeaseVerifier struct {
	err error
}

func (f fakeLeaseVerifier) Verify(context.Context) error { return f.err }

type payH3RPC struct {
	*wallet.MockWallet
	balance   uint64
	unlocked  uint64
	height    uint64
	transfers *wallet.TransfersResult
	prepCalls int
	relCalls  int
}

func (r *payH3RPC) StoreWallet(context.Context) error { return nil }
func (r *payH3RPC) GetHeight(context.Context) (uint64, error) {
	return r.height, nil
}
func (r *payH3RPC) GetAddress(context.Context) ([]wallet.SubaddressEntry, error) {
	return nil, nil
}
func (r *payH3RPC) ValidateAddressRPC(context.Context, string) (bool, bool, bool, string, error) {
	return true, false, true, r.Network(), nil
}
func (r *payH3RPC) ScanIncoming(context.Context, uint64) ([]wallet.IncomingTransfer, error) {
	if r.transfers == nil {
		return nil, nil
	}
	return r.transfers.In, nil
}
func (r *payH3RPC) GetTransfers(context.Context, uint64) (*wallet.TransfersResult, error) {
	if r.transfers == nil {
		return &wallet.TransfersResult{}, nil
	}
	return r.transfers, nil
}
func (r *payH3RPC) GetTransferByTxID(context.Context, string) ([]wallet.TransferInfo, error) {
	return nil, nil
}
func (r *payH3RPC) PreparePayout(context.Context, []map[string]any) (*wallet.PreparedSplit, error) {
	r.prepCalls++
	return &wallet.PreparedSplit{
		TxMetadataList: []string{"deadbeef"},
		TxHashList:     []string{"txhash1"},
		FeeList:        []uint64{10},
	}, nil
}
func (r *payH3RPC) RelayTx(context.Context, string) (string, error) {
	r.relCalls++
	return "txhash1", nil
}
func (r *payH3RPC) GetBalance(context.Context) (uint64, uint64, error) {
	return r.balance, r.unlocked, nil
}

func TestPAYH1_GetHoldFailClosed(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	base, err := store.NewMemoryStore("", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	mockW := wallet.NewMockWallet("stagenet")
	payoutAddr, err := mockW.CreateSubaddress("payout-op1")
	if err != nil {
		t.Fatal(err)
	}

	if err := base.WithLock(func(tx *store.Tx) error {
		tx.Accounts["op1"] = &store.Account{
			ID:                        "op1",
			Username:                  "op1",
			EarningsPendingPiconero:   50_000_000_000,
			EarningsAvailablePiconero: 50_000_000_000,
			PayoutAddress:             &payoutAddr,
			CreatedAt:                 now,
		}
		tx.CashHot = 100_000_000_000
		tx.Nodes["n1"] = &store.NodeRecord{
			ID:             "n1",
			OwnerAccountID: "op1",
			Status:         "online",
		}
		tx.EarningLots["lot1"] = &store.EarningLot{
			ID:             "lot1",
			NodeID:         "n1",
			OwnerAccountID: "op1",
			AmountPiconero: 50_000_000_000,
			Status:         "pending",
			MaturesAt:      now.Add(-time.Minute),
			CreatedAt:      now.Add(-time.Hour),
		}
		tx.Payouts = append(tx.Payouts, store.PayoutRecord{
			ID:             "qp1",
			AccountID:      "op1",
			AmountPiconero: 20_000_000_000,
			Status:         "queued",
			Destinations:   []store.PayoutDest{{AccountID: "op1", Address: payoutAddr, AmountPiconero: 20_000_000_000}},
			CreatedAt:      now,
			UpdatedAt:      now,
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 1. MaturePendingEarnings: first WithReadLock loads lots/accounts, second is GetHold(n1).
	fst := &failingHoldStore{MemoryStore: base, err: errors.New("redis timeout")}
	fst.failAfter.Store(2)
	MaturePendingEarnings(fst)
	if err := base.WithReadLock(func(tx *store.Tx) error {
		if tx.EarningLots["lot1"].Status != "pending" {
			t.Fatalf("expected lot1 to remain pending on GetHold error, got %s", tx.EarningLots["lot1"].Status)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 2. ProcessPayoutsWithConfig queued payout: GetHold failure must skip WITHOUT cancelling qp1.
	fst2 := &failingHoldStore{MemoryStore: base, err: errors.New("redis timeout")}
	// Call 1: GetControl, Call 2: resumePreparedPayouts, Call 3: GetControl, Call 4: load eligible/queuedPayouts, Call 5: GetHold for qp1.
	fst2.failAfter.Store(5)
	rpc := &payH3RPC{MockWallet: mockW, balance: 100_000_000_000, unlocked: 100_000_000_000, height: 100}
	if err := ProcessPayoutsWithConfig(context.Background(), fst2, rpc, Config{BypassBatchWindow: true}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if rpc.prepCalls != 0 {
		t.Fatalf("expected PreparePayout not called when GetHold failed, got %d", rpc.prepCalls)
	}
	if err := base.WithReadLock(func(tx *store.Tx) error {
		if tx.Payouts[0].Status != "queued" {
			t.Fatalf("expected qp1 to remain queued on GetHold error, got %s", tx.Payouts[0].Status)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 3. ProcessPayoutsWithConfig eligible account: clear qp1, ensure GetHold error skips planning.
	if err := base.WithLock(func(tx *store.Tx) error {
		tx.Payouts = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	fst3 := &failingHoldStore{MemoryStore: base, err: errors.New("redis timeout")}
	// Call 1: GetControl, Call 2: resumePreparedPayouts, Call 3: GetControl, Call 4: load eligible, Call 5: GetHold for op1.
	fst3.failAfter.Store(5)
	if err := ProcessPayoutsWithConfig(context.Background(), fst3, rpc, Config{BypassBatchWindow: true}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if rpc.prepCalls != 0 {
		t.Fatalf("expected PreparePayout not called when eligible GetHold failed, got %d", rpc.prepCalls)
	}
}

func TestPAYH2_LeaseVerifiedBeforeWalletWrites(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	st, err := store.NewMemoryStore("", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	mockW := wallet.NewMockWallet("stagenet")
	payoutAddr, err := mockW.CreateSubaddress("payout-op1")
	if err != nil {
		t.Fatal(err)
	}
	depAddr, err := mockW.CreateSubaddress("dep-u1")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["op1"] = &store.Account{
			ID:                        "op1",
			Username:                  "op1",
			EarningsAvailablePiconero: 50_000_000_000,
			PayoutAddress:             &payoutAddr,
			CreatedAt:                 now,
		}
		tx.Accounts["u1"] = &store.Account{
			ID:             "u1",
			Username:       "u1",
			DepositAddress: depAddr,
			CreatedAt:      now,
		}
		tx.CashHot = 50_000_000_010
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	rpc := &payH3RPC{
		MockWallet: mockW,
		balance:    50_000_000_000,
		unlocked:   50_000_000_000,
		height:     200,
		transfers: &wallet.TransfersResult{
			In: []wallet.IncomingTransfer{
				{TxID: "tx1", Address: depAddr, Amount: 1_000, Confirmations: 12, Height: 188},
			},
		},
	}
	lost := fakeLeaseVerifier{err: ErrPaymentsLeaseLost}

	// PreparePayout blocked
	if err := ProcessPayoutsWithConfig(context.Background(), st, rpc, Config{BypassBatchWindow: true, Lease: lost}); !errors.Is(err, ErrPaymentsLeaseLost) {
		t.Fatalf("expected ErrPaymentsLeaseLost from ProcessPayoutsWithConfig, got %v", err)
	}
	if rpc.prepCalls != 0 {
		t.Fatalf("PreparePayout must not run without valid lease")
	}

	// RelayTx blocked
	if err := relayPreparedList(context.Background(), st, rpc, "p1", []string{"deadbeef"}, []string{"txhash1"},
		[]batchCand{{accountID: "op1", payoutID: "p1", amount: 50_000_000_000}}, []types.Money{10}, nil, false, lost); !errors.Is(err, ErrPaymentsLeaseLost) {
		t.Fatalf("expected ErrPaymentsLeaseLost from relayPreparedList, got %v", err)
	}
	if rpc.relCalls != 0 {
		t.Fatalf("RelayTx must not run without valid lease")
	}

	// Deposit/SaveWalletCursor blocked
	if err := ScanMoneroDepositsWithConfig(context.Background(), st, rpc, Config{Lease: lost}); !errors.Is(err, ErrPaymentsLeaseLost) {
		t.Fatalf("expected ErrPaymentsLeaseLost from ScanMoneroDepositsWithConfig, got %v", err)
	}

	// Verify Lua scripts exist and enforce fencing token/CAS semantics.
	for name, src := range map[string]string{
		"acquire": reflect.ValueOf(acquirePaymentsLeaseScript).Elem().FieldByName("src").String(),
		"renew":   reflect.ValueOf(renewPaymentsLeaseScript).Elem().FieldByName("src").String(),
		"release": reflect.ValueOf(releasePaymentsLeaseScript).Elem().FieldByName("src").String(),
	} {
		if src == "" {
			t.Fatalf("%s script source is empty", name)
		}
	}
	if !strings.Contains(reflect.ValueOf(acquirePaymentsLeaseScript).Elem().FieldByName("src").String(), "INCR") {
		t.Fatal("acquirePaymentsLeaseScript must monotonically INCR fencing token")
	}
}

func TestPAYH3_ReconcileFiltersUnattributedAndBoundsInFlightAge(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	st, err := store.NewMemoryStore("", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if err := st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["u1"] = &store.Account{
			ID:                "u1",
			Username:          "u1",
			DepositAddress:    "known-addr",
			AvailablePiconero: 1000,
			CreatedAt:         now,
		}
		tx.CashHot = 1000
		tx.WalletCursor = &store.WalletCursor{
			LastHeight:        500,
			CumulativeCredits: map[string]types.Money{},
			CreditGeneration:  map[string]int{},
			TxHeights:         map[string]uint64{},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// One fresh uncredited known transfer (500), one stale known transfer (9999, confs=200 > 120),
	// and one unattributed transfer to unknown address (7777).
	// Expected hot = 1000 (cash_hot) + 500 (fresh inFlight) = 1500.
	rpc := &payH3RPC{
		MockWallet: wallet.NewMockWallet("stagenet"),
		balance:    1500,
		unlocked:   1500,
		height:     500,
		transfers: &wallet.TransfersResult{
			In: []wallet.IncomingTransfer{
				{TxID: "fresh", Address: "known-addr", Amount: 500, Confirmations: 5, Height: 495},
				{TxID: "stale", Address: "known-addr", Amount: 9999, Confirmations: 200, Height: 300},
				{TxID: "unknown", Address: "stranger-addr", Amount: 7777, Confirmations: 3, Height: 497},
			},
		},
	}

	rep, err := ReconcileWalletAndLedger(context.Background(), st, rpc, ReconcileConfig{MaxInFlightBlocks: 120})
	if err != nil {
		t.Fatalf("ReconcileWalletAndLedger failed: %v", err)
	}
	if !rep.Balanced {
		t.Fatalf("expected balanced report, got %+v", rep)
	}
	if rep.UnattributedPiconero != 7777 {
		t.Fatalf("expected UnattributedPiconero=7777, got %d", rep.UnattributedPiconero)
	}
}

func TestPAYH4_ScanUpdatesCursorAtomicallyWithDepositAndReorg(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	st, err := store.NewMemoryStore("", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if err := st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["u1"] = &store.Account{
			ID:             "u1",
			Username:       "u1",
			DepositAddress: "dep-addr-1",
			CreatedAt:      now,
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	rpc := &payH3RPC{
		MockWallet: wallet.NewMockWallet("stagenet"),
		height:     100,
		transfers: &wallet.TransfersResult{
			In: []wallet.IncomingTransfer{
				{TxID: "txdep1", Address: "dep-addr-1", Amount: 2500, Confirmations: 12, Height: 88},
			},
		},
	}
	if err := ScanMoneroDepositsWithConfig(context.Background(), st, rpc, Config{}); err != nil {
		t.Fatalf("deposit scan failed: %v", err)
	}
	cur, err := store.GetWalletCursor(context.Background(), st)
	if err != nil {
		t.Fatal(err)
	}
	if cur.CumulativeCredits["txdep1:dep-addr-1"] != 2500 || cur.CreditGeneration["txdep1:dep-addr-1"] != 1 || cur.TxHeights["txdep1:dep-addr-1"] != 88 {
		t.Fatalf("unexpected cursor after deposit: %+v", cur)
	}

	// Simulate reorg dropping confirmed amount to 0.
	rpc.transfers = &wallet.TransfersResult{}
	if err := ScanMoneroDepositsWithConfig(context.Background(), st, rpc, Config{}); err != nil {
		t.Fatalf("reorg scan failed: %v", err)
	}
	cur, err = store.GetWalletCursor(context.Background(), st)
	if err != nil {
		t.Fatal(err)
	}
	if cur.CumulativeCredits["txdep1:dep-addr-1"] != 0 || cur.CreditGeneration["txdep1:dep-addr-1"] != 2 {
		t.Fatalf("unexpected cursor after reorg: %+v", cur)
	}
}
