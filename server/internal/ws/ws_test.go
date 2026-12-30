package ws

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	contracts "github.com/johnlrt/deliciouscow/contracts/generated/go"
	"github.com/johnlrt/deliciouscow/server/internal/auth"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/tokenizer"
	"github.com/johnlrt/deliciouscow/server/internal/types"
)

func TestActiveAttemptBackpressureNeverDropsTerminalComplete(t *testing.T) {
	att := newActiveAttempt("req-1", "att-1", "lease-1")
	// Fill the 64-element channel completely.
	for i := 0; i < 64; i++ {
		if !att.validateAndAdvanceChunk("lease-1", i) {
			t.Fatalf("expected monotonic chunk %d accepted", i)
		}
		if !att.send(InferenceEvent{Kind: "delta", ChunkIndex: i, Text: "x"}) {
			t.Fatalf("expected chunk %d buffered", i)
		}
	}

	// Drain slowly from consumer while producer emits 10 more deltas + terminal complete.
	doneProd := make(chan struct{})
	go func() {
		defer close(doneProd)
		for i := 64; i < 74; i++ {
			if !att.validateAndAdvanceChunk("lease-1", i) {
				t.Errorf("chunk %d rejected unexpectedly", i)
				return
			}
			if !att.send(InferenceEvent{Kind: "delta", ChunkIndex: i, Text: "y"}) {
				t.Errorf("chunk %d dropped unexpectedly during consumer drain", i)
				return
			}
		}
		lastIdx := 73
		if !att.matchesLeaseAndLastChunk("lease-1", &lastIdx) {
			t.Errorf("last_chunk_index check failed")
			return
		}
		att.finish(InferenceEvent{Kind: "complete", FinishReason: "stop", ClaimedOutputTokens: 74})
	}()

	time.Sleep(30 * time.Millisecond)
	var deltas int
	var gotComplete bool
	for ev := range att.ch {
		switch ev.Kind {
		case "delta":
			deltas++
		case "complete":
			gotComplete = true
		}
	}
	<-doneProd
	if deltas != 74 || !gotComplete {
		t.Fatalf("expected all 74 deltas + terminal complete without drop, got deltas=%d complete=%v", deltas, gotComplete)
	}
}

func TestLeaseIDChunkIndexAndStrictJSONValidation(t *testing.T) {
	st, err := store.NewMemoryStore("", nil)
	if err != nil {
		t.Fatal(err)
	}
	authCfg, err := auth.NewConfig("test-pepper-0123456789abcdef0123456789", true)
	if err != nil {
		t.Fatal(err)
	}
	hub := NewHub(st, authCfg, tokenizer.DefaultCatalog())
	nc := &nodeConn{
		nodeID:    "n-1",
		ownerID:   "o-1",
		sessionID: uuid.NewString(),
		closed:    make(chan struct{}),
	}

	// 1. Mismatched lease_id on inference.delta must fail the attempt with protocol_error.
	att1 := newActiveAttempt("req-bad-lease", "att-bad-lease", "lease-expected")
	nc.attempts.Store("att-bad-lease", att1)
	hub.handleNodeMessage(nc, &Envelope{
		V:       1,
		Type:    "inference.delta",
		Payload: json.RawMessage(`{"attempt_id":"att-bad-lease","lease_id":"lease-wrong","chunk_index":0,"text":"hi"}`),
	})
	ev1 := <-att1.ch
	if ev1.Kind != "error" || ev1.ErrCode != "protocol_error" {
		t.Fatalf("expected protocol_error for wrong lease_id, got %+v", ev1)
	}

	// 2. Non-monotonic chunk_index (skipping 0 -> 2) must fail the attempt.
	att2 := newActiveAttempt("req-bad-chunk", "att-bad-chunk", "lease-2")
	nc.attempts.Store("att-bad-chunk", att2)
	hub.handleNodeMessage(nc, &Envelope{
		V:       1,
		Type:    "inference.delta",
		Payload: json.RawMessage(`{"attempt_id":"att-bad-chunk","lease_id":"lease-2","chunk_index":0,"text":"a"}`),
	})
	hub.handleNodeMessage(nc, &Envelope{
		V:       1,
		Type:    "inference.delta",
		Payload: json.RawMessage(`{"attempt_id":"att-bad-chunk","lease_id":"lease-2","chunk_index":2,"text":"c"}`),
	})
	first := <-att2.ch
	second := <-att2.ch
	if first.Kind != "delta" || second.Kind != "error" || second.ErrCode != "protocol_error" {
		t.Fatalf("expected delta then protocol_error for chunk gap, got %+v then %+v", first, second)
	}

	// 3. Unknown JSON field in inference.complete must be rejected by strict decoding and close connection.
	ncStrict := &nodeConn{nodeID: "n-strict", ownerID: "o-1", sessionID: uuid.NewString(), closed: make(chan struct{})}
	att3 := newActiveAttempt("req-strict", "att-strict", "lease-3")
	ncStrict.attempts.Store("att-strict", att3)
	hub.handleNodeMessage(ncStrict, &Envelope{
		V:       1,
		Type:    "inference.complete",
		Payload: json.RawMessage(`{"attempt_id":"att-strict","lease_id":"lease-3","finish_reason":"stop","claimed_input_tokens":1,"claimed_output_tokens":1,"unexpected_extra":true}`),
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	select {
	case <-ncStrict.closed:
	case <-ctx.Done():
		t.Fatal("expected strict JSON unknown field to close node connection")
	}
	ev3 := <-att3.ch
	if ev3.Kind == "complete" {
		t.Fatalf("unknown-field inference.complete must not emit complete event")
	}
}

func TestWSHardeningModelStateBenchmarkAndAttemptGuards(t *testing.T) {
	st, err := store.NewMemoryStore("", nil)
	if err != nil {
		t.Fatal(err)
	}
	authCfg, err := auth.NewConfig("test-pepper-0123456789abcdef0123456789", true)
	if err != nil {
		t.Fatal(err)
	}
	now := st.Now().UTC()
	cat := tokenizer.DefaultCatalog()
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["o1"] = &store.Account{ID: "o1", Username: "o1", CreatedAt: now}
		rankQ := 0
		tx.Nodes["n-1"] = &store.NodeRecord{
			ID: "n-1", OwnerAccountID: "o1", Status: "online", CreatedAt: now,
			LastSeenAt: &now, LastBenchmarkAt: &now,
			Models: []types.NodeModel{{ModelID: cat[0].ID, State: "on_disk", MaxSlots: 1}},
		}
		tx.Nodes["n-q"] = &store.NodeRecord{
			ID: "n-q", OwnerAccountID: "o1", Status: "quarantined", Rank: &rankQ, CreatedAt: now,
			LastSeenAt: &now, LastBenchmarkAt: &now,
			Models: []types.NodeModel{{ModelID: cat[0].ID, State: "loaded", MaxSlots: 2}},
		}
		return nil
	})
	hub := NewHub(st, authCfg, cat)
	hub.SetTokenizer(tokenizer.SimpleEstimator{})

	// 1. Concurrent SetCatalogVersion must be safe alongside CandidateNodesForModel.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			hub.SetCatalogVersion(uuid.NewString())
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			_ = hub.CandidateNodesForModel(cat[0].ID)
		}
	}()
	wg.Wait()

	nc := &nodeConn{
		nodeID:    "n-1",
		ownerID:   "o1",
		sessionID: uuid.NewString(),
		closed:    make(chan struct{}),
	}

	// 2. Quarantined / rank-0 nodes must be excluded from CandidateNodesForModel & ModelAvailability.
	nq := &nodeConn{nodeID: "n-q", ownerID: "o1", sessionID: uuid.NewString(), closed: make(chan struct{})}
	hub.nodesMu.Lock()
	hub.nodes["n-q"] = nq
	hub.nodesMu.Unlock()
	if cands := hub.CandidateNodesForModel(cat[0].ID); len(cands) != 0 {
		t.Fatalf("expected quarantined node excluded from candidates, got %v", cands)
	}
	if avail := hub.ModelAvailability(cat[0].ID); avail != "unavailable" {
		t.Fatalf("expected unavailable for quarantined-only node, got %q", avail)
	}

	// 3. Duplicate inference.accepted is suppressed; empty lease_id on cancelled/error is rejected.
	att := newActiveAttempt("req-dup", "att-dup", "lease-dup")
	nc.attempts.Store("att-dup", att)
	hub.handleNodeMessage(nc, &Envelope{
		V: 1, Type: "inference.accepted",
		Payload: json.RawMessage(`{"attempt_id":"att-dup","lease_id":"lease-dup"}`),
	})
	hub.handleNodeMessage(nc, &Envelope{
		V: 1, Type: "inference.accepted",
		Payload: json.RawMessage(`{"attempt_id":"att-dup","lease_id":"lease-dup"}`),
	})
	hub.handleNodeMessage(nc, &Envelope{
		V: 1, Type: "inference.cancelled",
		Payload: json.RawMessage(`{"attempt_id":"att-dup","lease_id":""}`),
	})
	evFirst := <-att.ch
	evSecond := <-att.ch
	if evFirst.Kind != "accepted" || evSecond.Kind != "error" || evSecond.ErrCode != "protocol_error" {
		t.Fatalf("expected accepted then protocol_error on empty lease cancel, got %+v then %+v", evFirst, evSecond)
	}

	// 4. model.state rejects unknown catalog model and preserves calibrated MaxSlots.
	hub.handleControlMessage(nc, &Envelope{
		V: 1, Type: "model.state",
		Payload: json.RawMessage(`{"model_id":"evil-unlisted-model","state":"loaded","artifact_sha256":null,"active_slots":0,"max_slots":64,"reason_code":null}`),
	})
	pValid, _ := json.Marshal(map[string]any{
		"model_id": cat[0].ID, "state": "loaded", "artifact_sha256": nil, "active_slots": 99, "max_slots": 99, "reason_code": nil,
	})
	hub.handleControlMessage(nc, &Envelope{V: 1, Type: "model.state", Payload: pValid})
	_ = st.WithReadLock(func(tx *store.Tx) error {
		rec := tx.Nodes["n-1"]
		if len(rec.Models) != 1 || rec.Models[0].MaxSlots != 1 || rec.Models[0].ActiveSlots != 0 {
			t.Fatalf("model.state must not add unknown model or inflate MaxSlots/ActiveSlots: %+v", rec.Models)
		}
		return nil
	})

	// 5. benchmark.result deduplicates repeated slot_index (cannot pass 2-slot bench with repeated slot 0).
	benchID := uuid.NewString()
	bench := &activeBenchmark{
		benchmarkID:         benchID,
		modelID:             cat[0].ID,
		catalogVersion:      hub.catalogVersion(),
		requiredConcurrency: 2,
		leaseIDs:            map[int]string{0: "l0", 1: "l1"},
		startedAt:           now.Add(-time.Second),
		slotChunks:          map[int]int{},
		slotInvalid:         map[int]bool{},
		slotText:            map[int]*strings.Builder{},
	}
	nc.benchmarks.Store(benchID, bench)
	hub.handleControlMessage(nc, &Envelope{
		V: 1, Type: "benchmark.delta",
		Payload: json.RawMessage(`{"benchmark_id":"` + benchID + `","slot_index":0,"lease_id":"l0","chunk_index":0,"text":"hello benchmark world"}`),
	})
	// Out-of-order chunk_index=2 (skipping 0) on slot 1 invalidates slot 1.
	hub.handleControlMessage(nc, &Envelope{
		V: 1, Type: "benchmark.delta",
		Payload: json.RawMessage(`{"benchmark_id":"` + benchID + `","slot_index":1,"lease_id":"l1","chunk_index":2,"text":"bad"}`),
	})
	resPayload, _ := json.Marshal(map[string]any{
		"benchmark_id": benchID,
		"slots": []map[string]any{
			{"slot_index": 0, "lease_id": "l0", "claimed_output_tokens": 50, "finish_reason": "stop"},
			{"slot_index": 0, "lease_id": "l0", "claimed_output_tokens": 50, "finish_reason": "stop"},
		},
		"reported_peak_vram_bytes": 16_000_000_000,
		"completed_slots":          2,
	})
	hub.handleControlMessage(nc, &Envelope{V: 1, Type: "benchmark.result", Payload: resPayload})
	_ = st.WithReadLock(func(tx *store.Tx) error {
		if tx.Nodes["n-1"].Models[0].MaxSlots != 1 {
			t.Fatalf("duplicate slot_index benchmark must not raise calibrated MaxSlots: %+v", tx.Nodes["n-1"].Models[0])
		}
		return nil
	})
}

func TestServeNodeWSWelcomeFailureCleansGhostAndLiveOrder(t *testing.T) {
	st, err := store.NewMemoryStore("", nil)
	if err != nil {
		t.Fatal(err)
	}
	authCfg, err := auth.NewConfig("test-pepper-0123456789abcdef0123456789", true)
	if err != nil {
		t.Fatal(err)
	}
	now := st.Now().UTC()
	cat := tokenizer.DefaultCatalog()
	accID := uuid.NewString()
	sessID := uuid.NewString()
	nodeID := uuid.NewString()
	ticket := strings.Repeat("t", 48)
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts[accID] = &store.Account{ID: accID, Username: "u1", CreatedAt: now}
		tx.Sessions["s1"] = &store.Session{ID: sessID, AccountID: accID, ExpiresAt: now.Add(time.Hour), AbsExpiry: now.Add(2 * time.Hour), CreatedAt: now}
		tx.LiveTickets[auth.SHA256Hex(ticket)] = &store.LiveTicket{TokenHash: auth.SHA256Hex(ticket), AccountID: accID, SessionID: sessID, ExpiresAt: now.Add(time.Minute)}
		tx.Nodes[nodeID] = &store.NodeRecord{ID: nodeID, OwnerAccountID: accID, Status: "offline", SecretVersion: 1, CreatedAt: now}
		return nil
	})
	hub := NewHub(st, authCfg, cat)

	// 1. Live WS: live.ready must arrive before any live.event pushed concurrently.
	liveSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hub.ServeLiveWSWithSession(w, r, sessID, accID, r.Host)
	}))
	defer liveSrv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	lc, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(liveSrv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial live: %v", err)
	}
	defer lc.Close(websocket.StatusNormalClosure, "")
	ab, _ := json.Marshal(Envelope{
		V: 1, Type: "live.auth", MessageID: uuid.NewString(), Seq: 1,
		SentAt: now.Format(time.RFC3339), Payload: json.RawMessage(`{"ticket":"` + ticket + `"}`),
	})
	if err := lc.Write(ctx, websocket.MessageText, ab); err != nil {
		t.Fatal(err)
	}
	_, rawReady, err := lc.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var readyEnv Envelope
	if err := json.Unmarshal(rawReady, &readyEnv); err != nil || readyEnv.Type != "live.ready" || readyEnv.Seq != 1 {
		t.Fatalf("expected live.ready with seq=1, got %s", string(rawReady))
	}

	// 2. Node WS closing immediately after hello cleans up h.nodes and sets node offline.
	nodeSrv := httptest.NewServer(http.HandlerFunc(hub.ServeNodeWS))
	defer nodeSrv.Close()
	tok, _, _ := authCfg.MintNodeJWT(nodeID, 1, uuid.NewString(), now)
	nc, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(nodeSrv.URL, "http"), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + tok}},
	})
	if err != nil {
		t.Fatalf("dial node: %v", err)
	}
	hp, _ := json.Marshal(map[string]any{
		"node_id": nodeID, "node_version": "0.2.0", "protocol_versions": []int{1},
		"hardware":  types.Hardware{Platform: "linux", Arch: "x86_64", Backend: "cpu", RAMBytes: 1 << 30},
		"hwid_hash": strings.Repeat("a", 64),
	})
	hb, _ := json.Marshal(Envelope{V: 1, Type: "hello", MessageID: uuid.NewString(), Seq: 1, SentAt: now.Format(time.RFC3339), Payload: hp})
	if err := nc.Write(ctx, websocket.MessageText, hb); err != nil {
		t.Fatal(err)
	}
	_ = nc.CloseNow()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if hub.ConnectedCount() == 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if hub.ConnectedCount() != 0 {
		t.Fatalf("expected disconnected/welcome-failed node cleaned up from hub, count=%d", hub.ConnectedCount())
	}
	_ = st.WithReadLock(func(tx *store.Tx) error {
		if tx.Nodes[nodeID].Status != "offline" {
			t.Fatalf("expected disconnected node status offline, got %q", tx.Nodes[nodeID].Status)
		}
		return nil
	})
}

func TestStartAttemptAndBenchmarkNormalizeNilSlicesToEmptyJSONArrays(t *testing.T) {
	st, err := store.NewMemoryStore("", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	authCfg, err := auth.NewConfig("test-pepper-0123456789abcdef0123456789", true)
	if err != nil {
		t.Fatal(err)
	}
	now := st.Now().UTC()
	cat := tokenizer.DefaultCatalog()
	accID := uuid.NewString()
	nodeID := uuid.NewString()
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts[accID] = &store.Account{ID: accID, Username: "u1", CreatedAt: now}
		tx.Nodes[nodeID] = &store.NodeRecord{ID: nodeID, OwnerAccountID: accID, Status: "offline", SecretVersion: 1, CreatedAt: now}
		return nil
	})
	hub := NewHub(st, authCfg, cat)
	nodeSrv := httptest.NewServer(http.HandlerFunc(hub.ServeNodeWS))
	defer nodeSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tok, _, _ := authCfg.MintNodeJWT(nodeID, 1, uuid.NewString(), now)
	nc, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(nodeSrv.URL, "http"), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + tok}},
	})
	if err != nil {
		t.Fatalf("dial node: %v", err)
	}
	defer nc.Close(websocket.StatusNormalClosure, "")

	hp, _ := json.Marshal(map[string]any{
		"node_id": nodeID, "node_version": "0.2.0", "protocol_versions": []int{1},
		"hardware":  types.Hardware{Platform: "linux", Arch: "x86_64", Backend: "cpu", RAMBytes: 1 << 30},
		"hwid_hash": strings.Repeat("b", 64),
	})
	hb, _ := json.Marshal(Envelope{V: 1, Type: "hello", MessageID: uuid.NewString(), Seq: 1, SentAt: now.Format(time.RFC3339), Payload: hp})
	if err := nc.Write(ctx, websocket.MessageText, hb); err != nil {
		t.Fatal(err)
	}
	_, rawWelcome, err := nc.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var wel Envelope
	if err := json.Unmarshal(rawWelcome, &wel); err != nil || wel.Type != "welcome" {
		t.Fatalf("expected welcome, got %s", string(rawWelcome))
	}

	// ServeNodeWS sends welcome before registering the session in h.nodes so
	// inference.start can never precede welcome on the wire; wait for registration.
	regDeadline := time.Now().Add(2 * time.Second)
	for !hub.IsNodeConnected(nodeID) {
		if time.Now().After(regDeadline) {
			t.Fatalf("timed out waiting for node %s registration", nodeID)
		}
		time.Sleep(5 * time.Millisecond)
	}

	if _, _, err := hub.StartAttempt(ctx, nodeID, InferenceStartReq{
		RequestID:     uuid.NewString(),
		AttemptID:     uuid.NewString(),
		LeaseID:       uuid.NewString(),
		ModelID:       cat[0].ID,
		InputTokenIDs: nil,
		Stop:          nil,
		MaxTokens:     16,
		Temperature:   0.7,
		TopP:          1.0,
		DeadlineAt:    now.Add(time.Minute),
	}); err != nil {
		t.Fatalf("StartAttempt: %v", err)
	}
	_, rawStart, err := nc.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var startEnv Envelope
	if err := json.Unmarshal(rawStart, &startEnv); err != nil || startEnv.Type != "inference.start" {
		t.Fatalf("expected inference.start, got %s", string(rawStart))
	}
	var sp map[string]json.RawMessage
	if err := json.Unmarshal(startEnv.Payload, &sp); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(sp["input_token_ids"])) != "[]" {
		t.Fatalf("expected input_token_ids=[], got %s", string(sp["input_token_ids"]))
	}
	var params map[string]json.RawMessage
	if err := json.Unmarshal(sp["parameters"], &params); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(params["stop"])) != "[]" {
		t.Fatalf("expected parameters.stop=[], got %s", string(params["stop"]))
	}

	if _, err := hub.StartBenchmark(ctx, nodeID, cat[0].ID, nil, 1, 42, now.Add(time.Minute)); err != nil {
		t.Fatalf("StartBenchmark: %v", err)
	}
	_, rawBench, err := nc.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var benchEnv Envelope
	if err := json.Unmarshal(rawBench, &benchEnv); err != nil || benchEnv.Type != "benchmark.start" {
		t.Fatalf("expected benchmark.start, got %s", string(rawBench))
	}
	var bp map[string]json.RawMessage
	if err := json.Unmarshal(benchEnv.Payload, &bp); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(bp["input_token_ids"])) != "[]" {
		t.Fatalf("expected benchmark input_token_ids=[], got %s", string(bp["input_token_ids"]))
	}
}

func TestServeNodeWSWelcomeAlwaysFirstFrame(t *testing.T) {
	st, err := store.NewMemoryStore("", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	authCfg, err := auth.NewConfig("test-pepper-0123456789abcdef0123456789", true)
	if err != nil {
		t.Fatal(err)
	}
	now := st.Now().UTC()
	cat := tokenizer.DefaultCatalog()
	accID := uuid.NewString()
	nodeID := uuid.NewString()
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts[accID] = &store.Account{ID: accID, Username: "u1", CreatedAt: now}
		tx.Nodes[nodeID] = &store.NodeRecord{ID: nodeID, OwnerAccountID: accID, Status: "offline", SecretVersion: 1, CreatedAt: now}
		return nil
	})
	hub := NewHub(st, authCfg, cat)
	nodeSrv := httptest.NewServer(http.HandlerFunc(hub.ServeNodeWS))
	defer nodeSrv.Close()

	for iter := 0; iter < 5; iter++ {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		stopSpam := make(chan struct{})
		spamDone := make(chan struct{})
		go func() {
			defer close(spamDone)
			for {
				select {
				case <-stopSpam:
					return
				default:
					if _, ok := hub.ConnectedNodes()[nodeID]; ok {
						_, _, _ = hub.StartAttempt(ctx, nodeID, InferenceStartReq{
							RequestID: uuid.NewString(), AttemptID: uuid.NewString(), LeaseID: uuid.NewString(),
							ModelID: cat[0].ID, MaxTokens: 8, Temperature: 0.7, TopP: 1.0, DeadlineAt: now.Add(time.Minute),
						})
						return
					}
				}
			}
		}()

		tok, _, _ := authCfg.MintNodeJWT(nodeID, 1, uuid.NewString(), now)
		nc, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(nodeSrv.URL, "http"), &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": []string{"Bearer " + tok}},
		})
		if err != nil {
			close(stopSpam)
			<-spamDone
			cancel()
			t.Fatalf("iter %d dial: %v", iter, err)
		}
		hp, _ := json.Marshal(map[string]any{
			"node_id": nodeID, "node_version": "0.2.0", "protocol_versions": []int{1},
			"hardware":  types.Hardware{Platform: "linux", Arch: "x86_64", Backend: "cpu", RAMBytes: 1 << 30},
			"hwid_hash": strings.Repeat("c", 64),
		})
		hb, _ := json.Marshal(Envelope{V: 1, Type: "hello", MessageID: uuid.NewString(), Seq: 1, SentAt: now.Format(time.RFC3339), Payload: hp})
		if err := nc.Write(ctx, websocket.MessageText, hb); err != nil {
			close(stopSpam)
			<-spamDone
			_ = nc.Close(websocket.StatusNormalClosure, "")
			cancel()
			t.Fatalf("iter %d write hello: %v", iter, err)
		}
		_, rawFirst, err := nc.Read(ctx)
		close(stopSpam)
		<-spamDone
		_ = nc.Close(websocket.StatusNormalClosure, "")
		cancel()
		if err != nil {
			t.Fatalf("iter %d read first frame: %v", iter, err)
		}
		var first Envelope
		if err := json.Unmarshal(rawFirst, &first); err != nil || first.Type != "welcome" {
			t.Fatalf("iter %d expected welcome as first frame, got %s", iter, string(rawFirst))
		}
	}
}

func TestCatalogSnapshotEmitsSignedCatalogManifest(t *testing.T) {
	const catalogVer = "11111111-1111-4111-8111-111111111111"
	seed := bytes.Repeat([]byte{7}, ed25519.SeedSize)
	priv := ed25519.NewKeyFromSeed(seed)
	pub := priv.Public().(ed25519.PublicKey)
	pubHex := hex.EncodeToString(pub)

	parsedPub, err := ParseCatalogPublicKeyHex(pubHex)
	if err != nil || !bytes.Equal(parsedPub, pub) {
		t.Fatalf("ParseCatalogPublicKeyHex failed: err=%v", err)
	}

	st, err := store.NewMemoryStore("", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	authCfg, err := auth.NewConfig("test-pepper-0123456789abcdef0123456789", true)
	if err != nil {
		t.Fatal(err)
	}
	now := st.Now().UTC()
	cat := tokenizer.DefaultCatalog()
	accID := uuid.NewString()
	nodeID := uuid.NewString()
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts[accID] = &store.Account{ID: accID, Username: "u1", CreatedAt: now}
		tx.Nodes[nodeID] = &store.NodeRecord{ID: nodeID, OwnerAccountID: accID, Status: "offline", SecretVersion: 1, CreatedAt: now}
		return nil
	})

	hub := NewHub(st, authCfg, cat)
	hub.SetCatalogVersion(catalogVer)

	nodeSrv := httptest.NewServer(http.HandlerFunc(hub.ServeNodeWS))
	defer nodeSrv.Close()

	dialAndGetSnapshot := func(t *testing.T, reqID string) ([]byte, Envelope, contracts.WsCatalogSnapshotPayload) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		tok, _, _ := authCfg.MintNodeJWT(nodeID, 1, uuid.NewString(), now)
		nc, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(nodeSrv.URL, "http"), &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": []string{"Bearer " + tok}},
		})
		if err != nil {
			t.Fatalf("dial node: %v", err)
		}
		defer nc.Close(websocket.StatusNormalClosure, "")

		hp, _ := json.Marshal(map[string]any{
			"node_id": nodeID, "node_version": "0.2.0", "protocol_versions": []int{1},
			"hardware":  types.Hardware{Platform: "linux", Arch: "x86_64", Backend: "cpu", RAMBytes: 1 << 30},
			"hwid_hash": strings.Repeat("d", 64),
		})
		hb, _ := json.Marshal(Envelope{V: 1, Type: "hello", MessageID: uuid.NewString(), Seq: 1, SentAt: now.Format(time.RFC3339), Payload: hp})
		if err := nc.Write(ctx, websocket.MessageText, hb); err != nil {
			t.Fatalf("write hello: %v", err)
		}
		_, rawWelcome, err := nc.Read(ctx)
		if err != nil {
			t.Fatalf("read welcome: %v", err)
		}
		var wel Envelope
		if err := contracts.DecodeStrictJSON(rawWelcome, MaxFrameBytes, &wel); err != nil || wel.Type != "welcome" || wel.SessionID == nil {
			t.Fatalf("expected valid welcome, got %s (err=%v)", string(rawWelcome), err)
		}

		gb, _ := json.Marshal(Envelope{
			V: 1, Type: "catalog.get", MessageID: uuid.NewString(), RequestID: &reqID,
			SessionID: wel.SessionID, Seq: 2, SentAt: now.Format(time.RFC3339),
			Payload: json.RawMessage(`{"known_version":null}`),
		})
		if err := nc.Write(ctx, websocket.MessageText, gb); err != nil {
			t.Fatalf("write catalog.get: %v", err)
		}
		_, rawSnap, err := nc.Read(ctx)
		if err != nil {
			t.Fatalf("read catalog.snapshot: %v", err)
		}
		var env Envelope
		if err := contracts.DecodeStrictJSON(rawSnap, MaxFrameBytes, &env); err != nil {
			t.Fatalf("strict decode envelope failed: %v\nraw=%s", err, string(rawSnap))
		}
		if env.Type != "catalog.snapshot" || env.Error != nil {
			t.Fatalf("expected catalog.snapshot without error, got %s", string(rawSnap))
		}
		if env.RequestID == nil || *env.RequestID != reqID {
			t.Fatalf("expected echoed request_id %q, got %v", reqID, env.RequestID)
		}
		var snap contracts.WsCatalogSnapshotPayload
		if err := contracts.DecodeStrictJSON(env.Payload, MaxFrameBytes, &snap); err != nil {
			t.Fatalf("strict decode CatalogSnapshotPayload failed: %v\npayload=%s", err, string(env.Payload))
		}
		return rawSnap, env, snap
	}

	// 1. Without configured manifests, catalog.snapshot must return an empty CatalogManifest array
	//    (never raw []types.Model with availability).
	_, _, emptySnap := dialAndGetSnapshot(t, "11111111-1111-4111-8111-000000000001")
	if emptySnap.Version != catalogVer || emptySnap.Models == nil || len(emptySnap.Models) != 0 {
		t.Fatalf("expected empty CatalogSnapshotPayload for version %s, got %+v", catalogVer, emptySnap)
	}

	// 2. Configure a signed CatalogManifest and verify the emitted wire frame matches C3 schema & fixture.
	def := ModelDefinitionFromModel(cat[0])
	def.PriceVersion = catalogVer
	manifest := contracts.CatalogManifest{
		Model:              def,
		ArtifactURL:        "https://models.cordova.invalid/cordova-chat-small-v1.gguf",
		ArtifactSHA256:     contracts.Hash(strings.Repeat("a", 64)),
		ArtifactSizeBytes:  1024000000,
		TokenizerSHA256:    contracts.Hash(strings.Repeat("b", 64)),
		TemplateSHA256:     contracts.Hash(strings.Repeat("c", 64)),
		LlamaCommit:        "5dbb191752a217f1269217fbaa3cb71b811da5d8",
		AddBOS:             true,
		MinMemoryBytes:     2147483648,
		MemoryPerSlotBytes: 536870912,
		LicenseSPDX:        "Apache-2.0",
		Version:            catalogVer,
	}
	if err := SignCatalogManifest(&manifest, priv); err != nil {
		t.Fatalf("SignCatalogManifest: %v", err)
	}
	if err := VerifyCatalogManifestSignature(manifest, pub); err != nil {
		t.Fatalf("VerifyCatalogManifestSignature: %v", err)
	}
	if err := hub.SetCatalogManifests([]contracts.CatalogManifest{manifest}); err != nil {
		t.Fatalf("SetCatalogManifests: %v", err)
	}

	rawSnap, env, snap := dialAndGetSnapshot(t, "11111111-1111-4111-8111-000000000002")
	if snap.Version != catalogVer || len(snap.Models) != 1 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
	if strings.Contains(string(env.Payload), `"availability"`) {
		t.Fatalf("catalog.snapshot leaked server-only availability field: %s", string(env.Payload))
	}
	if err := VerifyCatalogManifestSignature(snap.Models[0], pub); err != nil {
		t.Fatalf("emitted catalog.snapshot failed Ed25519 verification: %v", err)
	}

	// Verify exact match with shared cross-language Go->Rust test fixture.
	fixturePath := filepath.Join("testdata", "catalog_snapshot_signed.json")
	if os.Getenv("UPDATE_CATALOG_FIXTURE") == "1" {
		if err := os.MkdirAll(filepath.Dir(fixturePath), 0o755); err != nil {
			t.Fatal(err)
		}
		var pretty bytes.Buffer
		if err := json.Indent(&pretty, rawSnap, "", "  "); err != nil {
			t.Fatal(err)
		}
		pretty.WriteByte('\n')
		if err := os.WriteFile(fixturePath, pretty.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote fixture %s (pubkey_hex=%s)", fixturePath, pubHex)
	} else {
		fixBytes, err := os.ReadFile(fixturePath)
		if err != nil {
			t.Fatalf("read fixture %s: %v", fixturePath, err)
		}
		var fixEnv Envelope
		if err := contracts.DecodeStrictJSON(fixBytes, MaxFrameBytes, &fixEnv); err != nil {
			t.Fatalf("decode fixture envelope: %v", err)
		}
		var fixSnap contracts.WsCatalogSnapshotPayload
		if err := contracts.DecodeStrictJSON(fixEnv.Payload, MaxFrameBytes, &fixSnap); err != nil {
			t.Fatalf("decode fixture payload: %v", err)
		}
		if fixSnap.Version != snap.Version || len(fixSnap.Models) != len(snap.Models) || fixSnap.Models[0] != snap.Models[0] {
			t.Fatalf("emitted snapshot differs from fixture:\ngot:  %+v\nwant: %+v", snap, fixSnap)
		}
	}

	// 3. Tampering any signed field must fail verification.
	tampered := snap.Models[0]
	tampered.MinMemoryBytes++
	if err := VerifyCatalogManifestSignature(tampered, pub); err == nil {
		t.Fatal("expected tampered manifest signature verification to fail")
	}
	tamperedURL := snap.Models[0]
	tamperedURL.ArtifactURL = "http://models.cordova.invalid/m.gguf"
	if err := ValidateCatalogManifest(tamperedURL); err == nil {
		t.Fatal("expected non-https artifact_url to be rejected")
	}

	// 4. HTML-sensitive characters (e.g. '&' in signed CDN URL query string) must not be HTML-escaped when signing.
	queryManifest := manifest
	queryManifest.ArtifactURL = "https://models.cordova.invalid/m.gguf?a=1&b=2"
	if err := SignCatalogManifest(&queryManifest, priv); err != nil {
		t.Fatalf("sign query manifest: %v", err)
	}
	canonMsg, err := CanonicalManifestSigningMessage(queryManifest)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(canonMsg), `\u0026`) {
		t.Fatalf("canonical signing message must not HTML-escape '&': %s", string(canonMsg))
	}
	if err := hub.SetCatalogManifests([]contracts.CatalogManifest{queryManifest}); err != nil {
		t.Fatalf("SetCatalogManifests query manifest: %v", err)
	}
	_, _, querySnap := dialAndGetSnapshot(t, "11111111-1111-4111-8111-000000000003")
	if err := VerifyCatalogManifestSignature(querySnap.Models[0], pub); err != nil {
		t.Fatalf("query URL manifest failed signature verification after JSON round-trip: %v", err)
	}

	// 5. LoadCatalogManifestsFile accepts single manifest, array, and snapshot payload, and rejects bad sig/version.
	dir := t.TempDir()
	singleBytes, _ := json.Marshal(manifest)
	singlePath := filepath.Join(dir, "single.json")
	_ = os.WriteFile(singlePath, singleBytes, 0o600)
	if loaded, err := LoadCatalogManifestsFile(singlePath, catalogVer, pub); err != nil || len(loaded) != 1 {
		t.Fatalf("LoadCatalogManifestsFile single failed: len=%d err=%v", len(loaded), err)
	}
	arrBytes, _ := json.Marshal([]contracts.CatalogManifest{manifest})
	arrPath := filepath.Join(dir, "arr.json")
	_ = os.WriteFile(arrPath, arrBytes, 0o600)
	if loaded, err := LoadCatalogManifestsFile(arrPath, catalogVer, pub); err != nil || len(loaded) != 1 {
		t.Fatalf("LoadCatalogManifestsFile array failed: len=%d err=%v", len(loaded), err)
	}
	wrapBytes, _ := json.Marshal(contracts.WsCatalogSnapshotPayload{Version: catalogVer, Models: []contracts.CatalogManifest{manifest}})
	wrapPath := filepath.Join(dir, "wrap.json")
	_ = os.WriteFile(wrapPath, wrapBytes, 0o600)
	if loaded, err := LoadCatalogManifestsFile(wrapPath, catalogVer, pub); err != nil || len(loaded) != 1 {
		t.Fatalf("LoadCatalogManifestsFile snapshot failed: len=%d err=%v", len(loaded), err)
	}
	if _, err := LoadCatalogManifestsFile(singlePath, "22222222-2222-4222-8222-222222222222", pub); err == nil {
		t.Fatal("expected version mismatch error")
	}
	wrongPub := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{9}, ed25519.SeedSize)).Public().(ed25519.PublicKey)
	if _, err := LoadCatalogManifestsFile(singlePath, catalogVer, wrongPub); err == nil {
		t.Fatal("expected wrong pubkey verification error")
	}
}

func TestModelReadyArtifactCheckAndHeartbeatStateBypasses(t *testing.T) {
	st, err := store.NewMemoryStore("", nil)
	if err != nil {
		t.Fatal(err)
	}
	authCfg, err := auth.NewConfig("test-pepper-0123456789abcdef0123456789", true)
	if err != nil {
		t.Fatal(err)
	}
	cat := tokenizer.DefaultCatalog()
	modelID := cat[0].ID
	now := st.Now().UTC()
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["o1"] = &store.Account{ID: "o1", Username: "o1", CreatedAt: now}
		tx.Nodes["n-1"] = &store.NodeRecord{
			ID: "n-1", OwnerAccountID: "o1", Status: "online", CreatedAt: now,
			LastSeenAt: &now, LastBenchmarkAt: &now,
			Models: []types.NodeModel{{ModelID: modelID, State: "on_disk", MaxSlots: 1}},
		}
		return nil
	})
	hub := NewHub(st, authCfg, cat)
	artHash := strings.Repeat("a", 64)
	tokHash := strings.Repeat("b", 64)
	tplHash := strings.Repeat("c", 64)
	catVer := "11111111-1111-4111-8111-000000000001"
	hub.SetCatalogVersion(catVer)
	hub.SetModelPins(map[string]tokenizer.ModelPin{
		modelID: {TokenizerSHA256: tokHash, TemplateSHA256: tplHash},
	})
	if err := hub.SetCatalogManifests([]contracts.CatalogManifest{{
		Model: contracts.ModelDefinition{
			ID:                           modelID,
			Object:                       "model",
			Created:                      now.Unix(),
			OwnedBy:                      "cordova",
			ContextTokens:                4096,
			MaxOutputTokens:              1024,
			InputRatePiconeroPerMillion:  contracts.Money("1000"),
			OutputRatePiconeroPerMillion: contracts.Money("2000"),
			OwnerShareBps:                8000,
			PriceVersion:                 "22222222-2222-4222-8222-222222222222",
		},
		ArtifactURL:        "https://example.invalid/model.gguf",
		ArtifactSHA256:     contracts.Hash(artHash),
		ArtifactSizeBytes:  1024,
		TokenizerSHA256:    contracts.Hash(tokHash),
		TemplateSHA256:     contracts.Hash(tplHash),
		LlamaCommit:        strings.Repeat("1", 40),
		MinMemoryBytes:     1024,
		MemoryPerSlotBytes: 512,
		LicenseSPDX:        "Apache-2.0",
		Version:            catVer,
		Signature:          base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize)),
	}}); err != nil {
		t.Fatalf("SetCatalogManifests: %v", err)
	}

	// 1. validateModelReady must reject mismatched ArtifactSHA256 against catalogManifests.
	if hub.validateModelReady(&ModelReadyResp{
		ModelID:         modelID,
		ArtifactSHA256:  strings.Repeat("f", 64),
		TokenizerSHA256: tokHash,
		TemplateSHA256:  tplHash,
	}) {
		t.Fatal("expected validateModelReady to reject mismatched artifact_sha256")
	}

	// 2. Heartbeat cannot transition model to "loaded" without model.ready and drops invalid state enum.
	nc := &nodeConn{nodeID: "n-1", ownerID: "o1", sessionID: uuid.NewString(), closed: make(chan struct{})}
	hub.nodesMu.Lock()
	hub.nodes["n-1"] = nc
	hub.nodesMu.Unlock()
	sanitized := hub.sanitizeHeartbeatModelsForSession(nc, nil, []types.NodeModel{
		{ModelID: modelID, State: "loaded"},
	})
	if len(sanitized) != 1 || sanitized[0].State != "on_disk" {
		t.Fatalf("expected unverified heartbeat loaded downgraded to on_disk, got %+v", sanitized)
	}
	badEnum := hub.sanitizeHeartbeatModelsForSession(nc, nil, []types.NodeModel{
		{ModelID: modelID, State: "bogus_state"},
	})
	if len(badEnum) != 0 {
		t.Fatalf("expected invalid heartbeat state enum dropped, got %+v", badEnum)
	}

	// 3. model.state cannot transition to "loaded" without model.ready in current session.
	pState, _ := json.Marshal(map[string]any{
		"model_id": modelID, "state": "loaded", "artifact_sha256": nil, "active_slots": 0, "max_slots": 1, "reason_code": nil,
	})
	hub.handleControlMessage(nc, &Envelope{V: 1, Type: "model.state", Payload: pState})
	_ = st.WithReadLock(func(tx *store.Tx) error {
		if tx.Nodes["n-1"].Models[0].State != "on_disk" {
			t.Fatalf("expected unverified model.state loaded rejected, got %q", tx.Nodes["n-1"].Models[0].State)
		}
		return nil
	})
	if hub.IsModelVerifiedInSession("n-1", nc.sessionID, modelID) {
		t.Fatal("model must not be marked verified before model.ready")
	}

	// 4. Valid model.ready marks model verified in session and enables loaded in heartbeat.
	pReady, _ := json.Marshal(ModelReadyResp{
		ModelID:               modelID,
		CommandID:             "cmd-1",
		ArtifactSHA256:        artHash,
		TokenizerSHA256:       tokHash,
		TemplateSHA256:        tplHash,
		MaxSlots:              1,
		VerifiedCapacityBytes: 1024,
	})
	hub.handleControlMessage(nc, &Envelope{V: 1, Type: "model.ready", Payload: pReady})
	if !hub.IsModelVerifiedInSession("n-1", nc.sessionID, modelID) {
		t.Fatal("expected model verified after valid model.ready")
	}
	sanitized = hub.sanitizeHeartbeatModelsForSession(nc, nil, []types.NodeModel{
		{ModelID: modelID, State: "loaded"},
	})
	if len(sanitized) != 1 || sanitized[0].State != "loaded" {
		t.Fatalf("expected verified heartbeat to keep loaded, got %+v", sanitized)
	}
}

func TestLiveWSConnCapNonBlockingNotifyAndBogusLastEventID(t *testing.T) {
	st, err := store.NewMemoryStore("", nil)
	if err != nil {
		t.Fatal(err)
	}
	authCfg, err := auth.NewConfig("test-pepper-0123456789abcdef0123456789", true)
	if err != nil {
		t.Fatal(err)
	}
	hub := NewHub(st, authCfg, tokenizer.DefaultCatalog())
	now := st.Now().UTC()
	accID := "acc-live-cap"
	sesID := "ses-live-cap"
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts[accID] = &store.Account{ID: accID, Username: "livecap", CreatedAt: now}
		tx.Sessions[auth.SHA256Hex("tok")] = &store.Session{
			ID: sesID, AccountID: accID, TokenHash: auth.SHA256Hex("tok"),
			CreatedAt: now, LastSeen: now, ExpiresAt: now.Add(time.Hour), AbsExpiry: now.Add(24 * time.Hour),
		}
		return nil
	})

	// 1. Non-blocking NotifyAccount: full notifyCh drops without blocking.
	fullClient := &liveClient{
		accountID: accID,
		sessionID: sesID,
		topics:    map[string]bool{"nodes": true},
		notifyCh:  make(chan liveEventWire, 2),
		done:      make(chan struct{}),
	}
	fullClient.enqueueEvent(liveEventWire{EventID: "1", Topic: "nodes"})
	fullClient.enqueueEvent(liveEventWire{EventID: "2", Topic: "nodes"})
	fullClient.enqueueEvent(liveEventWire{EventID: "3", Topic: "nodes"}) // must drop, not block
	if len(fullClient.notifyCh) != 2 {
		t.Fatalf("expected bounded notifyCh len=2, got %d", len(fullClient.notifyCh))
	}

	// 2. Per-account connection cap (MaxLiveConnsPerAccount) rejects new sockets with 429.
	hub.liveMu.Lock()
	hub.liveClients[accID] = make(map[*liveClient]struct{})
	for i := 0; i < MaxLiveConnsPerAccount; i++ {
		hub.liveClients[accID][&liveClient{accountID: accID}] = struct{}{}
	}
	hub.liveMu.Unlock()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/live", nil)
	hub.ServeLiveWSWithSession(rec, req, sesID, accID, "127.0.0.1")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 at per-account /api/live cap, got %d", rec.Code)
	}

	// Reset liveClients and verify bogus last_event_id emits live.resync.
	hub.liveMu.Lock()
	delete(hub.liveClients, accID)
	hub.liveMu.Unlock()

	rawTicket := "ticket-bogus-cursor"
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.LiveTickets[auth.SHA256Hex(rawTicket)] = &store.LiveTicket{
			TokenHash: auth.SHA256Hex(rawTicket),
			SessionID: sesID,
			AccountID: accID,
			ExpiresAt: now.Add(time.Minute),
		}
		return nil
	})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hub.ServeLiveWSWithSession(w, r, sesID, accID, r.Host)
	}))
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/live"
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": []string{ts.URL}},
	})
	if err != nil {
		t.Fatalf("dial live ws: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "done")

	authPayload, _ := json.Marshal(map[string]any{"ticket": rawTicket})
	authBytes, _ := json.Marshal(Envelope{V: 1, Type: "live.auth", MessageID: uuid.NewString(), Seq: 1, SentAt: now.Format(time.RFC3339), Payload: authPayload})
	if err := conn.Write(ctx, websocket.MessageText, authBytes); err != nil {
		t.Fatal(err)
	}
	_, _, err = conn.Read(ctx) // live.ready
	if err != nil {
		t.Fatal(err)
	}
	subPayload, _ := json.Marshal(map[string]any{"topics": []string{"nodes"}, "last_event_id": "nonexistent-cursor-id"})
	subBytes, _ := json.Marshal(Envelope{V: 1, Type: "live.subscribe", MessageID: uuid.NewString(), SessionID: &sesID, Seq: 2, SentAt: now.Format(time.RFC3339), Payload: subPayload})
	if err := conn.Write(ctx, websocket.MessageText, subBytes); err != nil {
		t.Fatal(err)
	}
	_, rawResync, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var resyncEnv Envelope
	if err := json.Unmarshal(rawResync, &resyncEnv); err != nil || resyncEnv.Type != "live.resync" {
		t.Fatalf("expected live.resync for bogus last_event_id, got %s", string(rawResync))
	}
}

type captureBenchEvaluator struct {
	got []BenchmarkEvalInput
}

func (c *captureBenchEvaluator) EvaluateBenchmark(_ context.Context, in BenchmarkEvalInput) (*BenchmarkEvalOutcome, error) {
	c.got = append(c.got, in)
	return &BenchmarkEvalOutcome{Passed: true, CalibratedMaxSlots: in.CompletedSlots}, nil
}

func TestBenchmarkResultPopulatesEstimatedPerSlotBytesAndSlotOutputs(t *testing.T) {
	st, err := store.NewMemoryStore("", nil)
	if err != nil {
		t.Fatal(err)
	}
	authCfg, err := auth.NewConfig("test-pepper-0123456789abcdef0123456789", true)
	if err != nil {
		t.Fatal(err)
	}
	now := st.Now().UTC()
	cat := tokenizer.DefaultCatalog()
	const catalogVer = "11111111-1111-4111-8111-111111111111"
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["o1"] = &store.Account{ID: "o1", Username: "o1", CreatedAt: now}
		tx.Nodes["n-1"] = &store.NodeRecord{
			ID: "n-1", OwnerAccountID: "o1", Status: "online", CreatedAt: now,
			Models: []types.NodeModel{{ModelID: cat[0].ID, State: "loaded", MaxSlots: 1}},
		}
		return nil
	})
	hub := NewHub(st, authCfg, cat)
	hub.SetCatalogVersion(catalogVer)
	hub.SetTokenizer(tokenizer.SimpleEstimator{})

	def := ModelDefinitionFromModel(cat[0])
	def.PriceVersion = catalogVer
	seed := bytes.Repeat([]byte{9}, ed25519.SeedSize)
	priv := ed25519.NewKeyFromSeed(seed)
	manifest := contracts.CatalogManifest{
		Model:              def,
		ArtifactURL:        "https://models.cordova.invalid/m.gguf",
		ArtifactSHA256:     contracts.Hash(strings.Repeat("a", 64)),
		ArtifactSizeBytes:  1024000000,
		TokenizerSHA256:    contracts.Hash(strings.Repeat("b", 64)),
		TemplateSHA256:     contracts.Hash(strings.Repeat("c", 64)),
		LlamaCommit:        "5dbb191752a217f1269217fbaa3cb71b811da5d8",
		AddBOS:             true,
		MinMemoryBytes:     2_000_000_000,
		MemoryPerSlotBytes: 500_000_000,
		LicenseSPDX:        "Apache-2.0",
		Version:            catalogVer,
	}
	if err := SignCatalogManifest(&manifest, priv); err != nil {
		t.Fatal(err)
	}
	if err := hub.SetCatalogManifests([]contracts.CatalogManifest{manifest}); err != nil {
		t.Fatal(err)
	}
	ev := &captureBenchEvaluator{}
	hub.SetBenchmarkEvaluator(ev)

	nc := &nodeConn{nodeID: "n-1", ownerID: "o1", sessionID: uuid.NewString(), closed: make(chan struct{})}
	benchID := uuid.NewString()
	nc.benchmarks.Store(benchID, &activeBenchmark{
		benchmarkID:         benchID,
		modelID:             cat[0].ID,
		catalogVersion:      catalogVer,
		requiredConcurrency: 1,
		leaseIDs:            map[int]string{0: "l0"},
		startedAt:           now.Add(-time.Second),
		slotChunks:          map[int]int{},
		slotInvalid:         map[int]bool{},
		slotText:            map[int]*strings.Builder{},
	})
	hub.handleControlMessage(nc, &Envelope{
		V: 1, Type: "benchmark.delta",
		Payload: json.RawMessage(`{"benchmark_id":"` + benchID + `","slot_index":0,"lease_id":"l0","chunk_index":0,"text":"1 2 3 4 5 6 7 8 9 10"}`),
	})
	resPayload, _ := json.Marshal(map[string]any{
		"benchmark_id": benchID,
		"slots": []map[string]any{
			{"slot_index": 0, "lease_id": "l0", "claimed_output_tokens": 20, "finish_reason": "stop"},
		},
		"reported_peak_vram_bytes": 10_000_000_000,
		"completed_slots":          1,
	})
	hub.handleControlMessage(nc, &Envelope{V: 1, Type: "benchmark.result", Payload: resPayload})

	if len(ev.got) != 1 {
		t.Fatalf("expected 1 EvaluateBenchmark call, got %d", len(ev.got))
	}
	wantBytes := uint64(2_500_000_000)
	if ev.got[0].EstimatedPerSlotBytes != wantBytes {
		t.Fatalf("expected EstimatedPerSlotBytes=%d, got %d", wantBytes, ev.got[0].EstimatedPerSlotBytes)
	}
	if len(ev.got[0].SlotOutputs) != 1 || ev.got[0].SlotOutputs[0] != "1 2 3 4 5 6 7 8 9 10" {
		t.Fatalf("unexpected SlotOutputs: %+v", ev.got[0].SlotOutputs)
	}
}
