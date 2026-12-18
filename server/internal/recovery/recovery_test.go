package recovery_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/johnlrt/deliciouscow/server/internal/auth"
	"github.com/johnlrt/deliciouscow/server/internal/httpapi"
	"github.com/johnlrt/deliciouscow/server/internal/ledger"
	"github.com/johnlrt/deliciouscow/server/internal/recovery"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/tokenizer"
	"github.com/johnlrt/deliciouscow/server/internal/types"
	"github.com/johnlrt/deliciouscow/server/internal/wallet"
	"github.com/johnlrt/deliciouscow/server/internal/ws"
	"github.com/redis/go-redis/v9"
)

func setupRecoveryStores(t *testing.T) []store.Store {
	t.Helper()
	ms, err := store.NewMemoryStore("", nil)
	if err != nil {
		t.Fatal(err)
	}
	stores := []store.Store{ms}
	if addr := os.Getenv("REDIS_ADDR"); addr != "" {
		rdb := redis.NewClient(&redis.Options{Addr: addr, Password: os.Getenv("REDIS_PASSWORD")})
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		if err := rdb.Ping(ctx).Err(); err != nil {
			cancel()
			t.Fatalf("redis ping: %v", err)
		}
		cancel()
		prefix := "test:rec:" + uuid.NewString() + ":"
		rs := store.NewRedisStoreFromClient(rdb, prefix, false, nil)
		t.Cleanup(func() {
			cCtx, cCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cCancel()
			keys, _ := rs.Client().Keys(cCtx, prefix+"*").Result()
			if len(keys) > 0 {
				_ = rs.Client().Del(cCtx, keys...).Err()
			}
			_ = rs.Close()
		})
		stores = append(stores, rs)
	}
	return stores
}

func TestStartupRecoveryAndReadinessGate(t *testing.T) {
	ctx := context.Background()
	for idx, st := range setupRecoveryStores(t) {
		now := st.Now()
		authCfg, err := auth.NewConfig("test-pepper-0123456789abcdef0123456789", true)
		if err != nil {
			t.Fatal(err)
		}
		cat := tokenizer.DefaultCatalog()
		hub := ws.NewHub(st, authCfg, cat)
		srv := httpapi.NewServer(st, authCfg, tokenizer.SimpleEstimator{}, wallet.NewMockWallet("stagenet"), hub, cat, true, "")
		srv.SetReady(false)

		// /readyz MUST return 503 before recovery completes
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("store[%d] expected 503 before recovery, got %d", idx, rec.Code)
		}

		// Seed accounts, key, online node + active lease, orphan reserve, already-settled, and pre-reserve request
		if err := st.WithLock(func(tx *store.Tx) error {
			tx.Accounts["u1"] = &store.Account{ID: "u1", Username: "user1", BalanceUpdatedAt: now}
			tx.Accounts["o1"] = &store.Account{ID: "o1", Username: "owner1", BalanceUpdatedAt: now}
			tx.APIKeys["k1"] = &store.APIKeyRecord{ID: "k1", AccountID: "u1", CreatedAt: now}
			tx.Nodes["n1"] = &store.NodeRecord{
				ID:             "n1",
				OwnerAccountID: "o1",
				Status:         "online",
				ActiveSlots:    1,
				MaxSlots:       2,
				CreatedAt:      now,
			}
			tx.Usage = append(tx.Usage,
				store.UsageRecord{RequestID: "req-orphan", AccountID: "u1", APIKeyID: "k1", ModelID: "m1", Status: "running", CreatedAt: now},
				store.UsageRecord{RequestID: "req-accepted", AccountID: "u1", APIKeyID: "k1", ModelID: "m1", Status: "accepted", CreatedAt: now},
				store.UsageRecord{RequestID: "req-settled", AccountID: "u1", APIKeyID: "k1", ModelID: "m1", Status: "recovering", CreatedAt: now},
				store.UsageRecord{RequestID: "req-unres", AccountID: "u1", APIKeyID: "k1", ModelID: "m1", Status: "running", CreatedAt: now},
			)
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		if err := srv.Router.Leases().SyncNodeSession(ctx, "n1", "sess-1", "o1", "online", 10, 100, []types.NodeModel{
			{ModelID: "m1", State: "loaded", MaxSlots: 2},
		}, 5*time.Minute); err != nil {
			t.Fatal(err)
		}
		if err := srv.Router.Leases().ClaimInferenceLease(ctx, "n1", "sess-1", "m1", "lease-expired", "req-orphan", "att1", 1*time.Millisecond); err != nil {
			t.Fatal(err)
		}
		time.Sleep(15 * time.Millisecond)

		day := now.UTC().Format("2006-01-02")
		if _, err := ledger.ExecDeposit(ctx, st, "dep-rec-1", "u1", "tx1", 100_000, now); err != nil {
			t.Fatal(err)
		}
		if _, err := ledger.ExecReserve(ctx, st, "reserve:req-orphan:1", "u1", "k1", "req-orphan", "att1", 25_000, now); err != nil {
			t.Fatal(err)
		}
		if _, err := ledger.ExecReserve(ctx, st, "reserve:req-settled:1", "u1", "k1", "req-settled", "att1", 10_000, now); err != nil {
			t.Fatal(err)
		}
		if _, err := ledger.ExecSettle(ctx, st, "settle:req-settled", "u1", "o1", "k1", day, "req-settled", "att1", 10_000, 4_000, 3_200, now); err != nil {
			t.Fatal(err)
		}

		_ = store.TrackActiveRequest(ctx, st, &store.ActiveRequest{
			RequestID: "req-orphan", AttemptID: "att1", AccountID: "u1", APIKeyID: "k1", SpendDay: day,
			ReservedPiconero: 25_000, ReserveOpID: "reserve:req-orphan:1", NodeID: "n1", LeaseID: "lease-expired", CreatedAt: now,
		})
		_ = store.TrackActiveRequest(ctx, st, &store.ActiveRequest{
			RequestID: "req-settled", AttemptID: "att1", AccountID: "u1", APIKeyID: "k1", SpendDay: day,
			ReservedPiconero: 10_000, ReserveOpID: "reserve:req-settled:1", NodeID: "n1", LeaseID: "lease-s", CreatedAt: now,
		})
		_ = store.TrackActiveRequest(ctx, st, &store.ActiveRequest{
			RequestID: "req-unres", AttemptID: "att1", AccountID: "u1", APIKeyID: "k1", SpendDay: day,
			ReservedPiconero: 5_000, ReserveOpID: "reserve:req-unres:1", NodeID: "n1", LeaseID: "lease-u", CreatedAt: now,
		})
		_ = store.TrackActiveRequest(ctx, st, &store.ActiveRequest{
			RequestID: "req-accepted", AttemptID: "att1", AccountID: "u1", APIKeyID: "k1", SpendDay: day,
			ReservedPiconero: 5_000, ReserveOpID: "reserve:req-accepted:1", NodeID: "n1", LeaseID: "lease-a", CreatedAt: now,
		})

		rep, err := recovery.RunStartupRecovery(ctx, st, srv.Router)
		if err != nil {
			t.Fatalf("store[%d] RunStartupRecovery failed: %v", idx, err)
		}
		if rep.NodesFenced != 1 || rep.OrphansRefunded != 1 || rep.AlreadySettled != 1 || rep.UnreservedCleared != 2 {
			t.Fatalf("store[%d] unexpected recovery report: %+v", idx, rep)
		}

		// Second recovery pass must be idempotent (0 new actions)
		rep2, err := recovery.RunStartupRecovery(ctx, st, srv.Router)
		if err != nil {
			t.Fatalf("store[%d] second recovery pass failed: %v", idx, err)
		}
		if rep2.OrphansRefunded != 0 || rep2.AlreadySettled != 0 || rep2.UnreservedCleared != 0 {
			t.Fatalf("store[%d] expected idempotent 0 second pass, got %+v", idx, rep2)
		}

		bal, err := ledger.GetBalance(ctx, st, "u1")
		if err != nil {
			t.Fatal(err)
		}
		// Started with 100,000; req-settled spent 4,000; req-orphan 25,000 refunded => 96,000 available, 0 reserved
		if bal.AvailablePiconero != "96000" || bal.ReservedPiconero != "0" {
			t.Fatalf("store[%d] expected available=96000 reserved=0, got %+v", idx, bal)
		}

		// Verify node fenced & Usage statuses updated
		var nodeStatus string
		usageStatus := map[string]string{}
		_ = st.WithReadLock(func(tx *store.Tx) error {
			nodeStatus = tx.Nodes["n1"].Status
			for _, u := range tx.Usage {
				usageStatus[u.RequestID] = u.Status
			}
			return nil
		})
		if nodeStatus != "offline" {
			t.Fatalf("store[%d] expected n1 status offline, got %q", idx, nodeStatus)
		}
		if usageStatus["req-orphan"] != "refunded" || usageStatus["req-accepted"] != "refunded" || usageStatus["req-settled"] != "settled" || usageStatus["req-unres"] != "refunded" {
			t.Fatalf("store[%d] unexpected usage statuses: %v", idx, usageStatus)
		}

		srv.SetReady(true)
		rec2 := httptest.NewRecorder()
		srv.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if rec2.Code != http.StatusOK {
			t.Fatalf("store[%d] expected 200 after recovery, got %d", idx, rec2.Code)
		}

		// Corrupt hash chain -> RunStartupRecovery must fail, latch control:billing closed, and block readiness
		if rs, ok := st.(*store.RedisStore); ok {
			_ = rs.Client().Set(ctx, rs.KeyPrefix()+"ledger-head", "tampered-head", 0).Err()
		} else {
			_ = st.WithLock(func(tx *store.Tx) error {
				tx.Ledger[0].EntryHash = ""
				return nil
			})
		}
		srv.SetReady(false)
		if _, err := recovery.RunStartupRecovery(ctx, st, srv.Router); err == nil {
			t.Fatalf("store[%d] expected integrity error on tampered hash chain", idx)
		}
		ctl, _ := store.GetControl(ctx, st, "billing")
		if ctl != "closed:integrity_failure" {
			t.Fatalf("store[%d] expected control:billing=closed:integrity_failure, got %q", idx, ctl)
		}
		rec3 := httptest.NewRecorder()
		srv.ServeHTTP(rec3, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if rec3.Code != http.StatusServiceUnavailable {
			t.Fatalf("store[%d] expected /readyz 503 after failed recovery, got %d", idx, rec3.Code)
		}
	}
}

func TestStartupRecoveryPreservesQuarantinedNode(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewMemoryStore("", nil)
	if err != nil {
		t.Fatal(err)
	}
	now := st.Now()
	if err := st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["o1"] = &store.Account{ID: "o1", Username: "owner1", BalanceUpdatedAt: now}
		tx.Nodes["nq"] = &store.NodeRecord{
			ID:             "nq",
			OwnerAccountID: "o1",
			Status:         "quarantined",
			CreatedAt:      now,
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := recovery.RunStartupRecovery(ctx, st, nil); err != nil {
		t.Fatalf("RunStartupRecovery failed: %v", err)
	}
	_ = st.WithReadLock(func(tx *store.Tx) error {
		if tx.Nodes["nq"].Status != "quarantined" {
			t.Fatalf("expected quarantined node to remain quarantined, got %q", tx.Nodes["nq"].Status)
		}
		return nil
	})
}

func TestP16RecoveryModelSlotsSettledChargeAndDualLatch(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewMemoryStore("", nil)
	if err != nil {
		t.Fatal(err)
	}
	now := st.Now()
	day := now.UTC().Format("2006-01-02")
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["u1"] = &store.Account{ID: "u1", Username: "u1", BalanceUpdatedAt: now}
		tx.Accounts["o1"] = &store.Account{ID: "o1", Username: "o1", BalanceUpdatedAt: now}
		tx.Nodes["n1"] = &store.NodeRecord{
			ID: "n1", OwnerAccountID: "o1", Status: "online", ActiveSlots: 1, MaxSlots: 2, CreatedAt: now,
			Models: []types.NodeModel{
				{ModelID: "m1", State: "loaded", ActiveSlots: 1, MaxSlots: 2},
				{ModelID: "m2", State: "loading", ActiveSlots: 0, MaxSlots: 1},
			},
		}
		tx.Usage = append(tx.Usage, store.UsageRecord{
			RequestID: "req-set-rec", AccountID: "u1", ModelID: "m1", Status: "recovering", CreatedAt: now,
		})
		return nil
	})
	_, _ = ledger.ExecDeposit(ctx, st, "dep-r", "u1", "tx1", 50_000, now)
	_, _ = ledger.ExecReserve(ctx, st, "reserve:req-set-rec:1", "u1", "", "req-set-rec", "att1", 10_000, now)
	_, _ = ledger.ExecSettle(ctx, st, "settle:req-set-rec", "u1", "o1", "", day, "req-set-rec", "att1", 10_000, 4_000, 3_200, now)
	_ = store.TrackActiveRequest(ctx, st, &store.ActiveRequest{
		RequestID: "req-set-rec", AttemptID: "att1", AccountID: "u1", SpendDay: day, ReservedPiconero: 10_000, ReserveOpID: "reserve:req-set-rec:1", CreatedAt: now,
	})

	rep, err := recovery.RunStartupRecovery(ctx, st, nil)
	if err != nil || rep.AlreadySettled != 1 {
		t.Fatalf("expected AlreadySettled=1, got rep=%+v err=%v", rep, err)
	}
	_ = st.WithReadLock(func(tx *store.Tx) error {
		n := tx.Nodes["n1"]
		if n.Models[0].ActiveSlots != 0 || n.Models[1].State != "on_disk" {
			t.Fatalf("expected model ActiveSlots=0 and loading->on_disk, got %+v", n.Models)
		}
		u := tx.Usage[0]
		if u.Status != "settled" || u.ChargedPiconero == nil || *u.ChargedPiconero != 4_000 {
			t.Fatalf("expected settled Usage with ChargedPiconero=4000, got status=%q charged=%v", u.Status, u.ChargedPiconero)
		}
		return nil
	})

	// Tampered ledger must close BOTH control:billing AND control:payouts.
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Ledger[0].EntryHash = ""
		return nil
	})
	if _, err := recovery.RunStartupRecovery(ctx, st, nil); err == nil {
		t.Fatal("expected integrity failure on tampered ledger")
	}
	if cb, _ := store.GetControl(ctx, st, "billing"); cb != "closed:integrity_failure" {
		t.Fatalf("expected control:billing closed, got %q", cb)
	}
	if cp, _ := store.GetControl(ctx, st, "payouts"); cp != "closed:integrity_failure" {
		t.Fatalf("expected control:payouts closed, got %q", cp)
	}
}
