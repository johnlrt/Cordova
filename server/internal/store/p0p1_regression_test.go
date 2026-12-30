package store

import (
	"context"
	"testing"
	"time"
)

// Regression test for GOL-H4: UpdateNodeHeartbeat must not overwrite quarantine/revocation/benchmark fields.
func TestUpdateNodeHeartbeatPreservesQuarantineRevokedAndBenchmark(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	benchAt := now.Add(-30 * time.Minute)
	revokedAt := now.Add(-10 * time.Minute)

	st, err := NewMemoryStore("", func() time.Time { return now })
	if err != nil {
		t.Fatalf("NewMemoryStore: %v", err)
	}
	if err := st.WithLock(func(tx *Tx) error {
		tx.Nodes["n-quar"] = &NodeRecord{
			ID:              "n-quar",
			OwnerAccountID:  "o1",
			Status:          "quarantined",
			LastBenchmarkAt: &benchAt,
		}
		tx.Nodes["n-rev"] = &NodeRecord{
			ID:              "n-rev",
			OwnerAccountID:  "o1",
			Status:          "revoked",
			RevokedAt:       &revokedAt,
			LastBenchmarkAt: &benchAt,
		}
		return nil
	}); err != nil {
		t.Fatalf("seed nodes: %v", err)
	}

	newSeen := now.Add(time.Minute)
	zeroBench := now.Add(2 * time.Minute)
	if err := UpdateNodeHeartbeat(context.Background(), st, "n-quar", func(rec *NodeRecord) {
		rec.Status = "online"
		rec.LastSeenAt = &newSeen
		rec.LastBenchmarkAt = &zeroBench
	}); err != nil {
		t.Fatalf("UpdateNodeHeartbeat n-quar: %v", err)
	}
	if err := UpdateNodeHeartbeat(context.Background(), st, "n-rev", func(rec *NodeRecord) {
		rec.Status = "online"
		rec.RevokedAt = nil
		rec.LastSeenAt = &newSeen
		rec.LastBenchmarkAt = &zeroBench
	}); err != nil {
		t.Fatalf("UpdateNodeHeartbeat n-rev: %v", err)
	}

	_ = st.WithReadLock(func(tx *Tx) error {
		nq := tx.Nodes["n-quar"]
		if nq.Status != "quarantined" {
			t.Fatalf("n-quar status overwritten: got %q", nq.Status)
		}
		if nq.LastSeenAt == nil || !nq.LastSeenAt.Equal(newSeen) {
			t.Fatalf("n-quar last_seen_at not updated: got %v", nq.LastSeenAt)
		}
		if nq.LastBenchmarkAt == nil || !nq.LastBenchmarkAt.Equal(benchAt) {
			t.Fatalf("n-quar last_benchmark_at overwritten: got %v want %v", nq.LastBenchmarkAt, benchAt)
		}

		nr := tx.Nodes["n-rev"]
		if nr.Status != "revoked" || nr.RevokedAt == nil || !nr.RevokedAt.Equal(revokedAt) {
			t.Fatalf("n-rev revocation overwritten: status=%q revoked_at=%v", nr.Status, nr.RevokedAt)
		}
		if nr.LastBenchmarkAt == nil || !nr.LastBenchmarkAt.Equal(benchAt) {
			t.Fatalf("n-rev last_benchmark_at overwritten: got %v want %v", nr.LastBenchmarkAt, benchAt)
		}
		return nil
	})
}

// Regression test for GOL-H7: distributed migration lock script is registered and non-empty.
func TestMigrationLockScriptRegistered(t *testing.T) {
	if releaseMigrationLockScript.Hash() == "" {
		t.Fatal("expected non-empty releaseMigrationLockScript hash")
	}
	if ErrMigrationLock == nil {
		t.Fatal("expected ErrMigrationLock sentinel")
	}
}
