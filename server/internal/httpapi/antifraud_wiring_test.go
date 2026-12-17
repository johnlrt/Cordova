package httpapi_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/johnlrt/deliciouscow/server/internal/antifraud"
	"github.com/johnlrt/deliciouscow/server/internal/auth"
	"github.com/johnlrt/deliciouscow/server/internal/events"
	"github.com/johnlrt/deliciouscow/server/internal/httpapi"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/tokenizer"
	"github.com/johnlrt/deliciouscow/server/internal/wallet"
	"github.com/johnlrt/deliciouscow/server/internal/ws"
)

type recordingBus struct {
	mu     sync.Mutex
	events []events.EventEnvelope
}

func (b *recordingBus) Publish(_ context.Context, _, _ string, payload any) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if env, ok := payload.(events.EventEnvelope); ok {
		b.events = append(b.events, env)
	}
	return nil
}

func (b *recordingBus) Close() {}

func serveMockNodeCompletions(t *testing.T, conn *websocket.Conn, sid *string, text string) {
	t.Helper()
	go func() {
		var outSeq uint32 = 2
		for {
			_, raw, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			var msg ws.Envelope
			if json.Unmarshal(raw, &msg) != nil {
				return
			}
			if msg.Type == "inference.start" {
				var p struct {
					AttemptID string `json:"attempt_id"`
					LeaseID   string `json:"lease_id"`
				}
				_ = json.Unmarshal(msg.Payload, &p)
				outSeq++
				sendNodeWS(t, conn, outSeq, sid, msg.RequestID, "inference.accepted", map[string]any{
					"attempt_id": p.AttemptID, "lease_id": p.LeaseID,
				}, nil)
				outSeq++
				sendNodeWS(t, conn, outSeq, sid, msg.RequestID, "inference.delta", map[string]any{
					"attempt_id": p.AttemptID, "lease_id": p.LeaseID, "chunk_index": 0, "text": text,
				}, nil)
				time.Sleep(20 * time.Millisecond)
				outSeq++
				sendNodeWS(t, conn, outSeq, sid, msg.RequestID, "inference.complete", map[string]any{
					"attempt_id": p.AttemptID, "lease_id": p.LeaseID, "last_chunk_index": 0, "finish_reason": "stop", "claimed_input_tokens": 4, "claimed_output_tokens": 25,
				}, nil)
			}
		}
	}()
}

func TestThroughputAnomalyAndShadowSamplerWiring(t *testing.T) {
	st, err := store.NewMemoryStore("", nil)
	if err != nil {
		t.Fatal(err)
	}
	authCfg, err := auth.NewConfig("test-pepper-0123456789abcdef0123456789", true)
	if err != nil {
		t.Fatal(err)
	}
	cat := tokenizer.DefaultCatalog()
	recBus := &recordingBus{}
	hub := ws.NewHub(st, authCfg, cat, recBus)
	srv := httpapi.NewServer(st, authCfg, verifiedTestTokenizer{}, wallet.NewMockWallet("stagenet"), hub, cat, true, "")
	srv.ShadowSampler = antifraud.NewShadowSampler(1.0)
	srv.ShadowSampler.Metrics = srv.Metrics
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	// Register primary node owner (alice), foreign node owner (bob), and separate caller (charlie)
	// so router ExcludeOwners[caller] does not exclude nodeA.
	aliceJar, _ := cookiejar.New(nil)
	aliceClient := &http.Client{Jar: aliceJar}
	aliceReg, _, _ := registerAndKey(t, ts, aliceClient, "aliceaf", "100000000000")
	nodeA, wsA, sidA := enrollAndConnectNode(t, ts, aliceClient, aliceReg.CSRFToken, "node-a", "a")
	defer wsA.Close(websocket.StatusNormalClosure, "")
	serveMockNodeCompletions(t, wsA, sidA, "one two three four five six seven eight nine ten eleven twelve thirteen fourteen fifteen sixteen seventeen eighteen nineteen twenty twentyone twentytwo twentythree twentyfour twentyfive")

	bobJar, _ := cookiejar.New(nil)
	bobClient := &http.Client{Jar: bobJar}
	bobReg, _, _ := registerAndKey(t, ts, bobClient, "bobaf", "100000000000")
	nodeB, wsB, sidB := enrollAndConnectNode(t, ts, bobClient, bobReg.CSRFToken, "node-b", "b")
	defer wsB.Close(websocket.StatusNormalClosure, "")
	serveMockNodeCompletions(t, wsB, sidB, "shadow foreign response words here for count")

	charlieJar, _ := cookiejar.New(nil)
	charlieClient := &http.Client{Jar: charlieJar}
	charlieReg, _, keySecret := registerAndKey(t, ts, charlieClient, "charlieaf", "100000000000")

	// Set distinct ranks so nodeA is deterministically picked primary, and low ThroughputTPS on nodeA
	// so fast response triggers T03 SignalT03InflatedTPS.
	_ = srv.Store.WithLock(func(tx *store.Tx) error {
		tx.Accounts[charlieReg.Account.ID].AvailablePiconero = 50_000_000_000
		lowTPS := 0.001
		rankA := 95
		rankB := 50
		tx.Nodes[nodeA].Rank = &rankA
		tx.Nodes[nodeA].RankScore = 95
		tx.Nodes[nodeA].ThroughputTPS = &lowTPS
		tx.Nodes[nodeB].Rank = &rankB
		tx.Nodes[nodeB].RankScore = 50
		return nil
	})

	resp := postJSON(t, &http.Client{}, ts.URL+"/v1/chat/completions", "", keySecret, map[string]any{
		"model":    testModelID,
		"messages": []map[string]string{{"role": "user", "content": "hello"}},
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("chat completions status=%d", resp.StatusCode)
	}

	// Wait briefly for async shadow sample goroutine to pay foreign owner and update metrics.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if srv.ShadowSampler.SamplesPaid.Load() >= 1 && srv.Metrics.ShadowSamplesTotal.Load() >= 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if srv.ShadowSampler.SamplesPaid.Load() != 1 || srv.Metrics.ShadowSamplesTotal.Load() != 1 {
		t.Fatalf("expected 1 shadow sample paid & metric incremented, got paid=%d metric=%d",
			srv.ShadowSampler.SamplesPaid.Load(), srv.Metrics.ShadowSamplesTotal.Load())
	}

	// Verify node.request_outcome event recorded throughput_signal = t03_inflated_tps.
	foundSignal := false
	recBus.mu.Lock()
	for _, ev := range recBus.events {
		if ev.EventType == "node.request_outcome" && ev.NodeID != nil && *ev.NodeID == nodeA {
			if sig, ok := ev.Payload["throughput_signal"].(string); ok && sig == antifraud.SignalT03InflatedTPS {
				foundSignal = true
			}
		}
	}
	recBus.mu.Unlock()
	if !foundSignal {
		t.Fatalf("expected node.request_outcome event with throughput_signal=%q", antifraud.SignalT03InflatedTPS)
	}
}
