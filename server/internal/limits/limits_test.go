package limits_test

import (
	"context"
	"fmt"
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

func TestEphemeralSourceHashTrustedProxyAndRotation(t *testing.T) {
	t.Cleanup(func() { limits.SetTrustedProxies(nil) })
	limits.SetTrustedProxies(limits.ParseTrustedProxies("172.16.0.0/12"))

	pepper := []byte("0123456789abcdef0123456789abcdef")
	day1 := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	day2 := day1.Add(24 * time.Hour)

	// Untrusted peer spoofing X-Real-IP / X-Forwarded-For must be ignored.
	r1 := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
	r1.RemoteAddr = "198.51.100.10:4444"
	r1.Header.Set("X-Real-IP", "10.0.0.1")
	r1.Header.Set("X-Forwarded-For", "10.0.0.2")

	r2 := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
	r2.RemoteAddr = "198.51.100.10:5555"
	r2.Header.Set("X-Real-IP", "10.99.99.99")

	h1 := limits.EphemeralSourceHashAt(r1, pepper, day1)
	h2 := limits.EphemeralSourceHashAt(r2, pepper, day1)
	if h1 != h2 {
		t.Fatalf("untrusted peer must not spoof source hash via headers: %s != %s", h1, h2)
	}

	// Trusted proxy peer must honor X-Real-IP.
	rp1 := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
	rp1.RemoteAddr = "172.18.0.5:1234"
	rp1.Header.Set("X-Real-IP", "203.0.113.50")

	rp2 := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
	rp2.RemoteAddr = "172.18.0.5:1234"
	rp2.Header.Set("X-Real-IP", "203.0.113.51")

	hp1 := limits.EphemeralSourceHashAt(rp1, pepper, day1)
	hp2 := limits.EphemeralSourceHashAt(rp2, pepper, day1)
	if hp1 == hp2 {
		t.Fatalf("trusted proxy X-Real-IP must distinguish clients: both %s", hp1)
	}

	// 24h UTC rollover must rotate the hash.
	hp1Day2 := limits.EphemeralSourceHashAt(rp1, pepper, day2)
	if hp1Day2 == hp1 {
		t.Fatalf("source hash must rotate across UTC day boundary: %s == %s", hp1, hp1Day2)
	}
}

func TestTOTPNodeAuthAndAtomicAttemptLimits(t *testing.T) {
	clk := &fixedClock{t: time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)}
	for idx, st := range testLimitStores(t, clk) {
		lim := limits.New(st)
		ctx := context.Background()

		// Atomic auth attempt limit (2 * AuthPerMin = 10 attempts) prevents peek race.
		for i := 0; i < 10; i++ {
			if err := lim.CheckAuthAttemptRate(ctx, "src-a", "usr-a"); err != nil {
				t.Fatalf("store[%d] auth attempt %d: %v", idx, i, err)
			}
		}
		if err := lim.CheckAuthAttemptRate(ctx, "src-a", "usr-other"); err != limits.ErrRateLimited {
			t.Fatalf("store[%d] expected source auth attempt limit at 11, got %v", idx, err)
		}

		// TOTP setup/confirm/step-up limit (5/min per account)
		for i := 0; i < 5; i++ {
			if err := lim.CheckTOTPActionRate(ctx, "step-up", "src-t", "acct-1"); err != nil {
				t.Fatalf("store[%d] totp step-up %d: %v", idx, i, err)
			}
		}
		if err := lim.CheckTOTPActionRate(ctx, "step-up", "src-t2", "acct-1"); err != limits.ErrRateLimited {
			t.Fatalf("store[%d] expected TOTP account rate limit at 6, got %v", idx, err)
		}

		// Node challenge/token limit (20/min per node)
		for i := 0; i < 20; i++ {
			if err := lim.CheckNodeAuthRate(ctx, "node-chal", "src-n", "node-1"); err != nil {
				t.Fatalf("store[%d] node challenge %d: %v", idx, i, err)
			}
		}
		if err := lim.CheckNodeAuthRate(ctx, "node-chal", "src-n2", "node-1"); err != limits.ErrRateLimited {
			t.Fatalf("store[%d] expected node challenge rate limit at 21, got %v", idx, err)
		}

		// Atomic dual-key guarantee: blocked first key must NOT consume second key's budget.
		if err := lim.CheckAuthAttemptRate(ctx, "src-a", "usr-untouched"); err != limits.ErrRateLimited {
			t.Fatalf("store[%d] expected src-a limited: %v", idx, err)
		}
		if err := lim.CheckAuthAttemptRate(ctx, "src-clean", "usr-untouched"); err != nil {
			t.Fatalf("store[%d] expected usr-untouched budget intact after failed dual check: %v", idx, err)
		}

		// Enrollment token poll rate limit
		for i := 0; i < 30; i++ {
			if err := lim.CheckEnrollmentTokenRate(ctx, fmt.Sprintf("src-ep-%d", i%3), "dc-hash-1"); err != nil {
				t.Fatalf("store[%d] enrollment token poll %d: %v", idx, i, err)
			}
		}
		if err := lim.CheckEnrollmentTokenRate(ctx, "src-ep-fresh", "dc-hash-1"); err != limits.ErrRateLimited {
			t.Fatalf("store[%d] expected enrollment token poll limit at 31, got %v", idx, err)
		}
	}
}

func TestIsTrustedProxyRequest(t *testing.T) {
	t.Cleanup(func() { limits.SetTrustedProxies(nil) })
	limits.SetTrustedProxies(limits.ParseTrustedProxies("172.16.0.0/12"))

	untrusted := httptest.NewRequest(http.MethodGet, "/", nil)
	untrusted.RemoteAddr = "198.51.100.2:443"
	if limits.IsTrustedProxyRequest(untrusted) {
		t.Fatal("expected untrusted peer rejected")
	}

	trusted := httptest.NewRequest(http.MethodGet, "/", nil)
	trusted.RemoteAddr = "172.20.0.5:8080"
	if !limits.IsTrustedProxyRequest(trusted) {
		t.Fatal("expected trusted proxy peer accepted")
	}
}
