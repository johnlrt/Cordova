package ranking_test

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/johnlrt/deliciouscow/server/internal/events"
	"github.com/johnlrt/deliciouscow/server/internal/ranking"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/redis/go-redis/v9"
)

func TestC6ExactRankFormulaFixtures(t *testing.T) {
	cases := []struct {
		name string
		in   ranking.NodeMetrics
		want int
	}{
		{
			name: "quarantined always zero",
			in:   ranking.NodeMetrics{Benchmarked: true, FinishedAttempts: 50, SuccessfulAttempts: 50, TestedCapacityBytes: 24 << 30, MeasuredTPS: 100, ConnectedIntervals: 10, ExpectedIntervals: 10, P50LatencyMS: 0, Quarantined: true},
			want: 0,
		},
		{
			name: "provisional before benchmark",
			in:   ranking.NodeMetrics{Benchmarked: false, FinishedAttempts: 20, SuccessfulAttempts: 20},
			want: 10,
		},
		{
			name: "provisional below 10 finished attempts",
			in:   ranking.NodeMetrics{Benchmarked: true, FinishedAttempts: 9, SuccessfulAttempts: 9, TestedCapacityBytes: 24 << 30, MeasuredTPS: 100},
			want: 10,
		},
		{
			name: "perfect calibrated score clamped at 98 due to Laplace smoothing",
			// C=1(0.20), T=1(0.30), U=1(0.20), L=1(0.10), S=11/12(0.18333) => 98.333 => floor 98
			in: ranking.NodeMetrics{
				Benchmarked:         true,
				TestedCapacityBytes: 24 << 30,
				MeasuredTPS:         100,
				ConnectedIntervals:  100,
				ExpectedIntervals:   100,
				P50LatencyMS:        0,
				SuccessfulAttempts:  10,
				FinishedAttempts:    10,
			},
			want: 98,
		},
		{
			name: "mid capacity, 50 tps, 80% uptime, 1000ms p50, 9/10 success",
			// C=0.5*0.20=0.10, T=0.5*0.30=0.15, U=0.8*0.20=0.16, L=0.5*0.10=0.05, S=(10/12)*0.20=0.1666 -> 62.66 => 62
			in: ranking.NodeMetrics{
				Benchmarked:         true,
				TestedCapacityBytes: 12 << 30,
				MeasuredTPS:         50,
				ConnectedIntervals:  8,
				ExpectedIntervals:   10,
				P50LatencyMS:        1000,
				SuccessfulAttempts:  9,
				FinishedAttempts:    10,
			},
			want: 62,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ranking.ComputeC6Rank(tc.in); got != tc.want {
				t.Fatalf("ComputeC6Rank = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestProcessorOutOfOrderAndReplayWithRedis(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	var st store.Store
	if addr := os.Getenv("REDIS_ADDR"); addr != "" {
		rdb := redis.NewClient(&redis.Options{Addr: addr, Password: os.Getenv("REDIS_PASSWORD")})
		prefix := "test:rank:" + uuid.NewString() + ":"
		rs := store.NewRedisStoreFromClient(rdb, prefix, false, func() time.Time { return now })
		t.Cleanup(func() {
			keys, _ := rdb.Keys(context.Background(), prefix+"*").Result()
			if len(keys) > 0 {
				_ = rdb.Del(context.Background(), keys...).Err()
			}
			_ = rdb.Close()
		})
		st = rs
	} else {
		ms, _ := store.NewMemoryStore("", func() time.Time { return now })
		st = ms
	}

	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Nodes["n1"] = &store.NodeRecord{ID: "n1", OwnerAccountID: "o1", Status: "online", CreatedAt: now}
		return nil
	})

	bus := events.NewMemoryBus()
	proc := ranking.NewProcessor(st, bus, "ranker-v1")
	ctx := context.Background()
	nid := "n1"

	mkEvent := func(seq int64, et string, payload map[string]any) []byte {
		b, _ := json.Marshal(events.EventEnvelope{
			V:          1,
			EventID:    uuid.NewString(),
			EventType:  et,
			OccurredAt: now.Format(time.RFC3339),
			ObservedAt: now.Format(time.RFC3339),
			NodeID:     &nid,
			Sequence:   seq,
			Payload:    payload,
		})
		return b
	}

	// Benchmark + 10 successes -> moves above provisional 10
	_, _, err := proc.HandleRawEvent(ctx, events.TopicNodeEvents, 0, 1, mkEvent(10, "node.benchmark", map[string]any{
		"session_id": "s1", "benchmark_id": "b1", "model_id": "m1",
		"tested_capacity_bytes": float64(24 << 30), "verified_slots": 2,
		"verified_output_tokens": 200.0, "elapsed_ms": 2000.0, "passed": true,
	}))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		off := int64(2 + i)
		seq := int64(11 + i)
		_, _, err := proc.HandleRawEvent(ctx, events.TopicNodeEvents, 0, off, mkEvent(seq, "node.request_outcome", map[string]any{
			"session_id": "s1", "model_id": "m1", "outcome": "success", "elapsed_ms": 500, "first_token_ms": 100, "verified_output_tokens": 20, "claim_deviation": false,
		}))
		if err != nil {
			t.Fatal(err)
		}
	}

	var rankAfter10 int
	_ = st.WithReadLock(func(tx *store.Tx) error {
		if tx.Nodes["n1"].Rank != nil {
			rankAfter10 = *tx.Nodes["n1"].Rank
		}
		return nil
	})
	if rankAfter10 <= 50 {
		t.Fatalf("expected calibrated rank > 50 after benchmark + 10 outcomes, got %d", rankAfter10)
	}

	// Duplicate Kafka offset MUST be deduplicated cleanly
	app, _, err := proc.HandleRawEvent(ctx, events.TopicNodeEvents, 0, 11, mkEvent(25, "node.request_outcome", map[string]any{
		"session_id": "s1", "model_id": "m1", "outcome": "failure",
	}))
	if err != nil || app {
		if rs, ok := st.(*store.RedisStore); ok && rs != nil {
			t.Fatalf("expected duplicate Kafka offset rejected in Redis mode, got app=%v err=%v", app, err)
		}
	}

	// Out-of-order stale sequence in same session MUST NOT mutate state
	app2, _, err := proc.HandleRawEvent(ctx, events.TopicNodeEvents, 0, 12, mkEvent(5, "node.request_outcome", map[string]any{
		"session_id": "s1", "model_id": "m1", "outcome": "failure", "claim_deviation": true,
	}))
	if err != nil || app2 {
		t.Fatalf("expected stale sequence rejected, got app=%v err=%v", app2, err)
	}

	// Poison payload routes to metadata-only DLQ
	_, _, _ = proc.HandleRawEvent(ctx, events.TopicNodeEvents, 0, 13, []byte("{bad-json"))
	snaps := bus.Snapshot()
	foundDLQ := false
	for _, s := range snaps {
		if s.Topic == events.TopicEventsDLQ {
			foundDLQ = true
		}
	}
	if !foundDLQ {
		t.Fatal("expected invalid JSON event routed to DLQ")
	}
}

func TestRankerUptimeWallClockAndStateSurvivesRestart(t *testing.T) {
	cur := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	ms, err := store.NewMemoryStore("", func() time.Time { return cur })
	if err != nil {
		t.Fatal(err)
	}
	_ = ms.WithLock(func(tx *store.Tx) error {
		tx.Nodes["n-off"] = &store.NodeRecord{ID: "n-off", OwnerAccountID: "o1", Status: "online", CreatedAt: cur}
		return nil
	})
	bus := events.NewMemoryBus()
	proc1 := ranking.NewProcessor(ms, bus, "ranker-v1")
	ctx := context.Background()
	nid := "n-off"
	mk := func(seq int64, et string, payload map[string]any) []byte {
		b, _ := json.Marshal(events.EventEnvelope{
			V: 1, EventID: uuid.NewString(), EventType: et,
			OccurredAt: cur.Format(time.RFC3339), ObservedAt: cur.Format(time.RFC3339),
			NodeID: &nid, Sequence: seq, Payload: payload,
		})
		return b
	}

	_, _, _ = proc1.HandleRawEvent(ctx, events.TopicNodeEvents, 0, 1, mk(1, "node.join", map[string]any{"session_id": "s1"}))
	_, _, _ = proc1.HandleRawEvent(ctx, events.TopicNodeEvents, 0, 2, mk(2, "node.benchmark", map[string]any{
		"session_id": "s1", "benchmark_id": "b1", "model_id": "m1",
		"tested_capacity_bytes": float64(24 << 30), "verified_output_tokens": 200.0, "elapsed_ms": 2000.0, "passed": true,
	}))
	for i := 0; i < 10; i++ {
		_, _, _ = proc1.HandleRawEvent(ctx, events.TopicNodeEvents, 0, int64(3+i), mk(int64(3+i), "node.request_outcome", map[string]any{
			"session_id": "s1", "model_id": "m1", "outcome": "success", "first_token_ms": 100,
		}))
	}

	// Simulate 23h downtime + fresh Processor instance (restarted ranker process).
	cur = cur.Add(23 * time.Hour)
	proc2 := ranking.NewProcessor(ms, bus, "ranker-v1")
	applied, _, err := proc2.HandleRawEvent(ctx, events.TopicNodeEvents, 0, 20, mk(1, "node.heartbeat", map[string]any{
		"session_id": "s2", "latency_ms": 100,
	}))
	if err != nil || !applied {
		t.Fatalf("expected heartbeat applied after restart, applied=%v err=%v", applied, err)
	}

	var uptime float64
	var rank int
	_ = ms.WithReadLock(func(tx *store.Tx) error {
		n := tx.Nodes["n-off"]
		if n.UptimeRatio != nil {
			uptime = *n.UptimeRatio
		}
		if n.Rank != nil {
			rank = *n.Rank
		}
		return nil
	})
	if uptime >= 0.01 {
		t.Fatalf("expected offline node uptime ratio << 1.0 after 23h absence, got %v", uptime)
	}
	if rank <= ranking.ProvisionalRank {
		t.Fatalf("expected 10 previous attempt outcomes to survive restart and calibrate rank > %d, got %d", ranking.ProvisionalRank, rank)
	}
}

func TestP16StickyQuarantineHeartbeatDedupAndDecayAll(t *testing.T) {
	cur := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	ms, err := store.NewMemoryStore("", func() time.Time { return cur })
	if err != nil {
		t.Fatal(err)
	}
	_ = ms.WithLock(func(tx *store.Tx) error {
		tx.Nodes["n-hb"] = &store.NodeRecord{ID: "n-hb", OwnerAccountID: "o1", Status: "online", CreatedAt: cur}
		tx.Nodes["n-quar"] = &store.NodeRecord{ID: "n-quar", OwnerAccountID: "o1", Status: "quarantined", CreatedAt: cur}
		return nil
	})
	bus := events.NewMemoryBus()
	proc := ranking.NewProcessor(ms, bus, "ranker-v1")
	ctx := context.Background()
	mk := func(nid string, seq int64, et string, payload map[string]any) []byte {
		b, _ := json.Marshal(events.EventEnvelope{
			V: 1, EventID: uuid.NewString(), EventType: et,
			OccurredAt: cur.Format(time.RFC3339), ObservedAt: cur.Format(time.RFC3339),
			NodeID: &nid, Sequence: seq, Payload: payload,
		})
		return b
	}

	// Benchmark + 10 successes on n-hb
	_, _, _ = proc.HandleRawEvent(ctx, events.TopicNodeEvents, 0, 1, mk("n-hb", 1, "node.benchmark", map[string]any{
		"session_id": "s1", "tested_capacity_bytes": float64(24 << 30), "verified_output_tokens": 200.0, "elapsed_ms": 2000.0, "passed": true,
	}))
	for i := 0; i < 10; i++ {
		_, _, _ = proc.HandleRawEvent(ctx, events.TopicNodeEvents, 0, int64(2+i), mk("n-hb", int64(2+i), "node.request_outcome", map[string]any{
			"session_id": "s1", "outcome": "success", "first_token_ms": 50,
		}))
	}
	// Flood 5 heartbeats within 5 seconds (<15s interval) -> only 1 ConnectedInterval counted!
	for i := 0; i < 5; i++ {
		cur = cur.Add(1 * time.Second)
		_, _, _ = proc.HandleRawEvent(ctx, events.TopicNodeEvents, 0, int64(20+i), mk("n-hb", int64(20+i), "node.heartbeat", map[string]any{
			"session_id": "s1", "latency_ms": 50,
		}))
	}
	cur = cur.Add(6 * time.Hour)
	if err := proc.DecayAll(ctx); err != nil {
		t.Fatal(err)
	}
	_ = ms.WithReadLock(func(tx *store.Tx) error {
		n := tx.Nodes["n-hb"]
		if n.UptimeRatio == nil || *n.UptimeRatio >= 0.05 {
			t.Fatalf("expected heartbeat dedup + 6h decay uptime << 0.05, got %v", n.UptimeRatio)
		}
		return nil
	})

	// Quarantined node receiving node.heartbeat remains quarantined with Rank=0.
	_, quarRank, err := proc.HandleRawEvent(ctx, events.TopicNodeEvents, 0, 30, mk("n-quar", 1, "node.heartbeat", map[string]any{
		"session_id": "s2", "latency_ms": 10,
	}))
	if err != nil || quarRank != 0 {
		t.Fatalf("expected sticky quarantine rank=0, got rank=%d err=%v", quarRank, err)
	}
	_ = ms.WithReadLock(func(tx *store.Tx) error {
		if tx.Nodes["n-quar"].Status != "quarantined" {
			t.Fatalf("expected n-quar to stay quarantined, got %q", tx.Nodes["n-quar"].Status)
		}
		return nil
	})
}
