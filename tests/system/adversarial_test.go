package system_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestAdversarialThreatMatrix(t *testing.T) {
	if os.Getenv("RUN_ADVERSARIAL") == "" {
		t.Skip("set RUN_ADVERSARIAL=1 via scripts/test-adversarial.sh")
	}

	root := repoRoot(t)
	tmpDir := t.TempDir()
	staticDir := filepath.Join(tmpDir, "static")
	_ = os.MkdirAll(staticDir, 0755)
	_ = os.WriteFile(filepath.Join(staticDir, "index.html"), []byte("<!doctype html><html><body>Cordova</body></html>"), 0644)

	port := freePort(t)
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	srvProc := startBinary(t, filepath.Join(root, "server", "bin", "cordova-server"), []string{
		fmt.Sprintf("ADDR=127.0.0.1:%d", port),
		"SNAP_PATH=" + filepath.Join(tmpDir, "adv.json"),
		"DEV_MODE=1",
		"DEV_INSECURE_COOKIES=1",
		"STATIC_DIR=" + staticDir,
	})
	waitHealthy(t, baseURL, srvProc)

	u1, key1 := registerUserAndKey(t, baseURL, "adv_alice", "500000000000")
	u2, key2 := registerUserAndKey(t, baseURL, "adv_bob", "500000000000")

	key2ID, _ := u2.createKey(t, "bob-private-key")
	node1ID, _, node1Conn := enrollAndConnectNode(t, u1, baseURL, "alice-node", func(ctx context.Context, send func(string, *string, any, map[string]any), reqID *string, attemptID, leaseID string) {
		send("inference.accepted", reqID, map[string]any{"attempt_id": attemptID, "lease_id": leaseID}, nil)
		// T01: adversarial node attempts to grossly inflate claimed_output_tokens
		send("inference.delta", reqID, map[string]any{"attempt_id": attemptID, "lease_id": leaseID, "chunk_index": 0, "text": "ok"}, nil)
		send("inference.complete", reqID, map[string]any{
			"attempt_id": attemptID, "lease_id": leaseID, "finish_reason": "stop",
			"last_chunk_index":     0,
			"claimed_input_tokens": 5, "claimed_output_tokens": 99999,
		}, nil)
	})

	// T05: Cross-account IDOR checks (Alice cannot read/mutate Bob's keys or nodes, nor mutate without CSRF)
	reqIDOR, _ := http.NewRequest(http.MethodDelete, baseURL+"/api/keys/"+key2ID, nil)
	reqIDOR.Header.Set("X-CSRF-Token", u1.csrf)
	reqIDOR.Header.Set("Origin", baseURL)
	respIDOR, err := u1.http.Do(reqIDOR)
	if err != nil {
		t.Fatalf("T05 cross-account key delete request error: %v", err)
	}
	_ = respIDOR.Body.Close()
	if respIDOR.StatusCode != http.StatusNotFound && respIDOR.StatusCode != http.StatusForbidden {
		t.Fatalf("T05 cross-account key delete must fail 403/404, got %d", respIDOR.StatusCode)
	}
	reqNodeIDOR, _ := http.NewRequest(http.MethodGet, baseURL+"/api/nodes/"+node1ID, nil)
	respNodeIDOR, err := u2.http.Do(reqNodeIDOR)
	if err != nil {
		t.Fatalf("T05 cross-account GET node request error: %v", err)
	}
	_ = respNodeIDOR.Body.Close()
	if respNodeIDOR.StatusCode != http.StatusNotFound && respNodeIDOR.StatusCode != http.StatusForbidden {
		t.Fatalf("T05 cross-account GET node must fail 403/404, got %d", respNodeIDOR.StatusCode)
	}
	// Missing CSRF on mutation -> 403
	reqBadCSRF, _ := http.NewRequest(http.MethodPost, baseURL+"/api/live-ticket", bytes.NewReader([]byte(`{}`)))
	reqBadCSRF.Header.Set("Content-Type", "application/json")
	respBadCSRF, err := u1.http.Do(reqBadCSRF)
	if err != nil {
		t.Fatalf("T05 missing CSRF request error: %v", err)
	}
	_ = respBadCSRF.Body.Close()
	if respBadCSRF.StatusCode != http.StatusForbidden {
		t.Fatalf("T05 missing CSRF must return 403, got %d", respBadCSRF.StatusCode)
	}
	// Unauthenticated private endpoint -> 401
	respUnauth, err := http.Get(baseURL + "/api/billing/balance")
	if err != nil {
		t.Fatalf("T06 unauthenticated balance request error: %v", err)
	}
	_ = respUnauth.Body.Close()
	if respUnauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("T06 unauthenticated balance must return 401, got %d", respUnauth.StatusCode)
	}

	// T07: Duplicate JSON keys, unknown fields, and >1 MiB body rejected cleanly
	doBadChat := func(rawBody []byte, wantStatus int) {
		req, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/chat/completions", bytes.NewReader(rawBody))
		req.Header.Set("Authorization", "Bearer "+key1)
		req.Header.Set("Content-Type", "application/json")
		resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != wantStatus {
			t.Fatalf("expected status %d for %s..., got %d", wantStatus, string(rawBody[:min(40, len(rawBody))]), resp.StatusCode)
		}
	}
	doBadChat([]byte(`{"model":"cordova-chat-small-v1","model":"cordova-chat-small-v1","messages":[{"role":"user","content":"hi"}]}`), http.StatusBadRequest)
	doBadChat([]byte(`{"model":"cordova-chat-small-v1","bogus":true,"messages":[{"role":"user","content":"hi"}]}`), http.StatusBadRequest)
	oversized := bytes.Repeat([]byte("A"), (1<<20)+512)
	doBadChat(append([]byte(`{"model":"cordova-chat-small-v1","messages":[{"role":"user","content":"`), append(oversized, []byte(`"}]}`)...)...), http.StatusRequestEntityTooLarge)

	// T06: Replay already-consumed node access token JTI on WS must fail 401; invalid C4 ticket must be rejected
	reusedTok, _ := node1Conn.accessTok.Load().(string)
	wsNodeURL := "ws" + strings.TrimPrefix(baseURL, "http") + "/api/node/ws"
	replayConn, replayResp, replayErr := websocket.Dial(context.Background(), wsNodeURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + reusedTok}},
	})
	if replayErr == nil {
		_ = replayConn.Close(websocket.StatusNormalClosure, "")
		t.Fatal("T06 replayed node JTI JWT must be rejected")
	}
	if replayResp != nil && replayResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("T06 expected 401 on replayed node JTI, got %d", replayResp.StatusCode)
	}

	wsLiveURL := "ws" + strings.TrimPrefix(baseURL, "http") + "/api/live"
	wsLive, liveResp, err := websocket.Dial(context.Background(), wsLiveURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": []string{baseURL}},
	})
	if err == nil {
		_ = wsLive.Close(websocket.StatusNormalClosure, "")
		t.Fatal("T06 unauthenticated /api/live handshake must be rejected with 401")
	}
	if liveResp == nil || liveResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("T06 expected 401 on unauthenticated /api/live, got resp=%v err=%v", liveResp, err)
	}
	// Even with a valid authenticated dashboard session + Origin, an invalid/forged live.auth ticket must fail unauthenticated.
	wsAuthLive, _, err := websocket.Dial(context.Background(), wsLiveURL, &websocket.DialOptions{
		HTTPClient: u1.http,
		HTTPHeader: http.Header{"Origin": []string{baseURL}},
	})
	if err != nil {
		t.Fatalf("expected authenticated /api/live dial to succeed before live.auth, got %v", err)
	}
	ctxLive, cancelLive := context.WithTimeout(context.Background(), 2*time.Second)
	_ = wsAuthLive.Write(ctxLive, websocket.MessageText, []byte(`{"v":1,"type":"live.auth","message_id":"m1","seq":1,"sent_at":"2026-12-14T12:00:00Z","payload":{"ticket":"invalid-forged-ticket"}}`))
	_, msg, _ := wsAuthLive.Read(ctxLive)
	cancelLive()
	_ = wsAuthLive.Close(websocket.StatusNormalClosure, "")
	if !strings.Contains(string(msg), "unauthenticated") {
		t.Fatalf("expected C4 unauthenticated error on invalid live ticket, got %s", string(msg))
	}

	// T01: Adversarial node claim inflation triggers T01 quarantine cleanly on completion
	code, body, _ := doChatCompletion(t, baseURL, key1, false, "short prompt")
	if code != http.StatusOK {
		t.Fatalf("expected completion 200 before checking T01 quarantine, got %d body=%s", code, body)
	}
	var nView struct {
		Status string `json:"status"`
		Rank   *int   `json:"rank"`
	}
	quarantined := false
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		nResp, err := u1.http.Get(baseURL + "/api/nodes/" + node1ID)
		if err != nil {
			t.Fatal(err)
		}
		nView.Status = ""
		nView.Rank = nil
		_ = json.NewDecoder(nResp.Body).Decode(&nView)
		_ = nResp.Body.Close()
		if nView.Status == "quarantined" && nView.Rank != nil && *nView.Rank == 0 {
			quarantined = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !quarantined {
		t.Fatalf("T01 expected node %s to transition to quarantined with rank 0, got status=%q rank=%v", node1ID, nView.Status, nView.Rank)
	}

	// T14: Concurrency cap (>2 simultaneous streams per API key) returns 429
	// Connect two slow nodes (each capped to MaxSlots=1 before benchmark) so 2 concurrent requests hold 2 slots.
	slowHandler := func(ctx context.Context, send func(string, *string, any, map[string]any), reqID *string, attemptID, leaseID string) {
		send("inference.accepted", reqID, map[string]any{"attempt_id": attemptID, "lease_id": leaseID}, nil)
		time.Sleep(700 * time.Millisecond)
		send("inference.delta", reqID, map[string]any{"attempt_id": attemptID, "lease_id": leaseID, "chunk_index": 0, "text": "done"}, nil)
		send("inference.complete", reqID, map[string]any{
			"attempt_id": attemptID, "lease_id": leaseID, "finish_reason": "stop",
			"last_chunk_index":     0,
			"claimed_input_tokens": 5, "claimed_output_tokens": 1,
		}, nil)
	}
	enrollAndConnectNode(t, u1, baseURL, "slow-node-1", slowHandler)
	enrollAndConnectNode(t, u1, baseURL, "slow-node-2", slowHandler)
	doneCh := make(chan struct{}, 2)
	for i := 0; i < 2; i++ {
		go func() {
			defer func() { doneCh <- struct{}{} }()
			_, _, _ = doChatCompletion(t, baseURL, key2, true, "hold slot")
		}()
	}
	time.Sleep(150 * time.Millisecond)
	capCode, _, _ := doChatCompletion(t, baseURL, key2, false, "3rd concurrent should hit cap")
	if capCode != http.StatusTooManyRequests {
		t.Fatalf("T14 expected HTTP 429 on 3rd concurrent request for key2, got %d", capCode)
	}
	<-doneCh
	<-doneCh

	// Revoked API key must immediately return 401
	kRevID, kRevSecret := u1.createKey(t, "to-revoke")
	delReq, _ := http.NewRequest(http.MethodDelete, baseURL+"/api/keys/"+kRevID, nil)
	delReq.Header.Set("X-CSRF-Token", u1.csrf)
	delReq.Header.Set("Origin", baseURL)
	delResp, err := u1.http.Do(delReq)
	if err != nil {
		t.Fatalf("delete key request error: %v", err)
	}
	_ = delResp.Body.Close()
	revCode, _, _ := doChatCompletion(t, baseURL, kRevSecret, false, "after revoke")
	if revCode != http.StatusUnauthorized {
		t.Fatalf("expected revoked key 401, got %d", revCode)
	}
}
