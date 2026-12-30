package ws

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/johnlrt/deliciouscow/server/internal/auth"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/tokenizer"
	"github.com/johnlrt/deliciouscow/server/internal/types"
)

func TestMatchesLeaseAndLastChunkNilRequiresZeroChunks(t *testing.T) {
	att := newActiveAttempt("req-1", "att-1", "lease-1")
	if !att.matchesLeaseAndLastChunk("lease-1", nil) {
		t.Fatal("expected nil last_chunk_index accepted when nextChunk == 0")
	}
	if !att.validateAndAdvanceChunk("lease-1", 0) {
		t.Fatal("expected chunk 0 valid")
	}
	if att.matchesLeaseAndLastChunk("lease-1", nil) {
		t.Fatal("expected nil last_chunk_index rejected when nextChunk > 0")
	}
	zero := 0
	if !att.matchesLeaseAndLastChunk("lease-1", &zero) {
		t.Fatal("expected last_chunk_index=0 accepted when nextChunk == 1")
	}
}

func TestEscapeOriginPatternIPv6AndGlobs(t *testing.T) {
	got := escapeOriginPattern("[::1]:8443")
	if got != `\[::1\]:8443` {
		t.Fatalf("unexpected escaped IPv6 host: %q", got)
	}
	gotGlob := escapeOriginPattern(`a*b?c[d]\e`)
	if gotGlob != `a\*b\?c\[d\]\\e` {
		t.Fatalf("unexpected escaped glob host: %q", gotGlob)
	}
}

func TestPruneStaleBenchmarks(t *testing.T) {
	nc := &nodeConn{}
	now := time.Now().UTC()
	nc.benchmarks.Store("stale", &activeBenchmark{benchmarkID: "stale", startedAt: now.Add(-10 * time.Minute)})
	nc.benchmarks.Store("fresh", &activeBenchmark{benchmarkID: "fresh", startedAt: now.Add(-1 * time.Minute)})
	nc.pruneStaleBenchmarks(now, 5*time.Minute)
	if _, ok := nc.benchmarks.Load("stale"); ok {
		t.Fatal("expected stale benchmark pruned")
	}
	if _, ok := nc.benchmarks.Load("fresh"); !ok {
		t.Fatal("expected fresh benchmark retained")
	}
}

func TestDisconnectNodeRunsOfflineCleanup(t *testing.T) {
	st, err := store.NewMemoryStore("", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	authCfg, err := auth.NewConfig("test-pepper-0123456789abcdef0123456789", true)
	if err != nil {
		t.Fatal(err)
	}
	now := st.Now().UTC()
	accID := uuid.NewString()
	nodeID := uuid.NewString()
	hwid := strings.Repeat("b", 64)
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts[accID] = &store.Account{ID: accID, Username: "u1", CreatedAt: now}
		tx.Nodes[nodeID] = &store.NodeRecord{
			ID: nodeID, OwnerAccountID: accID, Status: "offline", SecretVersion: 1, HWIDHash: hwid, CreatedAt: now,
		}
		return nil
	})
	hub := NewHub(st, authCfg, tokenizer.DefaultCatalog())
	offlineCh := make(chan string, 1)
	hub.SetNodeStateCallback(func(nid, _ string, _ string, status string, _ []types.NodeModel) {
		if nid == nodeID && status == "offline" {
			select {
			case offlineCh <- status:
			default:
			}
		}
	})
	srv := httptest.NewServer(http.HandlerFunc(hub.ServeNodeWS))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tok, _, _ := authCfg.MintNodeJWT(nodeID, 1, uuid.NewString(), now)
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + tok}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()

	hp, _ := json.Marshal(map[string]any{
		"node_id": nodeID, "node_version": "0.2.0", "protocol_versions": []int{1},
		"hardware":  types.Hardware{Platform: "linux", Arch: "x86_64", Backend: "cpu", RAMBytes: 1 << 30},
		"hwid_hash": hwid,
	})
	hb, _ := json.Marshal(Envelope{V: 1, Type: "hello", MessageID: uuid.NewString(), Seq: 1, SentAt: now.Format(time.RFC3339), Payload: hp})
	if err := conn.Write(ctx, websocket.MessageText, hb); err != nil {
		t.Fatal(err)
	}
	if _, _, err := conn.Read(ctx); err != nil { // welcome
		t.Fatal(err)
	}

	// Drain socket so server close handshake completes immediately.
	draining := make(chan struct{})
	go func() {
		close(draining)
		for {
			if _, _, rErr := conn.Read(context.Background()); rErr != nil {
				return
			}
		}
	}()
	<-draining

	hub.DisconnectNode(nodeID, "test_disconnect")

	select {
	case <-offlineCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for offline callback after DisconnectNode")
	}
	if hub.ConnectedCount() != 0 {
		t.Fatalf("expected 0 connected nodes, got %d", hub.ConnectedCount())
	}
	_ = st.WithReadLock(func(tx *store.Tx) error {
		if tx.Nodes[nodeID].Status != "offline" {
			t.Fatalf("expected node status offline, got %q", tx.Nodes[nodeID].Status)
		}
		return nil
	})
}

func TestHelloRejectsHWIDMismatch(t *testing.T) {
	st, err := store.NewMemoryStore("", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	authCfg, err := auth.NewConfig("test-pepper-0123456789abcdef0123456789", true)
	if err != nil {
		t.Fatal(err)
	}
	now := st.Now().UTC()
	accID := uuid.NewString()
	nodeID := uuid.NewString()
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts[accID] = &store.Account{ID: accID, Username: "u1", CreatedAt: now}
		tx.Nodes[nodeID] = &store.NodeRecord{
			ID: nodeID, OwnerAccountID: accID, Status: "offline", SecretVersion: 1, HWIDHash: strings.Repeat("a", 64), CreatedAt: now,
		}
		return nil
	})
	hub := NewHub(st, authCfg, tokenizer.DefaultCatalog())
	srv := httptest.NewServer(http.HandlerFunc(hub.ServeNodeWS))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tok, _, _ := authCfg.MintNodeJWT(nodeID, 1, uuid.NewString(), now)
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + tok}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()

	hp, _ := json.Marshal(map[string]any{
		"node_id": nodeID, "node_version": "0.2.0", "protocol_versions": []int{1},
		"hardware":  types.Hardware{Platform: "linux", Arch: "x86_64", Backend: "cpu", RAMBytes: 1 << 30},
		"hwid_hash": strings.Repeat("f", 64),
	})
	hb, _ := json.Marshal(Envelope{V: 1, Type: "hello", MessageID: uuid.NewString(), Seq: 1, SentAt: now.Format(time.RFC3339), Payload: hp})
	if err := conn.Write(ctx, websocket.MessageText, hb); err != nil {
		t.Fatal(err)
	}
	if _, _, err := conn.Read(ctx); err == nil {
		t.Fatal("expected server to reject hello with mismatched hwid_hash")
	}
}
