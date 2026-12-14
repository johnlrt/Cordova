package wallet

import (
	"bytes"
	"context"
	"crypto/md5" // #nosec G501 -- RFC 2617 HTTP Digest auth required by monero-wallet-rpc
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/johnlrt/deliciouscow/server/internal/types"
)

// RPCClient defines the C8 wallet RPC boundary for real monero-wallet-rpc & fault-injection tests.
type RPCClient interface {
	Wallet
	StoreWallet(ctx context.Context) error
	GetHeight(ctx context.Context) (uint64, error)
	GetAddress(ctx context.Context) ([]SubaddressEntry, error)
	ValidateAddressRPC(ctx context.Context, addr string) (valid, integrated, subaddress bool, netType string, err error)
	ScanIncoming(ctx context.Context, minHeight uint64) ([]IncomingTransfer, error)
	GetTransfers(ctx context.Context, minHeight uint64) (*TransfersResult, error)
	GetTransferByTxID(ctx context.Context, txid string) ([]TransferInfo, error)
	PreparePayout(ctx context.Context, destinations []map[string]any) (*PreparedSplit, error)
	RelayTx(ctx context.Context, txMetadataHex string) (string, error)
	GetBalance(ctx context.Context) (balance, unlocked uint64, err error)
}

type digestState struct {
	Realm     string
	Nonce     string
	Qop       string
	Algorithm string
	Opaque    string
	NC        uint32
}

// MoneroRPCWallet implements Wallet and full C8 Monero JSON-RPC 2.0 operations
// with HTTP Digest Authentication (MD5 / SHA-256) and bounded deadlines.
type MoneroRPCWallet struct {
	Endpoint string
	Net      string
	Username string
	Password string
	Client   *http.Client
	reqID    atomic.Uint64

	authMu sync.Mutex
	digest *digestState
}

func NewMoneroRPCWallet(endpoint, net string) *MoneroRPCWallet {
	return NewMoneroRPCWalletWithAuth(endpoint, net, "", "")
}

func NewMoneroRPCWalletWithAuth(endpoint, net, username, password string) *MoneroRPCWallet {
	if net == "" {
		net = "stagenet"
	}
	return &MoneroRPCWallet{
		Endpoint: strings.TrimRight(endpoint, "/"),
		Net:      net,
		Username: username,
		Password: password,
		Client:   &http.Client{Timeout: 15 * time.Second},
	}
}

func (w *MoneroRPCWallet) Network() string            { return w.Net }
func (w *MoneroRPCWallet) ConfirmationsRequired() int { return 10 }
func (w *MoneroRPCWallet) MinimumPayoutPiconero() types.Money {
	return 10_000_000_000 // 0.01 XMR
}

func (w *MoneroRPCWallet) ValidateAddress(addr string) bool {
	return ValidateAddressFormat(addr, w.Net)
}

var digestParamRe = regexp.MustCompile(`([a-zA-Z0-9_-]+)=("([^"]*)"|([^,\s]+))`)

func parseDigestChallenge(header string) *digestState {
	idx := strings.Index(strings.ToLower(header), "digest ")
	if idx < 0 {
		return nil
	}
	rest := header[idx+7:]
	matches := digestParamRe.FindAllStringSubmatch(rest, -1)
	if len(matches) == 0 {
		return nil
	}
	st := &digestState{Algorithm: "MD5"}
	for _, m := range matches {
		k := strings.ToLower(m[1])
		v := m[3]
		if v == "" {
			v = m[4]
		}
		switch k {
		case "realm":
			st.Realm = v
		case "nonce":
			st.Nonce = v
		case "qop":
			st.Qop = v
		case "algorithm":
			st.Algorithm = v
		case "opaque":
			st.Opaque = v
		}
	}
	if st.Nonce == "" {
		return nil
	}
	return st
}

func (w *MoneroRPCWallet) buildDigestAuth(method, uri string, ch *digestState) string {
	algUpper := strings.ToUpper(strings.TrimSpace(ch.Algorithm))
	newHash := func() hash.Hash {
		if strings.HasPrefix(algUpper, "SHA-256") {
			return sha256.New()
		}
		return md5.New() // #nosec G401 -- monero-wallet-rpc Digest auth uses MD5 unless server offers SHA-256
	}
	hHex := func(s string) string {
		h := newHash()
		_, _ = h.Write([]byte(s))
		return hex.EncodeToString(h.Sum(nil))
	}

	var cb [8]byte
	_, _ = rand.Read(cb[:])
	cnonce := hex.EncodeToString(cb[:])

	w.authMu.Lock()
	ch.NC++
	ncStr := fmt.Sprintf("%08x", ch.NC)
	w.authMu.Unlock()

	ha1 := hHex(w.Username + ":" + ch.Realm + ":" + w.Password)
	if strings.HasSuffix(algUpper, "-SESS") {
		ha1 = hHex(ha1 + ":" + ch.Nonce + ":" + cnonce)
	}
	ha2 := hHex(method + ":" + uri)

	qop := "auth"
	hasAuth := false
	for _, part := range strings.Split(ch.Qop, ",") {
		if strings.TrimSpace(strings.ToLower(part)) == "auth" {
			hasAuth = true
			break
		}
	}

	var response string
	if hasAuth {
		response = hHex(ha1 + ":" + ch.Nonce + ":" + ncStr + ":" + cnonce + ":" + qop + ":" + ha2)
	} else {
		response = hHex(ha1 + ":" + ch.Nonce + ":" + ha2)
	}

	var parts []string
	parts = append(parts, fmt.Sprintf(`username="%s"`, w.Username))
	parts = append(parts, fmt.Sprintf(`realm="%s"`, ch.Realm))
	parts = append(parts, fmt.Sprintf(`nonce="%s"`, ch.Nonce))
	parts = append(parts, fmt.Sprintf(`uri="%s"`, uri))
	if ch.Algorithm != "" {
		parts = append(parts, fmt.Sprintf(`algorithm=%s`, ch.Algorithm))
	}
	if hasAuth {
		parts = append(parts, fmt.Sprintf(`qop=%s`, qop))
		parts = append(parts, fmt.Sprintf(`nc=%s`, ncStr))
		parts = append(parts, fmt.Sprintf(`cnonce="%s"`, cnonce))
	}
	parts = append(parts, fmt.Sprintf(`response="%s"`, response))
	if ch.Opaque != "" {
		parts = append(parts, fmt.Sprintf(`opaque="%s"`, ch.Opaque))
	}
	return "Digest " + strings.Join(parts, ", ")
}

func (w *MoneroRPCWallet) call(ctx context.Context, method string, params any, result any) error {
	id := w.reqID.Add(1)
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      fmt.Sprintf("%d", id),
		"method":  method,
		"params":  params,
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	doReq := func(authHeader string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.Endpoint+"/json_rpc", bytes.NewReader(b))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		return w.Client.Do(req)
	}

	var initialAuth string
	if w.Username != "" {
		w.authMu.Lock()
		cached := w.digest
		w.authMu.Unlock()
		if cached != nil {
			initialAuth = w.buildDigestAuth(http.MethodPost, "/json_rpc", cached)
		}
	}

	resp, err := doReq(initialAuth)
	if err != nil {
		return err
	}

	if resp.StatusCode == http.StatusUnauthorized && w.Username != "" {
		www := resp.Header.Get("WWW-Authenticate")
		_ = resp.Body.Close()
		ch := parseDigestChallenge(www)
		if ch == nil {
			return fmt.Errorf("monero-wallet-rpc http 401: missing digest challenge")
		}
		w.authMu.Lock()
		w.digest = ch
		w.authMu.Unlock()

		authHdr := w.buildDigestAuth(http.MethodPost, "/json_rpc", ch)
		resp, err = doReq(authHdr)
		if err != nil {
			return err
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("monero-wallet-rpc http %d", resp.StatusCode)
	}
	var rpcResp struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&rpcResp); err != nil {
		return err
	}
	if rpcResp.Error != nil {
		return fmt.Errorf("monero rpc error %d: %s", rpcResp.Error.Code, rpcResp.Error.Message)
	}
	if result != nil && len(rpcResp.Result) > 0 {
		return json.Unmarshal(rpcResp.Result, result)
	}
	return nil
}

type SubaddressEntry struct {
	Address      string `json:"address"`
	AddressIndex uint32 `json:"address_index"`
	Label        string `json:"label"`
	Used         bool   `json:"used"`
}

func (w *MoneroRPCWallet) GetAddress(ctx context.Context) ([]SubaddressEntry, error) {
	var res struct {
		Addresses []SubaddressEntry `json:"addresses"`
	}
	err := w.call(ctx, "get_address", map[string]any{"account_index": 0}, &res)
	return res.Addresses, err
}

func (w *MoneroRPCWallet) StoreWallet(ctx context.Context) error {
	return w.call(ctx, "store", map[string]any{}, nil)
}

func (w *MoneroRPCWallet) GetHeight(ctx context.Context) (uint64, error) {
	var res struct {
		Height uint64 `json:"height"`
	}
	err := w.call(ctx, "get_height", map[string]any{}, &res)
	return res.Height, err
}

func (w *MoneroRPCWallet) ValidateAddressRPC(ctx context.Context, addr string) (valid, integrated, subaddress bool, netType string, err error) {
	var res struct {
		Valid      bool   `json:"valid"`
		Integrated bool   `json:"integrated"`
		Subaddress bool   `json:"subaddress"`
		NetType    string `json:"nettype"`
	}
	err = w.call(ctx, "validate_address", map[string]any{"address": addr, "any_net_type": false}, &res)
	return res.Valid, res.Integrated, res.Subaddress, res.NetType, err
}

func findSubaddressByLabel(addrs []SubaddressEntry, label string) (SubaddressEntry, bool) {
	var best SubaddressEntry
	found := false
	for _, a := range addrs {
		if a.Label == label && a.Address != "" {
			if !found || a.AddressIndex < best.AddressIndex {
				best = a
				found = true
			}
		}
	}
	return best, found
}

// CreateSubaddress allocates a deterministic subaddress labeled by opaque accountID, calls store(),
// and recovers by label via get_address if a transient timeout occurs (C8).
func (w *MoneroRPCWallet) CreateSubaddress(accountID string) (string, error) {
	if strings.TrimSpace(accountID) == "" {
		return "", errors.New("accountID is required for subaddress label")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Check existing label first (fail closed if wallet state cannot be inspected) for allocation idempotency (C8).
	addrs, gErr := w.GetAddress(ctx)
	if gErr != nil {
		return "", fmt.Errorf("get_address before create_address: %w", gErr)
	}
	if existing, ok := findSubaddressByLabel(addrs, accountID); ok {
		if sErr := w.StoreWallet(ctx); sErr != nil {
			return "", fmt.Errorf("store wallet for existing subaddress: %w", sErr)
		}
		return existing.Address, nil
	}

	var res struct {
		Address      string `json:"address"`
		AddressIndex uint32 `json:"address_index"`
	}
	err := w.call(ctx, "create_address", map[string]any{
		"account_index": 0,
		"label":         accountID,
	}, &res)
	if err != nil {
		// Timeout recovery: check if wallet RPC persisted the labeled address despite lost reply.
		if recAddrs, rErr := w.GetAddress(ctx); rErr == nil {
			if recovered, ok := findSubaddressByLabel(recAddrs, accountID); ok {
				if sErr := w.StoreWallet(ctx); sErr != nil {
					return "", fmt.Errorf("store wallet after subaddress recovery: %w", sErr)
				}
				return recovered.Address, nil
			}
		}
		return "", err
	}
	if res.Address == "" {
		return "", errors.New("empty subaddress returned")
	}
	if sErr := w.StoreWallet(ctx); sErr != nil {
		return "", fmt.Errorf("store wallet after create_address: %w", sErr)
	}
	return res.Address, nil
}

type IncomingTransfer struct {
	TxID          string `json:"txid"`
	Address       string `json:"address"`
	Amount        uint64 `json:"amount"`
	Confirmations uint64 `json:"confirmations"`
	Height        uint64 `json:"height"`
	UnlockTime    uint64 `json:"unlock_time"`
	Locked        bool   `json:"locked"`
	DoubleSpend   bool   `json:"double_spend_seen"`
}

type TransferInfo struct {
	TxID          string `json:"txid"`
	Address       string `json:"address"`
	Amount        uint64 `json:"amount"`
	Fee           uint64 `json:"fee"`
	Confirmations uint64 `json:"confirmations"`
	Height        uint64 `json:"height"`
	Type          string `json:"type"`
	Locked        bool   `json:"locked"`
	DoubleSpend   bool   `json:"double_spend_seen"`
}

type TransfersResult struct {
	In      []IncomingTransfer `json:"in"`
	Out     []TransferInfo     `json:"out"`
	Pending []TransferInfo     `json:"pending"`
	Failed  []TransferInfo     `json:"failed"`
	Pool    []IncomingTransfer `json:"pool"`
}

func (w *MoneroRPCWallet) ScanIncoming(ctx context.Context, minHeight uint64) ([]IncomingTransfer, error) {
	res, err := w.GetTransfers(ctx, minHeight)
	if err != nil {
		return nil, err
	}
	return res.In, nil
}

func (w *MoneroRPCWallet) GetTransfers(ctx context.Context, minHeight uint64) (*TransfersResult, error) {
	var res TransfersResult
	err := w.call(ctx, "get_transfers", map[string]any{
		"in":               true,
		"out":              true,
		"pending":          true,
		"failed":           true,
		"pool":             true, // observed strictly as pending/uncredited; C8 never credits pool!
		"filter_by_height": minHeight > 0,
		"min_height":       minHeight,
		"account_index":    0,
	}, &res)
	return &res, err
}

func (w *MoneroRPCWallet) GetTransferByTxID(ctx context.Context, txid string) ([]TransferInfo, error) {
	var res struct {
		Transfer  *TransferInfo  `json:"transfer"`
		Transfers []TransferInfo `json:"transfers"`
	}
	err := w.call(ctx, "get_transfer_by_txid", map[string]any{
		"txid":          txid,
		"account_index": 0,
	}, &res)
	if err != nil {
		return nil, err
	}
	out := append([]TransferInfo{}, res.Transfers...)
	if res.Transfer != nil && len(out) == 0 {
		out = append(out, *res.Transfer)
	}
	return out, nil
}

type PreparedSplit struct {
	TxHashList     []string `json:"tx_hash_list"`
	TxMetadataList []string `json:"tx_metadata_list"`
	FeeList        []uint64 `json:"fee_list"`
	AmountList     []uint64 `json:"amount_list"`
}

// PreparePayout calls transfer_split with do_not_relay=true and get_tx_metadata=true per C8.
func (w *MoneroRPCWallet) PreparePayout(ctx context.Context, destinations []map[string]any) (*PreparedSplit, error) {
	var res PreparedSplit
	err := w.call(ctx, "transfer_split", map[string]any{
		"destinations":    destinations,
		"account_index":   0,
		"do_not_relay":    true,
		"get_tx_metadata": true,
	}, &res)
	return &res, err
}

// RelayTx broadcasts previously persisted transaction metadata per C8.
func (w *MoneroRPCWallet) RelayTx(ctx context.Context, txMetadataHex string) (string, error) {
	var res struct {
		TxHash string `json:"tx_hash"`
	}
	err := w.call(ctx, "relay_tx", map[string]any{
		"hex": txMetadataHex,
	}, &res)
	return res.TxHash, err
}

func (w *MoneroRPCWallet) GetBalance(ctx context.Context) (balance, unlocked uint64, err error) {
	var res struct {
		Balance         uint64 `json:"balance"`
		UnlockedBalance uint64 `json:"unlocked_balance"`
	}
	err = w.call(ctx, "get_balance", map[string]any{"account_index": 0}, &res)
	return res.Balance, res.UnlockedBalance, err
}
