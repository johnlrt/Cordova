package router

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/johnlrt/deliciouscow/server/internal/auth"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/tokenizer"
	"github.com/johnlrt/deliciouscow/server/internal/types"
	"github.com/johnlrt/deliciouscow/server/internal/ws"
)

func TestActiveSlotsTrackedOnClaimAndRelease(t *testing.T) {
	now := time.Now().UTC()
	st, err := store.NewMemoryStore("", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	authCfg, err := auth.NewConfig("test-pepper-0123456789abcdef0123456789", true)
	if err != nil {
		t.Fatal(err)
	}
	hub := ws.NewHub(st, authCfg, tokenizer.DefaultCatalog())
	rtr := New(st, hub)
	modelID := tokenizer.DefaultCatalog()[0].ID
	nodeID := uuid.NewString()
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Nodes[nodeID] = &store.NodeRecord{
			ID: nodeID, OwnerAccountID: "acc-1", Status: "online",
			LastSeenAt:      &now,
			LastBenchmarkAt: &now,
			Models: []types.NodeModel{{
				ModelID: modelID, State: "loaded", ActiveSlots: 0, MaxSlots: 2, UpdatedAt: now.Format(time.RFC3339),
			}},
		}
		return nil
	})
	_ = rtr.Leases().SyncNodeSession(context.Background(), nodeID, "sess-1", "acc-1", "online", 10, 50, []types.NodeModel{{
		ModelID: modelID, State: "loaded", ActiveSlots: 0, MaxSlots: 2,
	}}, time.Minute)
	rtr.recordActiveLease(context.Background(), "lease-1", nodeID, modelID)
	_ = st.WithReadLock(func(tx *store.Tx) error {
		if tx.Nodes[nodeID].ActiveSlots != 1 || tx.Nodes[nodeID].Models[0].ActiveSlots != 1 {
			t.Fatalf("expected ActiveSlots=1 after claim, got node=%d model=%d",
				tx.Nodes[nodeID].ActiveSlots, tx.Nodes[nodeID].Models[0].ActiveSlots)
		}
		return nil
	})
	if err := rtr.Leases().ClaimInferenceLease(context.Background(), nodeID, "sess-1", modelID, "lease-1", "req-1", "att-1", time.Minute); err != nil {
		t.Fatalf("claim lease: %v", err)
	}
	if err := rtr.ReleaseLease(context.Background(), "lease-1"); err != nil {
		t.Fatalf("release lease: %v", err)
	}
	_ = st.WithReadLock(func(tx *store.Tx) error {
		if tx.Nodes[nodeID].ActiveSlots != 0 || tx.Nodes[nodeID].Models[0].ActiveSlots != 0 {
			t.Fatalf("expected ActiveSlots=0 after release, got node=%d model=%d",
				tx.Nodes[nodeID].ActiveSlots, tx.Nodes[nodeID].Models[0].ActiveSlots)
		}
		return nil
	})
}

func TestMemoryLeaseStoreReapPrunesTerminalLeases(t *testing.T) {
	now := time.Now().UTC()
	ms := NewMemoryLeaseStore(func() time.Time { return now })
	_ = ms.SyncNodeSession(context.Background(), "n1", "s1", "o1", "online", 10, 50, []types.NodeModel{{
		ModelID: "m1", State: "loaded", MaxSlots: 2,
	}}, 5*time.Minute)
	if err := ms.ClaimInferenceLease(context.Background(), "n1", "s1", "m1", "l1", "r1", "a1", 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.ReleaseLease(context.Background(), "l1", "on_disk"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Minute)
	if _, err := ms.ReapExpired(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if _, exists := ms.leases["l1"]; exists {
		t.Fatal("expected terminal lease pruned after retention window")
	}
}
