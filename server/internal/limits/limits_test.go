package limits_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/johnlrt/deliciouscow/server/internal/limits"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/redis/go-redis/v9"
)

type fixedClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fixedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fixedClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func testLimitStores(t *testing.T, clk *fixedClock) []store.Store {
	t.Helper()
	var stores []store.Store
	ms, err := store.NewMemoryStore("", clk.Now)
	if err != nil {
		t.Fatalf("memory store: %v", err)
	}
	stores = append(stores, ms)

	if addr := os.Getenv("REDIS_ADDR"); addr != "" {
		rdb := redis.NewClient(&redis.Options{
			Addr:     addr,
			Password: os.Getenv("REDIS_PASSWORD"),
		})
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		if err := rdb.Ping(ctx).Err(); err != nil {
			cancel()
			t.Fatalf("redis ping: %v", err)
		}
		cancel()
		prefix := "test:lim:" + uuid.NewString() + ":"
		rs := store.NewRedisStoreFromClient(rdb, prefix, false, clk.Now)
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

func TestRateAndConcurrencyLimits(t *testing.T) {
	clk := &fixedClock{t: time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)}
	for idx, st := range testLimitStores(t, clk) {
		lim := limits.New(st)
		ctx := context.Background()

		// 1. API key per-minute cap (60/min)
		keyID := "k-" + uuid.NewString()
		for i := 0; i < 60; i++ {
			if err := lim.CheckAPIKeyRate(ctx, keyID); err != nil {
				t.Fatalf("store[%d] iter %d unexpected err: %v", idx, i, err)
			}
		}
		if err := lim.CheckAPIKeyRate(ctx, keyID); err != limits.ErrRateLimited {
			t.Fatalf("store[%d] expected ErrRateLimited at 61, got %v", idx, err)
		}

		// 2. Per-key concurrency (2) & per-account concurrency (10)
		acctID := "a-" + uuid.NewString()
		r1, err := lim.AcquireConcurrency(ctx, keyID, acctID, "req-1")
		if err != nil {
			t.Fatalf("store[%d] acquire 1: %v", idx, err)
		}
		r2, err := lim.AcquireConcurrency(ctx, keyID, acctID, "req-2")
		if err != nil {
			t.Fatalf("store[%d] acquire 2: %v", idx, err)
		}
		if _, err := lim.AcquireConcurrency(ctx, keyID, acctID, "req-3"); err != limits.ErrConcurrencyLimit {
			t.Fatalf("store[%d] expected ErrConcurrencyLimit for key 3rd slot, got %v", idx, err)
		}
		r1()
		r3, err := lim.AcquireConcurrency(ctx, keyID, acctID, "req-3")
		if err != nil {
			t.Fatalf("store[%d] acquire after release: %v", idx, err)
		}
		// Fill remaining 8 account slots across distinct keys to hit AccountMaxConcurrent=10
		var releases []func()
		releases = append(releases, r2, r3)
		for j := 0; j < 8; j++ {
			rel, err := lim.AcquireConcurrency(ctx, "other-key-"+uuid.NewString(), acctID, "areq-"+uuid.NewString())
			if err != nil {
				t.Fatalf("store[%d] acct slot %d failed: %v", idx, j+2, err)
			}
			releases = append(releases, rel)
		}
		if _, err := lim.AcquireConcurrency(ctx, "extra-key", acctID, "areq-over"); err != limits.ErrConcurrencyLimit {
			t.Fatalf("store[%d] expected account ErrConcurrencyLimit at 11th concurrent, got %v", idx, err)
		}
		for _, rel := range releases {
			rel()
		}

		// 3. Auth failure rate (5 failures / min per source AND per username)
		req := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
		req.RemoteAddr = "203.0.113.9:1234"
		srcHash := limits.EphemeralSourceHash(req, []byte("pepper"))
		usrHash := "usr-" + uuid.NewString()
		for i := 0; i < 5; i++ {
			if err := lim.CheckAuthFailureRate(ctx, srcHash, usrHash); err != nil {
				t.Fatalf("store[%d] auth check before fail %d: %v", idx, i, err)
			}
			lim.RecordAuthFailure(ctx, srcHash, usrHash)
		}
		if err := lim.CheckAuthFailureRate(ctx, srcHash, "other-usr"); err != limits.ErrRateLimited {
			t.Fatalf("store[%d] expected source auth limit after 5 failures, got %v", idx, err)
		}
		if err := lim.CheckAuthFailureRate(ctx, "other-src", usrHash); err != limits.ErrRateLimited {
			t.Fatalf("store[%d] expected username auth limit after 5 failures, got %v", idx, err)
		}

		// 4. Enrollment create (10/min) & daily approvals (5/acct, 100/global)
		enrSrc := "enr-" + uuid.NewString()
		for i := 0; i < 10; i++ {
			if err := lim.CheckEnrollmentCreateRate(ctx, enrSrc); err != nil {
				t.Fatalf("store[%d] enroll create %d: %v", idx, i, err)
			}
		}
		if err := lim.CheckEnrollmentCreateRate(ctx, enrSrc); err != limits.ErrRateLimited {
			t.Fatalf("store[%d] expected enroll create ErrRateLimited at 11, got %v", idx, err)
		}

		for a := 0; a < 20; a++ {
			ac := "acct-glob-" + uuid.NewString()
			for k := 0; k < 5; k++ {
				if err := lim.CheckEnrollmentApprovalDaily(ctx, ac); err != nil {
					t.Fatalf("store[%d] acct %d approval %d failed: %v", idx, a, k, err)
				}
			}
			if a == 0 {
				if err := lim.CheckEnrollmentApprovalDaily(ctx, ac); err != limits.ErrRateLimited {
					t.Fatalf("store[%d] expected per-acct 5/day limit, got %v", idx, err)
				}
			}
		}
		if err := lim.CheckEnrollmentApprovalDaily(ctx, "brand-new-acct"); err != limits.ErrRateLimited {
			t.Fatalf("store[%d] expected global 100/day enrollment limit, got %v", idx, err)
		}

		// 5. T04 failure circuit breaker (5 failures in 5m)
		fk := "fail-k-" + uuid.NewString()
		fa := "fail-a-" + uuid.NewString()
		for i := 0; i < 5; i++ {
			if err := lim.CheckFailureCircuit(ctx, fk, fa); err != nil {
				t.Fatalf("store[%d] circuit should stay open at %d failures, got %v", idx, i, err)
			}
			lim.RecordInferenceFailure(ctx, fk, fa)
		}
		if err := lim.CheckFailureCircuit(ctx, fk, "different-acct"); err != limits.ErrCircuitPaused {
			t.Fatalf("store[%d] expected ErrCircuitPaused on key, got %v", idx, err)
		}
		if err := lim.CheckFailureCircuit(ctx, "different-key", fa); err != limits.ErrCircuitPaused {
			t.Fatalf("store[%d] expected ErrCircuitPaused on account, got %v", idx, err)
		}
	}
}

func TestRedisConcurrencyParallelRace(t *testing.T) {
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR not set")
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr, Password: os.Getenv("REDIS_PASSWORD")})
	prefix := "test:limrace:" + uuid.NewString() + ":"
	rs := store.NewRedisStoreFromClient(rdb, prefix, false, nil)
	t.Cleanup(func() {
		cCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		keys, _ := rs.Client().Keys(cCtx, prefix+"*").Result()
		if len(keys) > 0 {
			_ = rs.Client().Del(cCtx, keys...).Err()
		}
		_ = rs.Close()
	})

	lim := limits.New(rs)
	ctx := context.Background()
	var admitted atomic.Int32
	var wg sync.WaitGroup
	var rels []func()
	var relMu sync.Mutex

	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rel, err := lim.AcquireConcurrency(ctx, "shared-key", "shared-acct", uuid.NewString())
			if err == nil {
				admitted.Add(1)
				relMu.Lock()
				rels = append(rels, rel)
				relMu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	for _, r := range rels {
		r()
	}
	if admitted.Load() != 2 {
		t.Fatalf("expected exactly 2 admitted for shared key under 20 racers, got %d", admitted.Load())
	}
}
