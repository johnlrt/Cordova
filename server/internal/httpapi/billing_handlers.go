package httpapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	contracts "github.com/johnlrt/deliciouscow/contracts/generated/go"
	"github.com/johnlrt/deliciouscow/server/internal/auth"
	"github.com/johnlrt/deliciouscow/server/internal/ledger"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/types"
	"github.com/johnlrt/deliciouscow/server/internal/wallet"
	"github.com/redis/go-redis/v9"
)

const (
	defaultConfirmationsRequired = 10
	defaultMinimumPayoutPiconero = types.Money(10_000_000_000)
)

func (s *Server) cursorHMACKey() []byte {
	if s != nil && s.Auth != nil {
		return s.Auth.CursorHMACKey()
	}
	return nil
}

func signCursor(hmacKey []byte, id string) string {
	body := "id:" + id
	if len(hmacKey) == 0 {
		return base64.RawURLEncoding.EncodeToString([]byte(body))
	}
	mac := hmac.New(sha256.New, hmacKey)
	mac.Write([]byte(body))
	sig := hex.EncodeToString(mac.Sum(nil))
	return base64.RawURLEncoding.EncodeToString([]byte(body + "|" + sig))
}

func verifyAndParseCursor(hmacKey []byte, rawCur string) (string, bool) {
	dec, err := base64.RawURLEncoding.DecodeString(rawCur)
	if err != nil {
		return "", false
	}
	s := string(dec)
	if len(hmacKey) > 0 {
		sep := strings.LastIndexByte(s, '|')
		if sep <= 3 {
			return "", false
		}
		body, sigHex := s[:sep], s[sep+1:]
		if !strings.HasPrefix(body, "id:") {
			return "", false
		}
		gotSig, dErr := hex.DecodeString(sigHex)
		if dErr != nil {
			return "", false
		}
		mac := hmac.New(sha256.New, hmacKey)
		mac.Write([]byte(body))
		if !hmac.Equal(gotSig, mac.Sum(nil)) {
			return "", false
		}
		return strings.TrimPrefix(body, "id:"), true
	}
	if !strings.HasPrefix(s, "id:") {
		return "", false
	}
	return strings.TrimPrefix(s, "id:"), true
}

func paginateWithKey[T any](w http.ResponseWriter, r *http.Request, hmacKey []byte, items []T, idOf func(T) string) (types.Page[T], bool) {
	limit := 50
	if rawLim := strings.TrimSpace(r.URL.Query().Get("limit")); rawLim != "" {
		n, err := strconv.Atoi(rawLim)
		if err != nil || n < 1 || n > 100 {
			writeErr(w, r, contracts.ErrCodeInvalidRequest, "limit must be an integer between 1 and 100", types.ErrPtr("limit"))
			return types.Page[T]{}, false
		}
		limit = n
	}
	start := 0
	if rawCur := r.URL.Query().Get("cursor"); rawCur != "" {
		if len(rawCur) > 512 {
			writeErr(w, r, contracts.ErrCodeInvalidRequest, "cursor too long", types.ErrPtr("cursor"))
			return types.Page[T]{}, false
		}
		afterID, valid := verifyAndParseCursor(hmacKey, rawCur)
		if !valid {
			writeErr(w, r, contracts.ErrCodeInvalidRequest, "invalid cursor", types.ErrPtr("cursor"))
			return types.Page[T]{}, false
		}
		foundIdx := -1
		for i, it := range items {
			if idOf(it) == afterID {
				foundIdx = i
				break
			}
		}
		if foundIdx < 0 {
			writeErr(w, r, contracts.ErrCodeInvalidRequest, "cursor not found", types.ErrPtr("cursor"))
			return types.Page[T]{}, false
		}
		start = foundIdx + 1
	}
	if start >= len(items) {
		return types.Page[T]{Data: []T{}, NextCursor: nil}, true
	}
	end := start + limit
	var nextCursor *string
	if end < len(items) {
		lastID := idOf(items[end-1])
		tok := signCursor(hmacKey, lastID)
		nextCursor = &tok
	} else {
		end = len(items)
	}
	page := make([]T, end-start)
	copy(page, items[start:end])
	return types.Page[T]{Data: page, NextCursor: nextCursor}, true
}

func (s *Server) moneroNetwork() string {
	if s.Network != "" {
		return s.Network
	}
	if s.Wallet != nil && s.Wallet.Network() != "" {
		return s.Wallet.Network()
	}
	return "stagenet"
}

func (s *Server) confirmationsRequired() int {
	if s.Wallet != nil {
		return s.Wallet.ConfirmationsRequired()
	}
	return defaultConfirmationsRequired
}

func (s *Server) minimumPayout() types.Money {
	if s.Wallet != nil {
		return s.Wallet.MinimumPayoutPiconero()
	}
	return defaultMinimumPayoutPiconero
}

func toUsageRowDTO(u store.UsageRecord) types.UsageRow {
	apiKeyID := u.APIKeyID
	return types.UsageRow{
		RequestID:            u.RequestID,
		APIKeyID:             &apiKeyID,
		ModelID:              u.ModelID,
		Status:               u.Status,
		InputTokens:          u.InputTokens,
		OutputTokens:         u.OutputTokens,
		ChargedPiconero:      types.NullableContractMoney(u.ChargedPiconero),
		Billable:             types.BoolPtr(u.Billable),
		TokenizationVerified: types.BoolPtr(u.TokenizationVerified),
		BillingNote:          types.ErrPtr(u.BillingNote),
		LatencyMS:            u.LatencyMS,
		CreatedAt:            types.FormatTS(u.CreatedAt),
		FinishedAt:           types.FormatTSPtr(u.FinishedAt),
	}
}

func (s *Server) handleBillingAddress(w http.ResponseWriter, r *http.Request) {
	ses, err := s.resolveSession(r)
	if err != nil {
		writeErr(w, r, contracts.ErrCodeUnauthenticated, "authentication required", nil)
		return
	}
	now := s.Store.Now()
	var addr string
	var createdAt time.Time
	var found bool
	err = s.Store.WithReadLock(func(tx *store.Tx) error {
		acc := tx.Accounts[ses.AccountID]
		if acc == nil {
			return store.ErrNotFound
		}
		if acc.DepositAddress != "" {
			found = true
			addr = acc.DepositAddress
			if acc.DepositAddrCreatedAt != nil {
				createdAt = *acc.DepositAddrCreatedAt
			} else {
				createdAt = now
			}
		}
		return nil
	})
	if err != nil {
		writeErr(w, r, contracts.ErrCodeWalletUnavailable, "deposit subaddress not yet allocated by payments service", nil)
		return
	}
	if !found {
		if s.Wallet == nil {
			writeErr(w, r, contracts.ErrCodeWalletUnavailable, "deposit subaddress not yet allocated by payments service", nil)
			return
		}
		err = s.Store.WithLock(func(tx *store.Tx) error {
			acc := tx.Accounts[ses.AccountID]
			if acc == nil {
				return store.ErrNotFound
			}
			if acc.DepositAddress == "" {
				a, err := s.Wallet.CreateSubaddress(acc.ID)
				if err != nil {
					return err
				}
				acc.DepositAddress = a
				acc.DepositAddrCreatedAt = &now
			}
			addr = acc.DepositAddress
			if acc.DepositAddrCreatedAt != nil {
				createdAt = *acc.DepositAddrCreatedAt
			} else {
				createdAt = now
			}
			return nil
		})
		if err != nil {
			writeErr(w, r, contracts.ErrCodeWalletUnavailable, "deposit subaddress not yet allocated by payments service", nil)
			return
		}
	}
	writeJSON(w, http.StatusOK, types.DepositAddress{
		Address:               addr,
		Network:               s.moneroNetwork(),
		ConfirmationsRequired: s.confirmationsRequired(),
		URI:                   "monero:" + addr,
		CreatedAt:             types.FormatTS(createdAt),
	})
}

func (s *Server) handleBillingBalance(w http.ResponseWriter, r *http.Request) {
	ses, err := s.resolveSession(r)
	if err != nil {
		writeErr(w, r, contracts.ErrCodeUnauthenticated, "authentication required", nil)
		return
	}
	bal, err := ledger.GetBalance(r.Context(), s.Store, ses.AccountID)
	if err != nil {
		writeErr(w, r, contracts.ErrCodeStorageUnavailable, "failed to load balance", nil)
		return
	}
	writeJSON(w, http.StatusOK, bal)
}

func (s *Server) handleBillingDeposits(w http.ResponseWriter, r *http.Request) {
	ses, err := s.resolveSession(r)
	if err != nil {
		writeErr(w, r, contracts.ErrCodeUnauthenticated, "authentication required", nil)
		return
	}
	var out []types.Deposit
	if err := s.Store.WithReadLock(func(tx *store.Tx) error {
		for i := len(tx.Deposits) - 1; i >= 0; i-- {
			d := tx.Deposits[i]
			if d.AccountID == ses.AccountID {
				out = append(out, types.Deposit{
					ID:             d.ID,
					TxID:           contracts.Hash(d.TxID),
					AmountPiconero: types.ContractMoney(d.AmountPiconero),
					Confirmations:  d.Confirmations,
					Status:         d.Status,
					ObservedAt:     types.FormatTS(d.ObservedAt),
					CreditedAt:     types.FormatTSPtr(d.CreditedAt),
				})
			}
		}
		return nil
	}); err != nil {
		writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage error", nil)
		return
	}
	page, ok := paginateWithKey(w, r, s.cursorHMACKey(), out, func(d types.Deposit) string { return d.ID })
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) handleBillingHistory(w http.ResponseWriter, r *http.Request) {
	ses, err := s.resolveSession(r)
	if err != nil {
		writeErr(w, r, contracts.ErrCodeUnauthenticated, "authentication required", nil)
		return
	}
	rows, err := ledger.GetAccountLedger(r.Context(), s.Store, ses.AccountID)
	if err != nil {
		writeErr(w, r, contracts.ErrCodeStorageUnavailable, "failed to load billing history", nil)
		return
	}
	out := make([]types.LedgerView, 0, len(rows))
	for _, row := range rows {
		out = append(out, types.LedgerView{
			ID:                   row.ID,
			Kind:                 row.Kind,
			RequestID:            row.RequestID,
			AmountPiconero:       types.SignedMoneyString(row.AmountPiconero),
			BalanceAfterPiconero: types.ContractMoney(row.BalanceAfterPiconero),
			CreatedAt:            types.FormatTS(row.CreatedAt),
			ReferenceID:          row.ReferenceID,
		})
	}
	page, ok := paginateWithKey(w, r, s.cursorHMACKey(), out, func(l types.LedgerView) string { return l.ID })
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) handleGetPayoutSettings(w http.ResponseWriter, r *http.Request) {
	ses, err := s.resolveSession(r)
	if err != nil {
		writeErr(w, r, contracts.ErrCodeUnauthenticated, "authentication required", nil)
		return
	}
	var ps types.PayoutSettings
	if err := s.Store.WithReadLock(func(tx *store.Tx) error {
		acc := tx.Accounts[ses.AccountID]
		if acc == nil {
			return store.ErrNotFound
		}
		ps = types.PayoutSettings{
			Address:         acc.PayoutAddress,
			Network:         s.moneroNetwork(),
			MinimumPiconero: types.ContractMoney(s.minimumPayout()),
			ChangedAt:       types.FormatTSPtr(acc.PayoutChangedAt),
			EligibleAfter:   types.FormatTSPtr(acc.PayoutEligibleAfter),
		}
		return nil
	}); err != nil {
		writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage error", nil)
		return
	}
	writeJSON(w, http.StatusOK, ps)
}

func (s *Server) handlePutPayoutSettings(w http.ResponseWriter, r *http.Request) {
	ses, ok := s.requireSessionCSRF(w, r)
	if !ok {
		return
	}
	var req struct {
		Address     string `json:"address"`
		StepUpToken string `json:"step_up_token"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeDecodeErr(w, r, err)
		return
	}
	req.Address = strings.TrimSpace(req.Address)
	if !wallet.ValidateAddressFormat(req.Address, s.moneroNetwork()) {
		writeErr(w, r, contracts.ErrCodeInvalidRequest, "invalid monero address checksum or network prefix", types.ErrPtr("address"))
		return
	}
	if req.StepUpToken == "" {
		writeErr(w, r, contracts.ErrCodeVerificationRequired, "step_up_token required", types.ErrPtr("step_up_token"))
		return
	}
	now := s.Store.Now()
	th := auth.SHA256Hex(req.StepUpToken)
	var ps types.PayoutSettings
	errAccountMissing := errors.New("account missing")
	err := s.Store.WithLock(func(tx *store.Tx) error {
		sut, ok := tx.StepUpTokens[th]
		if !ok || sut.Used || sut.SessionID != ses.ID || sut.AccountID != ses.AccountID || now.After(sut.ExpiresAt) {
			return store.ErrNotFound
		}
		acc := tx.Accounts[ses.AccountID]
		if acc == nil {
			return errAccountMissing
		}
		sut.Used = true
		addr := req.Address
		elig := now.Add(24 * time.Hour)
		acc.PayoutAddress = &addr
		acc.PayoutChangedAt = &now
		acc.PayoutEligibleAfter = &elig
		store.EmitEventLocked(tx, ses.AccountID, "billing", ses.AccountID)
		ps = types.PayoutSettings{
			Address:         acc.PayoutAddress,
			Network:         s.moneroNetwork(),
			MinimumPiconero: types.ContractMoney(s.minimumPayout()),
			ChangedAt:       types.FormatTSPtr(acc.PayoutChangedAt),
			EligibleAfter:   types.FormatTSPtr(acc.PayoutEligibleAfter),
		}
		return nil
	})
	if errors.Is(err, errAccountMissing) {
		writeErr(w, r, contracts.ErrCodeUnauthenticated, "account not found", nil)
		return
	}
	if err != nil {
		writeErr(w, r, contracts.ErrCodeVerificationRequired, "invalid or expired step_up_token", nil)
		return
	}
	s.Hub.NotifyAccount(ses.AccountID, "billing", ses.AccountID)
	writeJSON(w, http.StatusOK, ps)
}

func (s *Server) handleBillingPayouts(w http.ResponseWriter, r *http.Request) {
	ses, err := s.resolveSession(r)
	if err != nil {
		writeErr(w, r, contracts.ErrCodeUnauthenticated, "authentication required", nil)
		return
	}
	var out []types.Payout
	if err := s.Store.WithReadLock(func(tx *store.Tx) error {
		for i := len(tx.Payouts) - 1; i >= 0; i-- {
			p := tx.Payouts[i]
			if p.AccountID == ses.AccountID {
				txids := make([]contracts.Hash, len(p.TxIDs))
				for idx, h := range p.TxIDs {
					txids[idx] = contracts.Hash(h)
				}
				out = append(out, types.Payout{
					ID:             p.ID,
					AmountPiconero: types.ContractMoney(p.AmountPiconero),
					Status:         p.Status,
					TxIDs:          txids,
					CreatedAt:      types.FormatTS(p.CreatedAt),
					UpdatedAt:      types.FormatTS(p.UpdatedAt),
					HoldReason:     p.HoldReason,
				})
			}
		}
		return nil
	}); err != nil {
		writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage error", nil)
		return
	}
	page, ok := paginateWithKey(w, r, s.cursorHMACKey(), out, func(p types.Payout) string { return p.ID })
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) handleDevDeposit(w http.ResponseWriter, r *http.Request) {
	ses, ok := s.requireSessionCSRF(w, r)
	if !ok {
		return
	}
	var req struct {
		AmountPiconero types.Money `json:"amount_piconero"`
	}
	if err := decodeJSON(r, &req); err != nil || req.AmountPiconero <= 0 {
		writeErr(w, r, contracts.ErrCodeInvalidRequest, "positive amount_piconero required", types.ErrPtr("amount_piconero"))
		return
	}
	now := s.Store.Now()
	depID := uuid.NewString()
	txid := wallet.FakeTxID(depID)
	opID := fmt.Sprintf("deposit:%s:1", depID)
	applied, err := ledger.ExecDeposit(r.Context(), s.Store, opID, ses.AccountID, txid, req.AmountPiconero, now)
	if err != nil {
		writeErr(w, r, contracts.ErrCodeStorageUnavailable, "deposit failed", nil)
		return
	}
	if applied {
		_ = s.Store.WithLock(func(tx *store.Tx) error {
			tx.Deposits = append(tx.Deposits, store.DepositRecord{
				ID:             depID,
				AccountID:      ses.AccountID,
				TxID:           txid,
				AmountPiconero: req.AmountPiconero,
				Confirmations:  s.confirmationsRequired(),
				Status:         "credited",
				ObservedAt:     now,
				CreditedAt:     &now,
			})
			return nil
		})
	}
	bal, err := ledger.GetBalance(r.Context(), s.Store, ses.AccountID)
	if err != nil {
		writeErr(w, r, contracts.ErrCodeStorageUnavailable, "deposit succeeded but balance lookup failed", nil)
		return
	}
	s.Hub.NotifyAccount(ses.AccountID, "billing", ses.AccountID)
	writeJSON(w, http.StatusCreated, map[string]any{
		"deposit_id":         depID,
		"txid":               txid,
		"available_piconero": bal.AvailablePiconero,
	})
}

func (s *Server) resolveUsagePrincipal(w http.ResponseWriter, r *http.Request) (accountID, keyIDFilter string, ok bool) {
	if ses, err := s.resolveSession(r); err == nil {
		return ses.AccountID, "", true
	}
	k, err := s.resolveAPIKey(r)
	if err != nil {
		writeErr(w, r, contracts.ErrCodeUnauthenticated, "authentication required", nil)
		return "", "", false
	}
	for _, p := range k.Permissions {
		if p == "usage:read" {
			return k.AccountID, k.ID, true
		}
	}
	writeErr(w, r, contracts.ErrCodeForbidden, "missing usage:read permission", nil)
	return "", "", false
}

func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	accountID, keyIDFilter, ok := s.resolveUsagePrincipal(w, r)
	if !ok {
		return
	}
	modelFilter := strings.TrimSpace(r.URL.Query().Get("model"))
	if modelFilter == "" {
		modelFilter = strings.TrimSpace(r.URL.Query().Get("model_id"))
	}
	var fromPtr, toPtr *time.Time
	if f := strings.TrimSpace(r.URL.Query().Get("from")); f != "" {
		ft, err := time.Parse(time.RFC3339, f)
		if err != nil {
			writeErr(w, r, contracts.ErrCodeInvalidRequest, "from must be RFC3339 timestamp", types.ErrPtr("from"))
			return
		}
		u := ft.UTC()
		fromPtr = &u
	}
	if ts := strings.TrimSpace(r.URL.Query().Get("to")); ts != "" {
		tt, err := time.Parse(time.RFC3339, ts)
		if err != nil {
			writeErr(w, r, contracts.ErrCodeInvalidRequest, "to must be RFC3339 timestamp", types.ErrPtr("to"))
			return
		}
		u := tt.UTC()
		toPtr = &u
	}
	if fromPtr != nil && toPtr != nil && fromPtr.After(*toPtr) {
		writeErr(w, r, contracts.ErrCodeInvalidRequest, "from must be before or equal to to", types.ErrPtr("from"))
		return
	}
	var out []types.UsageRow
	if err := s.Store.WithReadLock(func(tx *store.Tx) error {
		for i := len(tx.Usage) - 1; i >= 0; i-- {
			u := tx.Usage[i]
			if u.AccountID != accountID {
				continue
			}
			if keyIDFilter != "" && u.APIKeyID != keyIDFilter {
				continue
			}
			if modelFilter != "" && u.ModelID != modelFilter {
				continue
			}
			if fromPtr != nil && u.CreatedAt.Before(*fromPtr) {
				continue
			}
			if toPtr != nil && u.CreatedAt.After(*toPtr) {
				continue
			}
			out = append(out, toUsageRowDTO(u))
		}
		return nil
	}); err != nil {
		writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage error", nil)
		return
	}
	page, ok := paginateWithKey(w, r, s.cursorHMACKey(), out, func(u types.UsageRow) string { return u.RequestID })
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) handleGetRequest(w http.ResponseWriter, r *http.Request) {
	accountID, keyIDFilter, ok := s.resolveUsagePrincipal(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if _, err := contracts.ParseID(id); err != nil {
		writeErr(w, r, contracts.ErrCodeInvalidRequest, "invalid request id", types.ErrPtr("id"))
		return
	}
	type requestStatusDTO struct {
		RequestID       string           `json:"request_id"`
		ModelID         string           `json:"model_id"`
		Status          string           `json:"status"`
		InputTokens     int              `json:"input_tokens"`
		OutputTokens    int              `json:"output_tokens"`
		ChargedPiconero *contracts.Money `json:"charged_piconero"`
		LatencyMS       *int64           `json:"latency_ms"`
		CreatedAt       string           `json:"created_at"`
		FinishedAt      *string          `json:"finished_at"`
	}
	var found *requestStatusDTO
	if err := s.Store.WithReadLock(func(tx *store.Tx) error {
		for i := len(tx.Usage) - 1; i >= 0; i-- {
			u := tx.Usage[i]
			if u.RequestID == id && u.AccountID == accountID {
				if keyIDFilter != "" && u.APIKeyID != keyIDFilter {
					return nil
				}
				var charged *contracts.Money
				if u.ChargedPiconero != nil && u.Status != "recovering" {
					m := types.ContractMoney(*u.ChargedPiconero)
					charged = &m
				}
				dto := requestStatusDTO{
					RequestID:       u.RequestID,
					ModelID:         u.ModelID,
					Status:          u.Status,
					InputTokens:     u.InputTokens,
					OutputTokens:    u.OutputTokens,
					ChargedPiconero: charged,
					LatencyMS:       u.LatencyMS,
					CreatedAt:       types.FormatTS(u.CreatedAt),
					FinishedAt:      types.FormatTSPtr(u.FinishedAt),
				}
				found = &dto
				return nil
			}
		}
		return nil
	}); err != nil {
		writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage error", nil)
		return
	}
	if found == nil {
		writeErr(w, r, contracts.ErrCodeNotFound, "request not found", nil)
		return
	}
	writeJSON(w, http.StatusOK, found)
}

func (s *Server) handleAnalytics(w http.ResponseWriter, r *http.Request) {
	ses, err := s.resolveSession(r)
	if err != nil {
		writeErr(w, r, contracts.ErrCodeUnauthenticated, "authentication required", nil)
		return
	}
	now := s.Store.Now()
	bucket := r.URL.Query().Get("bucket")
	if bucket == "" {
		bucket = "hour"
	} else if bucket != "hour" && bucket != "day" {
		writeErr(w, r, contracts.ErrCodeInvalidRequest, "bucket must be hour or day", types.ErrPtr("bucket"))
		return
	}
	to := now
	from := now.Add(-7 * 24 * time.Hour)
	if f := r.URL.Query().Get("from"); f != "" {
		t, err := time.Parse(time.RFC3339, f)
		if err != nil {
			writeErr(w, r, contracts.ErrCodeInvalidRequest, "from must be RFC3339 timestamp", types.ErrPtr("from"))
			return
		}
		from = t.UTC()
	}
	if tstr := r.URL.Query().Get("to"); tstr != "" {
		t, err := time.Parse(time.RFC3339, tstr)
		if err != nil {
			writeErr(w, r, contracts.ErrCodeInvalidRequest, "to must be RFC3339 timestamp", types.ErrPtr("to"))
			return
		}
		to = t.UTC()
	}
	if !from.Before(to) {
		writeErr(w, r, contracts.ErrCodeInvalidRequest, "from must be before to", types.ErrPtr("from"))
		return
	}
	if to.Sub(from) > 30*24*time.Hour {
		writeErr(w, r, contracts.ErrCodeInvalidRequest, "analytics span cannot exceed 30 days", nil)
		return
	}
	modelFilter := strings.TrimSpace(r.URL.Query().Get("model"))
	if modelFilter == "" {
		modelFilter = strings.TrimSpace(r.URL.Query().Get("model_id"))
	}
	if modelFilter != "" && !contracts.IsValidModelSlug(modelFilter) {
		writeErr(w, r, contracts.ErrCodeInvalidRequest, "invalid model", types.ErrPtr("model"))
		return
	}

	type accBucket struct {
		Start        string
		Requests     int
		InputTokens  int64
		OutputTokens int64
		Spend        types.Money
		P50LatencyMS *int64
		P95LatencyMS *int64
		Successes    int
		Failures     int
		latencies    []int64
	}
	m := make(map[string]*accBucket)
	projHours := make(map[string]bool)
	var spendOverflow bool
	addSpend := func(b *accBucket, amt types.Money) {
		if amt < 0 || amt > ledger.MaxMoney || b.Spend > ledger.MaxMoney-amt {
			spendOverflow = true
			return
		}
		b.Spend += amt
	}
	if modelFilter == "" {
		if rs, ok := s.Store.(*store.RedisStore); ok && rs != nil {
			startHr := from.UTC().Truncate(time.Hour)
			endHr := to.UTC().Truncate(time.Hour)
			type hrCmd struct {
				hr  time.Time
				cmd *redis.MapStringStringCmd
			}
			var cmds []hrCmd
			ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			_, pipeErr := rs.Client().Pipelined(ctx, func(pipe redis.Pipeliner) error {
				for h := startHr; !h.After(endHr); h = h.Add(time.Hour) {
					key := fmt.Sprintf("%sanalytics:%s:%s", rs.KeyPrefix(), ses.AccountID, h.Format("2006010215"))
					cmds = append(cmds, hrCmd{hr: h, cmd: pipe.HGetAll(ctx, key)})
				}
				return nil
			})
			cancel()
			if pipeErr == nil {
				for _, item := range cmds {
					vals := item.cmd.Val()
					if len(vals) == 0 {
						continue
					}
					projHours[item.hr.UTC().Format("2006010215")] = true
					var key string
					if bucket == "hour" {
						key = item.hr.UTC().Format(time.RFC3339)
					} else {
						key = item.hr.UTC().Truncate(24 * time.Hour).Format(time.RFC3339)
					}
					b, ok := m[key]
					if !ok {
						b = &accBucket{Start: key}
						m[key] = b
					}
					reqs, _ := strconv.Atoi(vals["requests"])
					succ, _ := strconv.Atoi(vals["successes"])
					fail, _ := strconv.Atoi(vals["failures"])
					inTok, _ := strconv.ParseInt(vals["input_tokens"], 10, 64)
					outTok, _ := strconv.ParseInt(vals["output_tokens"], 10, 64)
					spend, sErr := types.ParseMoney(vals["spend_piconero"])
					if sErr == nil {
						addSpend(b, spend)
					}
					latSum, _ := strconv.ParseInt(vals["latency_sum_ms"], 10, 64)
					latCnt, _ := strconv.ParseInt(vals["latency_count"], 10, 64)
					b.Requests += reqs
					b.Successes += succ
					b.Failures += fail
					b.InputTokens += inTok
					b.OutputTokens += outTok
					if latCnt > 0 && latSum >= 0 {
						avg := latSum / latCnt
						reps := int(latCnt)
						if reps > 200 {
							reps = 200
						}
						for rIdx := 0; rIdx < reps; rIdx++ {
							b.latencies = append(b.latencies, avg)
						}
					}
				}
			}
		}
	}
	if err := s.Store.WithReadLock(func(tx *store.Tx) error {
		for _, u := range tx.Usage {
			if u.AccountID != ses.AccountID || u.CreatedAt.Before(from) || u.CreatedAt.After(to) {
				continue
			}
			if modelFilter != "" && u.ModelID != modelFilter {
				continue
			}
			if modelFilter == "" && projHours[u.CreatedAt.UTC().Format("2006010215")] {
				continue
			}
			var key string
			if bucket == "hour" {
				key = u.CreatedAt.UTC().Truncate(time.Hour).Format(time.RFC3339)
			} else {
				key = u.CreatedAt.UTC().Truncate(24 * time.Hour).Format(time.RFC3339)
			}
			b, ok := m[key]
			if !ok {
				b = &accBucket{Start: key}
				m[key] = b
			}
			b.Requests++
			b.InputTokens += int64(u.InputTokens)
			b.OutputTokens += int64(u.OutputTokens)
			if u.ChargedPiconero != nil {
				addSpend(b, *u.ChargedPiconero)
			}
			if u.Status == "settled" {
				b.Successes++
			} else if u.Status == "refunded" || u.Status == "cancelled" {
				b.Failures++
			}
			if u.LatencyMS != nil {
				b.latencies = append(b.latencies, *u.LatencyMS)
			}
		}
		return nil
	}); err != nil {
		writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage error", nil)
		return
	}
	if spendOverflow {
		writeErr(w, r, contracts.ErrCodeStorageUnavailable, "analytics spend overflow", nil)
		return
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	buckets := make([]types.AnalyticsBucket, 0, len(keys))
	for _, k := range keys {
		b := m[k]
		if len(b.latencies) > 0 {
			sort.Slice(b.latencies, func(i, j int) bool { return b.latencies[i] < b.latencies[j] })
			p50 := b.latencies[len(b.latencies)*50/100]
			p95Idx := len(b.latencies) * 95 / 100
			if p95Idx >= len(b.latencies) {
				p95Idx = len(b.latencies) - 1
			}
			p95 := b.latencies[p95Idx]
			b.P50LatencyMS = &p50
			b.P95LatencyMS = &p95
		}
		buckets = append(buckets, types.AnalyticsBucket{
			Start:         b.Start,
			Requests:      b.Requests,
			InputTokens:   b.InputTokens,
			OutputTokens:  b.OutputTokens,
			SpendPiconero: types.ContractMoney(b.Spend),
			P50LatencyMS:  b.P50LatencyMS,
			P95LatencyMS:  b.P95LatencyMS,
			Successes:     b.Successes,
			Failures:      b.Failures,
		})
	}
	writeJSON(w, http.StatusOK, types.Analytics{
		From:    types.FormatTS(from),
		To:      types.FormatTS(to),
		Bucket:  bucket,
		Buckets: buckets,
	})
}
