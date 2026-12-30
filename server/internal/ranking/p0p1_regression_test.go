package ranking

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/johnlrt/deliciouscow/server/internal/events"
	"github.com/johnlrt/deliciouscow/server/internal/store"
)

// Regression test for GOL-H3: node.hold_released clears quarantine in ranker processor.
func TestRankerHoldReleasedClearsQuarantine(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	st, err := store.NewMemoryStore("", func() time.Time { return now })
	if err != nil {
		t.Fatalf("NewMemoryStore: %v", err)
	}
	nodeID := "node-h3"
	capBytes := uint64(8_000_000_000)
	tps := 25.0
	if err := st.WithLock(func(tx *store.Tx) error {
		tx.Nodes[nodeID] = &store.NodeRecord{
			ID:                    nodeID,
			OwnerAccountID:        "o1",
			Status:                "quarantined",
			VerifiedCapacityBytes: &capBytes,
			ThroughputTPS:         &tps,
			CreatedAt:             now.Add(-2 * time.Hour),
		}
		return nil
	}); err != nil {
		t.Fatalf("seed node: %v", err)
	}

	proc := NewProcessor(st, events.NoopBus{}, "ranker-test")

	// Quarantine event keeps node quarantined with rank 0.
	rawQ, _ := json.Marshal(events.EventEnvelope{
		V:          1,
		EventID:    "11111111-1111-4111-8111-111111111111",
		EventType:  "node.quarantined",
		OccurredAt: now.Format(time.RFC3339Nano),
		ObservedAt: now.Format(time.RFC3339Nano),
		NodeID:     &nodeID,
		Payload:    map[string]any{},
	})
	appliedQ, r0, err := proc.HandleRawEvent(context.Background(), events.TopicNodeEvents, 0, 1, rawQ)
	if err != nil {
		t.Fatalf("handle node.quarantined: %v", err)
	}
	if !appliedQ {
		t.Fatal("expected node.quarantined to be applied")
	}
	if r0 != 0 {
		t.Fatalf("expected rank 0 when quarantined, got %d", r0)
	}

	// Hold release event clears quarantine and restores non-zero rank + offline status.
	rawRel, _ := json.Marshal(events.EventEnvelope{
		V:          1,
		EventID:    "22222222-2222-4222-8222-222222222222",
		EventType:  "node.hold_released",
		OccurredAt: now.Add(time.Minute).Format(time.RFC3339Nano),
		ObservedAt: now.Add(time.Minute).Format(time.RFC3339Nano),
		NodeID:     &nodeID,
		Payload:    map[string]any{},
	})
	appliedRel, r1, err := proc.HandleRawEvent(context.Background(), events.TopicNodeEvents, 0, 2, rawRel)
	if err != nil {
		t.Fatalf("handle node.hold_released: %v", err)
	}
	if !appliedRel {
		t.Fatal("expected node.hold_released to be applied")
	}
	if r1 <= 0 {
		t.Fatalf("expected positive rank after hold release, got %d", r1)
	}

	_ = st.WithReadLock(func(tx *store.Tx) error {
		rec := tx.Nodes[nodeID]
		if rec.Status == "quarantined" {
			t.Fatalf("expected node status cleared from quarantined, got %q", rec.Status)
		}
		if rec.Rank == nil || *rec.Rank <= 0 {
			t.Fatalf("expected persisted rank > 0, got %v", rec.Rank)
		}
		return nil
	})
}
