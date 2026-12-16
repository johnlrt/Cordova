package worker_test

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/johnlrt/deliciouscow/server/internal/ledger"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/types"
	"github.com/johnlrt/deliciouscow/server/internal/wallet"
	"github.com/johnlrt/deliciouscow/server/internal/worker"
)

func TestWorkerMaturityAndMoneroScan(t *testing.T) {
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	st, _ := store.NewMemoryStore("", func() time.Time { return now })
	subaddr := "5" + string(make([]byte, 94))
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["u1"] = &store.Account{
			ID:                      "u1",
			DepositAddress:          subaddr,
			EarningsPendingPiconero: 5000,
			BalanceUpdatedAt:        now,
		}
		tx.EarningLots["lot-u1"] = &store.EarningLot{
			ID:             "lot-u1",
			SettlementID:   "settle-u1",
			NodeID:         "n-u1",
			OwnerAccountID: "u1",
			AmountPiconero: 5000,
			Status:         "pending",
			MaturesAt:      now.Add(-time.Minute),
			CreatedAt:      now.Add(-25 * time.Hour),
		}
		return nil
	})

	worker.MaturePendingEarnings(st)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "get_transfers":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"result": map[string]any{
					"in": []map[string]any{{
						"txid":          "tx999",
						"address":       subaddr,
						"amount":        123456,
						"confirmations": 12,
						"locked":        false,
					}},
				},
			})
		case "transfer_split":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"result": map[string]any{
					"tx_hash_list":     []string{"payout-tx-1"},
					"tx_metadata_list": []string{"metahex"},
					"fee_list":         []uint64{100},
					"amount_list":      []uint64{10000000000},
				},
			})
		case "relay_tx":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"result":  map[string]any{"tx_hash": "payout-tx-1"},
			})
		}
	}))
	defer srv.Close()

	rpc := wallet.NewMoneroRPCWallet(srv.URL, "stagenet")
	worker.ScanMoneroDeposits(context.Background(), st, rpc)
	// Second scan must be idempotent
	worker.ScanMoneroDeposits(context.Background(), st, rpc)

	// Set eligible payout address and earnings >= minimum (10_000_000_000)
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["u1"].PayoutAddress = &subaddr
		tx.Accounts["u1"].EarningsAvailablePiconero = 10_000_000_000
		tx.CashHot += 10_000_000_100
		tx.PlatformEquity += 100
		return nil
	})
	worker.ProcessPayouts(context.Background(), st, rpc)

	_ = st.WithReadLock(func(tx *store.Tx) error {
		acc := tx.Accounts["u1"]
		if acc.EarningsPendingPiconero != 0 || acc.EarningsAvailablePiconero != 0 || acc.PayoutReservedPiconero != 0 {
			t.Fatalf("unexpected earnings after payout: pending=%d avail=%d res=%d", acc.EarningsPendingPiconero, acc.EarningsAvailablePiconero, acc.PayoutReservedPiconero)
		}
		if acc.AvailablePiconero != 123456 {
			t.Fatalf("expected deposit 123456, got %d", acc.AvailablePiconero)
		}
		if len(tx.Deposits) != 1 || len(tx.Payouts) != 1 || tx.Payouts[0].Status != "broadcast" {
			t.Fatalf("unexpected deposits/payouts: deps=%d payouts=%+v", len(tx.Deposits), tx.Payouts)
		}
		return nil
	})
}

func TestAllocateBatchFeesNoOverflowAndMultiRecipientPayout(t *testing.T) {
	// 1e9 * 1e10 = 1e19 > math.MaxInt64; must not overflow.
	totalFee := types.Money(1_000_000_000)
	amounts := []types.Money{10_000_000_000, 500_000_000_000, 1_000_000_000_000}
	if uint64(totalFee)*uint64(amounts[0]) <= math.MaxInt64 {
		t.Fatal("expected test inputs to exceed MaxInt64 in raw product")
	}
	shares, err := worker.AllocateBatchFees(totalFee, amounts)
	if err != nil {
		t.Fatalf("AllocateBatchFees failed: %v", err)
	}
	var sum types.Money
	for i, s := range shares {
		if s < 0 || s > totalFee {
			t.Fatalf("share[%d] out of bounds: %d", i, s)
		}
		sum += s
	}
	if sum != totalFee {
		t.Fatalf("sum(shares)=%d != totalFee=%d", sum, totalFee)
	}

	// End-to-end multi-recipient payout batch where each amount >= 0.01 XMR and fee = 0.001 XMR.
	now := time.Date(2026, 12, 15, 0, 5, 0, 0, time.UTC)
	st, _ := store.NewMemoryStore("", func() time.Time { return now })
	sub1 := "5" + string(make([]byte, 94))
	sub2 := "7" + string(make([]byte, 94))
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["o1"] = &store.Account{
			ID:                        "o1",
			PayoutAddress:             &sub1,
			EarningsAvailablePiconero: 10_000_000_000, // 0.01 XMR
			BalanceUpdatedAt:          now,
		}
		tx.Accounts["o2"] = &store.Account{
			ID:                        "o2",
			PayoutAddress:             &sub2,
			EarningsAvailablePiconero: 20_000_000_000, // 0.02 XMR
			BalanceUpdatedAt:          now,
		}
		tx.CashHot = 31_000_000_000
		tx.PlatformEquity = 1_000_000_000
		return nil
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "transfer_split":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"result": map[string]any{
					"tx_hash_list":     []string{"payout-tx-multi-1"},
					"tx_metadata_list": []string{"metahex-multi"},
					"fee_list":         []uint64{1_000_000_000},
					"amount_list":      []uint64{30_000_000_000},
				},
			})
		case "relay_tx":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"result":  map[string]any{"tx_hash": "payout-tx-multi-1"},
			})
		}
	}))
	defer srv.Close()

	rpc := wallet.NewMoneroRPCWallet(srv.URL, "stagenet")
	worker.ProcessPayouts(context.Background(), st, rpc)

	_ = st.WithReadLock(func(tx *store.Tx) error {
		if len(tx.Payouts) != 2 {
			t.Fatalf("expected 2 payouts, got %d", len(tx.Payouts))
		}
		var feeSum types.Money
		for _, p := range tx.Payouts {
			if p.Status != "broadcast" {
				t.Fatalf("expected broadcast status, got %s", p.Status)
			}
			if p.FeePiconero <= 0 {
				t.Fatalf("expected positive fee share, got %d", p.FeePiconero)
			}
			feeSum += p.FeePiconero
		}
		if feeSum != 1_000_000_000 {
			t.Fatalf("expected feeSum=1000000000, got %d", feeSum)
		}
		_, _, balanced := ledger.Reconcile(tx)
		if !balanced {
			t.Fatal("ledger reconciliation failed after multi-recipient payout")
		}
		return nil
	})
}
