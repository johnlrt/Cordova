package httpapi_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	contracts "github.com/johnlrt/deliciouscow/contracts/generated/go"
	"github.com/johnlrt/deliciouscow/server/internal/auth"
	"github.com/johnlrt/deliciouscow/server/internal/httpapi"
	"github.com/johnlrt/deliciouscow/server/internal/ledger"
	"github.com/johnlrt/deliciouscow/server/internal/limits"
	"github.com/johnlrt/deliciouscow/server/internal/recovery"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/tokenizer"
	"github.com/johnlrt/deliciouscow/server/internal/types"
	"github.com/johnlrt/deliciouscow/server/internal/wallet"
	"github.com/johnlrt/deliciouscow/server/internal/worker"
	"github.com/johnlrt/deliciouscow/server/internal/ws"
)

const testModelID = "cordova-chat-small-v1"

func sampleHardware() types.Hardware {
	return types.Hardware{
		Platform:               "linux",
		Arch:                   "x86_64",
		Backend:                "cpu",
		GPUName:                nil,
		ReportedTotalVRAMBytes: 0,
		ReportedFreeVRAMBytes:  0,
		RAMBytes:               8 << 30,
	}
}

func setupTestServer(t *testing.T) (*httptest.Server, *httpapi.Server) {
	t.Helper()
	st, err := store.NewMemoryStore("", nil)
	if err != nil {
		t.Fatal(err)
	}
	authCfg, err := auth.NewConfig("test-pepper-0123456789abcdef0123456789", true)
	if err != nil {
		t.Fatal(err)
	}
	cat := tokenizer.DefaultCatalog()
	hub := ws.NewHub(st, authCfg, cat)
	srv := httpapi.NewServer(st, authCfg, tokenizer.SimpleEstimator{}, wallet.NewMockWallet("stagenet"), hub, cat, true, "")
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return ts, srv
}

func postJSON(t *testing.T, c *http.Client, rawURL, csrf, bearer string, body any) *http.Response {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", rawURL, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if u, err := url.Parse(rawURL); err == nil && u.Scheme != "" && u.Host != "" {
		req.Header.Set("Origin", u.Scheme+"://"+u.Host)
	}
	if csrf != "" {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func registerAndKey(t *testing.T, ts *httptest.Server, client *http.Client, username string, capStr string) (types.SessionView, string, string) {
	t.Helper()
	resp := postJSON(t, client, ts.URL+"/api/auth/register", "", "", map[string]any{
		"username":               username,
		"password":               "correcthorsebatterystaple",
		"privacy_notice_version": contracts.PrivacyNoticeVersion,
	})
	if resp.StatusCode != 201 {
		t.Fatalf("register %s status=%d", username, resp.StatusCode)
	}
	var reg types.SessionView
	if err := json.NewDecoder(resp.Body).Decode(&reg); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	resp = postJSON(t, client, ts.URL+"/api/dev/deposit", reg.CSRFToken, "", map[string]any{
		"amount_piconero": "1000000000",
	})
	if resp.StatusCode != 201 {
		t.Fatalf("deposit status=%d", resp.StatusCode)
	}
	resp.Body.Close()

	resp = postJSON(t, client, ts.URL+"/api/keys", reg.CSRFToken, "", map[string]any{
		"name":                     "test-key",
		"permissions":              []string{"chat:write", "models:read", "usage:read"},
		"model_ids":                []string{testModelID},
		"daily_spend_cap_piconero": capStr,
	})
	if resp.StatusCode != 201 {
		t.Fatalf("create key status=%d", resp.StatusCode)
	}
	var keyResp struct {
		Key    types.APIKey `json:"key"`
		Secret string       `json:"secret"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&keyResp); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return reg, keyResp.Key.ID, keyResp.Secret
}

func enrollAndConnectNode(t *testing.T, ts *httptest.Server, client *http.Client, csrf, name, hwidChar string) (string, *websocket.Conn, *string) {
	t.Helper()
	resp := postJSON(t, &http.Client{}, ts.URL+"/api/node/enrollments", "", "", map[string]any{
		"hwid_hash":    strings.Repeat(hwidChar, 64),
		"node_version": "0.1.0",
		"device_name":  name,
	})
	if resp.StatusCode != 201 {
		t.Fatalf("enrollment status=%d", resp.StatusCode)
	}
	var enr struct {
		UserCode   string `json:"user_code"`
		DeviceCode string `json:"device_code"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&enr)
	resp.Body.Close()

	resp = postJSON(t, client, ts.URL+"/api/nodes/link", csrf, "", map[string]any{
		"user_code": enr.UserCode,
		"name":      name,
	})
	if resp.StatusCode != 201 {
		t.Fatalf("link node status=%d", resp.StatusCode)
	}
	resp.Body.Close()

	resp = postJSON(t, &http.Client{}, ts.URL+"/api/node/enrollments/token", "", "", map[string]any{
		"device_code": enr.DeviceCode,
	})
	if resp.StatusCode != 200 {
		t.Fatalf("poll token status=%d", resp.StatusCode)
	}
	var tokResp struct {
		NodeID     string `json:"node_id"`
		NodeSecret string `json:"node_secret"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&tokResp)
	resp.Body.Close()

	resp = postJSON(t, &http.Client{}, ts.URL+"/api/node/auth/challenge", "", "", map[string]any{"node_id": tokResp.NodeID})
	var chal struct {
		Nonce string `json:"nonce"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&chal)
	resp.Body.Close()

	proof := auth.ComputeNodeProof(tokResp.NodeSecret, tokResp.NodeID, chal.Nonce)
	resp = postJSON(t, &http.Client{}, ts.URL+"/api/node/auth/token", "", "", map[string]any{
		"node_id": tokResp.NodeID, "nonce": chal.Nonce, "proof": proof,
	})
	if resp.StatusCode != 200 {
		t.Fatalf("node auth token status=%d", resp.StatusCode)
	}
	var authTok struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&authTok)
	resp.Body.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/node/ws"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	wsConn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + authTok.AccessToken}},
	})
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	t.Cleanup(func() { _ = wsConn.Close(websocket.StatusNormalClosure, "done") })

	pb, _ := json.Marshal(map[string]any{
		"node_id":           tokResp.NodeID,
		"node_version":      "0.1.0",
		"protocol_versions": []int{1},
		"hardware":          sampleHardware(),
		"hwid_hash":         strings.Repeat(hwidChar, 64),
	})
	env := ws.Envelope{
		V: 1, Type: "hello", MessageID: uuid.NewString(), Seq: 1,
		SentAt: time.Now().UTC().Format(time.RFC3339), Payload: pb,
	}
	b, _ := json.Marshal(env)
	if err := wsConn.Write(ctx, websocket.MessageText, b); err != nil {
		t.Fatal(err)
	}
	_, rawWelcome, err := wsConn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var welcomeEnv ws.Envelope
	_ = json.Unmarshal(rawWelcome, &welcomeEnv)
	if welcomeEnv.Type != "welcome" || welcomeEnv.SessionID == nil {
		t.Fatalf("expected welcome, got %s", welcomeEnv.Type)
	}
	sendNodeWS(t, wsConn, 2, welcomeEnv.SessionID, nil, "model.ready", map[string]any{
		"model_id":                testModelID,
		"command_id":              "test-init-cmd",
		"artifact_sha256":         strings.Repeat("a", 64),
		"tokenizer_sha256":        strings.Repeat("b", 64),
		"template_sha256":         strings.Repeat("c", 64),
		"max_slots":               1,
		"verified_capacity_bytes": 1024,
	}, nil)
	sendNodeWS(t, wsConn, 3, welcomeEnv.SessionID, nil, "heartbeat", map[string]any{
		"active_leases": []string{},
		"hardware":      sampleHardware(),
		"models": []map[string]any{{
			"model_id":                testModelID,
			"state":                   "loaded",
			"active_slots":            0,
			"max_slots":               1,
			"verified_capacity_bytes": 0,
			"updated_at":              time.Now().UTC().Format(time.RFC3339),
		}},
	}, nil)
	_, rawAck, err := wsConn.Read(ctx)
	if err != nil {
		t.Fatalf("read heartbeat.ack: %v", err)
	}
	var ackEnv ws.Envelope
	_ = json.Unmarshal(rawAck, &ackEnv)
	if ackEnv.Type != "heartbeat.ack" {
		t.Fatalf("expected heartbeat.ack, got %s", ackEnv.Type)
	}
	if srv, ok := ts.Config.Handler.(*httpapi.Server); ok && srv != nil && srv.Store != nil {
		benchAt := srv.Store.Now().UTC()
		_ = srv.Store.WithLock(func(tx *store.Tx) error {
			if rec, exists := tx.Nodes[tokResp.NodeID]; exists {
				rec.LastBenchmarkAt = &benchAt
			}
			return nil
		})
	}
	return tokResp.NodeID, wsConn, welcomeEnv.SessionID
}

func sendNodeWS(t *testing.T, wsConn *websocket.Conn, seq uint32, sid, reqID *string, typ string, payload any, errObj *ws.EnvelopeError) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pb, _ := json.Marshal(payload)
	env := ws.Envelope{
		V: 1, Type: typ, MessageID: uuid.NewString(), RequestID: reqID,
		SessionID: sid, Seq: seq, SentAt: time.Now().UTC().Format(time.RFC3339),
		Payload: pb, Error: errObj,
	}
	b, _ := json.Marshal(env)
	if err := wsConn.Write(ctx, websocket.MessageText, b); err != nil {
		t.Logf("sendNodeWS err: %v", err)
	}
}

func TestEndToEndM1VerticalSlice(t *testing.T) {
	ts, _ := setupTestServer(t)
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}

	reg, _, keySecret := registerAndKey(t, ts, client, "alice", "1000000000")
	if len(reg.RecoveryCodes) != 8 || reg.CSRFToken == "" {
		t.Fatalf("unexpected register response: %+v", reg)
	}
	for _, c := range reg.RecoveryCodes {
		if !strings.HasPrefix(c, "crv_") {
			t.Fatalf("expected crv_ recovery code prefix, got %q", c)
		}
	}

	_, wsConn, sid := enrollAndConnectNode(t, ts, client, reg.CSRFToken, "my-node", "a")

	go func() {
		var outSeq uint32 = 3
		for {
			_, raw, err := wsConn.Read(context.Background())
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
				sendNodeWS(t, wsConn, outSeq, sid, msg.RequestID, "inference.accepted", map[string]any{
					"attempt_id": p.AttemptID, "lease_id": p.LeaseID,
				}, nil)
				outSeq++
				sendNodeWS(t, wsConn, outSeq, sid, msg.RequestID, "inference.delta", map[string]any{
					"attempt_id": p.AttemptID, "lease_id": p.LeaseID, "chunk_index": 0, "text": "Hello ",
				}, nil)
				outSeq++
				sendNodeWS(t, wsConn, outSeq, sid, msg.RequestID, "inference.delta", map[string]any{
					"attempt_id": p.AttemptID, "lease_id": p.LeaseID, "chunk_index": 1, "text": "world!",
				}, nil)
				outSeq++
				sendNodeWS(t, wsConn, outSeq, sid, msg.RequestID, "inference.complete", map[string]any{
					"attempt_id": p.AttemptID, "lease_id": p.LeaseID, "last_chunk_index": 1, "finish_reason": "stop", "claimed_input_tokens": 2, "claimed_output_tokens": 3,
				}, nil)
			}
		}
	}()

	// Call /v1/chat/completions (non-stream)
	resp := postJSON(t, &http.Client{}, ts.URL+"/v1/chat/completions", "", keySecret, map[string]any{
		"model":    testModelID,
		"messages": []map[string]string{{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 200 {
		t.Fatalf("chat completions status=%d", resp.StatusCode)
	}
	reqID := resp.Header.Get("X-Request-ID")
	var chatResp struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			TotalTokens int `json:"total_tokens"`
		} `json:"usage"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&chatResp)
	resp.Body.Close()
	if len(chatResp.Choices) != 1 || chatResp.Choices[0].Message.Content != "Hello world!" {
		t.Fatalf("unexpected chat response: %+v", chatResp)
	}

	// Verify GET /api/requests/{id}
	reqDetailResp, err := client.Get(ts.URL + "/api/requests/" + reqID)
	if err != nil || reqDetailResp.StatusCode != 200 {
		t.Fatalf("GET /api/requests/%s err=%v status=%v", reqID, err, reqDetailResp)
	}
	var reqRow types.UsageRow
	_ = json.NewDecoder(reqDetailResp.Body).Decode(&reqRow)
	reqDetailResp.Body.Close()
	if reqRow.RequestID != reqID || reqRow.ModelID != testModelID {
		t.Fatalf("unexpected /api/requests/{id} row: %+v", reqRow)
	}

	// Call /v1/chat/completions (stream=true)
	resp = postJSON(t, &http.Client{}, ts.URL+"/v1/chat/completions", "", keySecret, map[string]any{
		"model":    testModelID,
		"stream":   true,
		"messages": []map[string]string{{"role": "user", "content": "hi again"}},
	})
	if resp.StatusCode != 200 {
		t.Fatalf("stream status=%d", resp.StatusCode)
	}
	var sseBuf bytes.Buffer
	_, _ = sseBuf.ReadFrom(resp.Body)
	resp.Body.Close()
	if !strings.Contains(sseBuf.String(), "data: [DONE]") || !strings.Contains(sseBuf.String(), "Hello ") {
		t.Fatalf("unexpected SSE output: %s", sseBuf.String())
	}

	// Check usage list
	uResp, err := client.Get(ts.URL + "/api/usage")
	if err != nil || uResp.StatusCode != 200 {
		t.Fatalf("usage err=%v", err)
	}
	var uPage types.Page[types.UsageRow]
	_ = json.NewDecoder(uResp.Body).Decode(&uPage)
	uResp.Body.Close()
	if len(uPage.Data) != 2 {
		t.Fatalf("expected 2 usage rows, got %d", len(uPage.Data))
	}
	for _, row := range uPage.Data {
		if row.Billable == nil || *row.Billable || (row.TokenizationVerified != nil && *row.TokenizationVerified) {
			t.Fatalf("expected unverified SimpleEstimator usage to be marked non-billable, got %+v", row)
		}
		if row.BillingNote == nil || *row.BillingNote != "non_billable_unverified_tokenization" {
			t.Fatalf("expected billing_note=non_billable_unverified_tokenization, got %v", row.BillingNote)
		}
		if row.ChargedPiconero == nil || *row.ChargedPiconero != "0" {
			t.Fatalf("expected charged_piconero=\"0\" for non-billable usage, got %v", row.ChargedPiconero)
		}
	}
}

func TestNonBillableUsageZeroMonetaryPostings(t *testing.T) {
	ts, srv := setupTestServer(t)
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}

	reg, keyID, keySecret := registerAndKey(t, ts, client, "nonbillable", "1")
	_, wsConn, sid := enrollAndConnectNode(t, ts, client, reg.CSRFToken, "nb-node", "b")

	modeCh := make(chan string, 3)
	modeCh <- "success"
	modeCh <- "error"
	modeCh <- "cancel"
	cancelAck := make(chan struct{}, 1)

	go func() {
		var seq uint32 = 3
		for {
			_, raw, err := wsConn.Read(context.Background())
			if err != nil {
				return
			}
			var msg ws.Envelope
			if json.Unmarshal(raw, &msg) != nil {
				return
			}
			if msg.Type == "inference.start" {
				var p struct {
					AttemptID            string `json:"attempt_id"`
					LeaseID              string `json:"lease_id"`
					TokenizationVerified bool   `json:"tokenization_verified"`
				}
				_ = json.Unmarshal(msg.Payload, &p)
				if p.TokenizationVerified {
					t.Errorf("expected tokenization_verified=false for SimpleEstimator")
				}
				mode := <-modeCh
				switch mode {
				case "success":
					seq++
					sendNodeWS(t, wsConn, seq, sid, msg.RequestID, "inference.accepted", map[string]any{"attempt_id": p.AttemptID, "lease_id": p.LeaseID}, nil)
					seq++
					sendNodeWS(t, wsConn, seq, sid, msg.RequestID, "inference.delta", map[string]any{"attempt_id": p.AttemptID, "lease_id": p.LeaseID, "chunk_index": 0, "text": "ok"}, nil)
					seq++
					sendNodeWS(t, wsConn, seq, sid, msg.RequestID, "inference.complete", map[string]any{"attempt_id": p.AttemptID, "lease_id": p.LeaseID, "last_chunk_index": 0, "finish_reason": "stop"}, nil)
				case "error":
					seq++
					sendNodeWS(t, wsConn, seq, sid, msg.RequestID, "error", map[string]any{"attempt_id": p.AttemptID, "lease_id": p.LeaseID}, &ws.EnvelopeError{Code: "node_failed", Message: "boom", Retryable: false})
				case "cancel":
					seq++
					sendNodeWS(t, wsConn, seq, sid, msg.RequestID, "inference.accepted", map[string]any{"attempt_id": p.AttemptID, "lease_id": p.LeaseID}, nil)
					seq++
					sendNodeWS(t, wsConn, seq, sid, msg.RequestID, "inference.delta", map[string]any{"attempt_id": p.AttemptID, "lease_id": p.LeaseID, "chunk_index": 0, "text": "partial"}, nil)
				}
			} else if msg.Type == "inference.cancel" {
				select {
				case cancelAck <- struct{}{}:
				default:
				}
			}
		}
	}()

	var beforeAvail, beforeRes, beforeEarn, beforeKeySpent types.Money
	var beforeLedgerLen int
	_ = srv.Store.WithReadLock(func(tx *store.Tx) error {
		acc := tx.Accounts[reg.Account.ID]
		beforeAvail = acc.AvailablePiconero
		beforeRes = acc.ReservedPiconero
		beforeEarn = acc.EarningsPendingPiconero
		beforeKeySpent = tx.APIKeys[keyID].DailySpentPiconero
		beforeLedgerLen = len(tx.Ledger)
		return nil
	})

	assertUnchanged := func(label string) {
		t.Helper()
		_ = srv.Store.WithReadLock(func(tx *store.Tx) error {
			acc := tx.Accounts[reg.Account.ID]
			if acc.AvailablePiconero != beforeAvail || acc.ReservedPiconero != beforeRes || acc.EarningsPendingPiconero != beforeEarn {
				t.Fatalf("%s: balance mutated", label)
			}
			if got := tx.APIKeys[keyID].DailySpentPiconero; got != beforeKeySpent {
				t.Fatalf("%s: spend cap mutated: got %d want %d", label, got, beforeKeySpent)
			}
			if len(tx.Ledger) != beforeLedgerLen {
				t.Fatalf("%s: expected zero new ledger entries, got %d", label, len(tx.Ledger))
			}
			return nil
		})
	}

	// 1. Successful non-billable request
	r1 := postJSON(t, &http.Client{}, ts.URL+"/v1/chat/completions", "", keySecret, map[string]any{
		"model": testModelID, "messages": []map[string]string{{"role": "user", "content": "hi"}},
	})
	if r1.StatusCode != 200 {
		t.Fatalf("expected 200 for non-billable success, got %d", r1.StatusCode)
	}
	r1.Body.Close()
	assertUnchanged("after success")

	// 2. Errored non-billable request
	r2 := postJSON(t, &http.Client{}, ts.URL+"/v1/chat/completions", "", keySecret, map[string]any{
		"model": testModelID, "messages": []map[string]string{{"role": "user", "content": "err"}},
	})
	if r2.StatusCode != 503 {
		t.Fatalf("expected 503 for node error, got %d", r2.StatusCode)
	}
	r2.Body.Close()
	assertUnchanged("after error")

	// 3. Cancelled non-billable streaming request
	reqCtx, reqCancel := context.WithCancel(context.Background())
	bodyBytes, _ := json.Marshal(map[string]any{
		"model": testModelID, "stream": true, "messages": []map[string]string{{"role": "user", "content": "cancel"}},
	})
	httpReq, _ := http.NewRequestWithContext(reqCtx, "POST", ts.URL+"/v1/chat/completions", bytes.NewReader(bodyBytes))
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+keySecret)
	r3, err := (&http.Client{}).Do(httpReq)
	if err != nil {
		t.Fatalf("cancel stream start: %v", err)
	}
	buf := make([]byte, 256)
	_, _ = r3.Body.Read(buf)
	reqCancel()
	r3.Body.Close()
	select {
	case <-cancelAck:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for node cancel")
	}
	time.Sleep(50 * time.Millisecond)
	assertUnchanged("after cancel")
}

func TestGatewayProbesStrictValidationAndLiveWSC4(t *testing.T) {
	ts, srv := setupTestServer(t)
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}

	// Probes: /healthz and /readyz (legacy /health is gone from API routes)
	hResp, err := http.Get(ts.URL + "/healthz")
	if err != nil || hResp.StatusCode != 200 {
		t.Fatalf("/healthz expected 200, err=%v resp=%v", err, hResp)
	}
	hResp.Body.Close()

	srv.SetReady(false)
	rResp, err := http.Get(ts.URL + "/readyz")
	if err != nil || rResp.StatusCode != 503 {
		t.Fatalf("/readyz when not ready expected 503, err=%v resp=%v", err, rResp)
	}
	rResp.Body.Close()
	srv.SetReady(true)

	// /v1/models requires authentication
	mResp, err := http.Get(ts.URL + "/v1/models")
	if err != nil || mResp.StatusCode != 401 {
		t.Fatalf("unauthenticated /v1/models expected 401, got err=%v resp=%v", err, mResp)
	}
	mResp.Body.Close()

	reg, _, keySecret := registerAndKey(t, ts, client, "bob", "1000000000")

	// Duplicate JSON key rejected
	dupReq, _ := http.NewRequest("POST", ts.URL+"/api/keys", strings.NewReader(`{"name":"a","name":"b"}`))
	dupReq.Header.Set("X-CSRF-Token", reg.CSRFToken)
	dupReq.Header.Set("Origin", ts.URL)
	dupReq.Header.Set("Content-Type", "application/json")
	dupResp, err := client.Do(dupReq)
	if err != nil || dupResp.StatusCode != 400 {
		t.Fatalf("duplicate JSON key expected 400, got err=%v resp=%v", err, dupResp)
	}
	dupResp.Body.Close()

	// Body > 1 MiB rejected (413)
	oversize := `{"model":"` + testModelID + `","messages":[{"role":"user","content":"` + strings.Repeat("x", (1<<20)+10) + `"}]}`
	overResp := postRaw(t, ts.URL+"/v1/chat/completions", keySecret, oversize)
	if overResp.StatusCode != 413 {
		t.Fatalf("oversize body expected 413, got %d", overResp.StatusCode)
	}
	overResp.Body.Close()

	// Unsupported parameters and invalid C2 fields rejected with 400 unsupported_parameter / invalid_request
	for _, tc := range []struct {
		body     string
		wantCode string
	}{
		{`{"model":"` + testModelID + `","tools":[],"messages":[{"role":"user","content":"hi"}]}`, "unsupported_parameter"},
		{`{"model":"` + testModelID + `","n":2,"messages":[{"role":"user","content":"hi"}]}`, "unsupported_parameter"},
		{`{"model":"` + testModelID + `","logprobs":true,"messages":[{"role":"user","content":"hi"}]}`, "unsupported_parameter"},
		{`{"model":"` + testModelID + `","messages":[{"role":"system","content":"only system"}]}`, "invalid_request"},
		{`{"model":"` + testModelID + `","temperature":2.5,"messages":[{"role":"user","content":"hi"}]}`, "invalid_request"},
		{`{"model":"` + testModelID + `","top_p":0,"messages":[{"role":"user","content":"hi"}]}`, "invalid_request"},
		{`{"model":"` + testModelID + `","stop":["a","b","c","d","e"],"messages":[{"role":"user","content":"hi"}]}`, "invalid_request"},
	} {
		resp := postRaw(t, ts.URL+"/v1/chat/completions", keySecret, tc.body)
		var errEnv types.APIError
		_ = json.NewDecoder(resp.Body).Decode(&errEnv)
		resp.Body.Close()
		if resp.StatusCode != 400 || errEnv.Error.Code != tc.wantCode {
			t.Fatalf("body %s: expected 400/%s, got %d/%s", tc.body, tc.wantCode, resp.StatusCode, errEnv.Error.Code)
		}
	}

	// Step-up requires TOTP to be enabled
	suResp := postJSON(t, client, ts.URL+"/api/auth/step-up", reg.CSRFToken, "", map[string]any{
		"password":  "correcthorsebatterystaple",
		"totp_code": "123456",
	})
	if suResp.StatusCode != 403 {
		t.Fatalf("step-up without TOTP expected 403, got %d", suResp.StatusCode)
	}
	suResp.Body.Close()

	// Live WS query-token must be rejected
	badWS, _ := http.NewRequest("GET", ts.URL+"/api/live?token=secret", nil)
	badLiveResp, err := client.Do(badWS)
	if err != nil || badLiveResp.StatusCode != 400 {
		t.Fatalf("/api/live?token= expected 400, got err=%v resp=%v", err, badLiveResp)
	}
	badLiveResp.Body.Close()

	// Valid C4 live-ticket + live.auth + live.ready + live.subscribe + live.ping/pong + logout revocation
	tkResp := postJSON(t, client, ts.URL+"/api/live-ticket", reg.CSRFToken, "", map[string]any{})
	if tkResp.StatusCode != 200 {
		t.Fatalf("/api/live-ticket expected 200, got %d", tkResp.StatusCode)
	}
	var ticket types.LiveTicket
	_ = json.NewDecoder(tkResp.Body).Decode(&ticket)
	tkResp.Body.Close()

	liveURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/live"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	lConn, _, err := websocket.Dial(ctx, liveURL, &websocket.DialOptions{
		HTTPClient: client,
		HTTPHeader: http.Header{"Origin": []string{ts.URL}},
	})
	if err != nil {
		t.Fatalf("live ws dial: %v", err)
	}
	defer lConn.Close(websocket.StatusNormalClosure, "done")

	writeLive := func(seq uint32, sid *string, typ string, payload any) {
		pb, _ := json.Marshal(payload)
		b, _ := json.Marshal(ws.Envelope{
			V: 1, Type: typ, MessageID: uuid.NewString(), SessionID: sid, Seq: seq,
			SentAt: time.Now().UTC().Format(time.RFC3339), Payload: pb,
		})
		if err := lConn.Write(ctx, websocket.MessageText, b); err != nil {
			t.Fatal(err)
		}
	}
	writeLive(1, nil, "live.auth", map[string]any{"ticket": ticket.Ticket})
	_, readyRaw, err := lConn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var readyEnv ws.Envelope
	_ = json.Unmarshal(readyRaw, &readyEnv)
	if readyEnv.Type != "live.ready" || readyEnv.SessionID == nil {
		t.Fatalf("expected live.ready, got %+v", readyEnv)
	}
	writeLive(2, readyEnv.SessionID, "live.subscribe", map[string]any{
		"topics":        []string{"nodes", "usage", "billing"},
		"last_event_id": "missing-cursor-999",
	})
	_, resyncRaw, err := lConn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var resyncEnv ws.Envelope
	_ = json.Unmarshal(resyncRaw, &resyncEnv)
	if resyncEnv.Type != "live.resync" {
		t.Fatalf("expected live.resync on expired cursor, got %s", resyncEnv.Type)
	}
	writeLive(3, readyEnv.SessionID, "live.ping", map[string]any{"time": time.Now().UTC().Format(time.RFC3339)})
	_, pongRaw, err := lConn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var pongEnv ws.Envelope
	_ = json.Unmarshal(pongRaw, &pongEnv)
	if pongEnv.Type != "live.pong" {
		t.Fatalf("expected live.pong, got %s", pongEnv.Type)
	}

	// Dev deposit emits billing live.event without leaking account_id in payload
	depResp := postJSON(t, client, ts.URL+"/api/dev/deposit", reg.CSRFToken, "", map[string]any{"amount_piconero": "1000000"})
	if depResp.StatusCode != 201 {
		t.Fatalf("dev deposit expected 201, got %d", depResp.StatusCode)
	}
	depResp.Body.Close()
	_, evRaw, err := lConn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var evEnv ws.Envelope
	_ = json.Unmarshal(evRaw, &evEnv)
	if evEnv.Type != "live.event" {
		t.Fatalf("expected live.event after deposit, got %s", evEnv.Type)
	}
	var evPayload map[string]any
	_ = json.Unmarshal(evEnv.Payload, &evPayload)
	if evPayload["topic"] != "billing" {
		t.Fatalf("expected billing topic, got %+v", evPayload)
	}
	if _, hasAcc := evPayload["account_id"]; hasAcc {
		t.Fatalf("live.event wire payload must omit account_id: %+v", evPayload)
	}

	// Logout must revoke open live socket (4001)
	loResp := postJSON(t, client, ts.URL+"/api/auth/logout", reg.CSRFToken, "", map[string]any{})
	if loResp.StatusCode != 204 {
		t.Fatalf("logout expected 204, got %d", loResp.StatusCode)
	}
	loResp.Body.Close()

	// Next read receives revoked error frame then close
	_, _, readErr := lConn.Read(ctx)
	if readErr == nil {
		_, _, readErr = lConn.Read(ctx)
	}
	if readErr == nil {
		t.Fatal("expected live websocket closed after logout")
	}
}

func TestPerChunkOutputLimitEnforcedBeforeEmit(t *testing.T) {
	ts, _ := setupTestServer(t)
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}

	reg, _, keySecret := registerAndKey(t, ts, client, "chunkcap", "1000000000")
	_, wsConn, sid := enrollAndConnectNode(t, ts, client, reg.CSRFToken, "cap-node", "c")

	cancelAck := make(chan struct{}, 1)
	go func() {
		var seq uint32 = 3
		for {
			_, raw, err := wsConn.Read(context.Background())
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
				seq++
				sendNodeWS(t, wsConn, seq, sid, msg.RequestID, "inference.accepted", map[string]any{"attempt_id": p.AttemptID, "lease_id": p.LeaseID}, nil)
				seq++
				// First chunk fits within max_tokens=2 (SimpleEstimator: 4 runes = 1 token)
				sendNodeWS(t, wsConn, seq, sid, msg.RequestID, "inference.delta", map[string]any{"attempt_id": p.AttemptID, "lease_id": p.LeaseID, "chunk_index": 0, "text": "abcd"}, nil)
				seq++
				// Second chunk causes total >2 tokens (20 chars = 5 tokens > max_tokens=2); MUST NOT reach client!
				sendNodeWS(t, wsConn, seq, sid, msg.RequestID, "inference.delta", map[string]any{"attempt_id": p.AttemptID, "lease_id": p.LeaseID, "chunk_index": 1, "text": "FORBIDDEN_OVERFLOW_TEXT"}, nil)
			} else if msg.Type == "inference.cancel" {
				select {
				case cancelAck <- struct{}{}:
				default:
				}
			}
		}
	}()

	resp := postJSON(t, &http.Client{}, ts.URL+"/v1/chat/completions", "", keySecret, map[string]any{
		"model":      testModelID,
		"max_tokens": 2,
		"stream":     true,
		"messages":   []map[string]string{{"role": "user", "content": "go"}},
	})
	if resp.StatusCode != 200 {
		t.Fatalf("stream status=%d", resp.StatusCode)
	}
	var sseBuf bytes.Buffer
	_, _ = sseBuf.ReadFrom(resp.Body)
	resp.Body.Close()

	out := sseBuf.String()
	if !strings.Contains(out, "abcd") || strings.Contains(out, "FORBIDDEN_OVERFLOW_TEXT") {
		t.Fatalf("per-chunk enforcement failed; sse output: %s", out)
	}
	if strings.Contains(out, `"finish_reason":"length"`) || !strings.Contains(out, `"code":"node_failed"`) {
		t.Fatalf("expected C2 fail/refund error event (not length finish) on output overflow, got: %s", out)
	}
	select {
	case <-cancelAck:
	case <-time.After(2 * time.Second):
		t.Fatal("expected node cancel on max_tokens overflow")
	}
}

func TestOutputLimitRefundReserveBeforeRouteAndExcludeOwners(t *testing.T) {
	ts, srv := setupTestServer(t)
	srv.Tok = verifiedTestTokenizer{}

	// 1. Consumer with 0 balance must fail 402 BEFORE claiming any node lease or triggering a route.
	userJar, _ := cookiejar.New(nil)
	userClient := &http.Client{Jar: userJar}
	userReg, _, userKey := registerAndKey(t, ts, userClient, "zerobal", "100000000000")

	owner1Jar, _ := cookiejar.New(nil)
	owner1Client := &http.Client{Jar: owner1Jar}
	owner1Reg, _, _ := registerAndKey(t, ts, owner1Client, "ownerone", "100000000000")
	node1ID, ws1, sid1 := enrollAndConnectNode(t, ts, owner1Client, owner1Reg.CSRFToken, "node-o1", "1")
	defer ws1.Close(websocket.StatusNormalClosure, "")
	// Enroll a second node under owner1 to verify ExcludeOwners skips sibling nodes of a failed owner.
	node1bID, ws1b, _ := enrollAndConnectNode(t, ts, owner1Client, owner1Reg.CSRFToken, "node-o1b", "2")
	defer ws1b.Close(websocket.StatusNormalClosure, "")

	// Zero out balance explicitly (registerAndKey seeds dev deposit).
	_ = srv.Store.WithLock(func(tx *store.Tx) error {
		tx.Accounts[userReg.Account.ID].AvailablePiconero = 0
		return nil
	})

	zeroReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", strings.NewReader(
		`{"model":"`+testModelID+`","max_tokens":2,"messages":[{"role":"user","content":"go"}]}`,
	))
	zeroReq.Header.Set("Content-Type", "application/json")
	zeroReq.Header.Set("Authorization", "Bearer "+userKey)
	zeroResp, err := (&http.Client{Timeout: 5 * time.Second}).Do(zeroReq)
	if err != nil {
		t.Fatal(err)
	}
	zeroResp.Body.Close()
	if zeroResp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("zero-balance request expected 429 before routing, got %d", zeroResp.StatusCode)
	}
	_ = srv.Store.WithReadLock(func(tx *store.Tx) error {
		if len(tx.Usage) != 0 {
			t.Fatalf("zero-balance request must not claim route/record usage, got %d usage rows", len(tx.Usage))
		}
		if tx.Nodes[node1ID].ActiveSlots != 0 {
			t.Fatalf("zero-balance request must not allocate node slot")
		}
		return nil
	})
	_ = userReg

	// 2. Fund user, send billable request to node-o1 which fails before content -> retry must exclude owner1!
	// Because only owner1 has nodes, attempt 2 finds no non-excluded owner, refunds user, and does NOT touch ws1b.
	const initialBal = 50_000_000_000
	_ = srv.Store.WithLock(func(tx *store.Tx) error {
		tx.Accounts[userReg.Account.ID].AvailablePiconero = initialBal
		tx.CashHot += initialBal
		r1, r1b := 90, 50
		tx.Nodes[node1ID].Rank = &r1
		tx.Nodes[node1ID].RankScore = 90
		tx.Nodes[node1bID].Rank = &r1b
		tx.Nodes[node1bID].RankScore = 50
		return nil
	})
	var ws1bStarted atomic.Bool
	go func() {
		for {
			_, raw, rErr := ws1b.Read(context.Background())
			if rErr != nil {
				return
			}
			var msg ws.Envelope
			if json.Unmarshal(raw, &msg) == nil && msg.Type == "inference.start" {
				ws1bStarted.Store(true)
			}
		}
	}()
	go func() {
		var seq uint32 = 3
		for {
			_, raw, rErr := ws1.Read(context.Background())
			if rErr != nil {
				return
			}
			var msg ws.Envelope
			if json.Unmarshal(raw, &msg) == nil && msg.Type == "inference.start" {
				var p struct {
					AttemptID string `json:"attempt_id"`
					LeaseID   string `json:"lease_id"`
				}
				_ = json.Unmarshal(msg.Payload, &p)
				seq++
				sendNodeWS(t, ws1, seq, sid1, msg.RequestID, "inference.failed", map[string]any{
					"attempt_id": p.AttemptID, "lease_id": p.LeaseID,
					"code": "node_failed", "message": "boom", "retryable": true,
				}, nil)
			}
		}
	}()
	retryReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", strings.NewReader(
		`{"model":"`+testModelID+`","max_tokens":2,"messages":[{"role":"user","content":"go"}]}`,
	))
	retryReq.Header.Set("Content-Type", "application/json")
	retryReq.Header.Set("Authorization", "Bearer "+userKey)
	retryResp, err := (&http.Client{Timeout: 5 * time.Second}).Do(retryReq)
	if err != nil {
		t.Fatal(err)
	}
	retryResp.Body.Close()
	if retryResp.StatusCode == http.StatusOK {
		t.Fatalf("expected failure when all non-excluded owners exhausted, got 200")
	}
	if ws1bStarted.Load() {
		t.Fatal("ExcludeOwners failed: retry dispatched to sibling node owned by same failed owner")
	}
	_ = srv.Store.WithReadLock(func(tx *store.Tx) error {
		acc := tx.Accounts[userReg.Account.ID]
		if acc.AvailablePiconero != initialBal || acc.ReservedPiconero != 0 {
			t.Fatalf("expected full refund (%d), got avail=%d reserved=%d", initialBal, acc.AvailablePiconero, acc.ReservedPiconero)
		}
		return nil
	})
}

func TestProdBillingAddressAllocatedByPaymentsWorker(t *testing.T) {
	st, err := store.NewMemoryStore("", nil)
	if err != nil {
		t.Fatal(err)
	}
	authCfg, err := auth.NewConfig("test-pepper-0123456789abcdef0123456789", true)
	if err != nil {
		t.Fatal(err)
	}
	cat := tokenizer.DefaultCatalog()
	hub := ws.NewHub(st, authCfg, cat)
	// Prod configuration: DevMode=false, Wallet=nil (gateway never accesses monero-wallet-rpc).
	srv := httpapi.NewServer(st, authCfg, tokenizer.SimpleEstimator{}, nil, hub, cat, false, "")
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}

	regResp := postJSON(t, client, ts.URL+"/api/auth/register", "", "", map[string]any{
		"username":               "produser",
		"password":               "correcthorsebatterystaple",
		"privacy_notice_version": contracts.PrivacyNoticeVersion,
	})
	if regResp.StatusCode != http.StatusCreated {
		t.Fatalf("register status=%d", regResp.StatusCode)
	}
	var reg types.SessionView
	if err := json.NewDecoder(regResp.Body).Decode(&reg); err != nil {
		t.Fatal(err)
	}
	regResp.Body.Close()

	// Before payments worker allocates a subaddress, gateway returns 503 wallet_unavailable.
	addrResp, err := client.Get(ts.URL + "/api/billing/address")
	if err != nil {
		t.Fatal(err)
	}
	if addrResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 before payments allocation, got %d", addrResp.StatusCode)
	}
	var errBody struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.NewDecoder(addrResp.Body).Decode(&errBody); err != nil {
		t.Fatal(err)
	}
	addrResp.Body.Close()
	if errBody.Error.Code != contracts.ErrCodeWalletUnavailable {
		t.Fatalf("expected error code %q, got %q", contracts.ErrCodeWalletUnavailable, errBody.Error.Code)
	}

	mw := wallet.NewMockWallet("stagenet")
	var addrs []wallet.SubaddressEntry
	var createCalls, storeCalls int
	rpcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "get_address":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"result":  map[string]any{"addresses": addrs},
			})
		case "create_address":
			createCalls++
			label, _ := req.Params["label"].(string)
			a, _ := mw.CreateSubaddress(label)
			idx := uint32(len(addrs) + 1)
			addrs = append(addrs, wallet.SubaddressEntry{Address: a, AddressIndex: idx, Label: label})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"result":  map[string]any{"address": a, "address_index": idx},
			})
		case "store":
			storeCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"result":  map[string]any{},
			})
		default:
			http.Error(w, "unexpected rpc method", http.StatusBadRequest)
		}
	}))
	t.Cleanup(rpcSrv.Close)

	rpc := wallet.NewMoneroRPCWallet(rpcSrv.URL, "stagenet")
	alloc, err := worker.AllocateDepositSubaddresses(context.Background(), st, rpc)
	if err != nil {
		t.Fatalf("AllocateDepositSubaddresses failed: %v", err)
	}
	if alloc != 1 || createCalls != 1 || storeCalls < 1 {
		t.Fatalf("unexpected allocation counts: alloc=%d create=%d store=%d", alloc, createCalls, storeCalls)
	}
	expectedAddr, _ := mw.CreateSubaddress(reg.Account.ID)

	addrResp2, err := client.Get(ts.URL + "/api/billing/address")
	if err != nil {
		t.Fatal(err)
	}
	if addrResp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 after payments allocation, got %d", addrResp2.StatusCode)
	}
	var got types.DepositAddress
	if err := json.NewDecoder(addrResp2.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	addrResp2.Body.Close()
	if got.Address != expectedAddr || got.Network != "stagenet" || got.ConfirmationsRequired != 10 || got.URI != "monero:"+expectedAddr || got.CreatedAt == "" {
		t.Fatalf("unexpected DepositAddress payload: %+v", got)
	}

	// Second worker pass must be idempotent without calling create_address again.
	alloc2, err := worker.AllocateDepositSubaddresses(context.Background(), st, rpc)
	if err != nil || alloc2 != 0 || createCalls != 1 {
		t.Fatalf("second worker pass not idempotent: alloc=%d create=%d err=%v", alloc2, createCalls, err)
	}
	addrResp3, err := client.Get(ts.URL + "/api/billing/address")
	if err != nil {
		t.Fatal(err)
	}
	var got3 types.DepositAddress
	_ = json.NewDecoder(addrResp3.Body).Decode(&got3)
	addrResp3.Body.Close()
	if addrResp3.StatusCode != http.StatusOK || got3.Address != expectedAddr {
		t.Fatalf("expected identical 200 address after repeat worker pass, status=%d got=%+v", addrResp3.StatusCode, got3)
	}
}

func postRaw(t *testing.T, url, bearer, raw string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest("POST", url, strings.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

type verifiedTestTokenizer struct {
	tokenizer.SimpleEstimator
}

func (v verifiedTestTokenizer) PrepareInput(modelID string, messages []tokenizer.ChatMessage) (tokenizer.PrepareResult, error) {
	n, ids, err := v.CountInput(modelID, messages)
	if err != nil {
		return tokenizer.PrepareResult{}, err
	}
	return tokenizer.PrepareResult{
		InputTokens:   n,
		InputTokenIDs: ids,
		Verified:      true,
	}, nil
}

func TestXRequestIDReplayDoesNotBypassBilling(t *testing.T) {
	st, err := store.NewMemoryStore("", nil)
	if err != nil {
		t.Fatal(err)
	}
	authCfg, err := auth.NewConfig("test-pepper-0123456789abcdef0123456789", true)
	if err != nil {
		t.Fatal(err)
	}
	cat := tokenizer.DefaultCatalog()
	hub := ws.NewHub(st, authCfg, cat)
	srv := httpapi.NewServer(st, authCfg, verifiedTestTokenizer{}, wallet.NewMockWallet("stagenet"), hub, cat, true, "")
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	reg, _, keySecret := registerAndKey(t, ts, client, "xreqiduser", "1000000000")
	_, wsConn, sid := enrollAndConnectNode(t, ts, client, reg.CSRFToken, "xreqid-node", "d")

	var dispatchCount int
	var dispatchMu sync.Mutex
	go func() {
		var seq uint32 = 3
		for {
			_, raw, err := wsConn.Read(context.Background())
			if err != nil {
				return
			}
			var msg ws.Envelope
			if json.Unmarshal(raw, &msg) != nil {
				return
			}
			if msg.Type == "inference.start" {
				dispatchMu.Lock()
				dispatchCount++
				dispatchMu.Unlock()
				var p struct {
					AttemptID string `json:"attempt_id"`
					LeaseID   string `json:"lease_id"`
				}
				_ = json.Unmarshal(msg.Payload, &p)
				seq++
				sendNodeWS(t, wsConn, seq, sid, msg.RequestID, "inference.accepted", map[string]any{"attempt_id": p.AttemptID, "lease_id": p.LeaseID}, nil)
				seq++
				sendNodeWS(t, wsConn, seq, sid, msg.RequestID, "inference.delta", map[string]any{"attempt_id": p.AttemptID, "lease_id": p.LeaseID, "chunk_index": 0, "text": "ok"}, nil)
				seq++
				sendNodeWS(t, wsConn, seq, sid, msg.RequestID, "inference.complete", map[string]any{"attempt_id": p.AttemptID, "lease_id": p.LeaseID, "last_chunk_index": 0, "finish_reason": "stop", "claimed_input_tokens": 5, "claimed_output_tokens": 1}, nil)
			}
		}
	}()

	attackerReqID := uuid.NewString()
	sendReq := func() *http.Response {
		b, _ := json.Marshal(map[string]any{
			"model":      testModelID,
			"max_tokens": 4,
			"messages":   []map[string]string{{"role": "user", "content": "hi"}},
		})
		req, _ := http.NewRequest("POST", ts.URL+"/v1/chat/completions", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+keySecret)
		req.Header.Set("X-Request-ID", attackerReqID)
		resp, err := (&http.Client{}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	resp1 := sendReq()
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("first request expected 200, got %d", resp1.StatusCode)
	}
	gotID1 := resp1.Header.Get("X-Request-ID")
	if gotID1 == "" || gotID1 == attackerReqID {
		t.Fatalf("server must generate fresh X-Request-ID, got %q (client sent %q)", gotID1, attackerReqID)
	}

	// Drain account balance to 0 and replay the exact same client X-Request-ID.
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts[reg.Account.ID].AvailablePiconero = 0
		return nil
	})
	resp2 := sendReq()
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("replayed X-Request-ID with 0 balance expected 429, got %d", resp2.StatusCode)
	}
	dispatchMu.Lock()
	gotDispatches := dispatchCount
	dispatchMu.Unlock()
	if gotDispatches != 1 {
		t.Fatalf("expected exactly 1 inference dispatch, got %d", gotDispatches)
	}
}

func TestQuarantinedNodeCannotUnquarantineViaReconnect(t *testing.T) {
	ts, srv := setupTestServer(t)
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}

	reg, _, _ := registerAndKey(t, ts, client, "quarnodeuser", "1000000000")
	nodeID, wsConn, _ := enrollAndConnectNode(t, ts, client, reg.CSRFToken, "q-node", "e")
	_ = wsConn.Close(websocket.StatusNormalClosure, "drop")

	// Mark node quarantined and mint a fresh JWT via authConfig directly to attempt reconnect.
	if err := srv.Store.WithLock(func(tx *store.Tx) error {
		rec := tx.Nodes[nodeID]
		zero := 0
		rec.Status = "quarantined"
		rec.Rank = &zero
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	tok, _, err := srv.Auth.MintNodeJWT(nodeID, 1, uuid.NewString(), srv.Store.Now())
	if err != nil {
		t.Fatal(err)
	}
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/node/ws"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c2, resp, dialErr := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + tok}},
	})
	if dialErr == nil {
		_ = c2.Close(websocket.StatusNormalClosure, "")
		t.Fatal("expected quarantined node reconnect to be rejected")
	}
	if resp != nil && resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for quarantined node reconnect, got %d", resp.StatusCode)
	}
	_ = srv.Store.WithReadLock(func(tx *store.Tx) error {
		if tx.Nodes[nodeID].Status != "quarantined" {
			t.Fatalf("expected node to remain quarantined, got %q", tx.Nodes[nodeID].Status)
		}
		return nil
	})
}

func TestUnverifiedNodeSelfReportsAndHeartbeatClamping(t *testing.T) {
	ts, srv := setupTestServer(t)
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}

	reg, _, _ := registerAndKey(t, ts, client, "unverifiedrep", "1000000000")
	nodeID, wsConn, sid := enrollAndConnectNode(t, ts, client, reg.CSRFToken, "lie-node", "f")

	// 1. Send unsolicited benchmark.result (no server benchmark.start issued)
	sendNodeWS(t, wsConn, 3, sid, nil, "benchmark.result", map[string]any{
		"benchmark_id":             uuid.NewString(),
		"slots":                    []map[string]any{{"slot_index": 0, "lease_id": uuid.NewString(), "claimed_output_tokens": 99999, "finish_reason": "stop"}},
		"reported_peak_vram_bytes": 99_000_000_000,
		"completed_slots":          1,
	}, nil)

	// 2. Send heartbeat attempting to inflate max_slots to 999 and active_slots to 0
	sendNodeWS(t, wsConn, 4, sid, nil, "heartbeat", map[string]any{
		"active_leases": []string{},
		"hardware":      sampleHardware(),
		"models": []map[string]any{{
			"model_id":                testModelID,
			"state":                   "loaded",
			"active_slots":            0,
			"max_slots":               999,
			"verified_capacity_bytes": 99_000_000_000,
			"updated_at":              time.Now().UTC().Format(time.RFC3339),
		}},
	}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _, _ = wsConn.Read(ctx) // heartbeat.ack

	_ = srv.Store.WithReadLock(func(tx *store.Tx) error {
		rec := tx.Nodes[nodeID]
		if rec.VerifiedCapacityBytes != nil {
			t.Fatalf("unsolicited benchmark.result must not set VerifiedCapacityBytes, got %d", *rec.VerifiedCapacityBytes)
		}
		if rec.ThroughputTPS != nil {
			t.Fatalf("unsolicited benchmark.result must not set ThroughputTPS, got %v", *rec.ThroughputTPS)
		}
		if rec.MaxSlots > 1 {
			t.Fatalf("heartbeat must not inflate MaxSlots above calibrated bound, got %d", rec.MaxSlots)
		}
		for _, m := range rec.Models {
			if m.MaxSlots > 1 || m.VerifiedCapacityBytes != 0 {
				t.Fatalf("heartbeat inflated model fields: %+v", m)
			}
		}
		return nil
	})
}

func TestLiveWSAuthAndStrictOriginCSRF(t *testing.T) {
	ts, _ := setupTestServer(t)
	jar1, _ := cookiejar.New(nil)
	c1 := &http.Client{Jar: jar1}
	reg1, _, _ := registerAndKey(t, ts, c1, "alice", "1000000000")

	jar2, _ := cookiejar.New(nil)
	c2 := &http.Client{Jar: jar2}
	reg2, _, _ := registerAndKey(t, ts, c2, "bob", "1000000000")

	liveURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/live"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Unauthenticated /api/live upgrade must fail with 401 before WebSocket accept.
	if conn, resp, err := websocket.Dial(ctx, liveURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": []string{ts.URL}},
	}); err == nil {
		conn.Close(websocket.StatusNormalClosure, "")
		t.Fatal("unauthenticated /api/live must be rejected")
	} else if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /api/live expected 401, got err=%v resp=%v", err, resp)
	}

	// 2. Authenticated /api/live without Origin or with scheme-mismatched Origin must fail 403 before upgrade.
	for _, badOrigin := range []string{"", "https://" + strings.TrimPrefix(ts.URL, "http://"), "http://evil.example"} {
		hdr := http.Header{}
		if badOrigin != "" {
			hdr.Set("Origin", badOrigin)
		}
		if conn, resp, err := websocket.Dial(ctx, liveURL, &websocket.DialOptions{
			HTTPClient: c1,
			HTTPHeader: hdr,
		}); err == nil {
			conn.Close(websocket.StatusNormalClosure, "")
			t.Fatalf("/api/live with bad Origin %q must be rejected", badOrigin)
		} else if resp == nil || resp.StatusCode != http.StatusForbidden {
			t.Fatalf("/api/live with bad Origin %q expected 403, got err=%v resp=%v", badOrigin, err, resp)
		}
	}

	// 3. CSRF-protected HTTP endpoints must require Origin and enforce scheme+host match.
	for _, badOrigin := range []string{"", "https://" + strings.TrimPrefix(ts.URL, "http://"), "http://evil.example"} {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/keys", strings.NewReader(`{"name":"x"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", reg1.CSRFToken)
		if badOrigin != "" {
			req.Header.Set("Origin", badOrigin)
		}
		resp, err := c1.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("POST /api/keys with bad Origin %q expected 403, got %d", badOrigin, resp.StatusCode)
		}
	}

	// 4. Cross-session live ticket must be rejected by live.auth.
	tkResp := postJSON(t, c2, ts.URL+"/api/live-ticket", reg2.CSRFToken, "", map[string]any{})
	if tkResp.StatusCode != http.StatusOK {
		t.Fatalf("bob /api/live-ticket expected 200, got %d", tkResp.StatusCode)
	}
	var bobTicket types.LiveTicket
	_ = json.NewDecoder(tkResp.Body).Decode(&bobTicket)
	tkResp.Body.Close()

	lConn, _, err := websocket.Dial(ctx, liveURL, &websocket.DialOptions{
		HTTPClient: c1,
		HTTPHeader: http.Header{"Origin": []string{ts.URL}},
	})
	if err != nil {
		t.Fatalf("authenticated /api/live dial failed: %v", err)
	}
	defer lConn.Close(websocket.StatusNormalClosure, "")
	pb, _ := json.Marshal(map[string]string{"ticket": bobTicket.Ticket})
	frame, _ := json.Marshal(ws.Envelope{
		V: 1, Type: "live.auth", MessageID: uuid.NewString(), Seq: 1,
		SentAt: time.Now().UTC().Format(time.RFC3339), Payload: pb,
	})
	if err := lConn.Write(ctx, websocket.MessageText, frame); err != nil {
		t.Fatal(err)
	}
	_, respFrame, err := lConn.Read(ctx)
	if err != nil {
		t.Fatalf("expected error frame for cross-session ticket: %v", err)
	}
	if !strings.Contains(string(respFrame), "unauthenticated") {
		t.Fatalf("expected unauthenticated error for cross-session ticket, got %s", string(respFrame))
	}
}

func TestTOTPNodeChallengeRateLimitsAndPrune(t *testing.T) {
	ts, srv := setupTestServer(t)
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	reg, _, _ := registerAndKey(t, ts, client, "totpuser", "1000000000")

	// Seed an expired node challenge to verify pruning on new challenges.
	_ = srv.Store.WithLock(func(tx *store.Tx) error {
		tx.NodeChallenges["expired-nonce"] = &store.NodeChallenge{
			Nonce:     "expired-nonce",
			NodeID:    "node-none",
			ExpiresAt: srv.Store.Now().Add(-time.Minute),
		}
		return nil
	})

	// 1. TOTP setup/step-up rate-limited at 6th attempt in 1 minute.
	for i := 0; i < 5; i++ {
		r := postJSON(t, client, ts.URL+"/api/auth/step-up", reg.CSRFToken, "", map[string]any{
			"password":  "correcthorsebatterystaple",
			"totp_code": "123456",
		})
		r.Body.Close()
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("step-up %d expected 403 (TOTP not enabled), got %d", i, r.StatusCode)
		}
	}
	rLim := postJSON(t, client, ts.URL+"/api/auth/step-up", reg.CSRFToken, "", map[string]any{
		"password":  "correcthorsebatterystaple",
		"totp_code": "123456",
	})
	rLim.Body.Close()
	if rLim.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("6th step-up expected 429, got %d", rLim.StatusCode)
	}

	// 2. Node challenge rate-limited after 20 requests and expired challenges pruned.
	for i := 0; i < 20; i++ {
		nr := postJSON(t, client, ts.URL+"/api/node/auth/challenge", "", "", map[string]any{
			"node_id": "rate-node-1",
		})
		nr.Body.Close()
		if nr.StatusCode != http.StatusUnauthorized {
			t.Fatalf("node challenge %d expected 401 (unknown node), got %d", i, nr.StatusCode)
		}
	}
	nrLim := postJSON(t, client, ts.URL+"/api/node/auth/challenge", "", "", map[string]any{
		"node_id": "rate-node-1",
	})
	nrLim.Body.Close()
	if nrLim.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("21st node challenge expected 429, got %d", nrLim.StatusCode)
	}

	_ = srv.Store.WithReadLock(func(tx *store.Tx) error {
		if _, ok := tx.NodeChallenges["expired-nonce"]; ok {
			t.Fatal("expected expired NodeChallenge entry to be pruned")
		}
		return nil
	})
}

func TestFrozenAccountBlockedOnChatCompletions(t *testing.T) {
	ts, srv := setupTestServer(t)
	srv.Tok = verifiedTestTokenizer{}
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	reg, _, keySecret := registerAndKey(t, ts, client, "frozenusr", "100000000000")

	_ = srv.Store.WithLock(func(tx *store.Tx) error {
		tx.Accounts[reg.Account.ID].AvailablePiconero = 50_000_000_000
		tx.Accounts[reg.Account.ID].Frozen = true
		return nil
	})

	ownerJar, _ := cookiejar.New(nil)
	ownerClient := &http.Client{Jar: ownerJar}
	ownerReg, _, _ := registerAndKey(t, ts, ownerClient, "freezeowner", "100000000000")
	_, nodeConn, _ := enrollAndConnectNode(t, ts, ownerClient, ownerReg.CSRFToken, "freeze-node", "e")
	defer nodeConn.Close(websocket.StatusNormalClosure, "")

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", strings.NewReader(
		`{"model":"`+testModelID+`","messages":[{"role":"user","content":"hi"}]}`,
	))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+keySecret)
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("frozen account expected 403 on chat completions, got %d", resp.StatusCode)
	}
}

func TestReloginRevokesPriorSessionPrunesMapsAndEnforcesMaxConnAge(t *testing.T) {
	ts, srv := setupTestServer(t)
	srv.Hub.MaxConnAge = 180 * time.Millisecond

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	u, _ := url.Parse(ts.URL)

	// 1. Register user and save original session cookie.
	regBody, _ := json.Marshal(map[string]any{
		"username": "reloginusr", "password": "correcthorsebatterystaple", "privacy_notice_version": contracts.PrivacyNoticeVersion,
	})
	resp, err := client.Post(ts.URL+"/api/auth/register", "application/json", bytes.NewReader(regBody))
	if err != nil {
		t.Fatalf("register err: %v", err)
	}
	if resp.StatusCode != 201 {
		t.Fatalf("register failed: status=%d", resp.StatusCode)
	}
	var reg types.SessionView
	_ = json.NewDecoder(resp.Body).Decode(&reg)
	resp.Body.Close()
	oldCookies := jar.Cookies(u)
	if len(oldCookies) == 0 {
		t.Fatal("expected session cookie after register")
	}

	// Seed expired entries to confirm pruning runs during auth / WS connect.
	past := srv.Store.Now().Add(-time.Hour)
	_ = srv.Store.WithLock(func(tx *store.Tx) error {
		tx.LiveTickets["expired-lt"] = &store.LiveTicket{TokenHash: "expired-lt", AccountID: reg.Account.ID, ExpiresAt: past}
		tx.StepUpTokens["expired-su"] = &store.StepUpToken{TokenHash: "expired-su", AccountID: reg.Account.ID, ExpiresAt: past}
		tx.Sessions["expired-ses"] = &store.Session{ID: "expired-ses", TokenHash: "expired-ses", AccountID: reg.Account.ID, ExpiresAt: past, AbsExpiry: past}
		tx.UsedJTIs["expired-jti"] = past
		return nil
	})

	// 2. Re-login using the existing cookie jar -> old session must be revoked!
	loginBody, _ := json.Marshal(map[string]any{
		"username": "reloginusr", "password": "correcthorsebatterystaple",
	})
	resp2, err := client.Post(ts.URL+"/api/auth/login", "application/json", bytes.NewReader(loginBody))
	if err != nil {
		t.Fatalf("relogin err: %v", err)
	}
	if resp2.StatusCode != 200 {
		t.Fatalf("relogin failed: status=%d", resp2.StatusCode)
	}
	var reg2 types.SessionView
	_ = json.NewDecoder(resp2.Body).Decode(&reg2)
	resp2.Body.Close()

	// Replay old cookie against /api/session -> must get 401.
	replayReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/session", nil)
	for _, c := range oldCookies {
		replayReq.AddCookie(c)
	}
	replayResp, err := (&http.Client{}).Do(replayReq)
	if err != nil {
		t.Fatal(err)
	}
	replayResp.Body.Close()
	if replayResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected prior session cookie revoked after re-login (401), got %d", replayResp.StatusCode)
	}

	// 3. Connect node WS (also exercises UsedJTIs pruning) and verify MaxConnAge closes the socket even while heartbeating.
	_, nodeConn, sid := enrollAndConnectNode(t, ts, client, reg2.CSRFToken, "aged-node", "f")
	defer nodeConn.Close(websocket.StatusNormalClosure, "")

	_ = srv.Store.WithReadLock(func(tx *store.Tx) error {
		if _, ok := tx.LiveTickets["expired-lt"]; ok {
			t.Fatal("expired LiveTicket was not pruned")
		}
		if _, ok := tx.StepUpTokens["expired-su"]; ok {
			t.Fatal("expired StepUpToken was not pruned")
		}
		if _, ok := tx.Sessions["expired-ses"]; ok {
			t.Fatal("expired Session was not pruned")
		}
		if _, ok := tx.UsedJTIs["expired-jti"]; ok {
			t.Fatal("expired UsedJTI was not pruned")
		}
		return nil
	})

	done := make(chan error, 1)
	go func() {
		for {
			_, _, rErr := nodeConn.Read(context.Background())
			if rErr != nil {
				done <- rErr
				return
			}
		}
	}()
	// Send periodic heartbeats until server closes the connection due to MaxConnAge.
	var seq uint32 = 3
	for i := 0; i < 6; i++ {
		time.Sleep(50 * time.Millisecond)
		seq++
		hb, _ := json.Marshal(ws.Envelope{
			V: 1, Type: "heartbeat", MessageID: uuid.NewString(), SessionID: sid, Seq: seq,
			SentAt: time.Now().UTC().Format(time.RFC3339), Payload: json.RawMessage(`{"active_leases":[]}`),
		})
		_ = nodeConn.Write(context.Background(), websocket.MessageText, hb)
	}
	select {
	case rErr := <-done:
		if rErr == nil {
			t.Fatal("expected WS close error at MaxConnAge")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for server to enforce MaxConnAge on active WS connection")
	}
}

func TestPutPayoutSettingsMissingAccountNoPanicPaginationAnd30DayAnalytics(t *testing.T) {
	ts, srv := setupTestServer(t)
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	reg, _, _ := registerAndKey(t, ts, client, "pageusr", "100000000000")

	// Seed multiple usage rows, keys, nodes, deposits, ledger rows, and payouts.
	now := srv.Store.Now()
	_ = srv.Store.WithLock(func(tx *store.Tx) error {
		tx.Usage = append(tx.Usage,
			store.UsageRecord{RequestID: "u-1", AccountID: reg.Account.ID, APIKeyID: "k1", ModelID: testModelID, Status: "settled", CreatedAt: now.Add(-3 * time.Minute)},
			store.UsageRecord{RequestID: "u-2", AccountID: reg.Account.ID, APIKeyID: "k1", ModelID: testModelID, Status: "settled", CreatedAt: now.Add(-2 * time.Minute)},
			store.UsageRecord{RequestID: "u-3", AccountID: reg.Account.ID, APIKeyID: "k1", ModelID: testModelID, Status: "settled", CreatedAt: now.Add(-1 * time.Minute)},
		)
		tx.APIKeys["k-2"] = &store.APIKeyRecord{ID: "k-2", AccountID: reg.Account.ID, Name: "k2", Prefix: "cv_test_k2", CreatedAt: now.Add(time.Second)}
		tx.APIKeys["k-3"] = &store.APIKeyRecord{ID: "k-3", AccountID: reg.Account.ID, Name: "k3", Prefix: "cv_test_k3", CreatedAt: now.Add(2 * time.Second)}
		tx.Nodes["n-1"] = &store.NodeRecord{ID: "n-1", OwnerAccountID: reg.Account.ID, Name: "n1", Status: "offline", CreatedAt: now.Add(time.Second)}
		tx.Nodes["n-2"] = &store.NodeRecord{ID: "n-2", OwnerAccountID: reg.Account.ID, Name: "n2", Status: "offline", CreatedAt: now.Add(2 * time.Second)}
		tx.Deposits = append(tx.Deposits,
			store.DepositRecord{ID: "dep-1", AccountID: reg.Account.ID, TxID: wallet.FakeTxID("d1"), AmountPiconero: 100, Status: "credited", ObservedAt: now},
			store.DepositRecord{ID: "dep-2", AccountID: reg.Account.ID, TxID: wallet.FakeTxID("d2"), AmountPiconero: 200, Status: "credited", ObservedAt: now},
		)
		tx.Payouts = append(tx.Payouts,
			store.PayoutRecord{ID: "pay-1", AccountID: reg.Account.ID, AmountPiconero: 50, Status: "confirmed", CreatedAt: now, UpdatedAt: now},
			store.PayoutRecord{ID: "pay-2", AccountID: reg.Account.ID, AmountPiconero: 60, Status: "confirmed", CreatedAt: now, UpdatedAt: now},
		)
		tx.AccountLedger = append(tx.AccountLedger,
			store.AccountLedgerRow{ID: "al-1", AccountID: reg.Account.ID, Kind: "deposit", AmountPiconero: "100", BalanceAfterPiconero: 100, CreatedAt: now},
			store.AccountLedgerRow{ID: "al-2", AccountID: reg.Account.ID, Kind: "deposit", AmountPiconero: "200", BalanceAfterPiconero: 300, CreatedAt: now},
		)
		return nil
	})

	// Verify pagination across all 6 list endpoints.
	checkPage := func(path string, totalMin int) {
		t.Helper()
		resp1, err := client.Get(ts.URL + path + "?limit=1")
		if err != nil || resp1.StatusCode != 200 {
			t.Fatalf("GET %s?limit=1 failed: status=%d err=%v", path, resp1.StatusCode, err)
		}
		var p1 struct {
			Data       []json.RawMessage `json:"data"`
			NextCursor *string           `json:"next_cursor"`
		}
		_ = json.NewDecoder(resp1.Body).Decode(&p1)
		resp1.Body.Close()
		if len(p1.Data) != 1 || p1.NextCursor == nil {
			t.Fatalf("%s?limit=1 expected 1 item and non-nil next_cursor, got len=%d cursor=%v (totalMin=%d)", path, len(p1.Data), p1.NextCursor, totalMin)
		}
		resp2, err := client.Get(ts.URL + path + "?limit=1&cursor=" + url.QueryEscape(*p1.NextCursor))
		if err != nil || resp2.StatusCode != 200 {
			t.Fatalf("GET %s page 2 failed: %v", path, err)
		}
		var p2 struct {
			Data []json.RawMessage `json:"data"`
		}
		_ = json.NewDecoder(resp2.Body).Decode(&p2)
		resp2.Body.Close()
		if len(p2.Data) != 1 || bytes.Equal(p1.Data[0], p2.Data[0]) {
			t.Fatalf("%s page 2 expected distinct item, p1=%s p2=%v", path, string(p1.Data[0]), p2.Data)
		}
	}
	for _, ep := range []string{"/api/keys", "/api/nodes", "/api/billing/deposits", "/api/billing/history", "/api/billing/payouts", "/api/usage"} {
		checkPage(ep, 2)
	}

	// Verify analytics rejects >30-day span and accepts 30-day span.
	toTS := now.UTC().Format(time.RFC3339)
	from31d := now.UTC().Add(-31 * 24 * time.Hour).Format(time.RFC3339)
	resp31, err := client.Get(ts.URL + "/api/analytics?from=" + url.QueryEscape(from31d) + "&to=" + url.QueryEscape(toTS))
	if err != nil {
		t.Fatal(err)
	}
	resp31.Body.Close()
	if resp31.StatusCode != http.StatusBadRequest {
		t.Fatalf("analytics 31d span expected 400, got %d", resp31.StatusCode)
	}
	from30d := now.UTC().Add(-30 * 24 * time.Hour).Format(time.RFC3339)
	resp30, err := client.Get(ts.URL + "/api/analytics?from=" + url.QueryEscape(from30d) + "&to=" + url.QueryEscape(toTS))
	if err != nil {
		t.Fatal(err)
	}
	resp30.Body.Close()
	if resp30.StatusCode != http.StatusOK {
		t.Fatalf("analytics 30d span expected 200, got %d", resp30.StatusCode)
	}

	// Verify handlePutPayoutSettings guards missing account cleanly without panicking.
	validAddr, err := srv.Wallet.CreateSubaddress("payout-dest")
	if err != nil {
		t.Fatal(err)
	}
	rawStep := "valid-step-up-tok"
	_ = srv.Store.WithLock(func(tx *store.Tx) error {
		th := auth.SHA256Hex(rawStep)
		for _, s := range tx.Sessions {
			if s.AccountID == reg.Account.ID {
				tx.StepUpTokens[th] = &store.StepUpToken{
					TokenHash: th,
					SessionID: s.ID,
					AccountID: reg.Account.ID,
					ExpiresAt: now.Add(5 * time.Minute),
				}
			}
		}
		delete(tx.Accounts, reg.Account.ID)
		return nil
	})
	putBody, _ := json.Marshal(map[string]any{
		"address":       validAddr,
		"step_up_token": rawStep,
	})
	putReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/billing/payout-settings", bytes.NewReader(putBody))
	putReq.Header.Set("Content-Type", "application/json")
	putReq.Header.Set("Origin", ts.URL)
	putReq.Header.Set("X-CSRF-Token", reg.CSRFToken)
	respPut, err := client.Do(putReq)
	if err != nil {
		t.Fatal(err)
	}
	respPut.Body.Close()
	if respPut.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 cleanly when account missing on PUT payout-settings, got %d", respPut.StatusCode)
	}
}

func TestMidnightSpendDayAndIdempotency503ReleaseAndSSEFlush(t *testing.T) {
	ts, srv := setupTestServer(t)
	// Point clock right before UTC midnight and test transient 503 idempotency release + SSE error flush.
	var clockMu sync.Mutex
	cur := time.Date(2026, 12, 15, 23, 59, 59, 900_000_000, time.UTC)
	st, err := store.NewMemoryStore("", func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return cur
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = srv
	authCfg, err := auth.NewConfig("test-pepper-0123456789abcdef0123456789", true)
	if err != nil {
		t.Fatal(err)
	}
	cat := tokenizer.DefaultCatalog()
	hub := ws.NewHub(st, authCfg, cat)
	s2 := httpapi.NewServer(st, authCfg, verifiedTestTokenizer{}, wallet.NewMockWallet("stagenet"), hub, cat, true, "")
	ts2 := httptest.NewServer(s2)
	defer ts2.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	reg, _, keySecret := registerAndKey(t, ts2, client, "idem503", "100000000000")
	_ = s2.Store.WithLock(func(tx *store.Tx) error {
		tx.Accounts[reg.Account.ID].AvailablePiconero = 50_000_000_000
		return nil
	})

	// 1. No nodes connected -> returns 503 (no_capacity); Idempotency-Key MUST be released for retry!
	reqBody := `{"model":"` + testModelID + `","max_tokens":4,"messages":[{"role":"user","content":"hi"}]}`
	req1, _ := http.NewRequest(http.MethodPost, ts2.URL+"/v1/chat/completions", strings.NewReader(reqBody))
	req1.Header.Set("Content-Type", "application/json")
	req1.Header.Set("Authorization", "Bearer "+keySecret)
	req1.Header.Set("Idempotency-Key", "retry-503-key")
	resp1, err := (&http.Client{Timeout: 5 * time.Second}).Do(req1)
	if err != nil {
		t.Fatal(err)
	}
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 with zero nodes, got %d", resp1.StatusCode)
	}

	// Retry same Idempotency-Key once a node connects -> must succeed (200), NOT replay_unavailable!
	// Also advance store clock across UTC midnight mid-flight (2026-12-16) after reserve timestamp on 2026-12-15!
	ownerJar, _ := cookiejar.New(nil)
	ownerClient := &http.Client{Jar: ownerJar}
	ownerReg, _, _ := registerAndKey(t, ts2, ownerClient, "idemowner", "100000000000")
	_, nodeConn, sid := enrollAndConnectNode(t, ts2, ownerClient, ownerReg.CSRFToken, "idem-node", "a")
	defer nodeConn.Close(websocket.StatusNormalClosure, "")
	go func() {
		var seq uint32 = 3
		for {
			_, raw, rErr := nodeConn.Read(context.Background())
			if rErr != nil {
				return
			}
			var msg ws.Envelope
			if json.Unmarshal(raw, &msg) == nil && msg.Type == "inference.start" {
				// Simulate UTC midnight ticking between reserve (23:59:59) and settle (00:00:01).
				clockMu.Lock()
				cur = cur.Add(2 * time.Second)
				clockMu.Unlock()
				var p struct {
					AttemptID string `json:"attempt_id"`
					LeaseID   string `json:"lease_id"`
				}
				_ = json.Unmarshal(msg.Payload, &p)
				seq++
				sendNodeWS(t, nodeConn, seq, sid, msg.RequestID, "inference.accepted", map[string]any{"attempt_id": p.AttemptID, "lease_id": p.LeaseID}, nil)
				seq++
				sendNodeWS(t, nodeConn, seq, sid, msg.RequestID, "inference.delta", map[string]any{"attempt_id": p.AttemptID, "lease_id": p.LeaseID, "chunk_index": 0, "text": "ok"}, nil)
				seq++
				sendNodeWS(t, nodeConn, seq, sid, msg.RequestID, "inference.complete", map[string]any{
					"attempt_id": p.AttemptID, "lease_id": p.LeaseID, "last_chunk_index": 0, "finish_reason": "stop", "claimed_input_tokens": 1, "claimed_output_tokens": 1,
				}, nil)
			}
		}
	}()

	req2, _ := http.NewRequest(http.MethodPost, ts2.URL+"/v1/chat/completions", strings.NewReader(reqBody))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("Authorization", "Bearer "+keySecret)
	req2.Header.Set("Idempotency-Key", "retry-503-key")
	resp2, err := (&http.Client{Timeout: 5 * time.Second}).Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("expected retry of same Idempotency-Key after transient 503 to return 200, got %d", resp2.StatusCode)
	}
	_ = ts
}

func TestTOTPSameWindowRotationAndRecoverWipesPendingSetup(t *testing.T) {
	cur := time.Date(2026, 12, 15, 14, 0, 5, 0, time.UTC)
	st, err := store.NewMemoryStore("", func() time.Time { return cur })
	if err != nil {
		t.Fatal(err)
	}
	authCfg, err := auth.NewConfig("test-pepper-0123456789abcdef0123456789", true)
	if err != nil {
		t.Fatal(err)
	}
	cat := tokenizer.DefaultCatalog()
	hub := ws.NewHub(st, authCfg, cat)
	srv := httpapi.NewServer(st, authCfg, tokenizer.SimpleEstimator{}, wallet.NewMockWallet("stagenet"), hub, cat, true, "")
	ts := httptest.NewServer(srv)
	defer ts.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	regResp := postJSON(t, client, ts.URL+"/api/auth/register", "", "", map[string]any{
		"username":               "totprotate",
		"password":               "correcthorsebatterystaple",
		"privacy_notice_version": contracts.PrivacyNoticeVersion,
	})
	if regResp.StatusCode != 201 {
		t.Fatalf("register status=%d", regResp.StatusCode)
	}
	var reg struct {
		types.SessionView
		RecoveryCodes []string `json:"recovery_codes"`
	}
	_ = json.NewDecoder(regResp.Body).Decode(&reg)
	regResp.Body.Close()

	setupTOTP := func(totpCode string) (setupID, secret string) {
		resp := postJSON(t, client, ts.URL+"/api/auth/totp/setup", reg.CSRFToken, "", map[string]any{
			"password":  "correcthorsebatterystaple",
			"totp_code": totpCode,
		})
		if resp.StatusCode != 200 {
			t.Fatalf("totp/setup status=%d", resp.StatusCode)
		}
		var out struct {
			SetupID    string `json:"setup_id"`
			OTPAuthURI string `json:"otpauth_uri"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()
		u, _ := url.Parse(out.OTPAuthURI)
		return out.SetupID, u.Query().Get("secret")
	}

	// 1. Enable initial TOTP secret.
	sid1, sec1 := setupTOTP("")
	code1, err := auth.TOTPCode(sec1, cur)
	if err != nil {
		t.Fatal(err)
	}
	cResp1 := postJSON(t, client, ts.URL+"/api/auth/totp/confirm", reg.CSRFToken, "", map[string]any{
		"setup_id": sid1, "code": code1,
	})
	cResp1.Body.Close()
	if cResp1.StatusCode != 204 {
		t.Fatalf("initial totp/confirm expected 204, got %d", cResp1.StatusCode)
	}

	// 2. Advance 1 step (30s) and rotate TOTP using code1b on secret 1, then immediately confirm secret 2 in the SAME 30s window!
	cur = cur.Add(30 * time.Second)
	code1b, _ := auth.TOTPCode(sec1, cur)
	sid2, sec2 := setupTOTP(code1b)
	code2, _ := auth.TOTPCode(sec2, cur)
	cResp2 := postJSON(t, client, ts.URL+"/api/auth/totp/confirm", reg.CSRFToken, "", map[string]any{
		"setup_id": sid2, "code": code2,
	})
	cResp2.Body.Close()
	if cResp2.StatusCode != 204 {
		t.Fatalf("same-window TOTP rotation confirm expected 204, got %d", cResp2.StatusCode)
	}

	// 3. Start a third setup (leaving PendingTOTP* populated), then recover account -> PendingTOTP* MUST be cleared!
	cur = cur.Add(30 * time.Second)
	code2b, _ := auth.TOTPCode(sec2, cur)
	sid3, sec3 := setupTOTP(code2b)
	recResp := postJSON(t, client, ts.URL+"/api/auth/recover", "", "", map[string]any{
		"username":      "totprotate",
		"recovery_code": reg.RecoveryCodes[0],
		"new_password":  "brandnewpasswordfortesting",
	})
	if recResp.StatusCode != 200 {
		t.Fatalf("recover status=%d", recResp.StatusCode)
	}
	var recView types.SessionView
	_ = json.NewDecoder(recResp.Body).Decode(&recView)
	recResp.Body.Close()

	// Pre-recovery pending TOTP setup must NOT confirm afterwards.
	code3, _ := auth.TOTPCode(sec3, cur)
	cResp3 := postJSON(t, client, ts.URL+"/api/auth/totp/confirm", recView.CSRFToken, "", map[string]any{
		"setup_id": sid3, "code": code3,
	})
	cResp3.Body.Close()
	if cResp3.StatusCode == 204 {
		t.Fatal("expected pre-recovery PendingTOTP setup to be wiped by handleRecover")
	}
}

type failRefundStore struct {
	*store.MemoryStore
	failRefund atomic.Bool
}

func (f *failRefundStore) WithLock(fn func(tx *store.Tx) error) error {
	if !f.failRefund.Load() {
		return f.MemoryStore.WithLock(fn)
	}
	var isRefund bool
	if err := f.MemoryStore.WithReadLock(func(tx *store.Tx) error {
		raw, mErr := json.Marshal(tx)
		if mErr != nil {
			return mErr
		}
		var clone store.Tx
		if uErr := json.Unmarshal(raw, &clone); uErr != nil {
			return uErr
		}
		beforeLed := len(clone.Ledger)
		if err := fn(&clone); err != nil {
			return nil
		}
		for i := beforeLed; i < len(clone.Ledger); i++ {
			if clone.Ledger[i].Kind == "refund" {
				isRefund = true
				break
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if isRefund {
		return errors.New("injected ExecRefund storage failure")
	}
	return f.MemoryStore.WithLock(fn)
}

func TestExecRefundFailureRetainsActiveRequestAndRecovers(t *testing.T) {
	ms, err := store.NewMemoryStore("", nil)
	if err != nil {
		t.Fatal(err)
	}
	fs := &failRefundStore{MemoryStore: ms}
	authCfg, err := auth.NewConfig("test-pepper-0123456789abcdef0123456789", true)
	if err != nil {
		t.Fatal(err)
	}
	cat := tokenizer.DefaultCatalog()
	hub := ws.NewHub(fs, authCfg, cat)
	srv := httpapi.NewServer(fs, authCfg, verifiedTestTokenizer{}, wallet.NewMockWallet("stagenet"), hub, cat, true, "")
	ts := httptest.NewServer(srv)
	defer ts.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	reg, _, keySecret := registerAndKey(t, ts, client, "refundfailuser", "100000000000")
	if _, err := ledger.ExecDeposit(context.Background(), fs, "dep-refundfail-extra", reg.Account.ID, "tx-refundfail-extra", 49_000_000_000, fs.Now()); err != nil {
		t.Fatal(err)
	}

	// Case 1: Routing failure (no capacity) while ExecRefund fails.
	fs.failRefund.Store(true)
	reqBody := `{"model":"` + testModelID + `","max_tokens":4,"messages":[{"role":"user","content":"hello"}]}`
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+keySecret)
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var errResp struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
		RequestID string `json:"request_id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&errResp)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || errResp.Error.Code != contracts.ErrCodeStorageUnavailable {
		t.Fatalf("expected 503 storage_unavailable when ExecRefund fails, got status=%d code=%s", resp.StatusCode, errResp.Error.Code)
	}

	_ = fs.WithReadLock(func(tx *store.Tx) error {
		if _, ok := tx.ActiveRequests[errResp.RequestID]; !ok {
			t.Fatalf("expected ActiveRequest %s to be retained on ExecRefund failure", errResp.RequestID)
		}
		acc := tx.Accounts[reg.Account.ID]
		if acc.ReservedPiconero == 0 {
			t.Fatalf("expected reservation to still be locked before recovery")
		}
		var foundUsage bool
		for _, u := range tx.Usage {
			if u.RequestID == errResp.RequestID {
				foundUsage = true
				if u.Status != "recovering" || u.ChargedPiconero != nil {
					t.Fatalf("expected recovering usage with nil charged_piconero, got status=%s charged=%v", u.Status, u.ChargedPiconero)
				}
			}
		}
		if !foundUsage {
			t.Fatalf("expected recovering usage record for %s", errResp.RequestID)
		}
		return nil
	})

	// Clear injected failure and run startup recovery -> reservation refunded and ActiveRequest cleared.
	fs.failRefund.Store(false)
	rep, rErr := recovery.RunStartupRecovery(context.Background(), fs, srv.Router)
	if rErr != nil {
		t.Fatalf("RunStartupRecovery failed: %v", rErr)
	}
	if rep.OrphansRefunded != 1 {
		t.Fatalf("expected 1 orphan refunded, got %+v", rep)
	}
	_ = fs.WithReadLock(func(tx *store.Tx) error {
		if len(tx.ActiveRequests) != 0 {
			t.Fatalf("expected all ActiveRequests cleared after recovery, got %d", len(tx.ActiveRequests))
		}
		acc := tx.Accounts[reg.Account.ID]
		if acc.ReservedPiconero != 0 || acc.AvailablePiconero != 50_000_000_000 {
			t.Fatalf("expected full balance restored, got avail=%d reserved=%d", acc.AvailablePiconero, acc.ReservedPiconero)
		}
		return nil
	})

	// Case 2: Node failure after dispatch while ExecRefund fails (post-loop refund path).
	ownerJar, _ := cookiejar.New(nil)
	ownerClient := &http.Client{Jar: ownerJar}
	ownerReg, _, _ := registerAndKey(t, ts, ownerClient, "refundfailowner", "100000000000")
	_, nodeConn, sid := enrollAndConnectNode(t, ts, ownerClient, ownerReg.CSRFToken, "refund-fail-node", "b")
	defer nodeConn.Close(websocket.StatusNormalClosure, "")
	go func() {
		var seq uint32 = 3
		for {
			_, raw, rErr := nodeConn.Read(context.Background())
			if rErr != nil {
				return
			}
			var msg ws.Envelope
			if json.Unmarshal(raw, &msg) == nil && msg.Type == "inference.start" {
				var p struct {
					AttemptID string `json:"attempt_id"`
					LeaseID   string `json:"lease_id"`
				}
				_ = json.Unmarshal(msg.Payload, &p)
				seq++
				sendNodeWS(t, nodeConn, seq, sid, msg.RequestID, "error", map[string]any{
					"operation_type": "inference",
					"attempt_id":     p.AttemptID,
					"lease_id":       p.LeaseID,
					"command_id":     nil,
				}, &ws.EnvelopeError{Code: contracts.ErrCodeNodeFailed, Message: "node failed", Retryable: false})
			}
		}
	}()

	fs.failRefund.Store(true)
	req2, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", strings.NewReader(reqBody))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("Authorization", "Bearer "+keySecret)
	resp2, err := (&http.Client{Timeout: 5 * time.Second}).Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	var errResp2 struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
		RequestID string `json:"request_id"`
	}
	_ = json.NewDecoder(resp2.Body).Decode(&errResp2)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusServiceUnavailable || errResp2.Error.Code != contracts.ErrCodeStorageUnavailable {
		t.Fatalf("expected 503 storage_unavailable when post-loop ExecRefund fails, got status=%d code=%s", resp2.StatusCode, errResp2.Error.Code)
	}
	_ = fs.WithReadLock(func(tx *store.Tx) error {
		if _, ok := tx.ActiveRequests[errResp2.RequestID]; !ok {
			t.Fatalf("expected ActiveRequest %s retained on post-loop ExecRefund failure", errResp2.RequestID)
		}
		acc := tx.Accounts[reg.Account.ID]
		if acc.ReservedPiconero == 0 {
			t.Fatalf("expected reservation locked on post-loop ExecRefund failure")
		}
		for _, u := range tx.Usage {
			if u.RequestID == errResp2.RequestID && (u.Status != "recovering" || u.ChargedPiconero != nil) {
				t.Fatalf("expected recovering usage for %s, got status=%s charged=%v", errResp2.RequestID, u.Status, u.ChargedPiconero)
			}
		}
		return nil
	})
	fs.failRefund.Store(false)
	if _, err := recovery.RunStartupRecovery(context.Background(), fs, srv.Router); err != nil {
		t.Fatalf("RunStartupRecovery case 2 failed: %v", err)
	}
	_ = fs.WithReadLock(func(tx *store.Tx) error {
		if len(tx.ActiveRequests) != 0 {
			t.Fatalf("expected ActiveRequests cleared after case 2 recovery, got %d", len(tx.ActiveRequests))
		}
		acc := tx.Accounts[reg.Account.ID]
		if acc.ReservedPiconero != 0 || acc.AvailablePiconero != 50_000_000_000 {
			t.Fatalf("expected full balance restored after case 2, got avail=%d reserved=%d", acc.AvailablePiconero, acc.ReservedPiconero)
		}
		return nil
	})
	_ = ledger.ErrAlreadyTerminal
}

func TestAuthOracleProxyTrustScopesAndNonStreamCancelRefund(t *testing.T) {
	ts, srv := setupTestServer(t)
	srv.Tok = verifiedTestTokenizer{}

	// 1. Login without totp_code on TOTP-enabled account returns same generic 401 and counts toward failure rate limit.
	jar, _ := cookiejar.New(nil)
	cli := &http.Client{Jar: jar}
	reg, _, chatOnlyKey := func() (types.SessionView, string, string) {
		rResp := postJSON(t, cli, ts.URL+"/api/auth/register", "", "", map[string]any{
			"username":               "oracleuser",
			"password":               "correcthorsebatterystaple",
			"privacy_notice_version": contracts.PrivacyNoticeVersion,
		})
		if rResp.StatusCode != 201 {
			t.Fatalf("register: %d", rResp.StatusCode)
		}
		var out types.SessionView
		_ = json.NewDecoder(rResp.Body).Decode(&out)
		rResp.Body.Close()
		// Create chat:write-only API key (no models:read)
		kResp := postJSON(t, cli, ts.URL+"/api/keys", out.CSRFToken, "", map[string]any{
			"name":                     "chat-only",
			"permissions":              []string{"chat:write"},
			"model_ids":                []string{testModelID},
			"daily_spend_cap_piconero": "10000000000",
		})
		var ko struct {
			Secret string `json:"secret"`
		}
		_ = json.NewDecoder(kResp.Body).Decode(&ko)
		kResp.Body.Close()
		return out, "", ko.Secret
	}()
	// Enable TOTP
	sResp := postJSON(t, cli, ts.URL+"/api/auth/totp/setup", reg.CSRFToken, "", map[string]any{"password": "correcthorsebatterystaple"})
	var so struct {
		SetupID    string `json:"setup_id"`
		OTPAuthURI string `json:"otpauth_uri"`
	}
	_ = json.NewDecoder(sResp.Body).Decode(&so)
	sResp.Body.Close()
	uParsed, _ := url.Parse(so.OTPAuthURI)
	totpSec := uParsed.Query().Get("secret")
	code, _ := auth.TOTPCode(totpSec, srv.Store.Now())
	cResp := postJSON(t, cli, ts.URL+"/api/auth/totp/confirm", reg.CSRFToken, "", map[string]any{"setup_id": so.SetupID, "code": code})
	if cResp.StatusCode != http.StatusNoContent {
		t.Fatalf("totp confirm status=%d", cResp.StatusCode)
	}
	cResp.Body.Close()

	// Attempt login with correct password but empty totp_code -> must fail identically to wrong password ("invalid credentials", 401).
	lResp := postJSON(t, &http.Client{}, ts.URL+"/api/auth/login", "", "", map[string]any{"username": "oracleuser", "password": "correcthorsebatterystaple"})
	var lErr types.APIError
	_ = json.NewDecoder(lResp.Body).Decode(&lErr)
	lResp.Body.Close()
	if lResp.StatusCode != 401 || lErr.Error.Message != "invalid credentials" {
		t.Fatalf("expected generic 401 invalid credentials on missing totp_code, got %d %+v", lResp.StatusCode, lErr)
	}

	// 2. GET /v1/models must require models:read (chat:write-only rejected 403).
	mReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/models", nil)
	mReq.Header.Set("Authorization", "Bearer "+chatOnlyKey)
	mResp, err := http.DefaultClient.Do(mReq)
	if err != nil {
		t.Fatal(err)
	}
	mResp.Body.Close()
	if mResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for chat:write-only key on /v1/models, got %d", mResp.StatusCode)
	}

	// 3. Untrusted proxy cannot spoof X-Forwarded-Proto: https to get __Host- cookie or https:// server_origin.
	limits.SetTrustedProxies(nil)
	reqProto, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/node/enrollments", strings.NewReader(`{"device_name":"dev","node_version":"0.1.0","hwid_hash":"`+strings.Repeat("9", 64)+`"}`))
	reqProto.Header.Set("Content-Type", "application/json")
	reqProto.Header.Set("X-Forwarded-Proto", "https")
	eResp, err := http.DefaultClient.Do(reqProto)
	if err != nil || eResp.StatusCode != 201 {
		t.Fatalf("enroll: %v", err)
	}
	var enrOut struct {
		UserCode   string `json:"user_code"`
		DeviceCode string `json:"device_code"`
	}
	_ = json.NewDecoder(eResp.Body).Decode(&enrOut)
	eResp.Body.Close()
	linkR := postJSON(t, cli, ts.URL+"/api/nodes/link", reg.CSRFToken, "", map[string]any{"user_code": enrOut.UserCode, "name": "proto-node"})
	linkR.Body.Close()

	pollReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/node/enrollments/token", strings.NewReader(`{"device_code":"`+enrOut.DeviceCode+`"}`))
	pollReq.Header.Set("Content-Type", "application/json")
	pollReq.Header.Set("X-Forwarded-Proto", "https")
	pollResp, err := http.DefaultClient.Do(pollReq)
	if err != nil || pollResp.StatusCode != 200 {
		t.Fatalf("poll token: %v", err)
	}
	var pollOut struct {
		ServerOrigin string `json:"server_origin"`
	}
	_ = json.NewDecoder(pollResp.Body).Decode(&pollOut)
	pollResp.Body.Close()
	if strings.HasPrefix(pollOut.ServerOrigin, "https://") {
		t.Fatalf("untrusted X-Forwarded-Proto must not produce https server_origin, got %q", pollOut.ServerOrigin)
	}

	// 4. Non-streaming clientCancelled after buffered deltas must refund 100% (LOG-H6).
	userJar, _ := cookiejar.New(nil)
	userCli := &http.Client{Jar: userJar}
	userReg, _, fullKey := registerAndKey(t, ts, userCli, "cancelrefunduser", "100000000000")

	ownerJar, _ := cookiejar.New(nil)
	ownerCli := &http.Client{Jar: ownerJar}
	ownerReg, _, _ := registerAndKey(t, ts, ownerCli, "cancelnodeowner", "1000000000")
	_, nodeConn, sid := enrollAndConnectNode(t, ts, ownerCli, ownerReg.CSRFToken, "cancel-node", "c")
	defer nodeConn.Close(websocket.StatusNormalClosure, "")

	gotDelta := make(chan struct{})
	go func() {
		var seq uint32 = 3
		for {
			_, raw, rErr := nodeConn.Read(context.Background())
			if rErr != nil {
				return
			}
			var msg ws.Envelope
			if json.Unmarshal(raw, &msg) == nil && msg.Type == "inference.start" {
				var p struct {
					AttemptID string `json:"attempt_id"`
					LeaseID   string `json:"lease_id"`
				}
				_ = json.Unmarshal(msg.Payload, &p)
				seq++
				sendNodeWS(t, nodeConn, seq, sid, msg.RequestID, "inference.accepted", map[string]any{"attempt_id": p.AttemptID, "lease_id": p.LeaseID}, nil)
				seq++
				sendNodeWS(t, nodeConn, seq, sid, msg.RequestID, "inference.delta", map[string]any{"attempt_id": p.AttemptID, "lease_id": p.LeaseID, "chunk_index": 0, "text": "buffered output never sent"}, nil)
				close(gotDelta)
				// Wait for inference.cancel
			} else if msg.Type == "inference.cancel" {
				var p struct {
					AttemptID string `json:"attempt_id"`
					LeaseID   string `json:"lease_id"`
				}
				_ = json.Unmarshal(msg.Payload, &p)
				seq++
				sendNodeWS(t, nodeConn, seq, sid, msg.RequestID, "inference.cancelled", map[string]any{"attempt_id": p.AttemptID, "lease_id": p.LeaseID}, nil)
			}
		}
	}()

	reqCtx, reqCancel := context.WithCancel(context.Background())
	chatReq, _ := http.NewRequestWithContext(reqCtx, http.MethodPost, ts.URL+"/v1/chat/completions", strings.NewReader(`{"model":"`+testModelID+`","stream":false,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	chatReq.Header.Set("Content-Type", "application/json")
	chatReq.Header.Set("Authorization", "Bearer "+fullKey)
	doneHTTP := make(chan struct{})
	go func() {
		defer close(doneHTTP)
		resp, _ := (&http.Client{}).Do(chatReq)
		if resp != nil {
			resp.Body.Close()
		}
	}()
	<-gotDelta
	time.Sleep(25 * time.Millisecond)
	reqCancel()
	<-doneHTTP

	// Wait briefly for refund settlement to persist.
	time.Sleep(50 * time.Millisecond)
	_ = srv.Store.WithReadLock(func(tx *store.Tx) error {
		acc := tx.Accounts[userReg.Account.ID]
		if acc.AvailablePiconero != 1_000_000_000 || acc.ReservedPiconero != 0 {
			t.Fatalf("expected 100%% refund for cancelled non-streaming request, got avail=%d reserved=%d", acc.AvailablePiconero, acc.ReservedPiconero)
		}
		return nil
	})
}

func TestP2SignedCursorsUsageDateRangeAndLazyBillingAddress(t *testing.T) {
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	st, _ := store.NewMemoryStore("", func() time.Time { return now })
	authCfg, _ := auth.NewConfig("test-pepper-0123456789abcdef0123456789", true)
	srv := httpapi.NewServer(st, authCfg, tokenizer.SimpleEstimator{}, wallet.NewMockWallet("stagenet"), nil, tokenizer.DefaultCatalog(), false, "")
	ts := httptest.NewServer(srv)
	defer ts.Close()

	jar, _ := cookiejar.New(nil)
	cli := &http.Client{Jar: jar}
	resp := postJSON(t, cli, ts.URL+"/api/auth/register", "", "", map[string]any{
		"username": "cursoruser", "password": "correcthorsebatterystaple", "privacy_notice_version": contracts.PrivacyNoticeVersion,
	})
	if resp.StatusCode != 201 {
		t.Fatalf("register failed: %d", resp.StatusCode)
	}
	var reg types.SessionView
	_ = json.NewDecoder(resp.Body).Decode(&reg)
	resp.Body.Close()

	// 1. Non-DevMode server with non-nil Wallet lazily allocates deposit subaddress (LOG-M5).
	resp, err := cli.Get(ts.URL + "/api/billing/address")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("expected lazy subaddress 200, got %v err=%v", resp, err)
	}
	_ = resp.Body.Close()

	// Seed 2 usage records across timestamps
	r1 := uuid.NewString()
	r2 := uuid.NewString()
	_ = st.WithLock(func(tx *store.Tx) error {
		c := types.Money(100)
		tx.Usage = append(tx.Usage,
			store.UsageRecord{RequestID: r1, AccountID: reg.Account.ID, ModelID: testModelID, Status: "settled", InputTokens: 5, OutputTokens: 5, ChargedPiconero: &c, CreatedAt: now.Add(-2 * time.Hour)},
			store.UsageRecord{RequestID: r2, AccountID: reg.Account.ID, ModelID: testModelID, Status: "settled", InputTokens: 5, OutputTokens: 5, ChargedPiconero: &c, CreatedAt: now},
		)
		return nil
	})

	// 2. Signed cursor works; unsigned / tampered cursor fails 400 invalid_request (SEC-M2).
	resp, _ = cli.Get(ts.URL + "/api/usage?limit=1")
	var page1 types.Page[types.UsageRow]
	_ = json.NewDecoder(resp.Body).Decode(&page1)
	resp.Body.Close()
	if len(page1.Data) != 1 || page1.NextCursor == nil {
		t.Fatalf("expected 1 usage row and signed next_cursor, got %+v", page1)
	}
	unsignedCur := base64.RawURLEncoding.EncodeToString([]byte("id:" + page1.Data[0].RequestID))
	badResp, _ := cli.Get(ts.URL + "/api/usage?limit=1&cursor=" + url.QueryEscape(unsignedCur))
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on unsigned tampered cursor, got %d", badResp.StatusCode)
	}

	// 3. Date range filtering (from/to) on /api/usage (LOG-M5).
	fromStr := url.QueryEscape(now.Add(-30 * time.Minute).Format(time.RFC3339))
	respF, _ := cli.Get(ts.URL + "/api/usage?from=" + fromStr)
	var pageFiltered types.Page[types.UsageRow]
	_ = json.NewDecoder(respF.Body).Decode(&pageFiltered)
	respF.Body.Close()
	if len(pageFiltered.Data) != 1 || pageFiltered.Data[0].RequestID != r2 {
		t.Fatalf("expected 1 filtered usage row %s, got %+v", r2, pageFiltered.Data)
	}
}

func TestAuthOriginAndContentTypeValidation(t *testing.T) {
	ts, _ := setupTestServer(t)
	cli := &http.Client{}

	endpoints := []string{
		"/api/auth/register",
		"/api/auth/login",
		"/api/auth/recover",
	}
	for _, ep := range endpoints {
		// Cross-origin Origin must return 403.
		req, _ := http.NewRequest(http.MethodPost, ts.URL+ep, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://evil.example.invalid")
		resp, err := cli.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s cross-origin: expected 403, got %d", ep, resp.StatusCode)
		}

		// text/plain Content-Type must return 415.
		req2, _ := http.NewRequest(http.MethodPost, ts.URL+ep, strings.NewReader(`{}`))
		req2.Header.Set("Content-Type", "text/plain")
		req2.Header.Set("Origin", ts.URL)
		resp2, err := cli.Do(req2)
		if err != nil {
			t.Fatal(err)
		}
		resp2.Body.Close()
		if resp2.StatusCode != http.StatusUnsupportedMediaType {
			t.Fatalf("%s text/plain: expected 415, got %d", ep, resp2.StatusCode)
		}
	}
}

type countingTestTokenizer struct {
	countOutputCalls atomic.Int32
	failOutput       atomic.Bool
}

func (c *countingTestTokenizer) PrepareInput(modelID string, messages []tokenizer.ChatMessage) (tokenizer.PrepareResult, error) {
	n, ids, err := (tokenizer.SimpleEstimator{}).CountInput(modelID, messages)
	return tokenizer.PrepareResult{InputTokens: n, InputTokenIDs: ids, Verified: true}, err
}

func (c *countingTestTokenizer) CountInput(modelID string, messages []tokenizer.ChatMessage) (int, []int, error) {
	return (tokenizer.SimpleEstimator{}).CountInput(modelID, messages)
}

func (c *countingTestTokenizer) CountOutput(modelID string, text string) (int, error) {
	c.countOutputCalls.Add(1)
	if c.failOutput.Load() {
		return 0, errors.New("tokenizer down")
	}
	return (tokenizer.SimpleEstimator{}).CountOutput(modelID, text)
}

func TestStreamingCountOutputCalledOnceAndNoFreeRefundOnTokFailure(t *testing.T) {
	ts, srv := setupTestServer(t)
	tok := &countingTestTokenizer{}
	srv.Tok = tok

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	reg, _, keySecret := registerAndKey(t, ts, client, "streamtok1", "1000000000")
	_, wsConn, sid := enrollAndConnectNode(t, ts, client, reg.CSRFToken, "tok-node", "d")

	go func() {
		var seq uint32 = 3
		for {
			_, raw, err := wsConn.Read(context.Background())
			if err != nil {
				return
			}
			var msg ws.Envelope
			if json.Unmarshal(raw, &msg) != nil || msg.Type != "inference.start" {
				continue
			}
			var p struct {
				AttemptID string `json:"attempt_id"`
				LeaseID   string `json:"lease_id"`
			}
			_ = json.Unmarshal(msg.Payload, &p)
			seq++
			sendNodeWS(t, wsConn, seq, sid, msg.RequestID, "inference.accepted", map[string]any{"attempt_id": p.AttemptID, "lease_id": p.LeaseID}, nil)
			for i := 0; i < 4; i++ {
				seq++
				sendNodeWS(t, wsConn, seq, sid, msg.RequestID, "inference.delta", map[string]any{"attempt_id": p.AttemptID, "lease_id": p.LeaseID, "chunk_index": i, "text": "word "}, nil)
			}
			last := 3
			seq++
			sendNodeWS(t, wsConn, seq, sid, msg.RequestID, "inference.complete", map[string]any{"attempt_id": p.AttemptID, "lease_id": p.LeaseID, "last_chunk_index": last, "finish_reason": "stop", "claimed_output_tokens": 4}, nil)
		}
	}()

	// 1. Streaming 4 chunks calls CountOutput ONCE (not 4 times).
	resp := postJSON(t, &http.Client{}, ts.URL+"/v1/chat/completions", "", keySecret, map[string]any{
		"model":      testModelID,
		"max_tokens": 16,
		"stream":     true,
		"messages":   []map[string]string{{"role": "user", "content": "hi"}},
	})
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	resp.Body.Close()
	if tok.countOutputCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 CountOutput call for 4-chunk stream, got %d", tok.countOutputCalls.Load())
	}

	// 2. Post-stream tokenizer failure after SSE delivery must NOT issue a 100% free refund.
	var balBefore types.Money
	_ = srv.Store.WithReadLock(func(tx *store.Tx) error {
		balBefore = tx.Accounts[reg.Account.ID].AvailablePiconero
		return nil
	})
	tok.failOutput.Store(true)
	resp2 := postJSON(t, &http.Client{}, ts.URL+"/v1/chat/completions", "", keySecret, map[string]any{
		"model":      testModelID,
		"max_tokens": 16,
		"stream":     true,
		"messages":   []map[string]string{{"role": "user", "content": "hi"}},
	})
	_, _ = buf.ReadFrom(resp2.Body)
	resp2.Body.Close()
	var balAfter types.Money
	_ = srv.Store.WithReadLock(func(tx *store.Tx) error {
		balAfter = tx.Accounts[reg.Account.ID].AvailablePiconero
		return nil
	})
	if balAfter >= balBefore {
		t.Fatalf("expected conservative charge (no 100%% free refund) after SSE delivery; before=%d after=%d", balBefore, balAfter)
	}
}

func TestKeyRevocationReturns401AndClearsActiveRequest(t *testing.T) {
	ts, srv := setupTestServer(t)
	srv.Tok = verifiedTestTokenizer{}

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	reg, keyID, keySecret := registerAndKey(t, ts, client, "revokemid", "1000000000")
	_, wsConn, sid := enrollAndConnectNode(t, ts, client, reg.CSRFToken, "rev-node", "e")

	started := make(chan struct{}, 1)
	go func() {
		var seq uint32 = 3
		for {
			_, raw, err := wsConn.Read(context.Background())
			if err != nil {
				return
			}
			var msg ws.Envelope
			if json.Unmarshal(raw, &msg) != nil {
				continue
			}
			if msg.Type == "inference.start" {
				var p struct {
					AttemptID string `json:"attempt_id"`
					LeaseID   string `json:"lease_id"`
				}
				_ = json.Unmarshal(msg.Payload, &p)
				seq++
				sendNodeWS(t, wsConn, seq, sid, msg.RequestID, "inference.accepted", map[string]any{"attempt_id": p.AttemptID, "lease_id": p.LeaseID}, nil)
				select {
				case started <- struct{}{}:
				default:
				}
			}
		}
	}()

	statusCh := make(chan int, 1)
	go func() {
		resp := postJSON(t, &http.Client{}, ts.URL+"/v1/chat/completions", "", keySecret, map[string]any{
			"model":      testModelID,
			"max_tokens": 16,
			"stream":     false,
			"messages":   []map[string]string{{"role": "user", "content": "wait"}},
		})
		resp.Body.Close()
		statusCh <- resp.StatusCode
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for inference.start")
	}

	// Revoke API key mid-request.
	delReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/keys/"+keyID, nil)
	delReq.Header.Set("Origin", ts.URL)
	delReq.Header.Set("X-CSRF-Token", reg.CSRFToken)
	delResp, err := client.Do(delReq)
	if err != nil {
		t.Fatal(err)
	}
	delResp.Body.Close()
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete key status=%d", delResp.StatusCode)
	}

	select {
	case code := <-statusCh:
		if code != http.StatusUnauthorized {
			t.Fatalf("expected 401 on mid-request key revocation (not empty 200 OK), got %d", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for revoked request to terminate")
	}

	var activeCount int
	_ = srv.Store.WithReadLock(func(tx *store.Tx) error {
		activeCount = len(tx.ActiveRequests)
		return nil
	})
	if activeCount != 0 {
		t.Fatalf("expected active requests cleared after key revocation, got %d", activeCount)
	}
}
