package antifraud_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/johnlrt/deliciouscow/server/internal/antifraud"
	"github.com/johnlrt/deliciouscow/server/internal/events"
	"github.com/johnlrt/deliciouscow/server/internal/observability"
	"github.com/johnlrt/deliciouscow/server/internal/store"
)

func TestCanaryIDIsUUID(t *testing.T) {
	c1 := antifraud.GenerateCanary(nil)
	c2 := antifraud.GenerateCanary(nil)
	if _, err := uuid.Parse(c1.ID); err != nil {
		t.Fatalf("expected 128-bit UUID Canary.ID, got %q: %v", c1.ID, err)
	}
	if _, err := uuid.Parse(c2.ID); err != nil {
		t.Fatalf("expected 128-bit UUID Canary.ID, got %q: %v", c2.ID, err)
	}
	if c1.ID == c2.ID {
		t.Fatalf("expected distinct UUIDs, got %q", c1.ID)
	}
}

func TestBenchmarkFailureUsesDedicatedCounterNotCanary(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	st, err := store.NewMemoryStore("", func() time.Time { return now })
	if err != nil {
		t.Fatalf("store init: %v", err)
	}
	metrics := &observability.Metrics{}
	bt := antifraud.NewBenchmarkTracker(st, events.NewMemoryBus())
	bt.Metrics = metrics

	ch := antifraud.NewChallenge("n1", "m1", "v1", 1, nil)
	out, err := bt.RecordResult(t.Context(), ch, 0, 0, time.Second, time.Second, 1024, 512)
	if err != nil {
		t.Fatalf("RecordResult: %v", err)
	}
	if out.Passed {
		t.Fatal("expected benchmark failure")
	}
	if bt.BenchmarkFailures.Load() != 1 {
		t.Fatalf("expected BenchmarkFailures=1, got %d", bt.BenchmarkFailures.Load())
	}
	if metrics.CanaryFailuresTotal.Load() != 0 {
		t.Fatalf("expected CanaryFailuresTotal=0 on benchmark failure, got %d", metrics.CanaryFailuresTotal.Load())
	}
}
