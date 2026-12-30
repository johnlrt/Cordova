package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	contracts "github.com/johnlrt/deliciouscow/contracts/generated/go"
	"github.com/johnlrt/deliciouscow/server/internal/auth"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/tokenizer"
	"github.com/johnlrt/deliciouscow/server/internal/wallet"
	"github.com/johnlrt/deliciouscow/server/internal/ws"
)

func TestP2P3OpenAPIAlignmentAndEnrollmentSingleUse(t *testing.T) {
	st, err := store.NewMemoryStore("", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	authCfg, err := auth.NewConfig("test-pepper-0123456789abcdef0123456789", true)
	if err != nil {
		t.Fatal(err)
	}
	cat := tokenizer.DefaultCatalog()
	hub := ws.NewHub(st, authCfg, cat)
	srv := NewServer(st, authCfg, tokenizer.SimpleEstimator{}, wallet.NewMockWallet("stagenet"), hub, cat, true, "")
	ts := httptest.NewServer(srv)
	defer ts.Close()

	postJSONLocal := func(cli *http.Client, urlStr, csrf string, body any) *http.Response {
		t.Helper()
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(http.MethodPost, urlStr, bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", ts.URL)
		if csrf != "" {
			req.Header.Set("X-CSRF-Token", csrf)
		}
		resp, err := cli.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	jar, _ := cookiejar.New(nil)
	cli := &http.Client{Jar: jar}

	// Register account
	regResp := postJSONLocal(cli, ts.URL+"/api/auth/register", "", map[string]any{
		"username": "p2p3user", "password": "correct horse battery staple 123", "privacy_notice_version": contracts.PrivacyNoticeVersion,
	})
	if regResp.StatusCode != http.StatusCreated {
		t.Fatalf("register status=%d", regResp.StatusCode)
	}
	var reg struct {
		Account struct {
			ID string `json:"id"`
		} `json:"account"`
		CSRFToken string `json:"csrf_token"`
	}
	_ = json.NewDecoder(regResp.Body).Decode(&reg)
	_ = regResp.Body.Close()

	// Create enrollment
	enrResp := postJSONLocal(&http.Client{}, ts.URL+"/api/node/enrollments", "", map[string]any{
		"hwid_hash": strings.Repeat("c", 64), "node_version": "0.2.0", "device_name": "testbox",
	})
	if enrResp.StatusCode != http.StatusCreated {
		t.Fatalf("create enrollment status=%d", enrResp.StatusCode)
	}
	var enr struct {
		UserCode   string `json:"user_code"`
		DeviceCode string `json:"device_code"`
	}
	_ = json.NewDecoder(enrResp.Body).Decode(&enr)
	_ = enrResp.Body.Close()

	// Invalid user_code must NOT burn daily quota (submit >10 invalid codes then valid approve).
	for i := 0; i < 12; i++ {
		bad := postJSONLocal(cli, ts.URL+"/api/node/enrollments/approve", reg.CSRFToken, map[string]any{
			"user_code": "XXXX-YYYY",
		})
		_ = bad.Body.Close()
		if bad.StatusCode != http.StatusNotFound {
			t.Fatalf("expected 404 for unknown user_code, got %d", bad.StatusCode)
		}
	}

	// POST /api/node/enrollments/approve returns 204
	appResp := postJSONLocal(cli, ts.URL+"/api/node/enrollments/approve", reg.CSRFToken, map[string]any{
		"user_code": enr.UserCode,
	})
	_ = appResp.Body.Close()
	if appResp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204 from /api/node/enrollments/approve, got %d", appResp.StatusCode)
	}

	// Poll token with Bearer header succeeds once, second read fails with 404 (wiped).
	pollOnce := func() *http.Response {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/node/enrollments/token", bytes.NewReader([]byte(`{"device_code":"`+enr.DeviceCode+`"}`)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+enr.DeviceCode)
		r, err := (&http.Client{}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	p1 := pollOnce()
	_ = p1.Body.Close()
	if p1.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on first poll, got %d", p1.StatusCode)
	}
	p2 := pollOnce()
	_ = p2.Body.Close()
	if p2.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 on second poll after wipe, got %d", p2.StatusCode)
	}

	// Seed a usage record and check /api/usage?model=, /api/analytics default bucket=hour + ?model=, and /api/requests/{id} strict fields.
	reqID := uuid.NewString()
	now := st.Now().UTC()
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Usage = append(tx.Usage, store.UsageRecord{
			RequestID: reqID, AccountID: reg.Account.ID, APIKeyID: "key-1", ModelID: cat[0].ID,
			Status: "settled", InputTokens: 5, OutputTokens: 7, Billable: true, CreatedAt: now, FinishedAt: &now,
		})
		return nil
	})

	rsResp, err := cli.Get(ts.URL + "/api/requests/" + reqID)
	if err != nil {
		t.Fatal(err)
	}
	defer rsResp.Body.Close()
	var rsMap map[string]any
	_ = json.NewDecoder(rsResp.Body).Decode(&rsMap)
	for _, forbidden := range []string{"api_key_id", "billable", "tokenization_verified", "billing_note"} {
		if _, exists := rsMap[forbidden]; exists {
			t.Fatalf("unexpected extra field %q in /api/requests/{id} response: %+v", forbidden, rsMap)
		}
	}

	uResp, err := cli.Get(ts.URL + "/api/usage?model=" + cat[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	defer uResp.Body.Close()
	var uPage struct {
		Data []map[string]any `json:"data"`
	}
	_ = json.NewDecoder(uResp.Body).Decode(&uPage)
	if len(uPage.Data) != 1 {
		t.Fatalf("expected 1 usage item for model=%s, got %d", cat[0].ID, len(uPage.Data))
	}

	aResp, err := cli.Get(ts.URL + "/api/analytics?model=" + cat[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	defer aResp.Body.Close()
	var an struct {
		Bucket  string           `json:"bucket"`
		Buckets []map[string]any `json:"buckets"`
	}
	_ = json.NewDecoder(aResp.Body).Decode(&an)
	if an.Bucket != "hour" {
		t.Fatalf("expected default analytics bucket='hour', got %q", an.Bucket)
	}
	if len(an.Buckets) != 1 {
		t.Fatalf("expected 1 analytics bucket for model=%s, got %d", cat[0].ID, len(an.Buckets))
	}
}
