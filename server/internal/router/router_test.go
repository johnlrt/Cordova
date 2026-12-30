package router_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	contracts "github.com/johnlrt/deliciouscow/contracts/generated/go"
	"github.com/johnlrt/deliciouscow/server/internal/auth"
	"github.com/johnlrt/deliciouscow/server/internal/events"
	"github.com/johnlrt/deliciouscow/server/internal/httpapi"
	"github.com/johnlrt/deliciouscow/server/internal/router"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/tokenizer"
	"github.com/johnlrt/deliciouscow/server/internal/types"
	"github.com/johnlrt/deliciouscow/server/internal/ws"
)

type testFakeNode struct {
	NodeID    string
	OwnerID   string
	SessionID string
	Conn      *websocket.Conn

	mu          sync.Mutex
	seq         uint32
	RecvTypes   []string
	CancelCount atomic.Int32
	DownloadCnt atomic.Int32
}

func (n *testFakeNode) SendFrame(typ string, reqID *string, payload any, errObj *ws.EnvelopeError) {
	n.mu.Lock()
	n.seq++
	seq := n.seq
	n.mu.Unlock()
	pb, _ := json.Marshal(payload)
	sid := n.SessionID
	env := ws.Envelope{
		V:         1,
		Type:      typ,
		MessageID: uuid.NewString(),
		RequestID: reqID,
		SessionID: &sid,
		Seq:       seq,
		SentAt:    time.Now().UTC().Format(time.RFC3339),
		Payload:   pb,
		Error:     errObj,
	}
	b, _ := json.Marshal(env)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = n.Conn.Write(ctx, websocket.MessageText, b)
}

func setupRouterHarness(t *testing.T, redisPrefix string, clk func() time.Time) (store.Store, *ws.Hub, *router.Router, *httptest.Server, *auth.Config) {
	t.Helper()
	var st store.Store
	if addr := os.Getenv("REDIS_ADDR"); addr != "" && redisPrefix != "" {
		rs, err := store.NewRedisStore(addr, "", 0, false, clk)
		if err != nil {
			t.Fatalf("NewRedisStore: %v", err)
		}
		rs = store.NewRedisStoreFromClient(rs.Client(), redisPrefix, false, clk)
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			iter := rs.Client().Scan(ctx, 0, redisPrefix+"*", 200).Iterator()
			for iter.Next(ctx) {
				_ = rs.Client().Del(ctx, iter.Val()).Err()
			}
			_ = rs.Close()
		})
		st = rs
	} else {
		ms, err := store.NewMemoryStore("", clk)
		if err != nil {
			t.Fatalf("NewMemoryStore: %v", err)
		}
		st = ms
	}

	authCfg, err := auth.NewConfigStrict("", "", "", true, true)
	if err != nil {
		t.Fatalf("auth config: %v", err)
	}
	catalog := tokenizer.DefaultCatalog()
	hub := ws.NewHub(st, authCfg, catalog, events.NoopBus{})
	srv := httpapi.NewServer(st, authCfg, tokenizer.SimpleEstimator{}, nil, hub, catalog, true, "")
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return st, hub, srv.Router, ts, authCfg
}

func seedAndConnectNode(
	t *testing.T,
	st store.Store,
	authCfg *auth.Config,
	ts *httptest.Server,
	ownerID string,
	rank int,
	p50MS uint64,
	models []types.NodeModel,
	onMsg func(n *testFakeNode, env ws.Envelope),
) *testFakeNode {
	t.Helper()
	nodeID := uuid.NewString()
	nodeSecret, _ := auth.RandomHex(32)
	rCopy := rank
	lCopy := p50MS

	if err := st.WithLock(func(tx *store.Tx) error {
		if tx.Accounts[ownerID] == nil {
			tx.Accounts[ownerID] = &store.Account{
				ID:        ownerID,
				Username:  "user-" + ownerID[:8],
				CreatedAt: st.Now(),
			}
		}
		encSecret, encErr := authCfg.EncryptNodeSecret(nodeSecret)
		if encErr != nil {
			return encErr
		}
		tx.Nodes[nodeID] = &store.NodeRecord{
			ID:              nodeID,
			OwnerAccountID:  ownerID,
			Name:            "node-" + nodeID[:6],
			SecretHash:      encSecret,
			SecretVersion:   1,
			Rank:            &rCopy,
			LatencyMS:       &lCopy,
			Models:          append([]types.NodeModel(nil), models...),
			Status:          "offline",
			LastBenchmarkAt: func() *time.Time { t := st.Now().UTC(); return &t }(),
			CreatedAt:       st.Now(),
		}
		return nil
	}); err != nil {
		t.Fatalf("seed node: %v", err)
	}

	httpCli := &http.Client{Timeout: 5 * time.Second}
	chalBody, _ := json.Marshal(map[string]any{"node_id": nodeID})
	chalResp, err := httpCli.Post(ts.URL+"/api/node/auth/challenge", "application/json", bytes.NewReader(chalBody))
	if err != nil {
		t.Fatalf("challenge: %v", err)
	}
	var chal struct {
		Nonce string `json:"nonce"`
	}
	_ = json.NewDecoder(chalResp.Body).Decode(&chal)
	chalResp.Body.Close()

	proof := auth.ComputeNodeProof(nodeSecret, nodeID, chal.Nonce)
	tokBody, _ := json.Marshal(map[string]any{
		"node_id": nodeID,
		"nonce":   chal.Nonce,
		"proof":   proof,
	})
	tokResp, err := httpCli.Post(ts.URL+"/api/node/auth/token", "application/json", bytes.NewReader(tokBody))
	if err != nil || tokResp.StatusCode != 200 {
		t.Fatalf("auth token err=%v", err)
	}
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.NewDecoder(tokResp.Body).Decode(&tok)
	tokResp.Body.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/node/ws"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	wsConn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + tok.AccessToken}},
	})
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	t.Cleanup(func() { _ = wsConn.Close(websocket.StatusNormalClosure, "test end") })

	hw := types.Hardware{
		Platform:               "linux",
		Arch:                   "x86_64",
		Backend:                "cpu",
		ReportedTotalVRAMBytes: 0,
		ReportedFreeVRAMBytes:  0,
		RAMBytes:               8 * 1024 * 1024 * 1024,
	}
	pb, _ := json.Marshal(map[string]any{
		"node_id":           nodeID,
		"node_version":      "0.2.0",
		"protocol_versions": []int{1},
		"hardware":          hw,
		"hwid_hash":         strings.Repeat("a", 64),
	})
	hello := ws.Envelope{
		V: 1, Type: "hello", MessageID: uuid.NewString(), Seq: 1,
		SentAt: time.Now().UTC().Format(time.RFC3339), Payload: pb,
	}
	hb, _ := json.Marshal(hello)
	if err := wsConn.Write(ctx, websocket.MessageText, hb); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	_, rawWelcome, err := wsConn.Read(ctx)
	if err != nil {
		t.Fatalf("read welcome: %v", err)
	}
	var welcome ws.Envelope
	_ = json.Unmarshal(rawWelcome, &welcome)
	if welcome.Type != "welcome" || welcome.SessionID == nil {
		t.Fatalf("expected welcome, got %s", welcome.Type)
	}

	fn := &testFakeNode{
		NodeID:    nodeID,
		OwnerID:   ownerID,
		SessionID: *welcome.SessionID,
		Conn:      wsConn,
		seq:       1,
	}

	// Verify any initially loaded models via model.ready in the current session before sending heartbeat.
	for _, m := range models {
		if m.State == "loaded" {
			fn.SendFrame("model.ready", nil, map[string]any{
				"model_id":                m.ModelID,
				"command_id":              "init-" + m.ModelID,
				"artifact_sha256":         strings.Repeat("a", 64),
				"tokenizer_sha256":        strings.Repeat("b", 64),
				"template_sha256":         strings.Repeat("c", 64),
				"max_slots":               m.MaxSlots,
				"verified_capacity_bytes": 1024,
			}, nil)
		}
	}

	// Send initial heartbeat announcing initial models & wait for heartbeat.ack so Router syncs models synchronously.
	fn.SendFrame("heartbeat", nil, map[string]any{
		"active_leases": []string{},
		"hardware":      hw,
		"models":        models,
	}, nil)
	_, rawAck, err := wsConn.Read(ctx)
	if err != nil {
		t.Fatalf("read heartbeat.ack: %v", err)
	}
	var ack ws.Envelope
	_ = json.Unmarshal(rawAck, &ack)
	if ack.Type != "heartbeat.ack" {
		t.Fatalf("expected heartbeat.ack, got %s", ack.Type)
	}

	// Start reader loop
	go func() {
		for {
			rctx, rcancel := context.WithTimeout(context.Background(), 30*time.Second)
			_, raw, err := wsConn.Read(rctx)
			rcancel()
			if err != nil {
				return
			}
			var env ws.Envelope
			if err := json.Unmarshal(raw, &env); err != nil {
				continue
			}
			fn.mu.Lock()
			fn.RecvTypes = append(fn.RecvTypes, env.Type)
			fn.mu.Unlock()
			switch env.Type {
			case "inference.cancel":
				fn.CancelCount.Add(1)
			case "model.download":
				fn.DownloadCnt.Add(1)
			}
			if onMsg != nil {
				onMsg(fn, env)
			}
		}
	}()

	return fn
}

func TestC6TiersPriorityRankAndOwnerExclusions(t *testing.T) {
	st, _, rtr, ts, authCfg := setupRouterHarness(t, "", nil)
	rtr.DeterministicTieBreak = true
	modelID := "cordova-chat-small-v1"
	now := st.Now()

	ownerHigh := uuid.NewString()
	ownerLow := uuid.NewString()
	ownerC := uuid.NewString()

	nodeA := seedAndConnectNode(t, st, authCfg, ts, ownerLow, 50, 100, []types.NodeModel{
		{ModelID: modelID, State: "loaded", ActiveSlots: 0, MaxSlots: 2, UpdatedAt: now.UTC().Format(time.RFC3339)},
	}, nil)
	nodeB := seedAndConnectNode(t, st, authCfg, ts, ownerHigh, 80, 200, []types.NodeModel{
		{ModelID: modelID, State: "loaded", ActiveSlots: 0, MaxSlots: 2, UpdatedAt: now.UTC().Format(time.RFC3339)},
	}, nil)
	nodeC := seedAndConnectNode(t, st, authCfg, ts, ownerC, 99, 40, []types.NodeModel{
		{ModelID: modelID, State: "loaded", ActiveSlots: 1, MaxSlots: 2, UpdatedAt: now.UTC().Format(time.RFC3339)},
	}, nil)
	_ = seedAndConnectNode(t, st, authCfg, ts, uuid.NewString(), 99, 20, []types.NodeModel{
		{ModelID: modelID, State: "on_disk", ActiveSlots: 0, MaxSlots: 2, UpdatedAt: now.UTC().Format(time.RFC3339)},
	}, nil)

	ctx := context.Background()

	// Tier 1 picks nodeB (rank 80 > rank 50), beating Tier 2 (rank 99) and Tier 3 (rank 99)
	c1, err := rtr.RouteAndClaim(ctx, router.RouteRequest{ModelID: modelID, RequestID: uuid.NewString(), LeaseTTL: time.Minute})
	if err != nil {
		t.Fatalf("RouteAndClaim 1 failed: %v", err)
	}
	if c1.NodeID != nodeB.NodeID || c1.Tier != 1 {
		t.Fatalf("expected Tier 1 nodeB %s, got node=%s tier=%d", nodeB.NodeID, c1.NodeID, c1.Tier)
	}

	// Owner exclusion skips ownerHigh -> picks Tier 1 nodeA
	c2, err := rtr.RouteAndClaim(ctx, router.RouteRequest{
		ModelID:       modelID,
		RequestID:     uuid.NewString(),
		LeaseTTL:      time.Minute,
		ExcludeOwners: map[string]bool{ownerHigh: true},
	})
	if err != nil {
		t.Fatalf("RouteAndClaim 2 failed: %v", err)
	}
	if c2.NodeID != nodeA.NodeID || c2.Tier != 1 {
		t.Fatalf("expected Tier 1 nodeA %s, got node=%s tier=%d", nodeA.NodeID, c2.NodeID, c2.Tier)
	}

	// Release prior leases first, then sync all three Tier1/Tier2 nodes as loaded busy (1/2) -> Tier 2 picks highest rank (nodeC rank 99 > B 80 > A 50)
	_ = rtr.ReleaseLease(ctx, c1.LeaseID)
	_ = rtr.ReleaseLease(ctx, c2.LeaseID)
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Nodes[nodeA.NodeID].Models[0].ActiveSlots = 1
		tx.Nodes[nodeB.NodeID].Models[0].ActiveSlots = 1
		return nil
	})
	// Sync active slots via heartbeat on A & B so store.Tx reflects busy tier 2
	nodeA.SendFrame("heartbeat", nil, map[string]any{
		"active_leases": []string{},
		"hardware":      types.Hardware{Platform: "linux", Arch: "x86_64", Backend: "cpu", RAMBytes: 1024},
		"models":        []types.NodeModel{{ModelID: modelID, State: "loaded", ActiveSlots: 1, MaxSlots: 2, UpdatedAt: now.UTC().Format(time.RFC3339)}},
	}, nil)
	nodeB.SendFrame("heartbeat", nil, map[string]any{
		"active_leases": []string{},
		"hardware":      types.Hardware{Platform: "linux", Arch: "x86_64", Backend: "cpu", RAMBytes: 1024},
		"models":        []types.NodeModel{{ModelID: modelID, State: "loaded", ActiveSlots: 1, MaxSlots: 2, UpdatedAt: now.UTC().Format(time.RFC3339)}},
	}, nil)
	time.Sleep(50 * time.Millisecond)

	c3, err := rtr.RouteAndClaim(ctx, router.RouteRequest{ModelID: modelID, RequestID: uuid.NewString(), LeaseTTL: time.Minute})
	if err != nil {
		t.Fatalf("RouteAndClaim 3 failed: %v", err)
	}
	if c3.NodeID != nodeC.NodeID || c3.Tier != 2 {
		t.Fatalf("expected Tier 2 nodeC %s, got node=%s tier=%d", nodeC.NodeID, c3.NodeID, c3.Tier)
	}
	_ = rtr.ReleaseLease(ctx, c3.LeaseID)
}

func TestEquivalentBinRandomizationSpread(t *testing.T) {
	st, _, rtr, ts, authCfg := setupRouterHarness(t, "", nil)
	rtr.DeterministicTieBreak = false
	modelID := "cordova-chat-small-v1"
	now := st.Now()

	n1 := seedAndConnectNode(t, st, authCfg, ts, uuid.NewString(), 80, 100, []types.NodeModel{
		{ModelID: modelID, State: "loaded", ActiveSlots: 0, MaxSlots: 4, UpdatedAt: now.UTC().Format(time.RFC3339)},
	}, nil)
	n2 := seedAndConnectNode(t, st, authCfg, ts, uuid.NewString(), 79, 120, []types.NodeModel{
		{ModelID: modelID, State: "loaded", ActiveSlots: 0, MaxSlots: 4, UpdatedAt: now.UTC().Format(time.RFC3339)},
	}, nil)

	counts := map[string]int{}
	ctx := context.Background()
	for i := 0; i < 40; i++ {
		c, err := rtr.RouteAndClaim(ctx, router.RouteRequest{ModelID: modelID, RequestID: uuid.NewString(), LeaseTTL: time.Minute})
		if err != nil {
			t.Fatalf("round %d claim failed: %v", i, err)
		}
		counts[c.NodeID]++
		_ = rtr.ReleaseLease(ctx, c.LeaseID)
	}
	if counts[n1.NodeID] < 5 || counts[n2.NodeID] < 5 {
		t.Fatalf("expected both equivalent-bin nodes to share traffic, got counts=%v", counts)
	}
}

func TestTier3OnDiskQueryLoadAndRollbackOnTimeout(t *testing.T) {
	st, _, rtr, ts, authCfg := setupRouterHarness(t, "", nil)
	rtr.DeterministicTieBreak = true
	rtr.LoadTimeout = 150 * time.Millisecond
	modelID := "cordova-chat-small-v1"
	now := st.Now()

	// Node Slow fails/times out on model.load -> router must release load lease and fall back to Node Good
	_ = seedAndConnectNode(t, st, authCfg, ts, uuid.NewString(), 90, 50, []types.NodeModel{
		{ModelID: modelID, State: "on_disk", ActiveSlots: 0, MaxSlots: 2, UpdatedAt: now.UTC().Format(time.RFC3339)},
	}, func(n *testFakeNode, env ws.Envelope) {
		switch env.Type {
		case "model.query":
			n.SendFrame("model.state", env.RequestID, map[string]any{
				"model_id":        modelID,
				"state":           "on_disk",
				"artifact_sha256": nil,
				"active_slots":    0,
				"max_slots":       2,
				"reason_code":     nil,
			}, nil)
		case "model.load":
			// Deliberately do not respond -> triggers LoadTimeout
		}
	})

	nodeGood := seedAndConnectNode(t, st, authCfg, ts, uuid.NewString(), 70, 50, []types.NodeModel{
		{ModelID: modelID, State: "on_disk", ActiveSlots: 0, MaxSlots: 2, UpdatedAt: now.UTC().Format(time.RFC3339)},
	}, func(n *testFakeNode, env ws.Envelope) {
		switch env.Type {
		case "model.query":
			n.SendFrame("model.state", env.RequestID, map[string]any{
				"model_id":        modelID,
				"state":           "on_disk",
				"artifact_sha256": nil,
				"active_slots":    0,
				"max_slots":       2,
				"reason_code":     nil,
			}, nil)
		case "model.load":
			cmdID, _ := jsonStringField(env.Payload, "command_id")
			n.SendFrame("model.accepted", env.RequestID, map[string]any{
				"model_id": modelID, "command_id": cmdID, "operation": "load",
			}, nil)
			n.SendFrame("model.ready", env.RequestID, map[string]any{
				"model_id":                modelID,
				"command_id":              cmdID,
				"artifact_sha256":         strings.Repeat("a", 64),
				"tokenizer_sha256":        strings.Repeat("b", 64),
				"template_sha256":         strings.Repeat("c", 64),
				"max_slots":               2,
				"verified_capacity_bytes": 1024,
			}, nil)
		}
	})

	ctx := context.Background()
	c, err := rtr.RouteAndClaim(ctx, router.RouteRequest{ModelID: modelID, RequestID: uuid.NewString(), LeaseTTL: time.Minute})
	if err != nil {
		t.Fatalf("Tier 3 fallback RouteAndClaim failed: %v", err)
	}
	if c.NodeID != nodeGood.NodeID || c.Tier != 3 {
		t.Fatalf("expected Tier 3 nodeGood %s, got node=%s tier=%d", nodeGood.NodeID, c.NodeID, c.Tier)
	}
	_ = rtr.ReleaseLease(ctx, c.LeaseID)
}

func TestTier3RejectsUnverifiedLoadedQueryWithoutModelReady(t *testing.T) {
	st, hub, rtr, ts, authCfg := setupRouterHarness(t, "", nil)
	rtr.DeterministicTieBreak = true
	rtr.LoadTimeout = 150 * time.Millisecond
	modelID := "cordova-chat-small-v1"
	now := st.Now()

	var loadCalled atomic.Bool
	node := seedAndConnectNode(t, st, authCfg, ts, uuid.NewString(), 90, 50, []types.NodeModel{
		{ModelID: modelID, State: "on_disk", ActiveSlots: 0, MaxSlots: 2, UpdatedAt: now.UTC().Format(time.RFC3339)},
	}, func(n *testFakeNode, env ws.Envelope) {
		switch env.Type {
		case "model.query":
			// Claim "loaded" without having sent model.ready in this session!
			n.SendFrame("model.state", env.RequestID, map[string]any{
				"model_id":        modelID,
				"state":           "loaded",
				"artifact_sha256": nil,
				"active_slots":    0,
				"max_slots":       2,
				"reason_code":     nil,
			}, nil)
		case "model.load":
			loadCalled.Store(true)
			cmdID, _ := jsonStringField(env.Payload, "command_id")
			n.SendFrame("model.ready", env.RequestID, map[string]any{
				"model_id":                modelID,
				"command_id":              cmdID,
				"artifact_sha256":         strings.Repeat("a", 64),
				"tokenizer_sha256":        strings.Repeat("b", 64),
				"template_sha256":         strings.Repeat("c", 64),
				"max_slots":               2,
				"verified_capacity_bytes": 1024,
			}, nil)
		}
	})

	if hub.IsModelVerifiedInSession(node.NodeID, "", modelID) {
		t.Fatal("model must not be verified prior to model.ready")
	}
	c, err := rtr.RouteAndClaim(context.Background(), router.RouteRequest{ModelID: modelID, RequestID: uuid.NewString(), LeaseTTL: time.Minute})
	if err == nil || c != nil {
		t.Fatalf("expected unverified loaded model.query to be rejected (not claimed), got c=%+v err=%v", c, err)
	}
	if loadCalled.Load() {
		t.Fatal("unverified loaded model.query must not bypass model.ready check")
	}
	if hub.IsModelVerifiedInSession(node.NodeID, "", modelID) {
		t.Fatal("model must remain unverified after rejected model.state loaded")
	}
}

func TestTier4BackgroundDownloadDedupAndTier5NoCapacityHTTP(t *testing.T) {
	st, _, rtr, ts, authCfg := setupRouterHarness(t, "", nil)
	rtr.DownloadCooldown = 30 * time.Second
	modelID := "cordova-chat-small-v1"
	now := st.Now()

	// Create API user + key for real /v1/chat/completions HTTP status verification
	accID := uuid.NewString()
	rawSecret, _ := auth.RandomHex(32)
	apiSecret := "cvk_" + rawSecret
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts[accID] = &store.Account{ID: accID, Username: "router-http-user", CreatedAt: now}
		kid := uuid.NewString()
		vh := authCfg.HashWithPepper(apiSecret)
		tx.KeyHashIndex[vh] = kid
		tx.APIKeys[kid] = &store.APIKeyRecord{
			ID:           kid,
			AccountID:    accID,
			Name:         "test",
			Prefix:       apiSecret[:12],
			VerifierHash: vh,
			Permissions:  []string{"chat:write"},
			ModelIDs:     []string{modelID},
			CreatedAt:    now,
		}
		return nil
	})

	callChat := func() (*http.Response, contracts.ErrorResponse) {
		body, _ := json.Marshal(map[string]any{
			"model":    modelID,
			"messages": []map[string]string{{"role": "user", "content": "hi"}},
		})
		req, _ := http.NewRequest("POST", ts.URL+"/v1/chat/completions", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+apiSecret)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("chat http err: %v", err)
		}
		defer resp.Body.Close()
		var er contracts.ErrorResponse
		_ = json.NewDecoder(resp.Body).Decode(&er)
		return resp, er
	}

	// Tier 5: no nodes connected -> HTTP 503 no_capacity, Retry-After: 2, 0 usage rows
	resp5, err5 := callChat()
	if resp5.StatusCode != http.StatusServiceUnavailable || err5.Error.Code != contracts.ErrCodeNoCapacity || resp5.Header.Get("Retry-After") != "2" {
		t.Fatalf("expected 503 no_capacity Retry-After=2, got status=%d code=%s ra=%q", resp5.StatusCode, err5.Error.Code, resp5.Header.Get("Retry-After"))
	}

	// Tier 4: node connected with model absent -> 503 model_warming Retry-After: 10 + max 1 model.download within cooldown
	nAbsent := seedAndConnectNode(t, st, authCfg, ts, uuid.NewString(), 80, 50, []types.NodeModel{
		{ModelID: modelID, State: "absent", ActiveSlots: 0, MaxSlots: 0, UpdatedAt: now.UTC().Format(time.RFC3339)},
	}, nil)

	resp4a, err4a := callChat()
	resp4b, err4b := callChat()
	if resp4a.StatusCode != http.StatusServiceUnavailable || err4a.Error.Code != contracts.ErrCodeModelWarming || resp4a.Header.Get("Retry-After") != "10" {
		t.Fatalf("expected 503 model_warming Retry-After=10, got status=%d code=%s ra=%q", resp4a.StatusCode, err4a.Error.Code, resp4a.Header.Get("Retry-After"))
	}
	if resp4b.StatusCode != http.StatusServiceUnavailable || err4b.Error.Code != contracts.ErrCodeModelWarming {
		t.Fatalf("expected second 503 model_warming, got status=%d code=%s", resp4b.StatusCode, err4b.Error.Code)
	}
	time.Sleep(80 * time.Millisecond)
	if cnt := nAbsent.DownloadCnt.Load(); cnt != 1 {
		t.Fatalf("expected exactly 1 deduplicated model.download command within cooldown, got %d", cnt)
	}

	// Confirm zero orphaned usage rows created for 503 responses
	_ = st.WithReadLock(func(tx *store.Tx) error {
		if len(tx.Usage) != 0 {
			t.Fatalf("expected 0 usage rows on 503 rejections, got %d", len(tx.Usage))
		}
		return nil
	})
}

func runConcurrentSlotRaceAndReaperSuite(t *testing.T, useRedis bool) {
	nowVal := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	clk := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return nowVal
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		nowVal = nowVal.Add(d)
		nowMu.Unlock()
	}

	prefix := ""
	if useRedis {
		prefix = fmt.Sprintf("cv:test:rtr:%d:", time.Now().UnixNano())
	}
	st, _, rtr, ts, authCfg := setupRouterHarness(t, prefix, clk)
	modelID := "cordova-chat-small-v1"

	node := seedAndConnectNode(t, st, authCfg, ts, uuid.NewString(), 80, 50, []types.NodeModel{
		{ModelID: modelID, State: "loaded", ActiveSlots: 0, MaxSlots: 2, UpdatedAt: clk().UTC().Format(time.RFC3339)},
	}, nil)

	const workers = 20
	var okCount atomic.Int32
	var claimedLeases sync.Mutex
	var leaseIDs []string
	var wg sync.WaitGroup
	startGate := make(chan struct{})

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startGate
			c, err := rtr.RouteAndClaim(context.Background(), router.RouteRequest{
				ModelID:   modelID,
				RequestID: uuid.NewString(),
				LeaseTTL:  5 * time.Second,
			})
			if err == nil {
				okCount.Add(1)
				claimedLeases.Lock()
				leaseIDs = append(leaseIDs, c.LeaseID)
				claimedLeases.Unlock()
			}
		}()
	}
	close(startGate)
	wg.Wait()

	if got := okCount.Load(); got != 2 {
		t.Fatalf("expected strictly 2 claimed leases out of %d racers (max_slots=2), got %d", workers, got)
	}

	// Idempotent double release does not underflow slots
	for _, lid := range leaseIDs {
		if err := rtr.ReleaseLease(context.Background(), lid); err != nil {
			t.Fatalf("release1: %v", err)
		}
		if err := rtr.ReleaseLease(context.Background(), lid); err != nil {
			t.Fatalf("release2: %v", err)
		}
	}

	// Reclaim both slots cleanly to verify no negative underflow (2 consecutive claims succeed, 3rd fails)
	var held []*router.ClaimedRoute
	for i := 0; i < 2; i++ {
		c, err := rtr.RouteAndClaim(context.Background(), router.RouteRequest{
			ModelID:   modelID,
			RequestID: uuid.NewString(),
			LeaseTTL:  2 * time.Second,
		})
		if err != nil {
			t.Fatalf("post-release claim %d failed: %v", i, err)
		}
		held = append(held, c)
	}
	if _, err := rtr.RouteAndClaim(context.Background(), router.RouteRequest{
		ModelID:   modelID,
		RequestID: uuid.NewString(),
		LeaseTTL:  2 * time.Second,
	}); !errors.Is(err, router.ErrNoCapacity) {
		t.Fatalf("expected ErrNoCapacity on 3rd slot, got %v", err)
	}

	// Advance clock past TTL and run idempotent ReapOnce -> frees slots & sends inference.cancel
	advance(3 * time.Second)
	reaped, err := rtr.ReapOnce(context.Background())
	if err != nil {
		t.Fatalf("ReapOnce: %v", err)
	}
	if len(reaped) != 2 {
		t.Fatalf("expected 2 reaped leases, got %d (%+v)", len(reaped), reaped)
	}
	// Second ReapOnce is idempotent (0)
	reaped2, err := rtr.ReapOnce(context.Background())
	if err != nil || len(reaped2) != 0 {
		t.Fatalf("expected idempotent 0 reaped on repeat, got len=%d err=%v", len(reaped2), err)
	}

	// Verify node received inference.cancel frames and slots are claimable again
	time.Sleep(80 * time.Millisecond)
	if node.CancelCount.Load() < 2 {
		t.Fatalf("expected >= 2 inference.cancel notifications from reaper, got %d", node.CancelCount.Load())
	}
	_ = held
	cAfter, err := rtr.RouteAndClaim(context.Background(), router.RouteRequest{
		ModelID:   modelID,
		RequestID: uuid.NewString(),
		LeaseTTL:  5 * time.Second,
	})
	if err != nil {
		t.Fatalf("claim after reaper failed: %v", err)
	}
	_ = rtr.ReleaseLease(context.Background(), cAfter.LeaseID)
}

func TestConcurrentSlotRaceAndReaperMemory(t *testing.T) {
	runConcurrentSlotRaceAndReaperSuite(t, false)
}

func TestConcurrentSlotRaceAndReaperRedisLua(t *testing.T) {
	if os.Getenv("REDIS_ADDR") == "" {
		t.Skip("REDIS_ADDR not set; run via make test-node-routing")
	}
	runConcurrentSlotRaceAndReaperSuite(t, true)
}

func jsonStringField(raw json.RawMessage, field string) (string, bool) {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return "", false
	}
	v, ok := m[field].(string)
	return v, ok
}

func TestEmptyModelNodeRejectedByDefault(t *testing.T) {
	st, _, rtr, ts, authCfg := setupRouterHarness(t, "", nil)
	_ = seedAndConnectNode(t, st, authCfg, ts, uuid.NewString(), 99, 10, nil, nil)
	if _, err := rtr.RouteAndClaim(context.Background(), router.RouteRequest{
		ModelID:   "cordova-chat-small-v1",
		RequestID: uuid.NewString(),
		LeaseTTL:  time.Minute,
	}); !errors.Is(err, router.ErrNoCapacity) {
		t.Fatalf("expected empty-model node to be rejected with ErrNoCapacity by default, got %v", err)
	}
}

func TestRouteAndClaimEnforcesHeartbeatAndBenchmarkFreshness(t *testing.T) {
	nowVal := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	clk := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return nowVal
	}
	st, _, rtr, ts, authCfg := setupRouterHarness(t, "", clk)
	modelID := "cordova-chat-small-v1"
	n := seedAndConnectNode(t, st, authCfg, ts, uuid.NewString(), 80, 20, []types.NodeModel{
		{ModelID: modelID, State: "loaded", ActiveSlots: 0, MaxSlots: 2, UpdatedAt: nowVal.Format(time.RFC3339)},
	}, nil)

	// 1. Stale heartbeat (>45s old) must be rejected.
	staleHB := nowVal.Add(-46 * time.Second)
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Nodes[n.NodeID].LastSeenAt = &staleHB
		return nil
	})
	if _, err := rtr.RouteAndClaim(context.Background(), router.RouteRequest{
		ModelID: modelID, RequestID: uuid.NewString(), LeaseTTL: time.Minute,
	}); !errors.Is(err, router.ErrNoCapacity) {
		t.Fatalf("expected stale-heartbeat node rejected with ErrNoCapacity, got %v", err)
	}

	// 2. Fresh heartbeat + stale benchmark (>24h old) or nil benchmark must be rejected.
	freshHB := nowVal.Add(-10 * time.Second)
	staleBench := nowVal.Add(-25 * time.Hour)
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Nodes[n.NodeID].LastSeenAt = &freshHB
		tx.Nodes[n.NodeID].LastBenchmarkAt = &staleBench
		return nil
	})
	if _, err := rtr.RouteAndClaim(context.Background(), router.RouteRequest{
		ModelID: modelID, RequestID: uuid.NewString(), LeaseTTL: time.Minute,
	}); !errors.Is(err, router.ErrNoCapacity) {
		t.Fatalf("expected stale-benchmark node rejected with ErrNoCapacity, got %v", err)
	}
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Nodes[n.NodeID].LastBenchmarkAt = nil
		return nil
	})
	if _, err := rtr.RouteAndClaim(context.Background(), router.RouteRequest{
		ModelID: modelID, RequestID: uuid.NewString(), LeaseTTL: time.Minute,
	}); !errors.Is(err, router.ErrNoCapacity) {
		t.Fatalf("expected unbenchmarked node rejected with ErrNoCapacity, got %v", err)
	}

	// 3. Fresh heartbeat (<45s) + fresh benchmark (<24h) routes successfully; ClaimNodeLease targets exact node.
	freshBench := nowVal.Add(-1 * time.Hour)
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Nodes[n.NodeID].LastBenchmarkAt = &freshBench
		return nil
	})
	c, err := rtr.ClaimNodeLease(context.Background(), n.NodeID, router.RouteRequest{
		ModelID: modelID, RequestID: uuid.NewString(), LeaseTTL: time.Minute,
	})
	if err != nil || c == nil || c.NodeID != n.NodeID {
		t.Fatalf("expected ClaimNodeLease to succeed for %s, got c=%+v err=%v", n.NodeID, c, err)
	}
	_ = rtr.ReleaseLease(context.Background(), c.LeaseID)
}
