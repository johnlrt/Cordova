package observability_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/johnlrt/deliciouscow/server/internal/events"
	"github.com/johnlrt/deliciouscow/server/internal/observability"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/redis/go-redis/v9"
)

func TestMetricsRefreshFromStoreAndHandler(t *testing.T) {
	now := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
	st, err := store.NewMemoryStore("", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Controls["billing"] = "closed:test"
		tx.Nodes["n1"] = &store.NodeRecord{ID: "n1", Status: "online", ActiveSlots: 2}
		tx.ActiveRequests["r1"] = &store.ActiveRequest{RequestID: "r1"}
		tx.Payouts = append(tx.Payouts,
			store.PayoutRecord{ID: "p1", Status: "queued"},
			store.PayoutRecord{ID: "p2", Status: "prepared"},
			store.PayoutRecord{ID: "p3", Status: "unknown"},
		)
		tx.Ledger = append(tx.Ledger, store.LedgerEntry{LedgerID: "l1"})
		return nil
	})
	stamp := filepath.Join(t.TempDir(), "backup.ok")
	_ = os.WriteFile(stamp, []byte("ok"), 0o600)
	_ = os.Chtimes(stamp, now.Add(-42*time.Second), now.Add(-42*time.Second))
	t.Setenv("BACKUP_STAMP_FILE", stamp)

	m := &observability.Metrics{}
	m.Requests5xx.Add(1)
	m.TokensInputTotal.Add(10)
	m.TokensOutputTotal.Add(20)
	m.RefreshFromStore(context.Background(), st)

	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("metrics status=%d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"cordova_requests_5xx_total 1",
		"cordova_tokens_input_total 10",
		"cordova_tokens_output_total 20",
		"cordova_reservations_active 1",
		"cordova_leases_active 2",
		"cordova_active_nodes 1",
		"cordova_ledger_entries_total 1",
		"cordova_payouts_queued 1",
		"cordova_payouts_prepared 1",
		"cordova_payouts_unknown 1",
		"cordova_backup_age_seconds 42",
		`cordova_circuit_closed{circuit="billing"} 1`,
		`cordova_circuit_closed{circuit="payouts"} 0`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected metric line %q in body:\n%s", want, body)
		}
	}
}

func TestP2RedisMetricsNoFullDBAndOutboxLag(t *testing.T) {
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR not set")
	}
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	rdb := redis.NewClient(&redis.Options{Addr: addr, Password: os.Getenv("REDIS_PASSWORD")})
	prefix := "test:metrics:" + uuid.NewString() + ":"
	rs := store.NewRedisStoreFromClient(rdb, prefix, false, func() time.Time { return now })
	ctx := context.Background()
	t.Cleanup(func() {
		keys, _ := rdb.Keys(ctx, prefix+"*").Result()
		if len(keys) > 0 {
			_ = rdb.Del(ctx, keys...).Err()
		}
		_ = rdb.Close()
	})

	_ = rs.WithLock(func(tx *store.Tx) error {
		tx.Nodes["n1"] = &store.NodeRecord{ID: "n1", Status: "online", ActiveSlots: 3}
		tx.Payouts = append(tx.Payouts, store.PayoutRecord{ID: "p1", Status: "queued"})
		return nil
	})
	pub := events.NewOutboxPublisher(rs, events.NewMemoryBus(), events.DefaultOutboxGroup, "m1")
	_ = pub.EnsureGroups(ctx)
	_ = rdb.XAdd(ctx, &redis.XAddArgs{
		Stream: prefix + events.StreamOutboxNode,
		Values: map[string]any{"topic": events.TopicNodeEvents, "key": "n1", "event_id": "e1", "payload": `{"v":1}`},
	}).Err()

	m := &observability.Metrics{}
	m.RefreshFromStore(ctx, rs)
	if m.ActiveNodes.Load() != 1 || m.LeasesActive.Load() != 3 || m.PayoutsQueued.Load() != 1 || m.OutboxLag.Load() != 1 {
		t.Fatalf("unexpected targeted Redis metrics: nodes=%d leases=%d queued=%d lag=%d",
			m.ActiveNodes.Load(), m.LeasesActive.Load(), m.PayoutsQueued.Load(), m.OutboxLag.Load())
	}
}
