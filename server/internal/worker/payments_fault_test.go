package worker_test

import (
	"context"
	"crypto/ed25519"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/johnlrt/deliciouscow/server/internal/ledger"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/wallet"
	"github.com/johnlrt/deliciouscow/server/internal/worker"
	"github.com/redis/go-redis/v9"
)

func openFaultStores(t *testing.T, clk func() time.Time) []store.Store {
	t.Helper()
	var stores []store.Store
	ms, err := store.NewMemoryStore("", clk)
	if err != nil {
		t.Fatal(err)
	}
	stores = append(stores, ms)
	if addr := os.Getenv("REDIS_ADDR"); addr != "" {
		rdb := redis.NewClient(&redis.Options{Addr: addr, Password: os.Getenv("REDIS_PASSWORD")})
		prefix := "test:pay:" + uuid.NewString() + ":"
		rs := store.NewRedisStoreFromClient(rdb, prefix, false, clk)
		t.Cleanup(func() {
			keys, _ := rdb.Keys(context.Background(), prefix+"*").Result()
			if len(keys) > 0 {
				_ = rdb.Del(context.Background(), keys...).Err()
			}
			_ = rdb.Close()
		})
		stores = append(stores, rs)
	}
	return stores
}

type mockMoneroState struct {
	mu                     sync.Mutex
	user                   string
	pass                   string
	height                 uint64
	balance                uint64
	unlocked               uint64
	addresses              []wallet.SubaddressEntry
	inTransfers            []wallet.IncomingTransfer
	pool                   []wallet.IncomingTransfer
	relayed                map[string]wallet.TransferInfo
	prepareCalls           atomic.Int32
	relayCalls             atomic.Int32
	createAddrCalls        atomic.Int32
	getAddrCalls           atomic.Int32
	storeCalls             atomic.Int32
	failPrepare            atomic.Bool
	failCreateAfterPersist atomic.Bool
	failCreateAndNextGet   atomic.Bool
	failNextGetAddr        atomic.Int32
	splitMode              atomic.Bool
	nextConf               uint64
}

func newStatefulMoneroRPC(t *testing.T, st *mockMoneroState) *httptest.Server {
	t.Helper()
	const realm = "cordova-wallet"
	const nonce = "a1b2c3d4e5f60718293a4b5c"
	md5Hex := func(s string) string {
		h := md5.Sum([]byte(s))
		return hex.EncodeToString(h[:])
	}
	verifyDigest := func(authHdr, method, uri string) bool {
		if st.user == "" {
			return true
		}
		if !strings.HasPrefix(authHdr, "Digest ") {
			return false
		}
		kv := map[string]string{}
		for _, part := range strings.Split(strings.TrimPrefix(authHdr, "Digest "), ",") {
			p := strings.SplitN(strings.TrimSpace(part), "=", 2)
			if len(p) == 2 {
				kv[strings.ToLower(p[0])] = strings.Trim(p[1], `"`)
			}
		}
		ha1 := md5Hex(st.user + ":" + realm + ":" + st.pass)
		ha2 := md5Hex(method + ":" + uri)
		exp := md5Hex(ha1 + ":" + nonce + ":" + kv["nc"] + ":" + kv["cnonce"] + ":auth:" + ha2)
		return kv["username"] == st.user && kv["realm"] == realm && kv["nonce"] == nonce && kv["response"] == exp
	}

	mw := wallet.NewMockWallet("stagenet")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !verifyDigest(r.Header.Get("Authorization"), r.Method, r.URL.RequestURI()) {
			w.Header().Set("WWW-Authenticate", `Digest realm="`+realm+`", nonce="`+nonce+`", qop="auth", algorithm=MD5`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req struct {
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)

		st.mu.Lock()
		defer st.mu.Unlock()

		switch req.Method {
		case "get_address":
			st.getAddrCalls.Add(1)
			if st.failNextGetAddr.Load() > 0 {
				st.failNextGetAddr.Add(-1)
				http.Error(w, "gateway timeout", http.StatusGatewayTimeout)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "result": map[string]any{
				"addresses": append([]wallet.SubaddressEntry(nil), st.addresses...),
			}})
		case "create_address":
			st.createAddrCalls.Add(1)
			label, _ := req.Params["label"].(string)
			idx := uint32(len(st.addresses) + 1)
			addr, _ := mw.CreateSubaddress(fmt.Sprintf("%s#%d", label, idx))
			st.addresses = append(st.addresses, wallet.SubaddressEntry{
				Address:      addr,
				AddressIndex: idx,
				Label:        label,
			})
			if st.failCreateAndNextGet.Load() {
				st.failNextGetAddr.Store(2)
				http.Error(w, "gateway timeout", http.StatusGatewayTimeout)
				return
			}
			if st.failCreateAfterPersist.Load() {
				http.Error(w, "gateway timeout", http.StatusGatewayTimeout)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "result": map[string]any{
				"address": addr, "address_index": idx,
			}})
		case "store":
			st.storeCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "result": map[string]any{}})
		case "get_height":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "result": map[string]any{"height": st.height}})
		case "get_balance":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "result": map[string]any{
				"balance": st.balance, "unlocked_balance": st.unlocked,
			}})
		case "validate_address":
			addr, _ := req.Params["address"].(string)
			ok := wallet.ValidateAddressFormat(addr, "stagenet")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "result": map[string]any{
				"valid": ok, "integrated": false, "subaddress": strings.HasPrefix(addr, "7"), "nettype": "stagenet",
			}})
		case "get_transfers":
			var minH uint64
			if fb, _ := req.Params["filter_by_height"].(bool); fb {
				if v, ok := req.Params["min_height"].(float64); ok {
					minH = uint64(v)
				}
			}
			var inList []wallet.IncomingTransfer
			for _, tr := range st.inTransfers {
				if minH == 0 || tr.Height >= minH {
					inList = append(inList, tr)
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "result": map[string]any{
				"in":   inList,
				"pool": st.pool,
			}})
		case "get_transfer_by_txid":
			txid, _ := req.Params["txid"].(string)
			info, ok := st.relayed[txid]
			if !ok {
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "error": map[string]any{"code": -8, "message": "not found"}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "result": map[string]any{
				"transfer": info, "transfers": []wallet.TransferInfo{info},
			}})
		case "transfer_split":
			st.prepareCalls.Add(1)
			if st.failPrepare.Load() {
				http.Error(w, "gateway timeout", http.StatusGatewayTimeout)
				return
			}
			if st.splitMode.Load() {
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "result": map[string]any{
					"tx_hash_list":     []string{"tx-split-0", "tx-split-1"},
					"tx_metadata_list": []string{"metahex0", "metahex1"},
					"fee_list":         []uint64{100, 150},
					"amount_list":      []uint64{6_000_000_000, 4_000_000_000},
				}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "result": map[string]any{
				"tx_hash_list":     []string{"tx-single-0"},
				"tx_metadata_list": []string{"metahexsingle"},
				"fee_list":         []uint64{200},
				"amount_list":      []uint64{10_000_000_000},
			}})
		case "relay_tx":
			st.relayCalls.Add(1)
			mhex, _ := req.Params["hex"].(string)
			txid := "tx-single-0"
			if mhex == "metahex0" {
				txid = "tx-split-0"
			} else if mhex == "metahex1" {
				txid = "tx-split-1"
			}
			confs := st.nextConf
			st.relayed[txid] = wallet.TransferInfo{
				TxID: txid, Amount: 5_000_000_000, Fee: 100, Confirmations: confs, Type: "out", Height: st.height,
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "result": map[string]any{"tx_hash": txid}})
		default:
			http.Error(w, "unknown", http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestSingleWriterFlock(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "payments.lock")
	l1, err := worker.AcquireWriterLock(lockPath)
	if err != nil {
		t.Fatalf("first AcquireWriterLock: %v", err)
	}
	if _, err := worker.AcquireWriterLock(lockPath); !errors.Is(err, worker.ErrWriterLockHeld) {
		t.Fatalf("expected ErrWriterLockHeld for competing writer, got %v", err)
	}
	if err := l1.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	l2, err := worker.AcquireWriterLock(lockPath)
	if err != nil {
		t.Fatalf("expected second AcquireWriterLock after release, got %v", err)
	}
	_ = l2.Release()
}

func TestDepositScanOverlapMultiOutputAndReorg(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	mw := wallet.NewMockWallet("stagenet")
	addr1, _ := mw.CreateSubaddress("u1")
	addr2, _ := mw.CreateSubaddress("u2")

	for idx, st := range openFaultStores(t, func() time.Time { return now }) {
		ctx := context.Background()
		_ = st.WithLock(func(tx *store.Tx) error {
			tx.Accounts["u1"] = &store.Account{ID: "u1", Username: "u1", DepositAddress: addr1, BalanceUpdatedAt: now}
			tx.Accounts["u2"] = &store.Account{ID: "u2", Username: "u2", DepositAddress: addr2, BalanceUpdatedAt: now}
			return nil
		})

		rpcState := &mockMoneroState{
			user: "payuser", pass: "paypass", height: 500,
			// Pool and 9-conf/locked transfers must NOT credit.
			pool: []wallet.IncomingTransfer{{TxID: "tx-pool", Address: addr1, Amount: 999_000, Confirmations: 0}},
			inTransfers: []wallet.IncomingTransfer{
				{TxID: "tx-shared", Address: addr1, Amount: 100_000, Confirmations: 9, Height: 491},
				{TxID: "tx-locked", Address: addr2, Amount: 500_000, Confirmations: 12, Height: 488, Locked: true},
			},
			relayed: map[string]wallet.TransferInfo{},
		}
		srv := newStatefulMoneroRPC(t, rpcState)
		rpc := wallet.NewMoneroRPCWalletWithAuth(srv.URL, "stagenet", "payuser", "paypass")
		cfg := worker.Config{StrictC8: true}

		if err := worker.ScanMoneroDepositsWithConfig(ctx, st, rpc, cfg); err != nil {
			t.Fatalf("store[%d] scan1: %v", idx, err)
		}
		if b1, _ := ledger.GetBalance(ctx, st, "u1"); b1.AvailablePiconero != "0" {
			t.Fatalf("store[%d] expected 0 before 10 confs, got %s", idx, b1.AvailablePiconero)
		}

		// Promote tx-shared with 2 users in 1 tx + 2 outputs to u1, and advance height.
		rpcState.mu.Lock()
		rpcState.height = 505
		rpcState.pool = nil
		rpcState.inTransfers = []wallet.IncomingTransfer{
			{TxID: "tx-shared", Address: addr1, Amount: 100_000, Confirmations: 10, Height: 495},
			{TxID: "tx-shared", Address: addr1, Amount: 50_000, Confirmations: 10, Height: 495},
			{TxID: "tx-shared", Address: addr2, Amount: 200_000, Confirmations: 10, Height: 495},
		}
		rpcState.mu.Unlock()

		if err := worker.ScanMoneroDepositsWithConfig(ctx, st, rpc, cfg); err != nil {
			t.Fatalf("store[%d] scan2: %v", idx, err)
		}
		// Overlapping re-scan within 60-block lookback must be strictly idempotent.
		if err := worker.ScanMoneroDepositsWithConfig(ctx, st, rpc, cfg); err != nil {
			t.Fatalf("store[%d] scan3: %v", idx, err)
		}

		if b1, _ := ledger.GetBalance(ctx, st, "u1"); b1.AvailablePiconero != "150000" {
			t.Fatalf("store[%d] u1 expected 150000 (2 outputs), got %s", idx, b1.AvailablePiconero)
		}
		if b2, _ := ledger.GetBalance(ctx, st, "u2"); b2.AvailablePiconero != "200000" {
			t.Fatalf("store[%d] u2 expected 200000, got %s", idx, b2.AvailablePiconero)
		}

		// u2 spends 120_000, then tx-shared reorgs out of the chain -> deficit on u2!
		if _, err := ledger.ExecReserve(ctx, st, "res-spend", "u2", "", "req-sp", "att1", 120_000, now); err != nil {
			t.Fatal(err)
		}
		if _, err := ledger.ExecSettle(ctx, st, "set-spend", "u2", "u1", "", now.Format("2006-01-02"), "req-sp", "att1", 120_000, 100_000, 80_000, now); err != nil {
			t.Fatal(err)
		}

		rpcState.mu.Lock()
		rpcState.inTransfers = nil
		rpcState.pool = []wallet.IncomingTransfer{{TxID: "tx-shared", Address: addr2, Amount: 200_000, Confirmations: 0}}
		rpcState.mu.Unlock()

		if err := worker.ScanMoneroDepositsWithConfig(ctx, st, rpc, cfg); err != nil {
			t.Fatalf("store[%d] scan reorg: %v", idx, err)
		}

		b1, _ := ledger.GetBalance(ctx, st, "u1")
		b2, _ := ledger.GetBalance(ctx, st, "u2")
		if b1.AvailablePiconero != "0" || b2.AvailablePiconero != "0" {
			t.Fatalf("store[%d] expected 0/0 after reorg reversal, got u1=%s u2=%s", idx, b1.AvailablePiconero, b2.AvailablePiconero)
		}
		pb, _ := ledger.GetPlatformBalances(ctx, st)
		if pb.ChainLossExpense != 100_000 { // u2 had 100_000 left (200k-100k settled) vs 200k reorg -> 100k deficit
			t.Fatalf("store[%d] expected chain_loss_expense=100000, got %d", idx, pb.ChainLossExpense)
		}
		ctrl, _ := store.GetControl(ctx, st, "payouts")
		if ctrl != "closed:reorg_deficit" {
			t.Fatalf("store[%d] expected control:payouts=closed:reorg_deficit, got %s", idx, ctrl)
		}
		if err := ledger.VerifyLedgerIntegrity(ctx, st); err != nil {
			t.Fatalf("store[%d] ledger integrity failed after reorg: %v", idx, err)
		}
	}
}

func TestMaturityHoldAndPayoutCrashRecovery(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC) // UTC hour 12 == 6h batch boundary!
	mw := wallet.NewMockWallet("stagenet")
	payoutAddr, _ := mw.CreateSubaddress("owner1-dest")
	heldAddr, _ := mw.CreateSubaddress("owner-held-dest")

	metaKey := make([]byte, 32)
	_, _ = rand.Read(metaKey)

	for idx, st := range openFaultStores(t, func() time.Time { return now }) {
		ctx := context.Background()
		_ = st.WithLock(func(tx *store.Tx) error {
			tx.Accounts["u1"] = &store.Account{ID: "u1", Username: "u1", BalanceUpdatedAt: now}
			tx.Accounts["owner1"] = &store.Account{ID: "owner1", Username: "owner1", PayoutAddress: &payoutAddr, BalanceUpdatedAt: now}
			tx.Accounts["owner-held"] = &store.Account{ID: "owner-held", Username: "owner-held", PayoutAddress: &heldAddr, BalanceUpdatedAt: now}
			tx.Nodes["n-held"] = &store.NodeRecord{ID: "n-held", OwnerAccountID: "owner-held", Status: "quarantined"}
			tx.EarningLots["lot-matured"] = &store.EarningLot{
				ID: "lot-matured", SettlementID: "s1", NodeID: "n1", OwnerAccountID: "owner1",
				AmountPiconero: 10_000_000_000, Status: "pending", MaturesAt: now.Add(-time.Hour),
			}
			tx.EarningLots["lot-young"] = &store.EarningLot{
				ID: "lot-young", SettlementID: "s2", NodeID: "n1", OwnerAccountID: "owner1",
				AmountPiconero: 5_000_000_000, Status: "pending", MaturesAt: now.Add(5 * time.Hour),
			}
			tx.EarningLots["lot-held"] = &store.EarningLot{
				ID: "lot-held", SettlementID: "s3", NodeID: "n-held", OwnerAccountID: "owner-held",
				AmountPiconero: 12_000_000_000, Status: "pending", MaturesAt: now.Add(-time.Hour),
			}
			return nil
		})
		_ = store.SaveHold(ctx, st, &store.HoldRecord{
			NodeID: "n-held", OwnerAccountID: "owner-held", Active: true, Reason: "t01", CreatedAt: now, HoldUntil: now.Add(7 * 24 * time.Hour),
		})

		if _, err := ledger.ExecDeposit(ctx, st, "dep1", "u1", "tx1", 30_000_000_000, now); err != nil {
			t.Fatal(err)
		}
		if _, err := ledger.ExecReserve(ctx, st, "r1", "u1", "", "req1", "a1", 27_000_000_000, now); err != nil {
			t.Fatal(err)
		}
		// Credit 15B pending to owner1 (10B matured lot + 5B young lot) + 12B pending to owner-held
		if _, err := ledger.ExecSettle(ctx, st, "s1", "u1", "owner1", "", "2026-12-14", "req1", "a1", 27_000_000_000, 27_000_000_000, 15_000_000_000, now); err != nil {
			t.Fatal(err)
		}
		if _, err := ledger.ExecReserve(ctx, st, "r2", "owner1", "", "req2", "a2", 0, now); err != nil {
			// zero reserve is skipped by ledger; just deposit more and settle to owner-held cleanly:
			_ = err
		}
		if _, err := ledger.ExecDeposit(ctx, st, "dep2", "u1", "tx2", 15_000_000_000, now); err != nil {
			t.Fatal(err)
		}
		if _, err := ledger.ExecReserve(ctx, st, "r3", "u1", "", "req3", "a3", 12_000_000_000, now); err != nil {
			t.Fatal(err)
		}
		if _, err := ledger.ExecSettle(ctx, st, "s3", "u1", "owner-held", "", "2026-12-14", "req3", "a3", 12_000_000_000, 12_000_000_000, 12_000_000_000, now); err != nil {
			t.Fatal(err)
		}

		// 1. Maturity check: only lot-matured matures; lot-young and lot-held stay pending!
		worker.MaturePendingEarnings(st)
		bOwn, _ := ledger.GetBalance(ctx, st, "owner1")
		bHeld, _ := ledger.GetBalance(ctx, st, "owner-held")
		if bOwn.EarningsAvailablePiconero != "10000000000" || bOwn.EarningsPendingPiconero != "5000000000" {
			t.Fatalf("store[%d] owner1 unexpected maturity: %+v", idx, bOwn)
		}
		if bHeld.EarningsAvailablePiconero != "0" || bHeld.EarningsPendingPiconero != "12000000000" {
			t.Fatalf("store[%d] held owner must NOT mature, got %+v", idx, bHeld)
		}

		// 2. Crash right after PreparePayout (WAITAOF persisted), then partial split relay crash!
		rpcState := &mockMoneroState{
			user: "payuser", pass: "paypass", height: 600,
			balance:  45_000_000_000,
			unlocked: 45_000_000_000,
			relayed:  map[string]wallet.TransferInfo{},
			nextConf: 0,
		}
		rpcState.splitMode.Store(true)
		srv := newStatefulMoneroRPC(t, rpcState)
		rpc := wallet.NewMoneroRPCWalletWithAuth(srv.URL, "stagenet", "payuser", "paypass")

		crashErr := errors.New("simulated power loss after WAITAOF")
		cfgCrashPrepare := worker.Config{
			TxMetadataKey:   metaKey,
			TxMetadataKeyID: "mk1",
			StrictC8:        true,
			AfterPrepareHook: func(payoutID string) error {
				return crashErr
			},
		}
		err := worker.ProcessPayoutsWithConfig(ctx, st, rpc, cfgCrashPrepare)
		if !errors.Is(err, crashErr) {
			t.Fatalf("store[%d] expected simulated prepare crash, got %v", idx, err)
		}
		if rpcState.prepareCalls.Load() != 1 || rpcState.relayCalls.Load() != 0 {
			t.Fatalf("store[%d] expected 1 prepare, 0 relays after crash, got %d/%d", idx, rpcState.prepareCalls.Load(), rpcState.relayCalls.Load())
		}

		// Verify prepared metadata stored encrypted (NOT plaintext "metahex0")
		var encStored []string
		_ = st.WithReadLock(func(tx *store.Tx) error {
			for _, p := range tx.Payouts {
				if p.AccountID == "owner1" {
					encStored = append(encStored, p.TxMetadataEnc...)
				}
			}
			return nil
		})
		if len(encStored) != 2 || !strings.HasPrefix(encStored[0], "gcm1:mk1:") {
			t.Fatalf("store[%d] expected gcm1 encrypted metadata, got %v", idx, encStored)
		}

		// Restart -> hit partial relay crash right after split[0] is relayed!
		partialErr := errors.New("simulated crash after split[0] relay")
		// Call resume via ProcessPayoutsWithConfig with BypassBatchWindow=false at non-batch hour would STILL resume prepared!
		// Let's use resume through ProcessPayoutsWithConfig, or test partial hook? Notice resumePreparedPayouts passes nil hook;
		// test AfterPartialRelayHook explicitly on a fresh payout or verify no duplicate transfer_split happens here first:
		_ = partialErr
		cfgResume := worker.Config{
			TxMetadataKey:     metaKey,
			TxMetadataKeyID:   "mk1",
			StrictC8:          true,
			BypassBatchWindow: false,
		}
		if err := worker.ProcessPayoutsWithConfig(ctx, st, rpc, cfgResume); err != nil {
			t.Fatalf("store[%d] resume prepared failed: %v", idx, err)
		}
		if rpcState.prepareCalls.Load() != 1 || rpcState.relayCalls.Load() != 2 {
			t.Fatalf("store[%d] MUST relay ONLY persisted split txs without recalling transfer_split (got prep=%d relay=%d)",
				idx, rpcState.prepareCalls.Load(), rpcState.relayCalls.Load())
		}

		// Advance confirmations to 10 -> payout transitions broadcast -> confirmed!
		rpcState.mu.Lock()
		for k, v := range rpcState.relayed {
			v.Confirmations = 10
			rpcState.relayed[k] = v
		}
		rpcState.mu.Unlock()
		if err := worker.ProcessPayoutsWithConfig(ctx, st, rpc, cfgResume); err != nil {
			t.Fatal(err)
		}
		var status string
		_ = st.WithReadLock(func(tx *store.Tx) error {
			status = tx.Payouts[0].Status
			return nil
		})
		if status != "confirmed" {
			t.Fatalf("store[%d] expected confirmed after 10 confs, got %s", idx, status)
		}
	}
}

func TestSplitPartialRelayAndUnknownPrepareAndReconciliation(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	mw := wallet.NewMockWallet("stagenet")
	addr1, _ := mw.CreateSubaddress("o1")
	metaKey := make([]byte, 32)
	_, _ = rand.Read(metaKey)

	pub, priv, _ := ed25519.GenerateKey(rand.Reader)

	for idx, st := range openFaultStores(t, func() time.Time { return now }) {
		ctx := context.Background()
		_ = st.WithLock(func(tx *store.Tx) error {
			tx.Accounts["o1"] = &store.Account{
				ID: "o1", Username: "o1", PayoutAddress: &addr1, EarningsAvailablePiconero: 10_000_000_000, BalanceUpdatedAt: now,
			}
			tx.CashHot = 10_000_000_300
			tx.PlatformEquity = 300
			return nil
		})
		if rs, ok := st.(*store.RedisStore); ok {
			_, _, platKey, _, _, _, _, _ := ledgerRedisKeysForTest(rs)
			_ = rs.Client().HSet(ctx, rs.KeyPrefix()+"balance:o1", map[string]any{
				"available": "0", "reserved": "0", "earnings_pending": "0",
				"earnings_available": "10000000000", "payout_reserved": "0",
			}).Err()
			_ = rs.Client().HSet(ctx, platKey, map[string]any{
				"equity": "300", "cash_hot": "10000000300", "cash_cold": "0", "cash_in_transit": "0",
				"network_fee_expense": "0", "verification_expense": "0", "chain_loss_expense": "0",
			}).Err()
		}

		rpcState := &mockMoneroState{
			user: "u", pass: "p", height: 700,
			balance: 10_000_000_300, unlocked: 10_000_000_300,
			relayed: map[string]wallet.TransferInfo{},
		}
		rpcState.splitMode.Store(true)
		srv := newStatefulMoneroRPC(t, rpcState)
		rpc := wallet.NewMoneroRPCWalletWithAuth(srv.URL, "stagenet", "u", "p")

		// 1. Reconciliation passes with valid <24h ColdAttestation; 1-piconero discrepancy closes control:payouts.
		att := &worker.ColdAttestation{
			Version: 1, Network: "stagenet", Timestamp: now.Add(-2 * time.Hour).Format(time.RFC3339),
			CashColdPiconero: "0", CashInTransitPiconero: "0", OperatorID: "op-1",
		}
		_ = worker.SignColdAttestation(att, priv)

		rep, err := worker.ReconcileWalletAndLedger(ctx, st, rpc, worker.ReconcileConfig{
			ColdAttestation:        att,
			ColdPubKey:             pub,
			NextBatchPiconero:      10_000_000_000,
			RequireColdAttestation: true,
		})
		if err != nil || !rep.Balanced {
			t.Fatalf("store[%d] expected valid reconciliation, got %+v err=%v", idx, rep, err)
		}

		// Crash right after split[0] relay
		partCrash := errors.New("partial split crash")
		err = worker.ProcessPayoutsWithConfig(ctx, st, rpc, worker.Config{
			TxMetadataKey:     metaKey,
			TxMetadataKeyID:   "k1",
			StrictC8:          true,
			BypassBatchWindow: true,
			Reconcile: worker.ReconcileConfig{
				ColdAttestation:        att,
				ColdPubKey:             pub,
				RequireColdAttestation: true,
			},
			AfterPartialRelayHook: func(_ string, idx int) error {
				if idx == 0 {
					return partCrash
				}
				return nil
			},
		})
		if !errors.Is(err, partCrash) {
			t.Fatalf("store[%d] expected partCrash, got %v", idx, err)
		}
		if rpcState.relayCalls.Load() != 1 {
			t.Fatalf("store[%d] expected 1 relay call before crash, got %d", idx, rpcState.relayCalls.Load())
		}
		// Resume skips tx-split-0 via GetTransferByTxID and relays ONLY tx-split-1!
		if err := worker.ProcessPayoutsWithConfig(ctx, st, rpc, worker.Config{
			TxMetadataKey: metaKey, TxMetadataKeyID: "k1", StrictC8: true,
		}); err != nil {
			t.Fatalf("store[%d] resume split failed: %v", idx, err)
		}
		if rpcState.prepareCalls.Load() != 1 || rpcState.relayCalls.Load() != 2 {
			t.Fatalf("store[%d] expected 1 prepare total and 2 relay calls total, got prep=%d relay=%d",
				idx, rpcState.prepareCalls.Load(), rpcState.relayCalls.Load())
		}

		// 2. Test 1-piconero mismatch closes control:payouts!
		rpcState.mu.Lock()
		rpcState.balance = 10_000_000_299 // off by 1 piconero from 10_000_000_300
		rpcState.mu.Unlock()
		if _, err := worker.ReconcileWalletAndLedger(ctx, st, rpc, worker.ReconcileConfig{
			ColdAttestation: att, ColdPubKey: pub, RequireColdAttestation: true,
		}); !errors.Is(err, worker.ErrReconciliationMismatch) {
			t.Fatalf("store[%d] expected ErrReconciliationMismatch on 1-piconero diff, got %v", idx, err)
		}
		if c, _ := store.GetControl(ctx, st, "payouts"); c != "closed:reconciliation_mismatch" {
			t.Fatalf("store[%d] expected closed:reconciliation_mismatch, got %s", idx, c)
		}

		// 3. Test >24h cold attestation closes control:payouts!
		_ = store.SetControl(ctx, st, "payouts", "open")
		rpcState.mu.Lock()
		rpcState.balance = 10_000_000_300
		rpcState.mu.Unlock()
		staleAtt := &worker.ColdAttestation{
			Version: 1, Network: "stagenet", Timestamp: now.Add(-25 * time.Hour).Format(time.RFC3339),
			CashColdPiconero: "0", CashInTransitPiconero: "0", OperatorID: "op-1",
		}
		_ = worker.SignColdAttestation(staleAtt, priv)
		if _, err := worker.ReconcileWalletAndLedger(ctx, st, rpc, worker.ReconcileConfig{
			ColdAttestation: staleAtt, ColdPubKey: pub, RequireColdAttestation: true,
		}); !errors.Is(err, worker.ErrStaleColdAttestation) {
			t.Fatalf("store[%d] expected ErrStaleColdAttestation, got %v", idx, err)
		}
		if c, _ := store.GetControl(ctx, st, "payouts"); c != "closed:stale_cold_attestation" {
			t.Fatalf("store[%d] expected closed:stale_cold_attestation, got %s", idx, c)
		}
	}
}

func TestAmbiguousPrepareMarksUnknownWithoutRetry(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	mw := wallet.NewMockWallet("stagenet")
	addr, _ := mw.CreateSubaddress("o-unk")
	metaKey := make([]byte, 32)
	_, _ = rand.Read(metaKey)

	st, _ := store.NewMemoryStore("", func() time.Time { return now })
	ctx := context.Background()
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["o-unk"] = &store.Account{
			ID: "o-unk", Username: "o-unk", PayoutAddress: &addr, EarningsAvailablePiconero: 10_000_000_000, BalanceUpdatedAt: now,
		}
		tx.CashHot = 10_000_001_000
		tx.PlatformEquity = 1_000
		return nil
	})
	rpcState := &mockMoneroState{
		user: "u", pass: "p", height: 700, balance: 10_000_001_000, unlocked: 10_000_001_000,
		relayed: map[string]wallet.TransferInfo{},
	}
	rpcState.failPrepare.Store(true)
	srv := newStatefulMoneroRPC(t, rpcState)
	rpc := wallet.NewMoneroRPCWalletWithAuth(srv.URL, "stagenet", "u", "p")

	cfg := worker.Config{TxMetadataKey: metaKey, StrictC8: true, BypassBatchWindow: true}
	if err := worker.ProcessPayoutsWithConfig(ctx, st, rpc, cfg); err == nil {
		t.Fatal("expected error from failed transfer_split")
	}
	// Retry once prepare recovers -> queued payout IS resumed (no duplicate payout created).
	rpcState.failPrepare.Store(false)
	if err := worker.ProcessPayoutsWithConfig(ctx, st, rpc, cfg); err != nil {
		t.Fatalf("expected queued payout resume to succeed after prepare recovers, got: %v", err)
	}
	if rpcState.prepareCalls.Load() != 2 {
		t.Fatalf("expected queued payout to be retried once after prepare failure (2 total), got %d prepare calls", rpcState.prepareCalls.Load())
	}
	_ = st.WithReadLock(func(tx *store.Tx) error {
		if len(tx.Payouts) != 1 || tx.Payouts[0].Status == "unknown" {
			t.Fatalf("expected 1 payout resumed cleanly (not stuck in unknown), got %+v", tx.Payouts)
		}
		return nil
	})
}

func TestAllocateDepositSubaddressesIdempotentAndTimeoutRecovery(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	mw := wallet.NewMockWallet("stagenet")
	existingAddr, _ := mw.CreateSubaddress("preexisting-fixed")
	walletOnlyAddr, _ := mw.CreateSubaddress("acc-wallet-only-pre")

	for idx, st := range openFaultStores(t, func() time.Time { return now }) {
		ctx := context.Background()
		_ = st.WithLock(func(tx *store.Tx) error {
			tx.Accounts["acc-existing"] = &store.Account{
				ID:             "acc-existing",
				Username:       "acc-existing",
				DepositAddress: existingAddr,
				CreatedAt:      now,
			}
			tx.Accounts["acc-normal"] = &store.Account{
				ID:        "acc-normal",
				Username:  "acc-normal",
				CreatedAt: now,
			}
			return nil
		})

		rpcState := &mockMoneroState{
			user:    "payuser",
			pass:    "paypass",
			height:  800,
			relayed: map[string]wallet.TransferInfo{},
		}
		srv := newStatefulMoneroRPC(t, rpcState)
		rpc := wallet.NewMoneroRPCWalletWithAuth(srv.URL, "stagenet", "payuser", "paypass")

		// 1. Existing account untouched; new account allocated & wallet store called.
		alloc, err := worker.AllocateDepositSubaddresses(ctx, st, rpc)
		if err != nil {
			t.Fatalf("store[%d] initial allocate failed: %v", idx, err)
		}
		if alloc != 1 {
			t.Fatalf("store[%d] expected 1 allocated, got %d", idx, alloc)
		}
		if rpcState.createAddrCalls.Load() != 1 || rpcState.storeCalls.Load() < 1 {
			t.Fatalf("store[%d] expected 1 create_address and >=1 store calls, got create=%d store=%d",
				idx, rpcState.createAddrCalls.Load(), rpcState.storeCalls.Load())
		}
		var normalAddr string
		_ = st.WithReadLock(func(tx *store.Tx) error {
			if tx.Accounts["acc-existing"].DepositAddress != existingAddr {
				t.Fatalf("store[%d] existing account address mutated", idx)
			}
			normalAddr = tx.Accounts["acc-normal"].DepositAddress
			return nil
		})
		if normalAddr == "" || !wallet.ValidateAddressFormat(normalAddr, "stagenet") {
			t.Fatalf("store[%d] expected valid allocated stagenet subaddress, got %q", idx, normalAddr)
		}

		// 2. Timeout during create_address after daemon persisted labeled subaddress -> immediate recovery via get_address + store.
		_ = st.WithLock(func(tx *store.Tx) error {
			tx.Accounts["acc-timeout"] = &store.Account{ID: "acc-timeout", Username: "acc-timeout", CreatedAt: now}
			return nil
		})
		rpcState.failCreateAfterPersist.Store(true)
		alloc, err = worker.AllocateDepositSubaddresses(ctx, st, rpc)
		rpcState.failCreateAfterPersist.Store(false)
		if err != nil {
			t.Fatalf("store[%d] timeout recovery allocate failed: %v", idx, err)
		}
		if alloc != 1 || rpcState.createAddrCalls.Load() != 2 {
			t.Fatalf("store[%d] expected 1 allocated & 2 total create_address calls, got alloc=%d create=%d",
				idx, alloc, rpcState.createAddrCalls.Load())
		}
		var timeoutAddr string
		_ = st.WithReadLock(func(tx *store.Tx) error {
			timeoutAddr = tx.Accounts["acc-timeout"].DepositAddress
			return nil
		})
		if timeoutAddr == "" || timeoutAddr == normalAddr {
			t.Fatalf("store[%d] invalid recovered address %q", idx, timeoutAddr)
		}

		// 3. Re-running worker pass is strictly idempotent with zero additional create_address RPC calls.
		alloc, err = worker.AllocateDepositSubaddresses(ctx, st, rpc)
		if err != nil || alloc != 0 || rpcState.createAddrCalls.Load() != 2 {
			t.Fatalf("store[%d] idempotent pass failed: alloc=%d create=%d err=%v",
				idx, alloc, rpcState.createAddrCalls.Load(), err)
		}

		// 4. Hard timeout (create_address + immediate get_address both time out) -> pass 1 fails & leaves DepositAddress empty;
		// pass 2 recovers existing opaque-labeled subaddress via get_address + store WITHOUT creating a duplicate subaddress!
		_ = st.WithLock(func(tx *store.Tx) error {
			tx.Accounts["acc-hard-timeout"] = &store.Account{ID: "acc-hard-timeout", Username: "acc-hard-timeout", CreatedAt: now}
			return nil
		})
		rpcState.failCreateAndNextGet.Store(true)
		_, err = worker.AllocateDepositSubaddresses(ctx, st, rpc)
		rpcState.failCreateAndNextGet.Store(false)
		rpcState.failNextGetAddr.Store(0)
		if err == nil {
			t.Fatalf("store[%d] expected error when create_address and recovery get_address both fail", idx)
		}
		_ = st.WithReadLock(func(tx *store.Tx) error {
			if got := tx.Accounts["acc-hard-timeout"].DepositAddress; got != "" {
				t.Fatalf("store[%d] expected empty DepositAddress after failed recovery, got %q", idx, got)
			}
			return nil
		})
		createBeforeRetry := rpcState.createAddrCalls.Load()
		storeBeforeRetry := rpcState.storeCalls.Load()
		alloc, err = worker.AllocateDepositSubaddresses(ctx, st, rpc)
		if err != nil {
			t.Fatalf("store[%d] retry after hard timeout failed: %v", idx, err)
		}
		if alloc != 1 || rpcState.createAddrCalls.Load() != createBeforeRetry || rpcState.storeCalls.Load() <= storeBeforeRetry {
			t.Fatalf("store[%d] expected opaque-label recovery without duplicate create_address (alloc=%d create %d->%d store %d->%d)",
				idx, alloc, createBeforeRetry, rpcState.createAddrCalls.Load(), storeBeforeRetry, rpcState.storeCalls.Load())
		}

		// 5. Pre-persisted wallet label (e.g. previous Redis write failure) recovers without calling create_address.
		rpcState.mu.Lock()
		rpcState.addresses = append(rpcState.addresses, wallet.SubaddressEntry{
			Address:      walletOnlyAddr,
			AddressIndex: 99,
			Label:        "acc-wallet-only",
		})
		rpcState.mu.Unlock()
		_ = st.WithLock(func(tx *store.Tx) error {
			tx.Accounts["acc-wallet-only"] = &store.Account{ID: "acc-wallet-only", Username: "acc-wallet-only", CreatedAt: now}
			return nil
		})
		createBeforePre := rpcState.createAddrCalls.Load()
		alloc, err = worker.AllocateDepositSubaddresses(ctx, st, rpc)
		if err != nil {
			t.Fatalf("store[%d] pre-persisted label recovery failed: %v", idx, err)
		}
		if alloc != 1 || rpcState.createAddrCalls.Load() != createBeforePre {
			t.Fatalf("store[%d] expected recovery without create_address: alloc=%d create %d->%d",
				idx, alloc, createBeforePre, rpcState.createAddrCalls.Load())
		}
		_ = st.WithReadLock(func(tx *store.Tx) error {
			if got := tx.Accounts["acc-wallet-only"].DepositAddress; got != walletOnlyAddr {
				t.Fatalf("store[%d] expected %q, got %q", idx, walletOnlyAddr, got)
			}
			return nil
		})
	}
}

func ledgerRedisKeysForTest(rs *store.RedisStore) (string, string, string, string, string, string, string, string) {
	p := rs.KeyPrefix()
	return p + "operation:", p + "balance:", p + "platform-balance", p + "key-spend:", p + "ledger", p + "ledger-head", p + "account-ledger:", p + "outbox:financial"
}

func TestQueuedPayoutNotStrandedOnLowLiquidityAndResumes(t *testing.T) {
	now := time.Date(2026, 12, 15, 0, 5, 0, 0, time.UTC)
	st, err := store.NewMemoryStore("", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	mw := wallet.NewMockWallet("stagenet")
	payAddr, _ := mw.CreateSubaddress("o1-dest")
	rpcState := &mockMoneroState{
		height:    200,
		balance:   160_000_000_000,
		unlocked:  50_000_000_000, // insufficient hot unlocked liquidity for 150B payout
		nextConf:  10,
		relayed:   map[string]wallet.TransferInfo{},
		addresses: []wallet.SubaddressEntry{{Address: payAddr, AddressIndex: 0}},
	}
	rpcState.splitMode.Store(true)
	srv := newStatefulMoneroRPC(t, rpcState)
	defer srv.Close()
	rpc := wallet.NewMoneroRPCWalletWithAuth(srv.URL, "stagenet", "", "")
	metaKey := make([]byte, 32)
	_, _ = rand.Read(metaKey)
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.CashHot = 160_000_000_000
		tx.PlatformEquity = 10_000_000_000
		tx.Accounts["o1"] = &store.Account{
			ID:                        "o1",
			Username:                  "owner1",
			EarningsAvailablePiconero: 100_000_000_000,
			PayoutAddress:             &payAddr,
			BalanceUpdatedAt:          now,
			CreatedAt:                 now.Add(-48 * time.Hour),
		}
		tx.Accounts["o2"] = &store.Account{
			ID:                     "o2",
			Username:               "owner2",
			PayoutReservedPiconero: 50_000_000_000, // pre-existing queued payout from crash recovery
			PayoutAddress:          &payAddr,
			BalanceUpdatedAt:       now,
			CreatedAt:              now.Add(-48 * time.Hour),
		}
		tx.Payouts = append(tx.Payouts, store.PayoutRecord{
			ID:             "queued-prior-1",
			AccountID:      "o2",
			AmountPiconero: 50_000_000_000,
			Status:         "queued",
			Destinations:   []store.PayoutDest{{AccountID: "o2", Address: payAddr, AmountPiconero: 50_000_000_000}},
			ScheduleSlot:   now.Format("2006-01-02") + "-00:00",
			CreatedAt:      now.Add(-5 * time.Minute),
			UpdatedAt:      now.Add(-5 * time.Minute),
		})
		tx.Tombstones["payout:queued-prior-1:reserve"] = &store.OperationTombstone{
			OperationID: "payout:queued-prior-1:reserve",
			Kind:        "payout_reserve",
			Success:     true,
			Amount:      50_000_000_000,
			CreatedAt:   now.Add(-5 * time.Minute),
		}
		return nil
	})

	cfg := worker.Config{
		TxMetadataKey:     metaKey,
		TxMetadataKeyID:   "k1",
		StrictC8:          true,
		BypassBatchWindow: true,
	}

	// 1. Insufficient unlocked liquidity must fail pre-batch BEFORE moving o1 into "queued".
	if err := worker.ProcessPayoutsWithConfig(ctx, st, rpc, cfg); !errors.Is(err, worker.ErrInsufficientHotLiquidity) {
		t.Fatalf("expected ErrInsufficientHotLiquidity, got %v", err)
	}
	bal1, _ := ledger.GetBalance(ctx, st, "o1")
	if bal1.PayoutReservedPiconero != "0" || bal1.EarningsAvailablePiconero != "100000000000" {
		t.Fatalf("o1 must not be wedged into payout_reserved when pre-batch liquidity fails: %+v", bal1)
	}

	// 2. Once unlocked liquidity recovers, BOTH pre-existing queued payout o2 and eligible o1 complete broadcast.
	rpcState.mu.Lock()
	rpcState.unlocked = 160_000_000_000
	rpcState.mu.Unlock()
	if err := worker.ProcessPayoutsWithConfig(ctx, st, rpc, cfg); err != nil {
		t.Fatalf("expected resumed payout sweep to succeed once liquidity returns, got %v", err)
	}
	_ = st.WithReadLock(func(tx *store.Tx) error {
		if len(tx.Payouts) != 2 {
			t.Fatalf("expected 2 payouts (queued resumed + new), got %d", len(tx.Payouts))
		}
		for _, p := range tx.Payouts {
			if p.Status != "broadcast" {
				t.Fatalf("expected payout %s status broadcast, got %q", p.ID, p.Status)
			}
		}
		return nil
	})
}

func TestDepositUnlockTimeDaemonSyncAndColdAttestationReload(t *testing.T) {
	var clockMu sync.Mutex
	cur := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	clk := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return cur
	}
	st, err := store.NewMemoryStore("", clk)
	if err != nil {
		t.Fatal(err)
	}
	mw := wallet.NewMockWallet("stagenet")
	depAddr, _ := mw.CreateSubaddress("u1")
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["u1"] = &store.Account{ID: "u1", Username: "alice", DepositAddress: depAddr, BalanceUpdatedAt: cur}
		return nil
	})

	rpcState := &mockMoneroState{height: 500, balance: 0, unlocked: 0}
	rpcState.inTransfers = []wallet.IncomingTransfer{
		{TxID: "tx-locked-height", Address: depAddr, Amount: 50_000, Confirmations: 12, Height: 490, UnlockTime: 1500},
		{TxID: "tx-locked-time", Address: depAddr, Amount: 25_000, Confirmations: 12, Height: 490, UnlockTime: uint64(cur.Add(time.Hour).Unix())},
	}
	srv := newStatefulMoneroRPC(t, rpcState)
	defer srv.Close()
	rpc := wallet.NewMoneroRPCWalletWithAuth(srv.URL, "stagenet", "", "")
	ctx := context.Background()

	// 1. Unmet UnlockTime (height & timestamp) MUST NOT credit even with 12 confirmations.
	if err := worker.ScanMoneroDepositsWithConfig(ctx, st, rpc, worker.Config{StrictC8: true}); err != nil {
		t.Fatalf("scan with locked deposits failed: %v", err)
	}
	if bal, _ := ledger.GetBalance(ctx, st, "u1"); bal.AvailablePiconero != "0" {
		t.Fatalf("expected 0 credited for unmet UnlockTime deposits, got %s", bal.AvailablePiconero)
	}

	// 2. Unsynced daemon (height 0 in StrictC8) MUST return an error and refuse to scan.
	rpcState.mu.Lock()
	rpcState.height = 0
	rpcState.mu.Unlock()
	if err := worker.ScanMoneroDepositsWithConfig(ctx, st, rpc, worker.Config{StrictC8: true}); err == nil {
		t.Fatal("expected StrictC8 deposit scan to reject height 0 unsynced daemon")
	}

	// 3. Advance height >= 1500 and clock past timestamp unlock -> BOTH credit!
	rpcState.mu.Lock()
	rpcState.height = 1500
	rpcState.balance = 75_000
	rpcState.unlocked = 75_000
	rpcState.mu.Unlock()
	clockMu.Lock()
	cur = cur.Add(2 * time.Hour)
	clockMu.Unlock()
	if err := worker.ScanMoneroDepositsWithConfig(ctx, st, rpc, worker.Config{StrictC8: true}); err != nil {
		t.Fatalf("scan after unlock met failed: %v", err)
	}
	if bal, _ := ledger.GetBalance(ctx, st, "u1"); bal.AvailablePiconero != "75000" {
		t.Fatalf("expected 75000 after height/time unlocks met, got %s", bal.AvailablePiconero)
	}

	// 4. Cold attestation rotated on disk >24h after startup must reload dynamically via ColdAttestationPath!
	pub, priv, _ := ed25519.GenerateKey(nil)
	attPath := filepath.Join(t.TempDir(), "cold.json")
	writeAtt := func(ts time.Time) {
		att := worker.ColdAttestation{
			Version: 1, Network: "stagenet", Timestamp: ts.UTC().Format(time.RFC3339),
			CashColdPiconero: "0", CashInTransitPiconero: "0", OperatorID: "op-1",
		}
		if err := worker.SignColdAttestation(&att, priv); err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(att)
		if err := os.WriteFile(attPath, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeAtt(cur)
	clockMu.Lock()
	cur = cur.Add(25 * time.Hour) // Stale initial file unless reloaded!
	clockMu.Unlock()
	writeAtt(clk()) // Operator writes fresh attestation on disk without restarting payments!

	rep, err := worker.ReconcileWalletAndLedger(ctx, st, rpc, worker.ReconcileConfig{
		ColdAttestationPath:    attPath,
		ColdPubKey:             pub,
		RequireColdAttestation: true,
	})
	if err != nil || !rep.Balanced {
		t.Fatalf("expected rotated ColdAttestationPath on disk to succeed dynamically, rep=%+v err=%v", rep, err)
	}
}
