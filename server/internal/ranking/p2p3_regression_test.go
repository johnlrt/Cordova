package ranking_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/johnlrt/deliciouscow/server/internal/events"
	"github.com/johnlrt/deliciouscow/server/internal/ranking"
	"github.com/johnlrt/deliciouscow/server/internal/store"
)

func TestFailedBenchmarkDoesNotUpdateCapacityOrTPS(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	st, err := store.NewMemoryStore("", func() time.Time { return now })
	if err != nil {
		t.Fatalf("store init: %v", err)
	}
	nodeID := "node-bench-fail"
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Nodes[nodeID] = &store.NodeRecord{
			ID:             nodeID,
			OwnerAccountID: "acc-1",
			Status:         "online",
			CreatedAt:      now,
		}
		return nil
	})
	proc := ranking.NewProcessor(st, events.NewMemoryBus(), "ranker-test")
	raw, _ := json.Marshal(events.EventEnvelope{
		V:          1,
		EventID:    uuid.NewString(),
		EventType:  "node.benchmark",
		OccurredAt: now.Format(time.RFC3339Nano),
		ObservedAt: now.Format(time.RFC3339Nano),
		NodeID:     &nodeID,
		Sequence:   1,
		Payload: map[string]any{
			"passed":                 false,
			"tested_capacity_bytes":  float64(16 << 30),
			"verified_output_tokens": float64(500),
			"elapsed_ms":             float64(1000),
		},
	})
	applied, _, err := proc.HandleRawEvent(context.Background(), events.TopicNodeEvents, 0, 1, raw)
	if err != nil || !applied {
		t.Fatalf("expected event applied, applied=%v err=%v", applied, err)
	}
	_ = st.WithReadLock(func(tx *store.Tx) error {
		rec := tx.Nodes[nodeID]
		if rec.VerifiedCapacityBytes != nil {
			t.Fatalf("expected nil VerifiedCapacityBytes on failed benchmark, got %d", *rec.VerifiedCapacityBytes)
		}
		if rec.ThroughputTPS != nil {
			t.Fatalf("expected nil ThroughputTPS on failed benchmark, got %f", *rec.ThroughputTPS)
		}
		return nil
	})
}

func TestThroughputSignalHandled(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	st, err := store.NewMemoryStore("", func() time.Time { return now })
	if err != nil {
		t.Fatalf("store init: %v", err)
	}
	nodeID := "node-t03"
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Nodes[nodeID] = &store.NodeRecord{
			ID:             nodeID,
			OwnerAccountID: "acc-1",
			Status:         "online",
			CreatedAt:      now,
		}
		return nil
	})
	proc := ranking.NewProcessor(st, events.NewMemoryBus(), "ranker-test")
	raw, _ := json.Marshal(events.EventEnvelope{
		V:          1,
		EventID:    uuid.NewString(),
		EventType:  "node.request_outcome",
		OccurredAt: now.Format(time.RFC3339Nano),
		ObservedAt: now.Format(time.RFC3339Nano),
		NodeID:     &nodeID,
		Sequence:   1,
		Payload: map[string]any{
			"outcome":           "none",
			"throughput_signal": "t03_inflated_tps",
		},
	})
	if _, _, err := proc.HandleRawEvent(context.Background(), events.TopicNodeEvents, 0, 1, raw); err != nil {
		t.Fatalf("HandleRawEvent: %v", err)
	}
	_ = st.WithReadLock(func(tx *store.Tx) error {
		rec := tx.Nodes[nodeID]
		if rec.Status == "quarantined" {
			t.Fatalf("t03_inflated_tps alone must not auto-quarantine node")
		}
		if rec.SuccessRatio == nil || *rec.SuccessRatio != 0 {
			t.Fatalf("expected failed attempt recorded for t03_inflated_tps, got %v", rec.SuccessRatio)
		}
		return nil
	})
}

func TestConcurrentHandleRawEventAndDecayAll(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	st, err := store.NewMemoryStore("", func() time.Time { return now })
	if err != nil {
		t.Fatalf("store init: %v", err)
	}
	nodeID := "node-race"
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Nodes[nodeID] = &store.NodeRecord{
			ID:             nodeID,
			OwnerAccountID: "acc-1",
			Status:         "online",
			CreatedAt:      now,
		}
		return nil
	})
	proc := ranking.NewProcessor(st, events.NewMemoryBus(), "ranker-test")
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func(seq int64) {
			defer wg.Done()
			raw, _ := json.Marshal(events.EventEnvelope{
				V:          1,
				EventID:    uuid.NewString(),
				EventType:  "node.heartbeat",
				OccurredAt: now.Format(time.RFC3339Nano),
				ObservedAt: now.Format(time.RFC3339Nano),
				NodeID:     &nodeID,
				Sequence:   seq + 1,
				Payload:    map[string]any{"session_id": "s1", "latency_ms": float64(50)},
			})
			_, _, _ = proc.HandleRawEvent(context.Background(), events.TopicNodeEvents, 0, seq+1, raw)
		}(int64(i))
		go func() {
			defer wg.Done()
			_ = proc.DecayAll(context.Background())
		}()
	}
	wg.Wait()
}
