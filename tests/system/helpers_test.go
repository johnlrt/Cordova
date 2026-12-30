package system_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Clean(filepath.Join(wd, "..", ".."))
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func computeNodeProof(secret, nodeID, nonce string) string {
	msg := "cordova-node-auth-v1\n" + nodeID + "\n" + nonce
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(msg))
	return hex.EncodeToString(mac.Sum(nil))
}

type capturedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *capturedBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *capturedBuffer) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

type startedProcess struct {
	cmd *exec.Cmd
	out *capturedBuffer
}

func startBinary(t *testing.T, binPath string, env []string, extraArgs ...string) *startedProcess {
	t.Helper()
	if runtime.GOOS == "windows" && filepath.Ext(binPath) == "" {
		if _, err := os.Stat(binPath + ".exe"); err == nil {
			binPath += ".exe"
		}
	}
	cmd := exec.Command(binPath, extraArgs...)
	cmd.Env = append(os.Environ(), env...)
	buf := &capturedBuffer{}
	cmd.Stdout = buf
	cmd.Stderr = buf
	if err := cmd.Start(); err != nil {
		t.Fatalf("start %s: %v", binPath, err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	})
	return &startedProcess{cmd: cmd, out: buf}
}

func waitHealthy(t *testing.T, baseURL string, proc *startedProcess) {
	t.Helper()
	cli := &http.Client{Timeout: time.Second}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := cli.Get(baseURL + "/readyz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("server at %s did not become /readyz in time; logs:\n%s", baseURL, proc.out.String())
}

type apiUserClient struct {
	baseURL string
	http    *http.Client
	csrf    string
}

func registerUserAndKey(t *testing.T, baseURL, username, depositPiconero string) (*apiUserClient, string) {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	cli := &http.Client{Jar: jar, Timeout: 10 * time.Second}

	regBody, _ := json.Marshal(map[string]any{
		"username":               username,
		"password":               "CorrectHorseBatteryStaple1!",
		"privacy_notice_version": "privacy-v1",
	})
	resp, err := cli.Post(baseURL+"/api/auth/register", "application/json", bytes.NewReader(regBody))
	if err != nil {
		t.Fatalf("register %s failed: err=%v", username, err)
	}
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		t.Fatalf("register %s failed: status=%d body=%s", username, resp.StatusCode, string(b))
	}
	var regOut struct {
		Session struct {
			CSRFToken string `json:"csrf_token"`
		} `json:"session"`
		CSRFToken string `json:"csrf_token"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&regOut)
	resp.Body.Close()
	csrf := regOut.CSRFToken
	if csrf == "" {
		csrf = regOut.Session.CSRFToken
	}

	uc := &apiUserClient{baseURL: baseURL, http: cli, csrf: csrf}
	if depositPiconero != "" {
		uc.postJSON(t, "/api/dev/deposit", map[string]any{"amount_piconero": depositPiconero}, http.StatusCreated)
	}
	keyResp := uc.postJSON(t, "/api/keys", map[string]any{
		"name":                     "sys-key-" + username,
		"permissions":              []string{"chat:write", "models:read", "usage:read"},
		"model_ids":                []string{"cordova-chat-small-v1"},
		"daily_spend_cap_piconero": "1000000000000",
	}, http.StatusCreated)
	var kOut struct {
		Secret string `json:"secret"`
	}
	_ = json.Unmarshal(keyResp, &kOut)
	if kOut.Secret == "" {
		t.Fatalf("empty API key secret: %s", string(keyResp))
	}
	return uc, kOut.Secret
}

func (u *apiUserClient) createKey(t *testing.T, name string) (id string, secret string) {
	t.Helper()
	raw := u.postJSON(t, "/api/keys", map[string]any{
		"name":                     name,
		"permissions":              []string{"chat:write", "models:read", "usage:read"},
		"model_ids":                []string{"cordova-chat-small-v1"},
		"daily_spend_cap_piconero": "1000000000000",
	}, http.StatusCreated)
	var out struct {
		Key struct {
			ID string `json:"id"`
		} `json:"key"`
		Secret string `json:"secret"`
	}
	_ = json.Unmarshal(raw, &out)
	return out.Key.ID, out.Secret
}

func (u *apiUserClient) postJSON(t *testing.T, path string, body any, wantCode int) []byte {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, u.baseURL+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", u.baseURL)
	if u.csrf != "" {
		req.Header.Set("X-CSRF-Token", u.csrf)
	}
	resp, err := u.http.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(resp.Body)
	if wantCode != 0 && resp.StatusCode != wantCode {
		t.Fatalf("POST %s status=%d (want %d): %s", path, resp.StatusCode, wantCode, string(rb))
	}
	return rb
}

func enrollAndConnectNode(t *testing.T, uc *apiUserClient, baseURL, name string, handler mockInferenceHandler) (string, string, *mockNodeConn) {
	t.Helper()
	startRaw := uc.postJSON(t, "/api/node/enrollments", map[string]any{
		"device_name":  name,
		"node_version": "0.2.0",
		"hwid_hash":    strings.Repeat("a", 64),
	}, http.StatusCreated)
	var startOut struct {
		UserCode   string `json:"user_code"`
		DeviceCode string `json:"device_code"`
	}
	_ = json.Unmarshal(startRaw, &startOut)

	uc.postJSON(t, "/api/nodes/link", map[string]any{
		"user_code": startOut.UserCode,
		"name":      name,
	}, http.StatusCreated)

	exchBody, _ := json.Marshal(map[string]any{"device_code": startOut.DeviceCode})
	exchResp, err := http.Post(baseURL+"/api/node/enrollments/token", "application/json", bytes.NewReader(exchBody))
	if err != nil {
		t.Fatal(err)
	}
	defer exchResp.Body.Close()
	var exchOut struct {
		NodeID     string `json:"node_id"`
		NodeSecret string `json:"node_secret"`
	}
	_ = json.NewDecoder(exchResp.Body).Decode(&exchOut)
	if exchOut.NodeID == "" || exchOut.NodeSecret == "" {
		t.Fatalf("enroll exchange failed for %s", name)
	}
	conn := connectMockNode(t, baseURL, exchOut.NodeID, exchOut.NodeSecret, handler)
	select {
	case <-conn.benchDone:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for mock node %s to send benchmark.result", exchOut.NodeID)
	}
	// Wait for coordinator to persist LastBenchmarkAt + calibrated slots in store (MemoryStore or RedisStore+WAITAOF).
	benchCommitted := false
	lastStatus := 0
	lastBody := ""
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		resp, gErr := uc.http.Get(baseURL + "/api/nodes/" + exchOut.NodeID)
		if gErr == nil {
			lastStatus = resp.StatusCode
			raw, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			lastBody = string(raw)
			var view struct {
				MeasuredTokensPerSecond *float64 `json:"measured_tokens_per_second"`
			}
			_ = json.Unmarshal(raw, &view)
			if view.MeasuredTokensPerSecond != nil {
				benchCommitted = true
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !benchCommitted {
		t.Fatalf("timed out waiting for coordinator to persist benchmark result for %s (last_status=%d body=%s)", exchOut.NodeID, lastStatus, lastBody)
	}
	return exchOut.NodeID, exchOut.NodeSecret, conn
}

type mockInferenceHandler func(ctx context.Context, send func(typ string, reqID *string, payload any, errObj map[string]any), reqID *string, attemptID, leaseID string)

type mockNodeConn struct {
	nodeID    string
	secret    string
	baseURL   string
	cancel    context.CancelFunc
	closed    chan struct{}
	benchDone chan struct{}
	benchOnce sync.Once
	accessTok atomic.Value
}

func (m *mockNodeConn) Stop() {
	if m.cancel != nil {
		m.cancel()
		select {
		case <-m.closed:
		case <-time.After(2 * time.Second):
		}
	}
}

func connectMockNode(t *testing.T, baseURL, nodeID, nodeSecret string, handler mockInferenceHandler) *mockNodeConn {
	t.Helper()
	mc, err := connectMockNodeErr(context.Background(), baseURL, nodeID, nodeSecret, handler)
	if err != nil {
		t.Fatalf("%v", err)
	}
	t.Cleanup(func() { mc.Stop() })
	return mc
}

func connectMockNodeErr(parentCtx context.Context, baseURL, nodeID, nodeSecret string, handler mockInferenceHandler) (*mockNodeConn, error) {
	cli := &http.Client{Timeout: 5 * time.Second}
	cBody, _ := json.Marshal(map[string]any{"node_id": nodeID})
	cReq, err := http.NewRequestWithContext(parentCtx, http.MethodPost, baseURL+"/api/node/auth/challenge", bytes.NewReader(cBody))
	if err != nil {
		return nil, fmt.Errorf("node challenge req: %w", err)
	}
	cReq.Header.Set("Content-Type", "application/json")
	cResp, err := cli.Do(cReq)
	if err != nil {
		return nil, fmt.Errorf("node challenge: %w", err)
	}
	cRespBody, _ := io.ReadAll(cResp.Body)
	_ = cResp.Body.Close()
	if cResp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("node challenge status=%d body=%s", cResp.StatusCode, strings.TrimSpace(string(cRespBody)))
	}
	var chal struct {
		Nonce string `json:"nonce"`
	}
	if err := json.Unmarshal(cRespBody, &chal); err != nil {
		return nil, fmt.Errorf("node challenge decode: %w", err)
	}
	if chal.Nonce == "" {
		return nil, fmt.Errorf("node challenge returned empty nonce: %s", strings.TrimSpace(string(cRespBody)))
	}

	tBody, _ := json.Marshal(map[string]any{
		"node_id": nodeID,
		"nonce":   chal.Nonce,
		"proof":   computeNodeProof(nodeSecret, nodeID, chal.Nonce),
	})
	tReq, err := http.NewRequestWithContext(parentCtx, http.MethodPost, baseURL+"/api/node/auth/token", bytes.NewReader(tBody))
	if err != nil {
		return nil, fmt.Errorf("node token req: %w", err)
	}
	tReq.Header.Set("Content-Type", "application/json")
	tResp, err := cli.Do(tReq)
	if err != nil {
		return nil, fmt.Errorf("node token err=%w", err)
	}
	tRespBody, _ := io.ReadAll(tResp.Body)
	_ = tResp.Body.Close()
	if tResp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("node token status=%d body=%s", tResp.StatusCode, strings.TrimSpace(string(tRespBody)))
	}
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(tRespBody, &tok); err != nil || tok.AccessToken == "" {
		return nil, fmt.Errorf("node token decode err=%v body=%s", err, strings.TrimSpace(string(tRespBody)))
	}

	wsURL := "ws" + strings.TrimPrefix(baseURL, "http") + "/api/node/ws"
	wsConn, wsResp, err := websocket.Dial(parentCtx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + tok.AccessToken}},
	})
	if err != nil {
		if wsResp != nil && wsResp.Body != nil {
			b, _ := io.ReadAll(wsResp.Body)
			_ = wsResp.Body.Close()
			return nil, fmt.Errorf("node ws dial (status=%d body=%s): %w", wsResp.StatusCode, strings.TrimSpace(string(b)), err)
		}
		return nil, fmt.Errorf("node ws dial: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())

	hw := map[string]any{
		"platform": "linux", "arch": "x86_64", "backend": "cpu",
		"reported_total_vram_bytes": 0, "reported_free_vram_bytes": 0, "ram_bytes": 8 * 1024 * 1024 * 1024,
	}
	var seqMu sync.Mutex
	var seq uint32
	var sessionID string

	sendFrame := func(typ string, reqID *string, payload any, errObj map[string]any) {
		seqMu.Lock()
		defer seqMu.Unlock()
		seq++
		pb, _ := json.Marshal(payload)
		var sidPtr *string
		if sessionID != "" {
			s := sessionID
			sidPtr = &s
		}
		env := map[string]any{
			"v": 1, "type": typ, "message_id": uuid.NewString(), "request_id": reqID,
			"session_id": sidPtr, "seq": seq, "sent_at": time.Now().UTC().Format(time.RFC3339),
			"payload": json.RawMessage(pb),
		}
		if errObj != nil {
			env["error"] = errObj
		}
		b, _ := json.Marshal(env)
		wCtx, wCancel := context.WithTimeout(ctx, 5*time.Second)
		defer wCancel()
		_ = wsConn.Write(wCtx, websocket.MessageText, b)
	}

	sendFrame("hello", nil, map[string]any{
		"node_id": nodeID, "node_version": "0.2.0", "protocol_versions": []int{1},
		"hardware": hw, "hwid_hash": strings.Repeat("a", 64),
	}, nil)

	_, rawWelcome, err := wsConn.Read(parentCtx)
	if err != nil {
		cancel()
		_ = wsConn.Close(websocket.StatusNormalClosure, "welcome_err")
		return nil, fmt.Errorf("read welcome: %w", err)
	}
	var welcome struct {
		Type      string  `json:"type"`
		SessionID *string `json:"session_id"`
	}
	_ = json.Unmarshal(rawWelcome, &welcome)
	if welcome.Type != "welcome" || welcome.SessionID == nil {
		cancel()
		_ = wsConn.Close(websocket.StatusNormalClosure, "bad_welcome")
		return nil, fmt.Errorf("expected welcome, got %s", string(rawWelcome))
	}
	sessionID = *welcome.SessionID

	mc := &mockNodeConn{
		nodeID: nodeID, secret: nodeSecret, baseURL: baseURL,
		cancel: cancel, closed: make(chan struct{}), benchDone: make(chan struct{}),
	}
	mc.accessTok.Store(tok.AccessToken)

	handleFrame := func(raw []byte) string {
		var env struct {
			Type      string          `json:"type"`
			RequestID *string         `json:"request_id"`
			Payload   json.RawMessage `json:"payload"`
		}
		if json.Unmarshal(raw, &env) != nil {
			return ""
		}
		if env.Type == "inference.start" && handler != nil {
			var p struct {
				AttemptID string `json:"attempt_id"`
				LeaseID   string `json:"lease_id"`
			}
			_ = json.Unmarshal(env.Payload, &p)
			go handler(ctx, sendFrame, env.RequestID, p.AttemptID, p.LeaseID)
		} else if env.Type == "model.query" {
			var p struct {
				ModelID string `json:"model_id"`
			}
			_ = json.Unmarshal(env.Payload, &p)
			sendFrame("model.state", env.RequestID, map[string]any{
				"model_id":        p.ModelID,
				"state":           "loaded",
				"artifact_sha256": nil,
				"active_slots":    0,
				"max_slots":       4,
				"reason_code":     nil,
			}, nil)
		} else if env.Type == "benchmark.start" {
			var p struct {
				BenchmarkID string `json:"benchmark_id"`
				Leases      []struct {
					SlotIndex int    `json:"slot_index"`
					LeaseID   string `json:"lease_id"`
				} `json:"leases"`
			}
			if json.Unmarshal(env.Payload, &p) == nil && p.BenchmarkID != "" {
				slots := make([]map[string]any, 0, len(p.Leases))
				for _, l := range p.Leases {
					sendFrame("benchmark.delta", env.RequestID, map[string]any{
						"benchmark_id": p.BenchmarkID,
						"slot_index":   l.SlotIndex,
						"lease_id":     l.LeaseID,
						"chunk_index":  0,
						"text":         "1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16",
					}, nil)
					slots = append(slots, map[string]any{
						"slot_index":            l.SlotIndex,
						"lease_id":              l.LeaseID,
						"claimed_output_tokens": 16,
						"finish_reason":         "stop",
					})
				}
				sendFrame("benchmark.result", env.RequestID, map[string]any{
					"benchmark_id":             p.BenchmarkID,
					"slots":                    slots,
					"reported_peak_vram_bytes": uint64(0),
					"completed_slots":          len(slots),
				}, nil)
				mc.benchOnce.Do(func() { close(mc.benchDone) })
			}
		}
		return env.Type
	}

	sendFrame("model.ready", nil, map[string]any{
		"model_id":                "cordova-chat-small-v1",
		"command_id":              uuid.NewString(),
		"artifact_sha256":         strings.Repeat("b", 64),
		"tokenizer_sha256":        strings.Repeat("c", 64),
		"template_sha256":         strings.Repeat("d", 64),
		"max_slots":               4,
		"verified_capacity_bytes": uint64(8_000_000_000),
	}, nil)
	models := []map[string]any{{
		"model_id": "cordova-chat-small-v1", "state": "loaded", "max_slots": 4, "active_slots": 0,
	}}
	sendFrame("heartbeat", nil, map[string]any{"active_leases": []string{}, "hardware": hw, "models": models}, nil)
	for {
		_, rawAck, rErr := wsConn.Read(parentCtx)
		if rErr != nil {
			cancel()
			_ = wsConn.Close(websocket.StatusNormalClosure, "ack_err")
			return nil, fmt.Errorf("read heartbeat.ack: %w", rErr)
		}
		if handleFrame(rawAck) == "heartbeat.ack" {
			break
		}
	}

	go func() {
		defer close(mc.closed)
		defer func() { _ = wsConn.Close(websocket.StatusNormalClosure, "bye") }()
		for {
			_, raw, rErr := wsConn.Read(ctx)
			if rErr != nil {
				return
			}
			handleFrame(raw)
		}
	}()

	return mc, nil
}

func doChatCompletion(t *testing.T, baseURL, apiKey string, stream bool, prompt string) (int, string, time.Duration) {
	t.Helper()
	cli := &http.Client{Timeout: 30 * time.Second}
	body, _ := json.Marshal(map[string]any{
		"model":    "cordova-chat-small-v1",
		"stream":   stream,
		"messages": []map[string]string{{"role": "user", "content": prompt}},
	})
	req, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/chat/completions", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	start := time.Now()
	resp, err := cli.Do(req)
	if err != nil {
		return 0, err.Error(), time.Since(start)
	}
	defer resp.Body.Close()

	var firstChunkDur time.Duration
	var sb strings.Builder
	if stream && resp.StatusCode == http.StatusOK {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			line := sc.Text()
			if firstChunkDur == 0 && strings.HasPrefix(line, "data:") {
				firstChunkDur = time.Since(start)
			}
			sb.WriteString(line)
			sb.WriteByte('\n')
		}
	} else {
		rb, _ := io.ReadAll(resp.Body)
		firstChunkDur = time.Since(start)
		sb.Write(rb)
	}
	if firstChunkDur == 0 {
		firstChunkDur = time.Since(start)
	}
	return resp.StatusCode, sb.String(), firstChunkDur
}

func writeSnapshotJSON(t *testing.T, path string, accounts map[string]any, nodes map[string]any) {
	t.Helper()
	state := map[string]any{
		"accounts":                      accounts,
		"username_index":                map[string]string{},
		"sessions":                      map[string]any{},
		"step_up_tokens":                map[string]any{},
		"live_tickets":                  map[string]any{},
		"used_totp_steps":               map[string]int64{},
		"api_keys":                      map[string]any{},
		"key_hash_index":                map[string]string{},
		"enrollments":                   map[string]any{},
		"user_code_index":               map[string]string{},
		"device_code_index":             map[string]string{},
		"nodes":                         nodes,
		"node_challenges":               map[string]any{},
		"used_jtis":                     map[string]string{},
		"ledger":                        []any{},
		"account_ledger":                []any{},
		"tombstones":                    map[string]any{},
		"usage":                         []any{},
		"deposits":                      []any{},
		"payouts":                       []any{},
		"idempotency":                   map[string]any{},
		"live_events":                   map[string]any{},
		"resource_rev":                  map[string]int64{},
		"active_requests":               map[string]any{},
		"controls":                      map[string]string{},
		"earning_lots":                  map[string]any{},
		"holds":                         map[string]any{},
		"platform_equity_piconero":      0,
		"cash_hot_piconero":             0,
		"cash_cold_piconero":            0,
		"cash_in_transit_piconero":      0,
		"network_fee_expense_piconero":  0,
		"verification_expense_piconero": 0,
		"chain_loss_expense_piconero":   0,
		"live_seq":                      0,
	}
	b, _ := json.Marshal(state)
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
}

func unusedCheck() { _ = fmt.Sprintf("") }
