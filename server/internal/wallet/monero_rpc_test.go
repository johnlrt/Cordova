package wallet_test

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/johnlrt/deliciouscow/server/internal/wallet"
)

func TestMoneroRPCWallet(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "get_address":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"result":  map[string]any{"addresses": []any{}},
			})
		case "store":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"result":  map[string]any{},
			})
		case "create_address":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"result":  map[string]any{"address": "5" + strings.Repeat("a", 94), "address_index": 1},
			})
		case "transfer_split":
			if req.Params["do_not_relay"] != true || req.Params["get_tx_metadata"] != true {
				t.Fatalf("expected do_not_relay & get_tx_metadata true, got %+v", req.Params)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"result": map[string]any{
					"tx_hash_list":     []string{"abc123"},
					"tx_metadata_list": []string{"deadbeef"},
					"fee_list":         []uint64{1000},
					"amount_list":      []uint64{50000},
				},
			})
		case "relay_tx":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"result":  map[string]any{"tx_hash": "abc123"},
			})
		default:
			http.Error(w, "unknown method", 400)
		}
	}))
	defer srv.Close()

	w := wallet.NewMoneroRPCWallet(srv.URL, "stagenet")
	addr, err := w.CreateSubaddress("acc-1")
	if err != nil || len(addr) != 95 {
		t.Fatalf("create_address failed: addr=%q err=%v", addr, err)
	}
	prep, err := w.PreparePayout(context.Background(), []map[string]any{{"address": addr, "amount": 50000}})
	if err != nil || len(prep.TxMetadataList) != 1 {
		t.Fatalf("prepare failed: %+v err=%v", prep, err)
	}
	txh, err := w.RelayTx(context.Background(), prep.TxMetadataList[0])
	if err != nil || txh != "abc123" {
		t.Fatalf("relay failed: %q err=%v", txh, err)
	}
}

func TestMoneroRPCDigestAuthAndAllocationRecovery(t *testing.T) {
	const wantUser = "cordova-rpc"
	const wantPass = "s3cret-digest-pass"
	const realm = "monero-rpc"
	const nonce = "dcd98b7102dd2f0e8b11d0f600bfb0c093"

	var created atomic.Bool
	var storeCalled atomic.Bool
	recoveredAddr := "7" + strings.Repeat("b", 94)

	md5Hex := func(s string) string {
		h := md5.Sum([]byte(s))
		return hex.EncodeToString(h[:])
	}
	verifyDigest := func(authHdr, method, uri string) bool {
		if !strings.HasPrefix(authHdr, "Digest ") {
			return false
		}
		kv := map[string]string{}
		for _, part := range strings.Split(strings.TrimPrefix(authHdr, "Digest "), ",") {
			p := strings.SplitN(strings.TrimSpace(part), "=", 2)
			if len(p) != 2 {
				continue
			}
			kv[strings.ToLower(p[0])] = strings.Trim(p[1], `"`)
		}
		if kv["username"] != wantUser || kv["realm"] != realm || kv["nonce"] != nonce {
			return false
		}
		ha1 := md5Hex(wantUser + ":" + realm + ":" + wantPass)
		ha2 := md5Hex(method + ":" + uri)
		var expected string
		if kv["qop"] == "auth" {
			expected = md5Hex(ha1 + ":" + nonce + ":" + kv["nc"] + ":" + kv["cnonce"] + ":auth:" + ha2)
		} else {
			expected = md5Hex(ha1 + ":" + nonce + ":" + ha2)
		}
		return kv["response"] == expected
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !verifyDigest(r.Header.Get("Authorization"), r.Method, r.URL.RequestURI()) {
			w.Header().Set("WWW-Authenticate", `Digest realm="`+realm+`", nonce="`+nonce+`", qop="auth", algorithm=MD5`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req struct {
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "get_address":
			var addrs []map[string]any
			if created.Load() {
				addrs = append(addrs, map[string]any{
					"address":       recoveredAddr,
					"address_index": 2,
					"label":         "acc-recover",
					"used":          false,
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"result":  map[string]any{"addresses": addrs},
			})
		case "create_address":
			// Simulate transient failure after persisting address on daemon side (lost reply).
			created.Store(true)
			http.Error(w, "gateway timeout", http.StatusGatewayTimeout)
		case "store":
			storeCalled.Store(true)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"result":  map[string]any{},
			})
		default:
			http.Error(w, "unexpected method", http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	badRPC := wallet.NewMoneroRPCWalletWithAuth(srv.URL, "stagenet", wantUser, "wrong-pass")
	if _, err := badRPC.CreateSubaddress("acc-recover"); err == nil {
		t.Fatal("expected HTTP 401 failure with wrong digest password")
	}

	goodRPC := wallet.NewMoneroRPCWalletWithAuth(srv.URL, "stagenet", wantUser, wantPass)
	addr, err := goodRPC.CreateSubaddress("acc-recover")
	if err != nil {
		t.Fatalf("expected recovery after create_address timeout, got err=%v", err)
	}
	if addr != recoveredAddr {
		t.Fatalf("expected recovered address %q, got %q", recoveredAddr, addr)
	}
	if !storeCalled.Load() {
		t.Fatal("expected wallet store RPC call after subaddress recovery")
	}
}
