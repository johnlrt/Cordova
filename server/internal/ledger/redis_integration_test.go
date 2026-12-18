package ledger_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/johnlrt/deliciouscow/server/internal/ledger"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/types"
	"github.com/redis/go-redis/v9"
)

func setupRealRedisStores(t *testing.T, count int) ([]*store.RedisStore, string) {
	t.Helper()
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR not set; skipping real Redis 7.2+ integration tests (Lua decimal arithmetic, WAITAOF, multi-client WATCH)")
	}
	prefix := "test:cv:" + uuid.NewString() + ":"
	stores := make([]*store.RedisStore, 0, count)
	for i := 0; i < count; i++ {
		rdb := redis.NewClient(&redis.Options{
			Addr:     addr,
			Password: os.Getenv("REDIS_PASSWORD"),
		})
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		if err := rdb.Ping(ctx).Err(); err != nil {
			cancel()
			t.Fatalf("redis ping failed: %v", err)
		}
		cancel()
		rs := store.NewRedisStoreFromClient(rdb, prefix, os.Getenv("REDIS_REQUIRE_REPLICA") == "1", nil)
		stores = append(stores, rs)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if len(stores) > 0 {
			keys, _ := stores[0].Client().Keys(ctx, prefix+"*").Result()
			if len(keys) > 0 {
				_ = stores[0].Client().Del(ctx, keys...).Err()
			}
		}
		for _, rs := range stores {
			_ = rs.Close()
		}
	})
	return stores, prefix
}

func TestRealRedisMultiClientConcurrencyAndAbove2Pow53(t *testing.T) {
	stores, prefix := setupRealRedisStores(t, 2)
	s1, s2 := stores[0], stores[1]
	ctx := context.Background()
	now := time.Now().UTC()

	// Seed accounts via s1.WithLock
	if err := s1.WithLock(func(tx *store.Tx) error {
		tx.Accounts["u1"] = &store.Account{ID: "u1", Username: "alice", BalanceUpdatedAt: now}
		tx.Accounts["o1"] = &store.Account{ID: "o1", Username: "bob", BalanceUpdatedAt: now}
		return nil
	}); err != nil {
		t.Fatalf("seed accounts: %v", err)
	}

	// 1. Multi-client concurrent WithLock metadata updates must not lose updates
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = s1.WithLock(func(tx *store.Tx) error {
			tx.Nodes["n1"] = &store.NodeRecord{ID: "n1", OwnerAccountID: "o1", Name: "node-1", CreatedAt: now}
			return nil
		})
	}()
	go func() {
		defer wg.Done()
		_ = s2.WithLock(func(tx *store.Tx) error {
			tx.Nodes["n2"] = &store.NodeRecord{ID: "n2", OwnerAccountID: "o1", Name: "node-2", CreatedAt: now}
			return nil
		})
	}()
	wg.Wait()

	_ = s1.WithReadLock(func(tx *store.Tx) error {
		if tx.Nodes["n1"] == nil || tx.Nodes["n2"] == nil {
			t.Fatalf("lost update in concurrent WithLock: n1=%v n2=%v", tx.Nodes["n1"], tx.Nodes["n2"])
		}
		return nil
	})

	// 2. Exact > 2^53 piconero arithmetic in real Redis Lua (no tonumber float rounding)
	const whaleDeposit types.Money = 9_007_199_254_740_993 // 2^53 + 1
	applied, err := ledger.ExecDeposit(ctx, s1, "dep:whale:1", "u1", "tx-whale", whaleDeposit, now)
	if err != nil || !applied {
		t.Fatalf("ExecDeposit > 2^53 failed: applied=%v err=%v", applied, err)
	}
	// Verify raw Redis string is exact "9007199254740993", not "9007199254740992" or "9.007e+15"
	rawAvail, err := s2.Client().HGet(ctx, prefix+"balance:u1", "available").Result()
	if err != nil || rawAvail != "9007199254740993" {
		t.Fatalf("expected exact decimal string 9007199254740993 in Redis, got %q (err=%v)", rawAvail, err)
	}

	// 3. Idempotent replay across separate Redis clients
	applied2, err := ledger.ExecDeposit(ctx, s2, "dep:whale:1", "u1", "tx-whale", whaleDeposit, now)
	if err != nil || applied2 {
		t.Fatalf("expected idempotent no-op from s2, got applied=%v err=%v", applied2, err)
	}
	ttl, err := s1.Client().TTL(ctx, prefix+"operation:dep:whale:1").Result()
	if err != nil || ttl != -1 {
		t.Fatalf("expected operation tombstone to have no TTL (-1), got %v (err=%v)", ttl, err)
	}

	// 4. Multi-client concurrent Reserve + Settle race
	const raceCount = 10
	var okCount atomic.Int32
	wg.Add(raceCount)
	for i := 0; i < raceCount; i++ {
		go func(idx int) {
			defer wg.Done()
			st := s1
			if idx%2 == 1 {
				st = s2
			}
			reqID := fmt.Sprintf("req-%d", idx)
			if ok, err := ledger.ExecReserve(ctx, st, "res:"+reqID+":1", "u1", "", reqID, "att1", 1000, now); err == nil && ok {
				if ok2, err2 := ledger.ExecSettle(ctx, st, "settle:"+reqID, "u1", "o1", "", "2026-11-18", reqID, "att1", 1000, 300, 240, now); err2 == nil && ok2 {
					okCount.Add(1)
				}
			}
		}(i)
	}
	wg.Wait()

	if okCount.Load() != raceCount {
		t.Fatalf("expected all %d concurrent reserve+settle ops to succeed, got %d", raceCount, okCount.Load())
	}

	// 5. Reconcile & hash-chain integrity in Redis Stream
	l, c, balanced, err := ledger.ExecReconcile(ctx, s2)
	if err != nil || !balanced {
		t.Fatalf("redis reconcile failed: l=%d c=%d balanced=%v err=%v", l, c, balanced, err)
	}
	entries, err := s1.Client().XRange(ctx, prefix+"ledger", "-", "+").Result()
	if err != nil || len(entries) != 1+2*raceCount {
		t.Fatalf("unexpected ledger stream length: %d (err=%v)", len(entries), err)
	}
	for i := 1; i < len(entries); i++ {
		if entries[i].Values["prev_hash"] != entries[i-1].Values["entry_hash"] {
			t.Fatalf("broken Redis ledger hash chain at %d", i)
		}
	}

	// 6. Wrong key type prevalidation must fail without mutating ledger
	badAcc := "badtype"
	_ = s1.WithLock(func(tx *store.Tx) error {
		tx.Accounts[badAcc] = &store.Account{ID: badAcc, BalanceUpdatedAt: now}
		return nil
	})
	_ = s1.Client().Set(ctx, prefix+"balance:"+badAcc, "corrupted-string-type", 0).Err()
	if _, err := ledger.ExecDeposit(ctx, s1, "dep:badtype:1", badAcc, "tx-bad", 100, now); err == nil {
		t.Fatalf("expected error on wrong key type")
	}
	if exists, _ := s1.Client().Exists(ctx, prefix+"operation:dep:badtype:1").Result(); exists != 0 {
		t.Fatalf("expected operation tombstone not written on prevalidation failure")
	}
	if legExists, _ := s1.Client().Exists(ctx, store.LegacyStateKey).Result(); legExists != 0 {
		t.Fatalf("expected zero %s legacy key written by C7 RedisStore", store.LegacyStateKey)
	}
}

func TestRedisGranularC7MigrationAndNoLegacyKey(t *testing.T) {
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR not set")
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr, Password: os.Getenv("REDIS_PASSWORD")})
	prefix := "test:c7mig:" + uuid.NewString() + ":"
	legacyKey := prefix + "legacy:state"
	rs := store.NewRedisStoreFromClient(rdb, prefix, false, nil)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 1, 0, 0, 0, time.UTC)

	t.Cleanup(func() {
		cCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		keys, _ := rdb.Keys(cCtx, prefix+"*").Result()
		if len(keys) > 0 {
			_ = rdb.Del(cCtx, keys...).Err()
		}
		_ = rdb.Close()
	})

	if err := rs.EnsureSchemaVersion(ctx, store.SchemaVersion); !errors.Is(err, store.ErrSchemaMissing) {
		t.Fatalf("expected ErrSchemaMissing before migrate, got %v", err)
	}

	legacyTx := store.Tx{
		Accounts: map[string]*store.Account{
			"u1": {
				ID:                        "u1",
				Username:                  "miguser",
				AvailablePiconero:         types.Money(9007199254740999),
				EarningsAvailablePiconero: types.Money(42),
				BalanceUpdatedAt:          now,
				CreatedAt:                 now,
			},
		},
		UsernameIndex:  map[string]string{"miguser": "u1"},
		PlatformEquity: 100,
		CashHot:        9007199254741141,
		Controls:       map[string]string{"billing": "open", "payouts": "open", "inference": "open"},
	}
	raw, err := json.Marshal(legacyTx)
	if err != nil {
		t.Fatal(err)
	}
	if err := rdb.Set(ctx, legacyKey, raw, 0).Err(); err != nil {
		t.Fatal(err)
	}

	migrated, err := rs.MigrateFromLegacy(ctx, legacyKey)
	if err != nil || !migrated {
		t.Fatalf("expected MigrateFromLegacy (true, nil), got (%v, %v)", migrated, err)
	}
	if err := rs.EnsureSchemaVersion(ctx, store.SchemaVersion); err != nil {
		t.Fatalf("EnsureSchemaVersion after migrate: %v", err)
	}
	// Second run is a no-op
	migrated2, err := rs.MigrateFromLegacy(ctx, legacyKey)
	if err != nil || migrated2 {
		t.Fatalf("expected idempotent second migration (false, nil), got (%v, %v)", migrated2, err)
	}
	// Legacy blob must be deleted and granular C7 keys populated
	if n, _ := rdb.Exists(ctx, legacyKey).Result(); n != 0 {
		t.Fatalf("expected legacyKey %s deleted after migration", legacyKey)
	}
	if n, _ := rdb.Exists(ctx, prefix+"account:u1", prefix+"balance:u1", prefix+"platform-balance").Result(); n != 3 {
		t.Fatalf("expected 3 granular C7 keys present, got %d", n)
	}
	if got, _ := rdb.HGet(ctx, prefix+"balance:u1", "available").Result(); got != "9007199254740999" {
		t.Fatalf("expected precision above 2^53 preserved in balance hash, got %q", got)
	}
}

func TestRedisConcurrentOverspendAbove2Pow53(t *testing.T) {
	stores, _ := setupRealRedisStores(t, 2)
	s1, s2 := stores[0], stores[1]
	ctx := context.Background()
	now := time.Now().UTC()

	_ = s1.WithLock(func(tx *store.Tx) error {
		tx.Accounts["big"] = &store.Account{ID: "big", Username: "whale", BalanceUpdatedAt: now}
		return nil
	})
	base := types.Money(9_007_199_254_740_993) // > 2^53
	const unit = types.Money(1_000_000)
	// Deposit base + 5*unit so at most 5 reserves of base? No, deposit 5*unit so 20 racers of 1*unit only allow 5!
	// Even better: deposit base + 5, race 20 reserves of (base/5 + 1) or deposit 5*10^15 + 7 and race 20 reserves of 10^15 + 1!
	depositAmt := base + 5*unit
	if _, err := ledger.ExecDeposit(ctx, s1, "dep-whale", "big", "tx-whale", depositAmt, now); err != nil {
		t.Fatal(err)
	}
	// First drain `base` with one reserve+settle or reserve of `base`, leaving exactly 5*unit + 1 (just above 2^53? Wait keep available above 2^53 and spend chunk = 2^51).
	// Wait: let's deposit 5 * 2_000_000_000_000_000? MaxMoney is 9e18, 2^51 = 2_251_799_813_685_248.
	// Or simpler: spend base itself via 1 reserve first? Better: deposit 5 * 1_801_439_850_948_199 = 9_007_199_254_740_995 (> 2^53!)
	// Wait maxMoney = 9e18! Deposit 5_000_000_000_000_000_000 (5e18 > 2^53) on top: no, 5 * (1<<50 * 2) = 1.12e16!
	// Wait: MaxMoney is 9e18! (5 * 2_000_000_000_000_001) + 7 = 10_000_000_000_000_012 << 9e18 AND each chunk is > 2^50 (or > 2^53: spend chunk 1_801_439_850_948_199 * 5 > 2^53 total)!
	// Even cleaner: deposit 5 * 1_000_000_000_000_000_000 = 5e18, race 20 reserves of 1e18 (Wait: 1e18 > 2^53 = 9.007e15!!).
	_ = s1.WithLock(func(tx *store.Tx) error {
		whaleCap := ledger.MaxMoney
		tx.Accounts["whale2"] = &store.Account{ID: "whale2", Username: "whale2", DailySpendCapPiconero: &whaleCap, BalanceUpdatedAt: now}
		return nil
	})
	fiveChunks := types.Money(5_000_000_000_000_000_005) // 5 * (1e18 + 1), both balance and chunk > 2^53!
	chunk := types.Money(1_000_000_000_000_000_001)      // > 2^53
	if _, err := ledger.ExecDeposit(ctx, s1, "dep-whale2", "whale2", "tx-whale2", fiveChunks, now); err != nil {
		t.Fatal(err)
	}

	var admitted, rejected atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			st := s1
			if idx%2 == 1 {
				st = s2
			}
			reqID := fmt.Sprintf("overspend-%d", idx)
			ok, err := ledger.ExecReserve(ctx, st, "res:"+reqID+":1", "whale2", "", reqID, "att1", chunk, now)
			if ok && err == nil {
				admitted.Add(1)
			} else if errors.Is(err, ledger.ErrInsufficientFunds) {
				rejected.Add(1)
			} else {
				t.Errorf("unexpected error on racer %d: ok=%v err=%v", idx, ok, err)
			}
		}(i)
	}
	wg.Wait()

	if admitted.Load() != 5 || rejected.Load() != 15 {
		t.Fatalf("expected 5 admitted and 15 rejected under 20-racer overspend, got admitted=%d rejected=%d", admitted.Load(), rejected.Load())
	}
	if err := ledger.VerifyLedgerIntegrity(ctx, s1); err != nil {
		t.Fatalf("ledger integrity after overspend race: %v", err)
	}
}

func TestRedisConcurrentSettleVsRefundRace(t *testing.T) {
	stores, _ := setupRealRedisStores(t, 2)
	s1, s2 := stores[0], stores[1]
	ctx := context.Background()
	now := time.Now().UTC()
	day := now.Format("2006-01-02")

	_ = s1.WithLock(func(tx *store.Tx) error {
		tx.Accounts["u1"] = &store.Account{ID: "u1", Username: "u1", BalanceUpdatedAt: now}
		tx.Accounts["o1"] = &store.Account{ID: "o1", Username: "o1", BalanceUpdatedAt: now}
		return nil
	})
	if _, err := ledger.ExecDeposit(ctx, s1, "dep-race", "u1", "tx-race", 50_000, now); err != nil {
		t.Fatal(err)
	}

	for round := 0; round < 10; round++ {
		reqID := fmt.Sprintf("race-sr-%d", round)
		if _, err := ledger.ExecReserve(ctx, s1, fmt.Sprintf("res:%s:1", reqID), "u1", "", reqID, "att1", 1000, now); err != nil {
			t.Fatal(err)
		}
		var settleWin, refundWin, termErrs atomic.Int32
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			ok, err := ledger.ExecSettle(ctx, s1, "settle:"+reqID, "u1", "o1", "", day, reqID, "att1", 1000, 400, 320, now)
			if ok && err == nil {
				settleWin.Add(1)
			} else if errors.Is(err, ledger.ErrAlreadyTerminal) {
				termErrs.Add(1)
			} else {
				t.Errorf("unexpected settle err: ok=%v err=%v", ok, err)
			}
		}()
		go func() {
			defer wg.Done()
			ok, err := ledger.ExecRefund(ctx, s2, fmt.Sprintf("refund:%s:1", reqID), "u1", "", day, reqID, "att1", 1000, now)
			if ok && err == nil {
				refundWin.Add(1)
			} else if errors.Is(err, ledger.ErrAlreadyTerminal) {
				termErrs.Add(1)
			} else {
				t.Errorf("unexpected refund err: ok=%v err=%v", ok, err)
			}
		}()
		wg.Wait()

		if settleWin.Load()+refundWin.Load() != 1 || termErrs.Load() != 1 {
			t.Fatalf("round %d expected 1 winner and 1 ErrAlreadyTerminal, got settle=%d refund=%d termErr=%d",
				round, settleWin.Load(), refundWin.Load(), termErrs.Load())
		}
	}
	if err := ledger.VerifyLedgerIntegrity(ctx, s1); err != nil {
		t.Fatalf("ledger integrity after settle/refund races: %v", err)
	}
}

func TestRedisWaitAOFFailureTripsBillingCircuit(t *testing.T) {
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR not set")
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr, Password: os.Getenv("REDIS_PASSWORD")})
	prefix := "test:waitaof:" + uuid.NewString() + ":"
	// requireReplica=true against single-node Redis causes WAITAOF(1, 1) to fail durability gate!
	rs := store.NewRedisStoreFromClient(rdb, prefix, true, nil)
	rsNoRepl := store.NewRedisStoreFromClient(rdb, prefix, false, nil)
	ctx := context.Background()
	now := time.Now().UTC()

	t.Cleanup(func() {
		cCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		keys, _ := rdb.Keys(cCtx, prefix+"*").Result()
		if len(keys) > 0 {
			_ = rdb.Del(cCtx, keys...).Err()
		}
		_ = rdb.Close()
	})

	_ = rsNoRepl.WithLock(func(tx *store.Tx) error {
		tx.Accounts["u1"] = &store.Account{ID: "u1", Username: "u1", BalanceUpdatedAt: now}
		return nil
	})
	if _, err := ledger.ExecDeposit(ctx, rsNoRepl, "dep-wao", "u1", "tx-wao", 50_000, now); err != nil {
		t.Fatal(err)
	}

	// Attempt reserve requiring replica WAITAOF when 0 replicas connected
	_, err := ledger.ExecReserve(ctx, rs, "res-wao-fail", "u1", "", "req-wao-1", "att1", 1000, now)
	if !errors.Is(err, store.ErrStorageDurability) {
		t.Fatalf("expected ErrStorageDurability when replica unavailable, got %v", err)
	}

	ctl, cErr := store.GetControl(ctx, rsNoRepl, "billing")
	if cErr != nil || ctl != "closed:waitaof_failure" {
		t.Fatalf("expected control:billing=closed:waitaof_failure, got %q (err=%v)", ctl, cErr)
	}

	// Subsequent reserve (even without requireReplica) must fail closed with ErrBillingCircuitClosed
	_, err = ledger.ExecReserve(ctx, rsNoRepl, "res-after-trip", "u1", "", "req-wao-2", "att1", 1000, now)
	if !errors.Is(err, ledger.ErrBillingCircuitClosed) {
		t.Fatalf("expected ErrBillingCircuitClosed after WAITAOF circuit trip, got %v", err)
	}
}

func TestRedisUTCMidnightSpendCapRollover(t *testing.T) {
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR not set")
	}
	var curMu sync.Mutex
	curTime := time.Date(2026, 12, 13, 23, 59, 59, 0, time.UTC)
	clk := func() time.Time {
		curMu.Lock()
		defer curMu.Unlock()
		return curTime
	}

	rdb := redis.NewClient(&redis.Options{Addr: addr, Password: os.Getenv("REDIS_PASSWORD")})
	prefix := "test:midnight:" + uuid.NewString() + ":"
	rs := store.NewRedisStoreFromClient(rdb, prefix, false, clk)
	t.Cleanup(func() {
		cCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		keys, _ := rdb.Keys(cCtx, prefix+"*").Result()
		if len(keys) > 0 {
			_ = rdb.Del(cCtx, keys...).Err()
		}
		_ = rdb.Close()
	})

	ctx := context.Background()
	capAmt := types.Money(1000)
	_ = rs.WithLock(func(tx *store.Tx) error {
		tx.Accounts["u1"] = &store.Account{ID: "u1", Username: "u1", BalanceUpdatedAt: clk()}
		tx.APIKeys["k1"] = &store.APIKeyRecord{
			ID:                    "k1",
			AccountID:             "u1",
			DailySpendCapPiconero: &capAmt,
			CreatedAt:             clk(),
		}
		return nil
	})
	if _, err := ledger.ExecDeposit(ctx, rs, "dep-mid", "u1", "tx-mid", 10_000, clk()); err != nil {
		t.Fatal(err)
	}

	// Reserve 1000 on 2026-12-13 at 23:59:59Z -> exhausts 2026-12-13 cap
	if _, err := ledger.ExecReserve(ctx, rs, "res-day1", "u1", "k1", "req-d1", "att1", 1000, clk()); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.ExecReserve(ctx, rs, "res-day1-over", "u1", "k1", "req-d1b", "att1", 1, clk()); !errors.Is(err, ledger.ErrSpendCapExceeded) {
		t.Fatalf("expected ErrSpendCapExceeded on day 1, got %v", err)
	}

	// Cross UTC midnight -> 2026-12-14 00:00:01Z
	curMu.Lock()
	curTime = time.Date(2026, 12, 14, 0, 0, 1, 0, time.UTC)
	curMu.Unlock()

	// Refund req-d1 referencing acceptance spendDay="2026-12-13" must release 2026-12-13 bucket, NOT touch 2026-12-14
	if _, err := ledger.ExecRefund(ctx, rs, "ref-day1", "u1", "k1", "2026-12-13", "req-d1", "att1", 1000, clk()); err != nil {
		t.Fatal(err)
	}
	if got, _ := rdb.Get(ctx, prefix+"key-spend:k1:2026-12-13").Result(); got != "0" {
		t.Fatalf("expected 2026-12-13 spend bucket released to 0, got %q", got)
	}

	// New day 2026-12-14 allows full 1000 cap
	if _, err := ledger.ExecReserve(ctx, rs, "res-day2", "u1", "k1", "req-d2", "att1", 1000, clk()); err != nil {
		t.Fatalf("expected full cap on new UTC day: %v", err)
	}
	if err := ledger.VerifyLedgerIntegrity(ctx, rs); err != nil {
		t.Fatalf("integrity check failed: %v", err)
	}
}

func TestRedisSSECancelAndQuarantineConservation(t *testing.T) {
	stores, _ := setupRealRedisStores(t, 1)
	rs := stores[0]
	ctx := context.Background()
	now := time.Now().UTC()
	day := now.Format("2006-01-02")

	_ = rs.WithLock(func(tx *store.Tx) error {
		tx.Accounts["u1"] = &store.Account{ID: "u1", Username: "u1", BalanceUpdatedAt: now}
		tx.Accounts["o1"] = &store.Account{ID: "o1", Username: "o1", BalanceUpdatedAt: now}
		tx.Nodes["n1"] = &store.NodeRecord{ID: "n1", OwnerAccountID: "o1", Status: "online", CreatedAt: now}
		return nil
	})
	if _, err := ledger.ExecDeposit(ctx, rs, "dep-sse", "u1", "tx-sse", 20_000, now); err != nil {
		t.Fatal(err)
	}

	// Case A: SSE cancelled after 0 output tokens -> full refund, zero owner credit
	if _, err := ledger.ExecReserve(ctx, rs, "res:sse0:1", "u1", "", "sse0", "att1", 5_000, now); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.ExecRefund(ctx, rs, "refund:sse0:1", "u1", "", day, "sse0", "att1", 5_000, now); err != nil {
		t.Fatal(err)
	}

	// Case B: SSE cancelled after partial output, then node quarantined -> partial settle still conserves
	if _, err := ledger.ExecReserve(ctx, rs, "res:sse1:1", "u1", "", "sse1", "att1", 5_000, now); err != nil {
		t.Fatal(err)
	}
	if err := rs.WithLock(func(tx *store.Tx) error {
		tx.Nodes["n1"].Status = "quarantined"
		zero := 0
		tx.Nodes["n1"].Rank = &zero
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.ExecSettle(ctx, rs, "settle:sse1", "u1", "o1", "", day, "sse1", "att1", 5_000, 1_200, 960, now); err != nil {
		t.Fatal(err)
	}

	uBal, err := ledger.GetBalance(ctx, rs, "u1")
	if err != nil {
		t.Fatal(err)
	}
	oBal, err := ledger.GetBalance(ctx, rs, "o1")
	if err != nil {
		t.Fatal(err)
	}
	if uBal.AvailablePiconero != "18800" || uBal.ReservedPiconero != "0" {
		t.Fatalf("unexpected u1 balance: %+v", uBal)
	}
	if oBal.EarningsPendingPiconero != "960" {
		t.Fatalf("unexpected o1 pending: %+v", oBal)
	}
	if err := ledger.VerifyLedgerIntegrity(ctx, rs); err != nil {
		t.Fatalf("integrity check failed: %v", err)
	}
}

func TestRedisP16IncrementalCheckpointAtomicReconcileAndDualCircuit(t *testing.T) {
	now := time.Date(2026, 12, 18, 13, 0, 0, 0, time.UTC)
	stores, prefix := setupRealRedisStores(t, 1)
	rs := stores[0]
	rsNoClk := store.NewRedisStoreFromClient(rs.Client(), prefix, false, func() time.Time { return now })
	ctx := context.Background()

	_ = rsNoClk.WithLock(func(tx *store.Tx) error {
		tx.Accounts["u1"] = &store.Account{ID: "u1", Username: "u1", BalanceUpdatedAt: now}
		tx.Accounts["o1"] = &store.Account{ID: "o1", Username: "o1", BalanceUpdatedAt: now}
		return nil
	})
	if _, err := ledger.ExecDeposit(ctx, rsNoClk, "dep-r16", "u1", "tx1", 50_000, now); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.ExecReserveWithPrice(ctx, rsNoClk, "res-r16", "u1", "", "req-r16", "att1", "pv-1", 10_000, now); err != nil {
		t.Fatal(err)
	}
	if err := ledger.VerifyLedgerIntegrity(ctx, rsNoClk); err != nil {
		t.Fatalf("first VerifyLedgerIntegrity failed: %v", err)
	}
	cpRaw, err := rs.Client().Get(ctx, prefix+"ledger-verify-checkpoint").Result()
	if err != nil || cpRaw == "" {
		t.Fatalf("expected persisted ledger-verify-checkpoint, got %q err=%v", cpRaw, err)
	}
	// Second transaction + incremental verification + PriceVersion hash reconstruction.
	if _, err := ledger.ExecSettleWithPrice(ctx, rsNoClk, "set-r16", "u1", "o1", "", "2026-12-18", "req-r16", "att1", "pv-1", 10_000, 4_000, 3_200, now); err != nil {
		t.Fatal(err)
	}
	if err := ledger.VerifyLedgerIntegrity(ctx, rsNoClk); err != nil {
		t.Fatalf("incremental VerifyLedgerIntegrity failed: %v", err)
	}

	// Drain cash_hot below reversal amount -> must return ErrInsufficientCashHot immediately (not ErrConflict).
	if err := rs.Client().HSet(ctx, prefix+"platform-balance", "cash_hot", "100").Err(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ledger.ExecReorgReversal(ctx, rsNoClk, "reorg-r16", "u1", "tx1", 1_000, now); !errors.Is(err, ledger.ErrInsufficientCashHot) {
		t.Fatalf("expected ErrInsufficientCashHot in Redis Lua, got %v", err)
	}

	// Corrupt balance field -> ExecReconcile returns ErrCorruptLedger AND closes BOTH control:billing and control:payouts.
	if err := rs.Client().HSet(ctx, prefix+"balance:u1", "available", "corrupt").Err(); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := ledger.ExecReconcile(ctx, rsNoClk); !errors.Is(err, ledger.ErrCorruptLedger) {
		t.Fatalf("expected ErrCorruptLedger on corrupt balance, got %v", err)
	}
	cBill, _ := store.GetControl(ctx, rsNoClk, "billing")
	cPay, _ := store.GetControl(ctx, rsNoClk, "payouts")
	if cBill != "closed:corrupt_ledger" || cPay != "closed:corrupt_ledger" {
		t.Fatalf("expected BOTH billing and payouts circuits closed, got billing=%q payouts=%q", cBill, cPay)
	}
}

func TestRedisP2MigrateFromLegacyHistoryAndTargetedOps(t *testing.T) {
	now := time.Date(2026, 12, 18, 14, 0, 0, 0, time.UTC)
	stores, prefix := setupRealRedisStores(t, 1)
	rs := stores[0]
	rsNoClk := store.NewRedisStoreFromClient(rs.Client(), prefix, false, func() time.Time { return now })
	ctx := context.Background()

	// Build a populated MemoryStore Tx with full ledger, account ledger, tombstones, req-terminals, and wallet cursor.
	ms, err := store.NewMemoryStore("", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	_ = ms.WithLock(func(tx *store.Tx) error {
		tx.Accounts["u1"] = &store.Account{ID: "u1", Username: "alice", DepositAddress: "5addr", BalanceUpdatedAt: now, CreatedAt: now}
		tx.APIKeys["k1"] = &store.APIKeyRecord{ID: "k1", AccountID: "u1", Prefix: "cdv_k1", CreatedAt: now}
		tx.WalletCursor = &store.WalletCursor{LastHeight: 420, CumulativeCredits: map[string]types.Money{"tx1:5addr": 10_000}}
		return nil
	})
	if _, err := ledger.ExecDeposit(ctx, ms, "dep-mig-1", "u1", "tx1", 10_000, now); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.ExecReserve(ctx, ms, "res-mig-1", "u1", "k1", "req-m1", "att1", 3_000, now); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.ExecRefund(ctx, ms, "ref-mig-1", "u1", "k1", "2026-12-18", "req-m1", "att1", 3_000, now); err != nil {
		t.Fatal(err)
	}

	var legacyRaw []byte
	_ = ms.WithReadLock(func(tx *store.Tx) error {
		var mErr error
		legacyRaw, mErr = json.Marshal(tx)
		return mErr
	})
	legacyKey := prefix + "legacy:state"
	if err := rs.Client().Set(ctx, legacyKey, string(legacyRaw), 0).Err(); err != nil {
		t.Fatal(err)
	}

	migrated, err := rsNoClk.MigrateFromLegacy(ctx, legacyKey)
	if err != nil || !migrated {
		t.Fatalf("MigrateFromLegacy failed: migrated=%v err=%v", migrated, err)
	}
	if err := ledger.VerifyLedgerIntegrity(ctx, rsNoClk); err != nil {
		t.Fatalf("VerifyLedgerIntegrity failed after legacy migration: %v", err)
	}
	hasOp, err := store.HasOperation(ctx, rsNoClk, "dep-mig-1")
	if err != nil || !hasOp {
		t.Fatalf("expected migrated operation tombstone dep-mig-1, hasOp=%v err=%v", hasOp, err)
	}
	amt, ok, err := store.GetOperationAmount(ctx, rsNoClk, "ref-mig-1")
	if err != nil || !ok || amt != 3_000 {
		t.Fatalf("expected migrated tombstone amount=3000, got amt=%d ok=%v err=%v", amt, ok, err)
	}
	rows, err := ledger.GetAccountLedger(ctx, rsNoClk, "u1")
	if err != nil || len(rows) != 1 {
		t.Fatalf("expected 1 migrated account ledger row, got %d err=%v", len(rows), err)
	}
	cur, err := store.GetWalletCursor(ctx, rsNoClk)
	if err != nil || cur.LastHeight != 420 {
		t.Fatalf("expected migrated wallet cursor LastHeight=420, got %+v err=%v", cur, err)
	}

	// Targeted O(1) lookups without full-DB load
	accRaw, err := rsNoClk.GetAccountRaw(ctx, "u1")
	if err != nil || accRaw.AvailablePiconero != 10_000 {
		t.Fatalf("GetAccountRaw mismatch: %+v err=%v", accRaw, err)
	}
	keyRaw, err := rsNoClk.GetAPIKeyRaw(ctx, "k1")
	if err != nil || keyRaw.AccountID != "u1" {
		t.Fatalf("GetAPIKeyRaw mismatch: %+v err=%v", keyRaw, err)
	}
	if _, err := ledger.ExecReserve(ctx, rsNoClk, "res-post-mig", "u1", "k1", "req-m2", "att1", 2_000, now); err != nil {
		t.Fatalf("ExecReserve after migration failed: %v", err)
	}
}
