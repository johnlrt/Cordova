package httpapi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	contracts "github.com/johnlrt/deliciouscow/contracts/generated/go"
	"github.com/johnlrt/deliciouscow/server/internal/antifraud"
	"github.com/johnlrt/deliciouscow/server/internal/events"
	"github.com/johnlrt/deliciouscow/server/internal/ledger"
	"github.com/johnlrt/deliciouscow/server/internal/limits"
	"github.com/johnlrt/deliciouscow/server/internal/router"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/tokenizer"
	"github.com/johnlrt/deliciouscow/server/internal/types"
	"github.com/johnlrt/deliciouscow/server/internal/ws"
)

func (s *Server) resolveAPIKey(r *http.Request) (*store.APIKeyRecord, error) {
	ah := r.Header.Get("Authorization")
	if !strings.HasPrefix(ah, "Bearer cvk_") {
		return nil, store.ErrNotFound
	}
	secret := strings.TrimPrefix(ah, "Bearer ")
	verifier := s.Auth.HashWithPepper(secret)
	now := s.Store.Now()
	return store.ResolveAPIKeyByHash(r.Context(), s.Store, verifier, now)
}

func (s *Server) findCatalogModel(id string) (types.Model, bool) {
	for _, m := range s.Catalog {
		if m.ID == id {
			m.Availability = s.Hub.ModelAvailability(m.ID)
			return m, true
		}
	}
	return types.Model{}, false
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	if _, err := s.resolveSession(r); err != nil {
		k, keyErr := s.resolveAPIKey(r)
		if keyErr != nil {
			writeErr(w, r, contracts.ErrCodeUnauthenticated, "authentication required", nil)
			return
		}
		hasScope := false
		for _, p := range k.Permissions {
			if p == "models:read" {
				hasScope = true
				break
			}
		}
		if !hasScope {
			writeErr(w, r, contracts.ErrCodeForbidden, "api key lacks models:read permission", nil)
			return
		}
	}
	models := make([]types.Model, len(s.Catalog))
	for i, m := range s.Catalog {
		m.Availability = s.Hub.ModelAvailability(m.ID)
		models[i] = m
	}
	writeJSON(w, http.StatusOK, types.ModelList{
		Object: "list",
		Data:   models,
	})
}

type chatCompletionReq struct {
	Model         string                  `json:"model"`
	Messages      []chatCompletionMessage `json:"messages"`
	MaxTokens     *int                    `json:"max_tokens"`
	Temperature   *float64                `json:"temperature"`
	TopP          *float64                `json:"top_p"`
	Stop          json.RawMessage         `json:"stop"`
	Seed          *int                    `json:"seed"`
	N             *int                    `json:"n"`
	Stream        *bool                   `json:"stream"`
	StreamOptions *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
	User *string `json:"user"`
}

type chatCompletionMessage struct {
	Role    string  `json:"role"`
	Content *string `json:"content"`
}

func parseStopParam(raw json.RawMessage) ([]string, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	if strings.HasPrefix(trimmed, `"`) {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, errors.New("stop must be a string or array of up to 4 strings")
		}
		if s == "" || len(s) > 128 {
			return nil, errors.New("stop string must be 1-128 bytes")
		}
		return []string{s}, nil
	}
	var arr []string
	if err := json.Unmarshal(raw, &arr); err != nil {
		return nil, errors.New("stop must be a string or array of up to 4 strings")
	}
	if len(arr) > 4 {
		return nil, errors.New("stop supports at most 4 sequences")
	}
	for _, s := range arr {
		if s == "" || len(s) > 128 {
			return nil, errors.New("each stop sequence must be 1-128 bytes")
		}
	}
	return arr, nil
}

func writeErrWithOriginal(w http.ResponseWriter, r *http.Request, code, msg string, param *string, origReqID *string) {
	status, errType := types.SafeErrorCodeStatus(code)
	reqID := w.Header().Get("X-Request-ID")
	if reqID == "" {
		reqID = uuid.NewString()
	}
	writeJSON(w, status, types.APIError{
		Error: types.APIErrorBody{
			Message: msg,
			Type:    errType,
			Param:   param,
			Code:    code,
		},
		RequestID:         reqID,
		OriginalRequestID: origReqID,
	})
}

func extractUnknownFieldName(err error) (string, bool) {
	msg := err.Error()
	const prefix = `json: unknown field "`
	if strings.HasPrefix(msg, prefix) && strings.HasSuffix(msg, `"`) {
		name := strings.TrimSuffix(strings.TrimPrefix(msg, prefix), `"`)
		if name != "" {
			return name, true
		}
	}
	return "", false
}

func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	key, err := s.resolveAPIKey(r)
	if err != nil {
		writeErr(w, r, contracts.ErrCodeUnauthenticated, "invalid or revoked api key", nil)
		return
	}
	hasChat := false
	for _, p := range key.Permissions {
		if p == "chat:write" {
			hasChat = true
			break
		}
	}
	if !hasChat {
		writeErr(w, r, contracts.ErrCodeForbidden, "api key lacks chat:write permission", nil)
		return
	}

	rawBody, err := readLimitBody(r, contracts.MaxBodyBytes)
	if err != nil {
		writeDecodeErr(w, r, err)
		return
	}
	var req chatCompletionReq
	if err := contracts.DecodeStrictJSON(rawBody, contracts.MaxBodyBytes, &req); err != nil {
		if _, ok := extractUnknownFieldName(err); ok {
			writeErr(w, r, contracts.ErrCodeUnsupportedParameter, "unsupported parameter", nil)
			return
		}
		writeErr(w, r, contracts.ErrCodeInvalidRequest, "invalid json request body", nil)
		return
	}
	if req.N != nil && *req.N != 1 {
		writeErr(w, r, contracts.ErrCodeUnsupportedParameter, "n must equal 1 in v1", types.ErrPtr("n"))
		return
	}
	if req.User != nil {
		if len(*req.User) > 128 {
			writeErr(w, r, contracts.ErrCodeInvalidRequest, "user exceeds 128 bytes", types.ErrPtr("user"))
			return
		}
		req.User = nil // privacy: discard immediately
	}
	model, ok := s.findCatalogModel(req.Model)
	if !ok {
		writeErr(w, r, contracts.ErrCodeModelNotFound, "unknown model", types.ErrPtr("model"))
		return
	}
	if len(key.ModelIDs) > 0 {
		allowed := false
		for _, mid := range key.ModelIDs {
			if mid == model.ID {
				allowed = true
				break
			}
		}
		if !allowed {
			writeErr(w, r, contracts.ErrCodeForbidden, "api key not permitted for this model", types.ErrPtr("model"))
			return
		}
	}
	// Authoritative server-generated request ID; never derive ledger operation_id from client headers.
	requestID := uuid.NewString()
	w.Header().Set("X-Request-ID", requestID)
	if ctrl, cErr := store.GetControl(r.Context(), s.Store, "inference"); cErr != nil {
		w.Header().Set("Retry-After", "5")
		writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage unavailable", nil)
		return
	} else if store.IsControlClosed(ctrl) {
		w.Header().Set("Retry-After", "5")
		writeErr(w, r, contracts.ErrCodeStorageUnavailable, "inference temporarily paused", nil)
		return
	}
	if ctrl, cErr := store.GetControl(r.Context(), s.Store, "billing"); cErr != nil {
		w.Header().Set("Retry-After", "5")
		writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage unavailable", nil)
		return
	} else if store.IsControlClosed(ctrl) {
		w.Header().Set("Retry-After", "5")
		writeErr(w, r, contracts.ErrCodeStorageUnavailable, "billing circuit breaker open", nil)
		return
	}
	if s.Limits != nil {
		if err := s.Limits.CheckFailureCircuit(r.Context(), key.ID, key.AccountID); err != nil {
			if errors.Is(err, limits.ErrCircuitPaused) {
				w.Header().Set("Retry-After", "60")
				writeErr(w, r, contracts.ErrCodeRateLimited, "temporary circuit breaker active due to repeated failures", nil)
				return
			}
			w.Header().Set("Retry-After", "5")
			writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage error", nil)
			return
		}
		if err := s.Limits.CheckAPIKeyRate(r.Context(), key.ID); err != nil {
			if errors.Is(err, limits.ErrRateLimited) {
				w.Header().Set("Retry-After", "60")
				writeErr(w, r, contracts.ErrCodeRateLimited, "rate limit exceeded", nil)
				return
			}
			w.Header().Set("Retry-After", "5")
			writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage error", nil)
			return
		}
		releaseConc, err := s.Limits.AcquireConcurrency(r.Context(), key.ID, key.AccountID, requestID)
		if err != nil {
			if errors.Is(err, limits.ErrConcurrencyLimit) {
				w.Header().Set("Retry-After", "2")
				writeErr(w, r, contracts.ErrCodeRateLimited, "concurrent request limit exceeded", nil)
				return
			}
			w.Header().Set("Retry-After", "5")
			writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage error", nil)
			return
		}
		defer releaseConc()
	}
	if len(req.Messages) == 0 || len(req.Messages) > 128 {
		writeErr(w, r, contracts.ErrCodeInvalidRequest, "messages must contain 1-128 items", types.ErrPtr("messages"))
		return
	}
	msgs := make([]tokenizer.ChatMessage, len(req.Messages))
	hasUserTurn := false
	for i, m := range req.Messages {
		switch m.Role {
		case "system", "user", "assistant":
		default:
			writeErr(w, r, contracts.ErrCodeInvalidRequest, "message role must be system, user, or assistant", types.ErrPtr("messages"))
			return
		}
		if m.Role == "user" {
			hasUserTurn = true
		}
		if m.Content == nil {
			writeErr(w, r, contracts.ErrCodeInvalidRequest, "message content must be a non-null string", types.ErrPtr("messages"))
			return
		}
		if !utf8.ValidString(*m.Content) || len(*m.Content) > 256*1024 {
			writeErr(w, r, contracts.ErrCodeInvalidRequest, "message content must be valid UTF-8 <= 256 KiB", types.ErrPtr("messages"))
			return
		}
		msgs[i] = tokenizer.ChatMessage{Role: m.Role, Content: *m.Content}
	}
	if !hasUserTurn {
		writeErr(w, r, contracts.ErrCodeInvalidRequest, "messages must include at least one user message", types.ErrPtr("messages"))
		return
	}

	stream := false
	if req.Stream != nil {
		stream = *req.Stream
	}
	if !stream && req.StreamOptions != nil {
		writeErr(w, r, contracts.ErrCodeInvalidRequest, "stream_options requires stream=true", types.ErrPtr("stream_options"))
		return
	}

	maxTok := 512
	if maxTok > model.MaxOutputTokens {
		maxTok = model.MaxOutputTokens
	}
	if req.MaxTokens != nil {
		if *req.MaxTokens < 1 || *req.MaxTokens > model.MaxOutputTokens {
			writeErr(w, r, contracts.ErrCodeInvalidRequest, "max_tokens out of range", types.ErrPtr("max_tokens"))
			return
		}
		maxTok = *req.MaxTokens
	}
	temp := 0.7
	if req.Temperature != nil {
		tVal := *req.Temperature
		if math.IsNaN(tVal) || math.IsInf(tVal, 0) || tVal < 0 || tVal > 2 {
			writeErr(w, r, contracts.ErrCodeInvalidRequest, "temperature must be between 0 and 2", types.ErrPtr("temperature"))
			return
		}
		temp = tVal
	}
	topP := 0.95
	if req.TopP != nil {
		pVal := *req.TopP
		if math.IsNaN(pVal) || math.IsInf(pVal, 0) || pVal <= 0 || pVal > 1 {
			writeErr(w, r, contracts.ErrCodeInvalidRequest, "top_p must be in (0, 1]", types.ErrPtr("top_p"))
			return
		}
		topP = pVal
	}
	if req.Seed != nil && (*req.Seed < 0 || *req.Seed > math.MaxInt32) {
		writeErr(w, r, contracts.ErrCodeInvalidRequest, "seed must be between 0 and 2147483647", types.ErrPtr("seed"))
		return
	}
	stopSeqs, err := parseStopParam(req.Stop)
	if err != nil {
		writeErr(w, r, contracts.ErrCodeInvalidRequest, err.Error(), types.ErrPtr("stop"))
		return
	}

	inRate, err := types.ParseMoney(string(model.InputRatePiconeroPerMillion))
	if err != nil {
		writeErr(w, r, "server_error", "invalid model input price", nil)
		return
	}
	outRate, err := types.ParseMoney(string(model.OutputRatePiconeroPerMillion))
	if err != nil {
		writeErr(w, r, "server_error", "invalid model output price", nil)
		return
	}

	// Idempotency-Key check
	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	reserveNow := s.Store.Now()
	now := reserveNow
	createdUnix := now.Unix()
	spendDay := reserveNow.UTC().Format("2006-01-02")
	releaseIdem := false
	if idemKey != "" {
		if len(idemKey) > 128 {
			writeErr(w, r, contracts.ErrCodeInvalidRequest, "Idempotency-Key exceeds 128 characters", nil)
			return
		}
		canonBytes, _ := json.Marshal(req)
		scopeKey := key.AccountID + ":" + key.ID + ":" + idemKey
		bodyDigest := s.Auth.HashWithPepper(string(canonBytes))
		var conflictCode string
		var origReqID string
		if err := s.Store.WithLock(func(tx *store.Tx) error {
			for k, rec := range tx.Idempotency {
				if rec != nil && now.Sub(rec.CreatedAt) > 24*time.Hour {
					delete(tx.Idempotency, k)
				}
			}
			if existing, exists := tx.Idempotency[scopeKey]; exists {
				origReqID = existing.RequestID
				if subtle.ConstantTimeCompare([]byte(existing.BodyDigest), []byte(bodyDigest)) != 1 {
					conflictCode = contracts.ErrCodeInvalidRequest
					return nil
				}
				if !existing.Terminal {
					conflictCode = contracts.ErrCodeConflict
					return nil
				}
				conflictCode = contracts.ErrCodeReplayUnavailable
				return nil
			}
			tx.Idempotency[scopeKey] = &store.IdempotencyRecord{
				ScopeKey:   scopeKey,
				BodyDigest: bodyDigest,
				RequestID:  requestID,
				Terminal:   false,
				CreatedAt:  now,
			}
			return nil
		}); err != nil {
			writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage error", nil)
			return
		}
		if conflictCode != "" {
			var origPtr *string
			if origReqID != "" {
				origPtr = &origReqID
			}
			writeErrWithOriginal(w, r, conflictCode, "idempotency key already used", nil, origPtr)
			return
		}
		defer func() {
			_ = s.Store.WithLock(func(tx *store.Tx) error {
				if releaseIdem {
					delete(tx.Idempotency, scopeKey)
				} else if rec, exists := tx.Idempotency[scopeKey]; exists {
					rec.Terminal = true
				}
				return nil
			})
		}()
	}

	if s.Metrics != nil {
		s.Metrics.TokenizerQueueDepth.Add(1)
	}
	tokStart := time.Now()
	prep, err := tokenizer.PrepareInput(s.Tok, model.ID, msgs)
	if s.Metrics != nil {
		s.Metrics.TokenizerQueueDepth.Add(-1)
		s.Metrics.TokenizerLatencyMS.Store(time.Since(tokStart).Milliseconds())
	}
	if err != nil {
		switch {
		case errors.Is(err, tokenizer.ErrContextExceeded):
			writeErr(w, r, contracts.ErrCodeInvalidRequest, "prompt exceeds model context_tokens", types.ErrPtr("messages"))
		case errors.Is(err, tokenizer.ErrInvalidRequest):
			writeErr(w, r, contracts.ErrCodeInvalidRequest, "invalid prompt messages", types.ErrPtr("messages"))
		case errors.Is(err, tokenizer.ErrModelNotFound):
			writeErr(w, r, contracts.ErrCodeModelNotFound, "unknown model", types.ErrPtr("model"))
		default:
			releaseIdem = true
			w.Header().Set("Retry-After", "1")
			writeErr(w, r, contracts.ErrCodeTokenizerUnavailable, "failed to tokenize input", nil)
		}
		return
	}
	inputTokens, inputTokenIDs := prep.InputTokens, prep.InputTokenIDs
	if inputTokens+maxTok > model.ContextTokens {
		writeErr(w, r, contracts.ErrCodeInvalidRequest, "prompt + max_tokens exceeds model context_tokens", types.ErrPtr("max_tokens"))
		return
	}

	billable := prep.Verified
	var reservation types.Money
	if billable {
		_, reservation, err = ledger.ComputeReservation(inputTokens, maxTok, inRate, outRate)
		if err != nil {
			writeErr(w, r, contracts.ErrCodeInvalidRequest, "cost calculation overflow", nil)
			return
		}
	}

	billingNote := ""
	if !billable {
		billingNote = "non_billable_unverified_tokenization"
	}

	causeCtx, causeCancel := context.WithCancelCause(r.Context())
	reqCtx, reqCancel := context.WithTimeoutCause(causeCtx, 120*time.Second, errRequestTimeout)
	defer reqCancel()
	defer causeCancel(nil)
	s.registerRequestCancel(key.ID, requestID, causeCancel)
	defer s.unregisterRequestCancel(key.ID, requestID)

	startTime := time.Now()
	var finalText strings.Builder
	var finishReason = "stop"
	var settled bool
	var lastErrCode = contracts.ErrCodeNodeFailed
	var lastErrMsg = "node failed"
	var headersSent bool
	var usageRecorded bool

	var shadowCancel context.CancelFunc
	var shadowPrimaryCh chan string
	var shadowDone chan struct{}
	var shadowCloseOnce sync.Once
	finishShadow := func(primaryOut string, deliver bool) {
		shadowCloseOnce.Do(func() {
			if shadowPrimaryCh != nil {
				if deliver {
					shadowPrimaryCh <- primaryOut
				}
				close(shadowPrimaryCh)
			}
			if !deliver && shadowCancel != nil {
				shadowCancel()
			}
		})
	}
	defer func() {
		finishShadow("", false)
		if shadowDone != nil {
			<-shadowDone
		}
	}()

	ensureUsageRecorded := func() bool {
		if usageRecorded {
			return true
		}
		if s.Metrics != nil {
			s.Metrics.RequestsTotal.Add(1)
		}
		if err := store.RecordUsageAccepted(context.Background(), s.Store, store.UsageRecord{
			RequestID:            requestID,
			AccountID:            key.AccountID,
			APIKeyID:             key.ID,
			ModelID:              model.ID,
			Status:               "accepted",
			InputTokens:          inputTokens,
			Billable:             billable,
			TokenizationVerified: prep.Verified,
			BillingNote:          billingNote,
			CreatedAt:            now,
		}); err != nil {
			return false
		}
		usageRecorded = true
		return true
	}

	// Try up to 2 nodes if failure happens before first accepted content chunk.
	tried := make(map[string]bool)
	triedOwners := make(map[string]bool)
	for attemptNum := 1; attemptNum <= 2; attemptNum++ {
		if attemptNum > 1 && shadowDone != nil {
			finishShadow("", false)
			<-shadowDone
			shadowCancel = nil
			shadowPrimaryCh = nil
			shadowDone = nil
			shadowCloseOnce = sync.Once{}
		}
		finalText.Reset()
		totalRunes := 0
		finishReason = "stop"
		var firstTokenMS *int64

		attemptID := uuid.NewString()
		leaseID := uuid.NewString()
		reserveOp := fmt.Sprintf("reserve:%s:%d", requestID, attemptNum)

		refundAttempt := func() error {
			if !billable {
				return nil
			}
			finCtx, finCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer finCancel()
			_, rErr := ledger.ExecRefundWithPrice(finCtx, s.Store, fmt.Sprintf("refund:%s:%d", requestID, attemptNum), key.AccountID, key.ID, spendDay, requestID, attemptID, model.PriceVersion, reservation, s.Store.Now())
			if rErr != nil && !errors.Is(rErr, ledger.ErrAlreadyTerminal) {
				_ = ensureUsageRecorded()
				s.markUsageTerminal(requestID, "recovering", 0, 0, startTime)
				return rErr
			}
			_ = store.ClearActiveRequest(finCtx, s.Store, requestID)
			return nil
		}

		// Reserve balance and validate spend caps BEFORE claiming node leases or triggering model loads.
		if billable {
			_ = store.TrackActiveRequest(reqCtx, s.Store, &store.ActiveRequest{
				RequestID:        requestID,
				AttemptID:        attemptID,
				AccountID:        key.AccountID,
				APIKeyID:         key.ID,
				SpendDay:         spendDay,
				ReservedPiconero: reservation,
				ReserveOpID:      reserveOp,
				CreatedAt:        s.Store.Now(),
			})
			reserveApplied, rErr := ledger.ExecReserveWithPrice(reqCtx, s.Store, reserveOp, key.AccountID, key.ID, requestID, attemptID, model.PriceVersion, reservation, reserveNow)
			if rErr != nil {
				if errors.Is(rErr, ledger.ErrAccountFrozen) {
					_ = store.ClearActiveRequest(context.Background(), s.Store, requestID)
					writeErr(w, r, contracts.ErrCodeForbidden, "account is frozen", nil)
					log.Printf("inference failed: request_id=%s model=%s code=forbidden msg=account_frozen", requestID, model.ID)
					s.markUsageTerminal(requestID, "refunded", 0, 0, startTime)
					return
				}
				if errors.Is(rErr, ledger.ErrInsufficientFunds) {
					_ = store.ClearActiveRequest(context.Background(), s.Store, requestID)
					writeErr(w, r, contracts.ErrCodeInsufficientFunds, "insufficient available balance", nil)
					log.Printf("inference failed: request_id=%s model=%s code=insufficient_funds msg=insufficient_balance", requestID, model.ID)
					s.markUsageTerminal(requestID, "refunded", 0, 0, startTime)
					return
				}
				if errors.Is(rErr, ledger.ErrSpendCapExceeded) {
					_ = store.ClearActiveRequest(context.Background(), s.Store, requestID)
					writeErr(w, r, contracts.ErrCodeSpendCapExceeded, "daily spend cap exceeded", nil)
					log.Printf("inference failed: request_id=%s model=%s code=spend_cap_exceeded msg=spend_cap_exceeded", requestID, model.ID)
					s.markUsageTerminal(requestID, "refunded", 0, 0, startTime)
					return
				}
				// Ambiguous/indeterminate reserve failure: retain ActiveRequest for recovery.
				releaseIdem = true
				_ = ensureUsageRecorded()
				s.markUsageTerminal(requestID, "recovering", 0, 0, startTime)
				w.Header().Set("Retry-After", "5")
				writeErr(w, r, contracts.ErrCodeStorageUnavailable, "reservation failed", nil)
				log.Printf("inference failed: request_id=%s model=%s code=storage_unavailable msg=reservation_failed_recovering err=%v", requestID, model.ID, rErr)
				return
			}
			if !reserveApplied {
				_ = store.ClearActiveRequest(context.Background(), s.Store, requestID)
				writeErr(w, r, contracts.ErrCodeConflict, "duplicate reservation rejected", nil)
				log.Printf("inference failed: request_id=%s model=%s code=conflict msg=duplicate_reservation", requestID, model.ID)
				s.markUsageTerminal(requestID, "refunded", 0, 0, startTime)
				return
			}
		}

		var chosenNode string
		var ownerAccountID string
		var claimedLeaseID string

		if s.Router != nil {
			claimed, routeErr := s.Router.RouteAndClaim(reqCtx, router.RouteRequest{
				ModelID:       model.ID,
				RequestID:     requestID,
				AttemptID:     attemptID,
				LeaseID:       leaseID,
				LeaseTTL:      130 * time.Second,
				ExcludeNodes:  tried,
				ExcludeOwners: triedOwners,
			})
			if routeErr != nil {
				if rErr := refundAttempt(); rErr != nil {
					w.Header().Set("Retry-After", "5")
					writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage unavailable", nil)
					return
				}
				if attemptNum == 1 {
					releaseIdem = true
					if errors.Is(routeErr, router.ErrModelWarming) {
						w.Header().Set("Retry-After", "10")
						writeErr(w, r, contracts.ErrCodeModelWarming, "model warming in progress", nil)
					} else {
						w.Header().Set("Retry-After", "2")
						writeErr(w, r, contracts.ErrCodeNoCapacity, "no nodes available for model", nil)
					}
					return
				}
				break
			}
			chosenNode = claimed.NodeID
			ownerAccountID = claimed.OwnerAccountID
			claimedLeaseID = claimed.LeaseID
		} else {
			candidates := s.Hub.CandidateNodesForModel(model.ID)
			candNodes, _ := store.GetNodesByIDs(r.Context(), s.Store, candidates)
			for _, nid := range candidates {
				if tried[nid] {
					continue
				}
				var owner string
				if n, ok := candNodes[nid]; ok && n != nil {
					owner = n.OwnerAccountID
				}
				if owner != "" && triedOwners[owner] {
					continue
				}
				chosenNode = nid
				ownerAccountID = owner
				break
			}
			if chosenNode == "" {
				if rErr := refundAttempt(); rErr != nil {
					w.Header().Set("Retry-After", "5")
					writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage unavailable", nil)
					return
				}
				if attemptNum == 1 {
					releaseIdem = true
					w.Header().Set("Retry-After", "2")
					writeErr(w, r, contracts.ErrCodeNoCapacity, "no nodes available for model", nil)
					return
				}
				break
			}
		}

		releaseLease := func() {
			if claimedLeaseID == "" || s.Router == nil {
				return
			}
			relCtx, relCancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = s.Router.ReleaseLease(relCtx, claimedLeaseID)
			relCancel()
			claimedLeaseID = ""
		}

		if !ensureUsageRecorded() {
			releaseLease()
			if rErr := refundAttempt(); rErr != nil {
				w.Header().Set("Retry-After", "5")
				writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage unavailable", nil)
				return
			}
			releaseIdem = true
			writeErr(w, r, contracts.ErrCodeStorageUnavailable, "failed to persist request state", nil)
			return
		}
		tried[chosenNode] = true
		if ownerAccountID != "" {
			triedOwners[ownerAccountID] = true
		}

		if billable {
			_ = store.TrackActiveRequest(reqCtx, s.Store, &store.ActiveRequest{
				RequestID:        requestID,
				AttemptID:        attemptID,
				AccountID:        key.AccountID,
				APIKeyID:         key.ID,
				SpendDay:         spendDay,
				ReservedPiconero: reservation,
				ReserveOpID:      reserveOp,
				NodeID:           chosenNode,
				LeaseID:          leaseID,
				CreatedAt:        s.Store.Now(),
			})
		}

		var devMsgs []tokenizer.ChatMessage
		if s.DevMode && s.DevPassthroughMessages && !prep.Verified {
			devMsgs = msgs
		}
		log.Printf("inference dispatched: request_id=%s model=%s node_id=%s stream=%v verified=%v", requestID, model.ID, chosenNode, stream, prep.Verified)
		if billable && attemptNum == 1 && s.ShadowSampler != nil && s.ShadowSampler.ShouldSample(requestID) && s.Router != nil && s.Hub != nil {
			sCtx, sCancel := context.WithTimeout(reqCtx, 45*time.Second)
			shadowCancel = sCancel
			defer sCancel()
			shadowPrimaryCh = make(chan string, 1)
			shadowDone = make(chan struct{})
			tokSnapshot := append([]int(nil), inputTokenIDs...)
			stopCopy := append([]string(nil), stopSeqs...)
			var seedCopy *int
			if req.Seed != nil {
				v := *req.Seed
				seedCopy = &v
			}
			go func(ctx context.Context, pCh <-chan string, dCh chan struct{}, pNode, pOwner string) {
				defer close(dCh)
				s.runShadowSampleConcurrent(ctx, model, requestID, pNode, pOwner, pCh, tokSnapshot, inputTokens, maxTok, temp, topP, stopCopy, seedCopy, prep.Verified)
			}(sCtx, shadowPrimaryCh, shadowDone, chosenNode, ownerAccountID)
		}
		evCh, cancelNode, err := s.Hub.StartAttempt(reqCtx, chosenNode, ws.InferenceStartReq{
			RequestID:            requestID,
			AttemptID:            attemptID,
			LeaseID:              leaseID,
			ModelID:              model.ID,
			InputTokenIDs:        inputTokenIDs,
			InputTokens:          inputTokens,
			TokenizationVerified: prep.Verified,
			MaxTokens:            maxTok,
			Temperature:          temp,
			TopP:                 topP,
			Stop:                 stopSeqs,
			Seed:                 req.Seed,
			DeadlineAt:           s.Store.Now().Add(120 * time.Second),
			DevMessages:          devMsgs,
		})
		if err != nil {
			releaseLease()
			if s.Limits != nil {
				s.Limits.RecordInferenceFailure(context.Background(), key.ID, key.AccountID)
			}
			if billable {
				finCtx, finCancel := context.WithTimeout(context.Background(), 5*time.Second)
				_, rErr := ledger.ExecRefundWithPrice(finCtx, s.Store, fmt.Sprintf("refund:%s:%d", requestID, attemptNum), key.AccountID, key.ID, spendDay, requestID, attemptID, model.PriceVersion, reservation, s.Store.Now())
				if rErr != nil && !errors.Is(rErr, ledger.ErrAlreadyTerminal) {
					finCancel()
					s.markUsageTerminal(requestID, "recovering", 0, 0, startTime)
					w.Header().Set("Retry-After", "5")
					writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage unavailable", nil)
					return
				}
				_ = store.ClearActiveRequest(finCtx, s.Store, requestID)
				finCancel()
			}
			lastErrCode = contracts.ErrCodeNodeFailed
			lastErrMsg = "failed to dispatch to node"
			continue
		}

		attemptFailedBeforeContent := false
		tokenizerFailed := false
		clientCancelled := false
		keyRevoked := false
		requestTimedOut := false
		accepted := false
		var flusher http.Flusher
		if stream {
			flusher, _ = w.(http.Flusher)
		}

		idleTimer := time.NewTimer(2 * time.Second) // C5 accept timeout (2s)
		hbTicker := time.NewTicker(15 * time.Second)
		finalizeComplete := false
		claimedOutTok := 0
		hasClaimedOut := false

	loop:
		for {
			select {
			case <-reqCtx.Done():
				cause := context.Cause(reqCtx)
				switch {
				case errors.Is(cause, errKeyRevoked):
					keyRevoked = true
					lastErrCode = contracts.ErrCodeUnauthenticated
					lastErrMsg = "api key revoked"
					cancelNode("client_cancelled")
				case errors.Is(cause, errRequestTimeout) || errors.Is(reqCtx.Err(), context.DeadlineExceeded):
					requestTimedOut = true
					lastErrCode = contracts.ErrCodeTimeout
					lastErrMsg = "request exceeded 120s deadline"
					cancelNode("deadline")
				default:
					clientCancelled = true
					cancelNode("client_cancelled")
				}
				break loop
			case <-idleTimer.C:
				if !accepted {
					lastErrCode = contracts.ErrCodeTimeout
					lastErrMsg = "node did not accept request within 2s"
				} else {
					lastErrCode = contracts.ErrCodeTimeout
					lastErrMsg = "node stream stalled"
				}
				cancelNode("timeout")
				if finalText.Len() == 0 {
					attemptFailedBeforeContent = true
				}
				break loop
			case <-hbTicker.C:
				if stream && headersSent {
					if _, werr := io.WriteString(w, ": heartbeat\n\n"); werr != nil {
						clientCancelled = true
						cancelNode("client_write_failed")
						break loop
					}
					if flusher != nil {
						flusher.Flush()
					}
				}
			case ev, ok := <-evCh:
				if !ok {
					if !settled && finalText.Len() == 0 {
						attemptFailedBeforeContent = true
					}
					break loop
				}
				switch ev.Kind {
				case "accepted":
					accepted = true
					if !idleTimer.Stop() {
						select {
						case <-idleTimer.C:
						default:
						}
					}
					idleTimer.Reset(30 * time.Second) // C5 first-token timeout (30s)
				case "delta":
					accepted = true
					if firstTokenMS == nil {
						v := time.Since(startTime).Milliseconds()
						firstTokenMS = &v
					}
					if !idleTimer.Stop() {
						select {
						case <-idleTimer.C:
						default:
						}
					}
					idleTimer.Reset(15 * time.Second) // C5 inter-chunk timeout (15s)

					if len(ev.Text) > contracts.MaxDeltaTextBytes {
						cancelNode("delta_too_large")
						lastErrCode = contracts.ErrCodeNodeFailed
						lastErrMsg = "node emitted oversized delta chunk"
						if finalText.Len() == 0 {
							attemptFailedBeforeContent = true
						}
						break loop
					}
					if finalText.Len()+len(ev.Text) > contracts.MaxBodyBytes {
						cancelNode("limit_exceeded")
						lastErrCode = contracts.ErrCodeNodeFailed
						lastErrMsg = "node exceeded output byte limit"
						if finalText.Len() == 0 {
							attemptFailedBeforeContent = true
						}
						break loop
					}
					nextRunes := totalRunes + utf8.RuneCountInString(ev.Text)
					estTok := 0
					if nextRunes > 0 {
						estTok = (nextRunes + 3) / 4
						if estTok < 1 {
							estTok = 1
						}
					}
					if estTok > maxTok {
						cancelNode("limit_exceeded")
						lastErrCode = contracts.ErrCodeNodeFailed
						lastErrMsg = "node exceeded max_tokens output limit"
						if finalText.Len() == 0 {
							attemptFailedBeforeContent = true
						}
						break loop
					}

					finalText.WriteString(ev.Text)
					totalRunes = nextRunes
					if stream {
						if !headersSent {
							w.Header().Set("Content-Type", "text/event-stream")
							w.Header().Set("Cache-Control", "no-cache, no-store")
							w.Header().Set("X-Accel-Buffering", "no")
							w.WriteHeader(http.StatusOK)
							headersSent = true
							if err := writeSSEChunk(w, requestID, model.ID, createdUnix, map[string]any{"role": "assistant"}, nil, nil); err != nil {
								clientCancelled = true
								cancelNode("client_write_failed")
								break loop
							}
						}
						if err := writeSSEChunk(w, requestID, model.ID, createdUnix, map[string]any{"content": ev.Text}, nil, nil); err != nil {
							clientCancelled = true
							cancelNode("client_write_failed")
							break loop
						}
						if flusher != nil {
							flusher.Flush()
						}
					}
				case "complete":
					if ev.FinishReason == "stop" || ev.FinishReason == "length" {
						finishReason = ev.FinishReason
					} else {
						finishReason = "stop"
					}
					claimedOutTok = ev.ClaimedOutputTokens
					hasClaimedOut = true
					finalizeComplete = true
					break loop
				case "error":
					lastErrCode = ev.ErrCode
					if lastErrCode == "" {
						lastErrCode = contracts.ErrCodeNodeFailed
					}
					lastErrMsg = ev.ErrMsg
					if lastErrMsg == "" {
						lastErrMsg = "node error"
					}
					if finalText.Len() == 0 {
						attemptFailedBeforeContent = true
					}
					break loop
				}
			}
		}
		idleTimer.Stop()
		hbTicker.Stop()

		if finalizeComplete {
			postStreamTokDegraded := false
			outTok, tokErr := s.Tok.CountOutput(model.ID, finalText.String())
			if tokErr != nil {
				if stream && headersSent && finalText.Len() > 0 {
					// Never issue a 100% free refund after SSE output has already been delivered.
					estTok, _ := (tokenizer.SimpleEstimator{}).CountOutput(model.ID, finalText.String())
					if estTok < 1 {
						estTok = 1
					}
					if estTok > maxTok {
						estTok = maxTok
					}
					outTok = estTok
					postStreamTokDegraded = true
					log.Printf("post-stream tokenizer error after SSE delivery; settling conservative estimate: request_id=%s model=%s est_tokens=%d err=%v", requestID, model.ID, outTok, tokErr)
				} else {
					releaseLease()
					var refundErr error
					if billable {
						finCtx, finCancel := context.WithTimeout(context.Background(), 5*time.Second)
						_, refundErr = ledger.ExecRefundWithPrice(finCtx, s.Store, fmt.Sprintf("refund:%s:%d", requestID, attemptNum), key.AccountID, key.ID, spendDay, requestID, attemptID, model.PriceVersion, reservation, s.Store.Now())
						finCancel()
					}
					if refundErr != nil && !errors.Is(refundErr, ledger.ErrAlreadyTerminal) {
						s.markUsageTerminal(requestID, "recovering", 0, 0, startTime)
						if stream && headersSent {
							_ = writeSSEError(w, requestID, contracts.ErrCodeStorageUnavailable, "storage unavailable")
							if flusher != nil {
								flusher.Flush()
							}
						} else {
							w.Header().Set("Retry-After", "5")
							writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage unavailable", nil)
						}
						return
					}
					log.Printf("inference failed: request_id=%s model=%s code=%s msg=%s", requestID, model.ID, lastErrCode, lastErrMsg)
					s.markUsageTerminal(requestID, "refunded", 0, 0, startTime)
					if stream && headersSent {
						_ = writeSSEError(w, requestID, contracts.ErrCodeTokenizerUnavailable, "output tokenization failed")
						if flusher != nil {
							flusher.Flush()
						}
					} else {
						w.Header().Set("Retry-After", "1")
						writeErr(w, r, contracts.ErrCodeTokenizerUnavailable, "output tokenization failed", nil)
					}
					return
				}
			}
			if outTok > maxTok {
				releaseLease()
				if billable {
					finCtx, finCancel := context.WithTimeout(context.Background(), 5*time.Second)
					_, rErr := ledger.ExecRefundWithPrice(finCtx, s.Store, fmt.Sprintf("refund:%s:%d", requestID, attemptNum), key.AccountID, key.ID, spendDay, requestID, attemptID, model.PriceVersion, reservation, s.Store.Now())
					finCancel()
					if rErr != nil && !errors.Is(rErr, ledger.ErrAlreadyTerminal) {
						s.markUsageTerminal(requestID, "recovering", outTok, 0, startTime)
						if stream && headersSent {
							_ = writeSSEError(w, requestID, contracts.ErrCodeStorageUnavailable, "storage unavailable")
							if flusher != nil {
								flusher.Flush()
							}
						} else {
							w.Header().Set("Retry-After", "5")
							writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage unavailable", nil)
						}
						return
					}
				}
				s.markUsageTerminal(requestID, "refunded", outTok, 0, startTime)
				if stream && headersSent {
					_ = writeSSEError(w, requestID, contracts.ErrCodeNodeFailed, "node exceeded max_tokens output limit")
					if flusher != nil {
						flusher.Flush()
					}
				} else {
					writeErr(w, r, contracts.ErrCodeNodeFailed, "node exceeded max_tokens output limit", nil)
				}
				return
			}
			var actualCost types.Money
			var settledOwnerCredit types.Money
			var settleApplied bool
			if billable {
				var ownerCredit types.Money
				var settleCalcErr error
				actualCost, ownerCredit, _, settleCalcErr = ledger.ComputeSettlement(inputTokens, outTok, inRate, outRate, model.OwnerShareBps)
				settledOwnerCredit = ownerCredit
				if settleCalcErr != nil || actualCost > reservation {
					releaseLease()
					finCtx, finCancel := context.WithTimeout(context.Background(), 5*time.Second)
					_, rErr := ledger.ExecRefundWithPrice(finCtx, s.Store, fmt.Sprintf("refund:%s:%d", requestID, attemptNum), key.AccountID, key.ID, spendDay, requestID, attemptID, model.PriceVersion, reservation, s.Store.Now())
					finCancel()
					if rErr != nil && !errors.Is(rErr, ledger.ErrAlreadyTerminal) {
						s.markUsageTerminal(requestID, "recovering", outTok, 0, startTime)
						if stream && headersSent {
							_ = writeSSEError(w, requestID, contracts.ErrCodeStorageUnavailable, "storage unavailable")
							if flusher != nil {
								flusher.Flush()
							}
						} else {
							w.Header().Set("Retry-After", "5")
							writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage unavailable", nil)
						}
						return
					}
					s.markUsageTerminal(requestID, "refunded", outTok, 0, startTime)
					if stream && headersSent {
						_ = writeSSEError(w, requestID, contracts.ErrCodeStorageUnavailable, "settlement arithmetic error")
						if flusher != nil {
							flusher.Flush()
						}
					} else {
						writeErr(w, r, contracts.ErrCodeStorageUnavailable, "settlement arithmetic error", nil)
					}
					return
				}
				finCtx, finCancel := context.WithTimeout(context.Background(), 5*time.Second)
				var settleErr error
				settleApplied, settleErr = ledger.ExecSettleWithPrice(finCtx, s.Store, "settle:"+requestID, key.AccountID, ownerAccountID, key.ID, spendDay, requestID, attemptID, model.PriceVersion, reservation, actualCost, ownerCredit, s.Store.Now())
				finCancel()
				if settleErr != nil {
					releaseLease()
					s.markUsageTerminal(requestID, "recovering", outTok, actualCost, startTime)
					if stream && headersSent {
						_ = writeSSEError(w, requestID, contracts.ErrCodeStorageUnavailable, "settlement failed")
						if flusher != nil {
							flusher.Flush()
						}
					} else {
						writeErr(w, r, contracts.ErrCodeStorageUnavailable, "settlement failed", nil)
					}
					return
				}
			}
			releaseLease()
			settled = true
			if s.Metrics != nil {
				s.Metrics.TokensInputTotal.Add(int64(inputTokens))
				s.Metrics.TokensOutputTotal.Add(int64(outTok))
			}
			s.markUsageTerminal(requestID, "settled", outTok, actualCost, startTime)
			log.Printf("inference settled: request_id=%s model=%s node_id=%s out_tokens=%d elapsed_ms=%d", requestID, model.ID, chosenNode, outTok, time.Since(startTime).Milliseconds())
			settleNow := s.Store.Now()
			if billable && settleApplied && settledOwnerCredit > 0 {
				if rErr := store.RecordEarningLot(context.Background(), s.Store, &store.EarningLot{
					ID:             requestID,
					SettlementID:   requestID,
					NodeID:         chosenNode,
					OwnerAccountID: ownerAccountID,
					AmountPiconero: settledOwnerCredit,
					Status:         "pending",
					MaturesAt:      settleNow.Add(24 * time.Hour),
					CreatedAt:      settleNow,
				}); rErr != nil {
					log.Printf("RecordEarningLot failed for %s: %v", requestID, rErr)
				}
			}
			claimDev := hasClaimedOut && (!s.DevPassthroughMessages || billable) && antifraud.CheckClaimDeviation(claimedOutTok, outTok)
			elapsedDur := time.Since(startTime)
			elapsedMS := elapsedDur.Milliseconds()
			var benchTPS float64
			if nodesMap, err := store.GetNodesByIDs(context.Background(), s.Store, []string{chosenNode}); err == nil {
				if n, ok := nodesMap[chosenNode]; ok && n != nil && n.ThroughputTPS != nil {
					benchTPS = *n.ThroughputTPS
				}
			}
			throughputSignal := antifraud.CheckThroughputAnomaly(outTok, elapsedDur, benchTPS)
			if throughputSignal == antifraud.SignalT03InflatedTPS {
				log.Printf("antifraud signal=%s node_id=%s request_id=%s", throughputSignal, chosenNode, requestID)
			}
			nodeCopy := chosenNode
			reqCopy := requestID
			attCopy := attemptID
			var bus events.Bus
			if s.Hub != nil {
				bus = s.Hub.Bus()
			}
			_ = events.AppendOutbox(context.Background(), s.Store, bus, events.StreamOutboxNode, events.TopicNodeEvents, chosenNode, events.EventEnvelope{
				V:          1,
				EventID:    uuid.NewString(),
				EventType:  "node.request_outcome",
				OccurredAt: settleNow.UTC().Format(time.RFC3339Nano),
				ObservedAt: settleNow.UTC().Format(time.RFC3339Nano),
				NodeID:     &nodeCopy,
				RequestID:  &reqCopy,
				AttemptID:  &attCopy,
				Payload: map[string]any{
					"model_id":               model.ID,
					"outcome":                "success",
					"elapsed_ms":             elapsedMS,
					"first_token_ms":         firstTokenMS,
					"verified_output_tokens": outTok,
					"claim_deviation":        claimDev,
					"throughput_signal":      throughputSignal,
				},
			})
			if shadowDone != nil {
				finishShadow(finalText.String(), true)
			}
			_ = events.AppendOutbox(context.Background(), s.Store, bus, events.StreamOutboxUsage, events.TopicAccountUsage, key.AccountID, events.EventEnvelope{
				V:          1,
				EventID:    uuid.NewString(),
				EventType:  "request.updated",
				OccurredAt: settleNow.UTC().Format(time.RFC3339Nano),
				ObservedAt: settleNow.UTC().Format(time.RFC3339Nano),
				RequestID:  &reqCopy,
				Payload: map[string]any{
					"account_id":       key.AccountID,
					"model_id":         model.ID,
					"status":           "settled",
					"input_tokens":     inputTokens,
					"output_tokens":    outTok,
					"charged_piconero": actualCost.String(),
					"latency_ms":       elapsedMS,
					"revision":         1,
				},
			})
			if claimDev {
				qCtx := context.WithoutCancel(r.Context())
				go func(baseCtx context.Context, nid string) {
					qRunCtx, qCancel := context.WithTimeout(baseCtx, 10*time.Second)
					defer qCancel()
					_, _ = antifraud.QuarantineAndHoldNode(qRunCtx, s.Store, s.Router, s.Hub, bus, nid, "system:t01", "t01_claim_deviation", s.Store.Now())
				}(qCtx, chosenNode)
			}
			if billable {
				_ = store.EmitLiveEvent(context.Background(), s.Store, key.AccountID, "billing", key.AccountID)
				if ownerAccountID != "" && ownerAccountID != key.AccountID {
					_ = store.EmitLiveEvent(context.Background(), s.Store, ownerAccountID, "billing", ownerAccountID)
				}
			}
			s.Hub.NotifyAccount(key.AccountID, "usage", requestID)
			if billable {
				s.Hub.NotifyAccount(key.AccountID, "billing", key.AccountID)
				if ownerAccountID != "" && ownerAccountID != key.AccountID {
					s.Hub.NotifyAccount(ownerAccountID, "billing", ownerAccountID)
				}
			}

			if stream {
				if !headersSent {
					w.Header().Set("Content-Type", "text/event-stream")
					w.Header().Set("Cache-Control", "no-cache, no-store")
					w.Header().Set("X-Accel-Buffering", "no")
					w.WriteHeader(http.StatusOK)
					headersSent = true
					_ = writeSSEChunk(w, requestID, model.ID, createdUnix, map[string]any{"role": "assistant"}, nil, nil)
				}
				fr := finishReason
				_ = writeSSEChunk(w, requestID, model.ID, createdUnix, map[string]any{}, &fr, nil)
				if postStreamTokDegraded {
					_ = writeSSEError(w, requestID, contracts.ErrCodeTokenizerUnavailable, "output tokenization unavailable; settled conservative estimate")
				}
				if req.StreamOptions != nil && req.StreamOptions.IncludeUsage {
					_ = writeSSEUsageChunk(w, requestID, model.ID, createdUnix, inputTokens, outTok)
				}
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
				if flusher != nil {
					flusher.Flush()
				}
			} else {
				writeJSON(w, http.StatusOK, map[string]any{
					"id":      "chatcmpl-" + requestID,
					"object":  "chat.completion",
					"created": createdUnix,
					"model":   model.ID,
					"choices": []map[string]any{{
						"index": 0,
						"message": map[string]any{
							"role":    "assistant",
							"content": finalText.String(),
						},
						"finish_reason": finishReason,
					}},
					"usage": map[string]any{
						"prompt_tokens":     inputTokens,
						"completion_tokens": outTok,
						"total_tokens":      inputTokens + outTok,
					},
				})
			}
			if shadowDone != nil {
				select {
				case <-shadowDone:
				case <-r.Context().Done():
					shadowCancel()
				case <-time.After(150 * time.Millisecond):
					shadowCancel()
				}
				<-shadowDone
			}
			return
		}

		countDeliveredOutputTokens := func() int {
			outTok, tokErr := s.Tok.CountOutput(model.ID, finalText.String())
			if tokErr != nil || outTok < 0 {
				estTok, _ := (tokenizer.SimpleEstimator{}).CountOutput(model.ID, finalText.String())
				if estTok < 1 {
					estTok = 1
				}
				outTok = estTok
				log.Printf("mid-SSE tokenizer error; using conservative estimate: request_id=%s model=%s est_tokens=%d err=%v", requestID, model.ID, outTok, tokErr)
			}
			if outTok > maxTok {
				outTok = maxTok
			}
			return outTok
		}

		if clientCancelled || keyRevoked || requestTimedOut {
			releaseLease()
			usageStatus := "cancelled"
			if requestTimedOut {
				usageStatus = "refunded"
			} else if keyRevoked {
				usageStatus = "revoked"
			}
			outTok := 0
			// A10 / C5: only completion output already delivered over an active SSE response is billable.
			if stream && headersSent && finalText.Len() > 0 {
				outTok = countDeliveredOutputTokens()
			}
			var actualCost types.Money
			termNow := s.Store.Now()
			elapsedMS := time.Since(startTime).Milliseconds()
			if billable {
				finCtx, finCancel := context.WithTimeout(context.Background(), 5*time.Second)
				if outTok == 0 {
					_, rErr := ledger.ExecRefundWithPrice(finCtx, s.Store, fmt.Sprintf("refund:%s:%d", requestID, attemptNum), key.AccountID, key.ID, spendDay, requestID, attemptID, model.PriceVersion, reservation, termNow)
					if rErr != nil && !errors.Is(rErr, ledger.ErrAlreadyTerminal) {
						s.markUsageTerminal(requestID, "recovering", 0, 0, startTime)
						finCancel()
						if stream && headersSent {
							_ = writeSSEError(w, requestID, contracts.ErrCodeStorageUnavailable, "storage unavailable")
							if flusher != nil {
								flusher.Flush()
							}
						} else {
							w.Header().Set("Retry-After", "5")
							writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage unavailable", nil)
						}
						return
					}
					s.markUsageTerminal(requestID, usageStatus, 0, 0, startTime)
				} else {
					var ownerCredit types.Money
					var calcErr error
					actualCost, ownerCredit, _, calcErr = ledger.ComputeSettlement(inputTokens, outTok, inRate, outRate, model.OwnerShareBps)
					if calcErr != nil || actualCost > reservation {
						actualCost = 0
						_, rErr := ledger.ExecRefundWithPrice(finCtx, s.Store, fmt.Sprintf("refund:%s:%d", requestID, attemptNum), key.AccountID, key.ID, spendDay, requestID, attemptID, model.PriceVersion, reservation, termNow)
						if rErr != nil && !errors.Is(rErr, ledger.ErrAlreadyTerminal) {
							s.markUsageTerminal(requestID, "recovering", outTok, 0, startTime)
							finCancel()
							if stream && headersSent {
								_ = writeSSEError(w, requestID, contracts.ErrCodeStorageUnavailable, "storage unavailable")
								if flusher != nil {
									flusher.Flush()
								}
							} else {
								w.Header().Set("Retry-After", "5")
								writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage unavailable", nil)
							}
							return
						}
						s.markUsageTerminal(requestID, usageStatus, outTok, 0, startTime)
					} else {
						settleApplied, settleErr := ledger.ExecSettleWithPrice(finCtx, s.Store, "settle:"+requestID, key.AccountID, ownerAccountID, key.ID, spendDay, requestID, attemptID, model.PriceVersion, reservation, actualCost, ownerCredit, termNow)
						if settleErr != nil {
							s.markUsageTerminal(requestID, "recovering", outTok, actualCost, startTime)
						} else {
							s.markUsageTerminal(requestID, usageStatus, outTok, actualCost, startTime)
							if settleApplied && ownerCredit > 0 {
								if rErr := store.RecordEarningLot(context.Background(), s.Store, &store.EarningLot{
									ID:             requestID,
									SettlementID:   requestID,
									NodeID:         chosenNode,
									OwnerAccountID: ownerAccountID,
									AmountPiconero: ownerCredit,
									Status:         "pending",
									MaturesAt:      termNow.Add(24 * time.Hour),
									CreatedAt:      termNow,
								}); rErr != nil {
									log.Printf("RecordEarningLot failed for cancelled %s: %v", requestID, rErr)
								}
							}
						}
					}
				}
				finCancel()
			} else {
				s.markUsageTerminal(requestID, usageStatus, outTok, 0, startTime)
			}
			var bus events.Bus
			if s.Hub != nil {
				bus = s.Hub.Bus()
			}
			reqCopy := requestID
			_ = events.AppendOutbox(context.Background(), s.Store, bus, events.StreamOutboxUsage, events.TopicAccountUsage, key.AccountID, events.EventEnvelope{
				V:          1,
				EventID:    uuid.NewString(),
				EventType:  "request.updated",
				OccurredAt: termNow.UTC().Format(time.RFC3339Nano),
				ObservedAt: termNow.UTC().Format(time.RFC3339Nano),
				RequestID:  &reqCopy,
				Payload: map[string]any{
					"account_id":       key.AccountID,
					"model_id":         model.ID,
					"status":           usageStatus,
					"input_tokens":     inputTokens,
					"output_tokens":    outTok,
					"charged_piconero": actualCost.String(),
					"latency_ms":       elapsedMS,
					"revision":         1,
				},
			})
			if s.Hub != nil {
				s.Hub.NotifyAccount(key.AccountID, "usage", requestID)
				if billable && actualCost > 0 {
					_ = store.EmitLiveEvent(context.Background(), s.Store, key.AccountID, "billing", key.AccountID)
					s.Hub.NotifyAccount(key.AccountID, "billing", key.AccountID)
					if ownerAccountID != "" && ownerAccountID != key.AccountID {
						_ = store.EmitLiveEvent(context.Background(), s.Store, ownerAccountID, "billing", ownerAccountID)
						s.Hub.NotifyAccount(ownerAccountID, "billing", ownerAccountID)
					}
				}
			}
			if requestTimedOut || keyRevoked {
				if stream && headersSent {
					_ = writeSSEError(w, requestID, lastErrCode, lastErrMsg)
					if flusher != nil {
						flusher.Flush()
					}
				} else {
					writeErr(w, r, lastErrCode, lastErrMsg, nil)
				}
			}
			return
		}

		releaseLease()
		if s.Limits != nil && !tokenizerFailed && !clientCancelled {
			s.Limits.RecordInferenceFailure(context.Background(), key.ID, key.AccountID)
		}
		// EDGE-H1: For partial SSE streams interrupted by node fault (error, evCh close, idleTimer,
		// delta_too_large, limit_exceeded), charge the user for actually delivered tokens with
		// ownerCredit=0 (forfeited because node is at fault) instead of issuing a full refund.
		if stream && headersSent && finalText.Len() > 0 {
			outTok := countDeliveredOutputTokens()
			termNow := s.Store.Now()
			elapsedMS := time.Since(startTime).Milliseconds()
			var actualCost types.Money
			usageStatus := "refunded"
			if billable && outTok > 0 {
				finCtx, finCancel := context.WithTimeout(context.Background(), 5*time.Second)
				var calcErr error
				actualCost, _, _, calcErr = ledger.ComputeSettlement(inputTokens, outTok, inRate, outRate, 0)
				if calcErr != nil || actualCost > reservation {
					actualCost = 0
					_, rErr := ledger.ExecRefundWithPrice(finCtx, s.Store, fmt.Sprintf("refund:%s:%d", requestID, attemptNum), key.AccountID, key.ID, spendDay, requestID, attemptID, model.PriceVersion, reservation, termNow)
					finCancel()
					if rErr != nil && !errors.Is(rErr, ledger.ErrAlreadyTerminal) {
						s.markUsageTerminal(requestID, "recovering", outTok, 0, startTime)
						_ = writeSSEError(w, requestID, contracts.ErrCodeStorageUnavailable, "storage unavailable")
						if flusher != nil {
							flusher.Flush()
						}
						return
					}
					s.markUsageTerminal(requestID, "refunded", outTok, 0, startTime)
				} else {
					const forfeitOwnerCredit types.Money = 0
					_, settleErr := ledger.ExecSettleWithPrice(finCtx, s.Store, "settle:"+requestID, key.AccountID, ownerAccountID, key.ID, spendDay, requestID, attemptID, model.PriceVersion, reservation, actualCost, forfeitOwnerCredit, termNow)
					finCancel()
					if settleErr != nil {
						s.markUsageTerminal(requestID, "recovering", outTok, actualCost, startTime)
						usageStatus = "recovering"
					} else {
						usageStatus = "settled"
						s.markUsageTerminal(requestID, usageStatus, outTok, actualCost, startTime)
					}
				}
			} else {
				s.markUsageTerminal(requestID, usageStatus, outTok, 0, startTime)
			}
			var bus events.Bus
			if s.Hub != nil {
				bus = s.Hub.Bus()
			}
			reqCopy := requestID
			_ = events.AppendOutbox(context.Background(), s.Store, bus, events.StreamOutboxUsage, events.TopicAccountUsage, key.AccountID, events.EventEnvelope{
				V:          1,
				EventID:    uuid.NewString(),
				EventType:  "request.updated",
				OccurredAt: termNow.UTC().Format(time.RFC3339Nano),
				ObservedAt: termNow.UTC().Format(time.RFC3339Nano),
				RequestID:  &reqCopy,
				Payload: map[string]any{
					"account_id":       key.AccountID,
					"model_id":         model.ID,
					"status":           usageStatus,
					"input_tokens":     inputTokens,
					"output_tokens":    outTok,
					"charged_piconero": actualCost.String(),
					"latency_ms":       elapsedMS,
					"revision":         1,
				},
			})
			if s.Hub != nil {
				s.Hub.NotifyAccount(key.AccountID, "usage", requestID)
				if billable && actualCost > 0 && usageStatus == "settled" {
					_ = store.EmitLiveEvent(context.Background(), s.Store, key.AccountID, "billing", key.AccountID)
					s.Hub.NotifyAccount(key.AccountID, "billing", key.AccountID)
				}
			}
			log.Printf("inference failed after partial SSE delivery: request_id=%s model=%s code=%s out_tokens=%d charged=%s owner_credit=0", requestID, model.ID, lastErrCode, outTok, actualCost.String())
			_ = writeSSEError(w, requestID, lastErrCode, lastErrMsg)
			if flusher != nil {
				flusher.Flush()
			}
			return
		}
		// Refund failed attempt
		if billable {
			finCtx, finCancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, rErr := ledger.ExecRefundWithPrice(finCtx, s.Store, fmt.Sprintf("refund:%s:%d", requestID, attemptNum), key.AccountID, key.ID, spendDay, requestID, attemptID, model.PriceVersion, reservation, s.Store.Now())
			if rErr != nil && !errors.Is(rErr, ledger.ErrAlreadyTerminal) {
				finCancel()
				s.markUsageTerminal(requestID, "recovering", 0, 0, startTime)
				if stream && headersSent {
					_ = writeSSEError(w, requestID, contracts.ErrCodeStorageUnavailable, "storage unavailable")
					if flusher, ok := w.(http.Flusher); ok {
						flusher.Flush()
					}
				} else {
					w.Header().Set("Retry-After", "5")
					writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage unavailable", nil)
				}
				return
			}
			_ = store.ClearActiveRequest(finCtx, s.Store, requestID)
			finCancel()
		}
		if tokenizerFailed || !attemptFailedBeforeContent || headersSent {
			break
		}
	}

	log.Printf("inference failed: request_id=%s model=%s code=%s msg=%s", requestID, model.ID, lastErrCode, lastErrMsg)
	s.markUsageTerminal(requestID, "refunded", 0, 0, startTime)
	if stream && headersSent {
		_ = writeSSEError(w, requestID, lastErrCode, lastErrMsg)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		return
	}
	if status, _ := types.SafeErrorCodeStatus(lastErrCode); status == http.StatusServiceUnavailable {
		releaseIdem = true
	}
	if lastErrCode == contracts.ErrCodeNoCapacity {
		w.Header().Set("Retry-After", "2")
	} else if lastErrCode == contracts.ErrCodeTokenizerUnavailable {
		w.Header().Set("Retry-After", "1")
	}
	writeErr(w, r, lastErrCode, lastErrMsg, nil)
}

func (s *Server) markUsageTerminal(requestID, status string, outTokens int, charged types.Money, start time.Time) {
	if status != "recovering" {
		clrCtx, clrCancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = store.ClearActiveRequest(clrCtx, s.Store, requestID)
		clrCancel()
	}
	now := s.Store.Now()
	lat := time.Since(start).Milliseconds()
	_, matched, _ := store.UpdateUsageTerminal(context.Background(), s.Store, requestID, status, outTokens, charged, lat, now)
	if matched && s.Metrics != nil {
		if status == "settled" {
			s.Metrics.RequestsSettled.Add(1)
		} else {
			s.Metrics.RequestsFailed.Add(1)
			if status == "recovering" {
				s.Metrics.UncertainWritesTotal.Add(1)
			}
		}
	}
}

func writeSSEChunk(w io.Writer, reqID, modelID string, created int64, delta map[string]any, finishReason *string, usage any) error {
	chunk := map[string]any{
		"id":      "chatcmpl-" + reqID,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   modelID,
		"choices": []map[string]any{{
			"index":         0,
			"delta":         delta,
			"finish_reason": finishReason,
		}},
		"usage": usage,
	}
	b, err := json.Marshal(chunk)
	if err != nil {
		return err
	}
	_, err = io.WriteString(w, "data: "+string(b)+"\n\n")
	return err
}

func writeSSEUsageChunk(w io.Writer, reqID, modelID string, created int64, inTok, outTok int) error {
	chunk := map[string]any{
		"id":      "chatcmpl-" + reqID,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   modelID,
		"choices": []any{},
		"usage": map[string]any{
			"prompt_tokens":     inTok,
			"completion_tokens": outTok,
			"total_tokens":      inTok + outTok,
		},
	}
	b, err := json.Marshal(chunk)
	if err != nil {
		return err
	}
	_, err = io.WriteString(w, "data: "+string(b)+"\n\n")
	return err
}

func writeSSEError(w io.Writer, reqID, code, msg string) error {
	_, errType := types.SafeErrorCodeStatus(code)
	b, err := json.Marshal(types.APIError{
		Error: types.APIErrorBody{
			Message: msg,
			Type:    errType,
			Code:    code,
		},
		RequestID: reqID,
	})
	if err != nil {
		return err
	}
	_, err = io.WriteString(w, "data: "+string(b)+"\n\n")
	return err
}

func (s *Server) runShadowSampleConcurrent(
	ctx context.Context,
	model types.Model,
	requestID string,
	primaryNodeID string,
	primaryOwnerID string,
	primaryCh <-chan string,
	inputTokenIDs []int,
	inputTokens int,
	maxTokens int,
	temp float64,
	topP float64,
	stop []string,
	seed *int,
	tokVerified bool,
) {
	if s.ShadowSampler == nil || s.Router == nil || s.Hub == nil {
		return
	}

	runner := func(rCtx context.Context, targetNodeID, leaseID string) (string, int, time.Duration, bool, error) {
		started := time.Now()
		evCh, cancelNode, err := s.Hub.StartAttempt(rCtx, targetNodeID, ws.InferenceStartReq{
			RequestID:            requestID,
			AttemptID:            uuid.NewString(),
			LeaseID:              leaseID,
			ModelID:              model.ID,
			InputTokenIDs:        inputTokenIDs,
			InputTokens:          inputTokens,
			TokenizationVerified: tokVerified,
			MaxTokens:            maxTokens,
			Temperature:          temp,
			TopP:                 topP,
			Stop:                 stop,
			Seed:                 seed,
			DeadlineAt:           s.Store.Now().Add(40 * time.Second),
			Kind:                 "shadow",
		})
		if err != nil {
			return "", 0, 0, false, err
		}
		var sb strings.Builder
		defer func() { sb.Reset() }()
		for {
			select {
			case <-rCtx.Done():
				cancelNode("deadline")
				return "", 0, time.Since(started), false, rCtx.Err()
			case ev, ok := <-evCh:
				if !ok {
					return "", 0, time.Since(started), false, errors.New("shadow channel closed")
				}
				switch ev.Kind {
				case "delta":
					if sb.Len()+len(ev.Text) <= contracts.MaxBodyBytes {
						sb.WriteString(ev.Text)
					}
				case "complete":
					outTxt := sb.String()
					outTok, tokErr := s.Tok.CountOutput(model.ID, outTxt)
					if tokErr != nil {
						return "", 0, time.Since(started), false, fmt.Errorf("shadow output tokenization failed: %w", tokErr)
					}
					return outTxt, outTok, time.Since(started), false, nil
				case "error":
					return "", 0, time.Since(started), false, errors.New(ev.ErrCode)
				}
			}
		}
	}

	out, err := s.ShadowSampler.ExecuteConcurrent(
		ctx,
		s.Store,
		s.Router,
		model,
		requestID,
		primaryNodeID,
		primaryOwnerID,
		primaryCh,
		inputTokens,
		runner,
	)
	if err != nil {
		log.Printf("antifraud shadow sample error: request_id=%s err=%v", requestID, err)
		return
	}
	if out != nil && out.SuspiciousMismatch {
		log.Printf("antifraud signal=a11_shadow_mismatch request_id=%s primary_node=%s foreign_node=%s", requestID, primaryNodeID, out.ForeignNodeID)
		var bus events.Bus
		if s.Hub != nil {
			bus = s.Hub.Bus()
		}
		if eErr := s.ShadowSampler.EscalateShadowMismatch(ctx, s.Store, s.Router, s.Hub, bus, primaryNodeID, requestID); eErr != nil {
			log.Printf("antifraud shadow escalation error: request_id=%s primary_node=%s err=%v", requestID, primaryNodeID, eErr)
		}
	}
}
