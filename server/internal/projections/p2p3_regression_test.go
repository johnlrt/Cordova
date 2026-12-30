package projections_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/johnlrt/deliciouscow/server/internal/events"
	"github.com/johnlrt/deliciouscow/server/internal/projections"
	"github.com/johnlrt/deliciouscow/server/internal/store"
)

func TestProjectorEmitsBillingEventOnNonZeroCharge(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	st, err := store.NewMemoryStore("", func() time.Time { return now })
	if err != nil {
		t.Fatalf("store init: %v", err)
	}
	proj := projections.New(st, events.NewMemoryBus(), "proj-test")
	reqID := "req-billing-1"
	raw, _ := json.Marshal(events.EventEnvelope{
		V:          1,
		EventID:    uuid.NewString(),
		EventType:  "request.updated",
		OccurredAt: now.Format(time.RFC3339Nano),
		ObservedAt: now.Format(time.RFC3339Nano),
		RequestID:  &reqID,
		Sequence:   1,
		Payload: map[string]any{
			"account_id":       "acc-1",
			"status":           "settled",
			"input_tokens":     float64(10),
			"output_tokens":    float64(20),
			"charged_piconero": "12345",
			"latency_ms":       float64(42),
		},
	})
	applied, err := proj.HandleRawEvent(context.Background(), events.TopicAccountUsage, 0, 1, raw)
	if err != nil || !applied {
		t.Fatalf("HandleRawEvent failed: applied=%v err=%v", applied, err)
	}
	var sawUsage, sawBilling bool
	_ = st.WithReadLock(func(tx *store.Tx) error {
		for _, ev := range tx.LiveEvents["acc-1"] {
			if ev.Topic == "usage" {
				sawUsage = true
			}
			if ev.Topic == "billing" {
				sawBilling = true
			}
		}
		return nil
	})
	if !sawUsage || !sawBilling {
		t.Fatalf("expected both usage and billing live events, sawUsage=%v sawBilling=%v", sawUsage, sawBilling)
	}
}
