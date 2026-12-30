package projections_test

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/johnlrt/deliciouscow/server/internal/events"
	"github.com/johnlrt/deliciouscow/server/internal/projections"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/redis/go-redis/v9"
)

func TestProjectorUsageAnalyticsPrecisionAndOffsetDedupe(t *testing.T) {
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR not set")
	}
	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)
	rdb := redis.NewClient(&redis.Options{Addr: addr, Password: os.Getenv("REDIS_PASSWORD")})
	prefix := "test:proj:" + uuid.NewString() + ":"
	rs := store.NewRedisStoreFromClient(rdb, prefix, false, func() time.Time { return now })
	ctx := context.Background()
	t.Cleanup(func() {
		keys, _ := rdb.Keys(ctx, prefix+"*").Result()
		if len(keys) > 0 {
			_ = rdb.Del(ctx, keys...).Err()
		}
		_ = rdb.Close()
	})

	bus := events.NewMemoryBus()
	proj := projections.New(rs, bus, "projections-v1")

	reqID1 := uuid.NewString()
	reqID2 := uuid.NewString()
	mkUsage := func(reqID, spend string) []byte {
		b, _ := json.Marshal(events.EventEnvelope{
			V:          1,
			EventID:    uuid.NewString(),
			EventType:  "request.updated",
			OccurredAt: now.Format(time.RFC3339),
			ObservedAt: now.Format(time.RFC3339),
			RequestID:  &reqID,
			Sequence:   1,
			Payload: map[string]any{
				"account_id":       "acc-1",
				"model_id":         "m1",
				"status":           "settled",
				"input_tokens":     10,
				"output_tokens":    20,
				"charged_piconero": spend,
				"latency_ms":       120,
			},
		})
		return b
	}

	// Spend above 2^53 (9007199254740993) + 5 == 9007199254740998 exact decimal string math
	app, err := proj.HandleRawEvent(ctx, events.TopicAccountUsage, 0, 1, mkUsage(reqID1, "9007199254740993"))
	if err != nil || !app {
		t.Fatalf("event 1 failed: app=%v err=%v", app, err)
	}
	app2, err := proj.HandleRawEvent(ctx, events.TopicAccountUsage, 0, 2, mkUsage(reqID2, "5"))
	if err != nil || !app2 {
		t.Fatalf("event 2 failed: app=%v err=%v", app2, err)
	}
	// Duplicate offset must be ignored atomically
	dup, err := proj.HandleRawEvent(ctx, events.TopicAccountUsage, 0, 2, mkUsage(reqID2, "99999"))
	if err != nil || dup {
		t.Fatalf("expected duplicate offset ignored, got dup=%v err=%v", dup, err)
	}

	anaKey := prefix + "analytics:acc-1:2026121415"
	fields, err := rdb.HGetAll(ctx, anaKey).Result()
	if err != nil {
		t.Fatal(err)
	}
	if fields["spend_piconero"] != "9007199254740998" {
		t.Fatalf("expected exact >2^53 spend_piconero=9007199254740998, got %q", fields["spend_piconero"])
	}
	if fields["requests"] != "2" || fields["successes"] != "2" {
		t.Fatalf("expected requests=2 successes=2, got %+v", fields)
	}

	// Verify live:<account> stream exists and has WRONGTYPE-free XRANGE entries
	// (2 usage + 2 billing live events for the 2 non-zero charge events per GOL-L2).
	liveEntries, err := rdb.XRange(ctx, prefix+"live:acc-1", "-", "+").Result()
	if err != nil || len(liveEntries) != 4 {
		t.Fatalf("expected 4 entries (2 usage + 2 billing) in live:acc-1 stream, got %d err=%v", len(liveEntries), err)
	}

	// 2. OccurredAt determines hour bucket even when consumer clock lags 4 days behind (LOG-H10).
	laggingNow := now.Add(96 * time.Hour)
	rsLag := store.NewRedisStoreFromClient(rdb, prefix, false, func() time.Time { return laggingNow })
	projLag := projections.New(rsLag, bus, "projections-v1")
	reqPast := uuid.NewString()
	pastEvt, _ := json.Marshal(events.EventEnvelope{
		V:          1,
		EventID:    uuid.NewString(),
		EventType:  "request.updated",
		OccurredAt: "2026-12-10T04:15:00Z",
		ObservedAt: laggingNow.Format(time.RFC3339),
		RequestID:  &reqPast,
		Sequence:   1,
		Payload: map[string]any{
			"account_id": "acc-p2", "model_id": "m1", "status": "settled",
			"input_tokens": 5, "output_tokens": 10, "charged_piconero": "42",
		},
	})
	if app, err := projLag.HandleRawEvent(ctx, events.TopicAccountUsage, 0, 10, pastEvt); err != nil || !app {
		t.Fatalf("OccurredAt event failed: app=%v err=%v", app, err)
	}
	fPast, err := rdb.HGetAll(ctx, prefix+"analytics:acc-p2:2026121004").Result()
	if err != nil || fPast["spend_piconero"] != "42" {
		t.Fatalf("expected OccurredAt bucket 2026121004 spend=42, got %+v err=%v", fPast, err)
	}

	// 3. MAX_MONEY overflow inside luaStringDecAdd fails closed instead of exceeding 9e18 (LOG-H10).
	overEvt, _ := json.Marshal(events.EventEnvelope{
		V:          1,
		EventID:    uuid.NewString(),
		EventType:  "request.updated",
		OccurredAt: "2026-12-10T04:20:00Z",
		ObservedAt: laggingNow.Format(time.RFC3339),
		RequestID:  &reqPast,
		Sequence:   2,
		Payload: map[string]any{
			"account_id": "acc-p2", "model_id": "m1", "status": "settled",
			"input_tokens": 1, "output_tokens": 1, "charged_piconero": "9000000000000000000",
		},
	})
	if _, err := projLag.HandleRawEvent(ctx, events.TopicAccountUsage, 0, 11, overEvt); err == nil {
		t.Fatal("expected MAX_MONEY overflow error from ApplyUsageProjectionScript")
	}
}
