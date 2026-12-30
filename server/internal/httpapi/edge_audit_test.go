package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	contracts "github.com/johnlrt/deliciouscow/contracts/generated/go"
	"github.com/johnlrt/deliciouscow/server/internal/ledger"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/types"
	"github.com/johnlrt/deliciouscow/server/internal/ws"
)

func TestEdgeH1PartialSSENodeFaultForfeitsOwnerCredit(t *testing.T) {
	cases := []struct {
		name      string
		fault     func(t *testing.T, wsConn *websocket.Conn, seq *uint32, sid, reqID *string, attemptID, leaseID string)
		wantCode  string
		maxTokens int
	}{
		{
			name:      "node_error",
			wantCode:  contracts.ErrCodeNodeFailed,
			maxTokens: 16,
			fault: func(t *testing.T, wsConn *websocket.Conn, seq *uint32, sid, reqID *string, attemptID, leaseID string) {
				*seq++
				sendNodeWS(t, wsConn, *seq, sid, reqID, "error", map[string]any{
					"operation_type": "inference.start",
					"attempt_id":     attemptID,
					"lease_id":       leaseID,
				}, &ws.EnvelopeError{
					Code:      "node_failed",
					Message:   "boom mid-stream",
					Retryable: false,
				})
			},
		},
		{
			name:      "evch_close",
			wantCode:  contracts.ErrCodeNodeFailed,
			maxTokens: 16,
			fault: func(t *testing.T, wsConn *websocket.Conn, seq *uint32, sid, reqID *string, attemptID, leaseID string) {
				_ = wsConn.Close(websocket.StatusNormalClosure, "drop")
			},
		},
		{
			name:      "delta_too_large",
			wantCode:  contracts.ErrCodeNodeFailed,
			maxTokens: 16,
			fault: func(t *testing.T, wsConn *websocket.Conn, seq *uint32, sid, reqID *string, attemptID, leaseID string) {
				*seq++
				sendNodeWS(t, wsConn, *seq, sid, reqID, "inference.delta", map[string]any{
					"attempt_id":  attemptID,
					"lease_id":    leaseID,
					"chunk_index": 1,
					"text":        strings.Repeat("x", contracts.MaxDeltaTextBytes+1),
				}, nil)
			},
		},
		{
			name:      "limit_exceeded_max_tokens",
			wantCode:  contracts.ErrCodeNodeFailed,
			maxTokens: 2,
			fault: func(t *testing.T, wsConn *websocket.Conn, seq *uint32, sid, reqID *string, attemptID, leaseID string) {
				*seq++
				sendNodeWS(t, wsConn, *seq, sid, reqID, "inference.delta", map[string]any{
					"attempt_id":  attemptID,
					"lease_id":    leaseID,
					"chunk_index": 1,
					"text":        "OVERFLOW_TEXT_EXCEEDS_MAX_TOKENS",
				}, nil)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts, srv := setupTestServer(t)
			srv.Tok = verifiedTestTokenizer{}
			st := srv.Store

			userJar, _ := cookiejar.New(nil)
			userClient := &http.Client{Jar: userJar}
			userReg, _, userKey := registerAndKey(t, ts, userClient, "h1user", "1000000000")

			ownerJar, _ := cookiejar.New(nil)
			ownerClient := &http.Client{Jar: ownerJar}
			ownerReg, _, _ := registerAndKey(t, ts, ownerClient, "h1owner", "0")
			_, wsConn, sid := enrollAndConnectNode(t, ts, ownerClient, ownerReg.CSRFToken, "h1-node", "f")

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
						sendNodeWS(t, wsConn, seq, sid, msg.RequestID, "inference.accepted", map[string]any{
							"attempt_id": p.AttemptID,
							"lease_id":   p.LeaseID,
						}, nil)
						seq++
						sendNodeWS(t, wsConn, seq, sid, msg.RequestID, "inference.delta", map[string]any{
							"attempt_id":  p.AttemptID,
							"lease_id":    p.LeaseID,
							"chunk_index": 0,
							"text":        "hello",
						}, nil)
						// Give server a moment to flush the SSE chunk before triggering fault.
						time.Sleep(50 * time.Millisecond)
						tc.fault(t, wsConn, &seq, sid, msg.RequestID, p.AttemptID, p.LeaseID)
					}
				}
			}()

			resp := postJSON(t, &http.Client{}, ts.URL+"/v1/chat/completions", "", userKey, map[string]any{
				"model":      testModelID,
				"max_tokens": tc.maxTokens,
				"stream":     true,
				"messages":   []map[string]string{{"role": "user", "content": "hi"}},
			})
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("expected 200 SSE stream, got %d", resp.StatusCode)
			}
			var buf bytes.Buffer
			_, _ = buf.ReadFrom(resp.Body)
			_ = resp.Body.Close()

			sse := buf.String()
			if !strings.Contains(sse, "hello") {
				t.Fatalf("expected partial delta 'hello' in SSE output, got: %s", sse)
			}
			if !strings.Contains(sse, `"code":"`+tc.wantCode+`"`) {
				t.Fatalf("expected error code %q in SSE output, got: %s", tc.wantCode, sse)
			}

			var (
				userAvail    types.Money
				userReserved types.Money
				ownerPending types.Money
				equity       types.Money
				lotCount     int
				usageRec     store.UsageRecord
			)
			_ = st.WithReadLock(func(tx *store.Tx) error {
				u := tx.Accounts[userReg.Account.ID]
				o := tx.Accounts[ownerReg.Account.ID]
				userAvail = u.AvailablePiconero
				userReserved = u.ReservedPiconero
				ownerPending = o.EarningsPendingPiconero
				equity = tx.PlatformEquity
				lotCount = len(tx.EarningLots)
				if len(tx.Usage) > 0 {
					usageRec = tx.Usage[len(tx.Usage)-1]
				}
				return nil
			})

			charged := types.Money(1000000000) - userAvail
			if charged <= 0 {
				t.Fatalf("expected user to be charged for delivered SSE tokens, avail=%d", userAvail)
			}
			if userReserved != 0 {
				t.Fatalf("expected user reserved=0 after settlement, got %d", userReserved)
			}
			if ownerPending != 0 {
				t.Fatalf("expected owner earnings_pending=0 on node fault, got %d", ownerPending)
			}
			if lotCount != 0 {
				t.Fatalf("expected 0 earning lots on node fault, got %d", lotCount)
			}
			if equity != charged {
				t.Fatalf("expected platform equity=%d to equal charged=%d", equity, charged)
			}
			if usageRec.Status != "settled" || usageRec.OutputTokens <= 0 || usageRec.ChargedPiconero == nil || *usageRec.ChargedPiconero != charged {
				t.Fatalf("unexpected usage record: %+v (want settled, out>0, charged=%d)", usageRec, charged)
			}
		})
	}
}

type failingReserveStore struct {
	store.Store
	failNext atomic.Bool
}

func (f *failingReserveStore) WithLock(fn func(tx *store.Tx) error) error {
	if f.failNext.Load() {
		var sawReserve bool
		err := f.Store.WithLock(func(tx *store.Tx) error {
			before := len(tx.Tombstones)
			e := fn(tx)
			if len(tx.Tombstones) > before {
				sawReserve = true
			}
			return e
		})
		if sawReserve {
			f.failNext.Store(false)
			return errors.New("ambiguous redis timeout")
		}
		return err
	}
	return f.Store.WithLock(fn)
}

func TestEdgeH2ReserveFailureActiveRequestRetention(t *testing.T) {
	t.Run("deterministic_insufficient_funds_clears_active", func(t *testing.T) {
		ts, srv := setupTestServer(t)
		srv.Tok = verifiedTestTokenizer{}
		st := srv.Store
		jar, _ := cookiejar.New(nil)
		client := &http.Client{Jar: jar}
		reg, _, userKey := registerAndKey(t, ts, client, "h2det", "1000000000")
		_ = st.WithLock(func(tx *store.Tx) error {
			tx.Accounts[reg.Account.ID].AvailablePiconero = 0
			return nil
		})

		resp := postJSON(t, &http.Client{}, ts.URL+"/v1/chat/completions", "", userKey, map[string]any{
			"model":      testModelID,
			"max_tokens": 8,
			"messages":   []map[string]string{{"role": "user", "content": "hi"}},
		})
		_ = resp.Body.Close()
		wantStatus, _ := types.SafeErrorCodeStatus(contracts.ErrCodeInsufficientFunds)
		if resp.StatusCode != wantStatus {
			t.Fatalf("expected %d insufficient_funds, got %d", wantStatus, resp.StatusCode)
		}

		var activeCount int
		_ = st.WithReadLock(func(tx *store.Tx) error {
			activeCount = len(tx.ActiveRequests)
			return nil
		})
		if activeCount != 0 {
			t.Fatalf("expected ActiveRequests cleared on deterministic rejection, got %d", activeCount)
		}
	})

	t.Run("ambiguous_failure_keeps_active_and_marks_recovering", func(t *testing.T) {
		ts, srv := setupTestServer(t)
		srv.Tok = verifiedTestTokenizer{}
		baseSt := srv.Store
		wrapped := &failingReserveStore{Store: baseSt}
		wrapped.failNext.Store(true)

		jar, _ := cookiejar.New(nil)
		client := &http.Client{Jar: jar}
		reg, _, userKey := registerAndKey(t, ts, client, "h2amb", "1000000000")

		// Swap server store to inject an ambiguous error during ExecReserveWithPrice.
		srv.Store = wrapped

		// Sanity-check account has balance.
		var avail types.Money
		_ = baseSt.WithReadLock(func(tx *store.Tx) error {
			avail = tx.Accounts[reg.Account.ID].AvailablePiconero
			return nil
		})
		if avail <= 0 {
			t.Fatalf("expected positive balance, got %d", avail)
		}

		resp := postJSON(t, &http.Client{}, ts.URL+"/v1/chat/completions", "", userKey, map[string]any{
			"model":      testModelID,
			"max_tokens": 8,
			"messages":   []map[string]string{{"role": "user", "content": "hi"}},
		})
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("expected 503 storage_unavailable, got %d", resp.StatusCode)
		}

		var (
			activeCount int
			usageStatus string
		)
		_ = baseSt.WithReadLock(func(tx *store.Tx) error {
			activeCount = len(tx.ActiveRequests)
			if len(tx.Usage) > 0 {
				usageStatus = tx.Usage[len(tx.Usage)-1].Status
			}
			return nil
		})
		if activeCount != 1 {
			t.Fatalf("expected ActiveRequest retained on ambiguous reserve failure, got %d", activeCount)
		}
		if usageStatus != "recovering" {
			t.Fatalf("expected usage status='recovering', got %q", usageStatus)
		}

		// Ensure deterministic ErrAccountFrozen is also cleared.
		_ = baseSt.WithLock(func(tx *store.Tx) error {
			tx.Accounts[reg.Account.ID].Frozen = true
			return nil
		})
		srv.Store = baseSt
		_ = baseSt.WithLock(func(tx *store.Tx) error {
			tx.ActiveRequests = map[string]*store.ActiveRequest{}
			return nil
		})
		resp2 := postJSON(t, &http.Client{}, ts.URL+"/v1/chat/completions", "", userKey, map[string]any{
			"model":      testModelID,
			"max_tokens": 8,
			"messages":   []map[string]string{{"role": "user", "content": "hi"}},
		})
		_ = resp2.Body.Close()
		if resp2.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for frozen account, got %d", resp2.StatusCode)
		}
		_ = baseSt.WithReadLock(func(tx *store.Tx) error {
			activeCount = len(tx.ActiveRequests)
			return nil
		})
		if activeCount != 0 {
			t.Fatalf("expected ActiveRequest cleared on ErrAccountFrozen, got %d", activeCount)
		}

		// Verify ErrSpendCapExceeded constant is checked too.
		_ = baseSt.WithLock(func(tx *store.Tx) error {
			tx.Accounts[reg.Account.ID].Frozen = false
			zero := types.Money(0)
			tx.Accounts[reg.Account.ID].DailySpendCapPiconero = &zero
			return nil
		})
		resp3 := postJSON(t, &http.Client{}, ts.URL+"/v1/chat/completions", "", userKey, map[string]any{
			"model":      testModelID,
			"max_tokens": 8,
			"messages":   []map[string]string{{"role": "user", "content": "hi"}},
		})
		_ = resp3.Body.Close()
		if resp3.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("expected 429 for %v, got %d", ledger.ErrSpendCapExceeded, resp3.StatusCode)
		}
		_ = baseSt.WithReadLock(func(tx *store.Tx) error {
			activeCount = len(tx.ActiveRequests)
			return nil
		})
		if activeCount != 0 {
			t.Fatalf("expected ActiveRequest cleared on ErrSpendCapExceeded, got %d", activeCount)
		}
	})
}

func TestEdgeH3StreamingDeltaIncrementalLimitCheck(t *testing.T) {
	ts, _ := setupTestServer(t)
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}

	reg, _, userKey := registerAndKey(t, ts, client, "h3user", "1000000000")
	_, wsConn, sid := enrollAndConnectNode(t, ts, client, reg.CSRFToken, "h3-node", "9")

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
				sendNodeWS(t, wsConn, seq, sid, msg.RequestID, "inference.accepted", map[string]any{
					"attempt_id": p.AttemptID,
					"lease_id":   p.LeaseID,
				}, nil)
				// 3 chunks of 3 multi-byte runes each ("ééé" = 6 bytes, 3 runes):
				// chunk 0: 3 runes -> estTok=1 (<=2 OK)
				// chunk 1: 6 runes -> estTok=2 (<=2 OK)
				// chunk 2: 9 runes -> estTok=3 (>2 MUST trigger limit_exceeded)
				for i := 0; i < 3; i++ {
					seq++
					sendNodeWS(t, wsConn, seq, sid, msg.RequestID, "inference.delta", map[string]any{
						"attempt_id":  p.AttemptID,
						"lease_id":    p.LeaseID,
						"chunk_index": i,
						"text":        "ééé",
					}, nil)
				}
			}
		}
	}()

	resp := postJSON(t, &http.Client{}, ts.URL+"/v1/chat/completions", "", userKey, map[string]any{
		"model":      testModelID,
		"max_tokens": 2,
		"stream":     true,
		"messages":   []map[string]string{{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 SSE stream, got %d", resp.StatusCode)
	}
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	_ = resp.Body.Close()

	out := buf.String()
	if got := strings.Count(out, "ééé"); got != 2 {
		t.Fatalf("expected exactly 2 multi-byte chunks before limit_exceeded, got %d in: %s", got, out)
	}
	if !strings.Contains(out, `"code":"node_failed"`) {
		t.Fatalf("expected node_failed error event on limit_exceeded, got: %s", out)
	}
}

func TestEdgeM6HandleRecoverRevokesAllAPIKeys(t *testing.T) {
	ts, srv := setupTestServer(t)
	st := srv.Store
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}

	reg, _, key1Secret := registerAndKey(t, ts, client, "m6user", "0")
	// Create a second active API key.
	k2Resp := postJSON(t, client, ts.URL+"/api/keys", reg.CSRFToken, "", map[string]any{
		"name":                     "second-key",
		"permissions":              []string{"chat:write", "models:read"},
		"model_ids":                []string{testModelID},
		"daily_spend_cap_piconero": "1000000",
	})
	if k2Resp.StatusCode != http.StatusCreated {
		t.Fatalf("create second key status=%d", k2Resp.StatusCode)
	}
	var k2 struct {
		Secret string `json:"secret"`
	}
	_ = json.NewDecoder(k2Resp.Body).Decode(&k2)
	_ = k2Resp.Body.Close()
	key2Secret := k2.Secret

	// Sanity check: both keys work before recovery.
	for i, secret := range []string{key1Secret, key2Secret} {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/models", nil)
		req.Header.Set("Authorization", "Bearer "+secret)
		resp, err := (&http.Client{}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("key %d expected 200 before recover, got %d", i+1, resp.StatusCode)
		}
	}

	// Recover account with a valid recovery code.
	recResp := postJSON(t, client, ts.URL+"/api/auth/recover", "", "", map[string]any{
		"username":      "m6user",
		"recovery_code": reg.RecoveryCodes[0],
		"new_password":  "brand new secure password 456",
	})
	if recResp.StatusCode != http.StatusOK {
		t.Fatalf("recover status=%d", recResp.StatusCode)
	}
	_ = recResp.Body.Close()

	// Both old API keys must now be revoked in store and key-by-hash index.
	_ = st.WithReadLock(func(tx *store.Tx) error {
		if len(tx.KeyHashIndex) != 0 {
			t.Fatalf("expected KeyHashIndex cleared after recover, got %d entries", len(tx.KeyHashIndex))
		}
		for id, k := range tx.APIKeys {
			if k.AccountID == reg.Account.ID && k.RevokedAt == nil {
				t.Fatalf("expected API key %s RevokedAt to be set after recover", id)
			}
		}
		return nil
	})

	// Both old API keys must immediately return 401.
	for i, secret := range []string{key1Secret, key2Secret} {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/models", nil)
		req.Header.Set("Authorization", "Bearer "+secret)
		resp, err := (&http.Client{}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("key %d expected 401 after recover, got %d", i+1, resp.StatusCode)
		}
	}

	// New session lists 0 active API keys.
	listResp, err := client.Get(ts.URL + "/api/keys")
	if err != nil {
		t.Fatal(err)
	}
	defer listResp.Body.Close()
	var list struct {
		Data []types.APIKey `json:"data"`
	}
	_ = json.NewDecoder(listResp.Body).Decode(&list)
	if len(list.Data) != 0 {
		t.Fatalf("expected 0 active keys after recover, got %d", len(list.Data))
	}
}
