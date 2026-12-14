package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	contracts "github.com/johnlrt/deliciouscow/contracts/generated/go"
	"github.com/johnlrt/deliciouscow/server/internal/auth"
	"github.com/johnlrt/deliciouscow/server/internal/httpapi"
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

func postJSON(t *testing.T, c *http.Client, url, csrf, bearer string, body any) *http.Response {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", url, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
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
		var outSeq uint32 = 1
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
		var seq uint32 = 1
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
	lConn, _, err := websocket.Dial(ctx, liveURL, nil)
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
		var seq uint32 = 1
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
	if !strings.Contains(out, `"finish_reason":"length"`) {
		t.Fatalf("expected finish_reason=length, got: %s", out)
	}
	select {
	case <-cancelAck:
	case <-time.After(2 * time.Second):
		t.Fatal("expected node cancel on max_tokens overflow")
	}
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
