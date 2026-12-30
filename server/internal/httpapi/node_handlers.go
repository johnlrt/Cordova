package httpapi

import (
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	contracts "github.com/johnlrt/deliciouscow/contracts/generated/go"
	"github.com/johnlrt/deliciouscow/server/internal/auth"
	"github.com/johnlrt/deliciouscow/server/internal/limits"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/types"
)

func (s *Server) serverOrigin(r *http.Request) string {
	if s.PublicOrigin != "" && (s.DevMode || strings.HasPrefix(strings.ToLower(s.PublicOrigin), "https://")) {
		return s.PublicOrigin
	}
	scheme := "https"
	if !s.isHTTPSRequest(r) {
		if s.DevMode {
			scheme = "http"
		}
	}
	return scheme + "://" + r.Host
}

func (s *Server) toNodeDTO(n *store.NodeRecord) types.Node {
	status := n.Status
	if status == "" || status == "revoked" {
		status = "offline"
	}
	if !s.Hub.IsNodeConnected(n.ID) && (status == "online" || status == "busy") {
		status = "offline"
	}
	models := n.Models
	if models == nil {
		models = []types.NodeModel{}
	}
	var hw *types.Hardware
	if n.Hardware != nil {
		cp := *n.Hardware
		hw = &cp
	}
	return types.Node{
		ID:                        n.ID,
		Name:                      n.Name,
		Status:                    status,
		Rank:                      n.Rank,
		RankUpdatedAt:             types.FormatTSPtr(n.RankUpdatedAt),
		Hardware:                  hw,
		VerifiedCapacityBytes:     n.VerifiedCapacityBytes,
		MeasuredTokensPerSecond:   n.ThroughputTPS,
		LatencyMS:                 n.LatencyMS,
		UptimeRatio:               n.UptimeRatio,
		SuccessRatio:              n.SuccessRatio,
		LastSeenAt:                types.FormatTSPtr(n.LastSeenAt),
		Models:                    models,
		EarningsPendingPiconero:   types.NullableContractMoney(n.EarningsPending),
		EarningsAvailablePiconero: types.NullableContractMoney(n.EarningsAvailable),
		HoldUntil:                 types.FormatTSPtr(n.HoldUntil),
	}
}

func (s *Server) handleListNodes(w http.ResponseWriter, r *http.Request) {
	ses, err := s.resolveSession(r)
	if err != nil {
		writeErr(w, r, contracts.ErrCodeUnauthenticated, "authentication required", nil)
		return
	}
	var rawNodes []*store.NodeRecord
	if err := s.Store.WithReadLock(func(tx *store.Tx) error {
		for _, n := range tx.Nodes {
			if n.OwnerAccountID == ses.AccountID && n.RevokedAt == nil {
				rawNodes = append(rawNodes, n)
			}
		}
		return nil
	}); err != nil {
		writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage error", nil)
		return
	}
	sort.Slice(rawNodes, func(i, j int) bool {
		if !rawNodes[i].CreatedAt.Equal(rawNodes[j].CreatedAt) {
			return rawNodes[i].CreatedAt.After(rawNodes[j].CreatedAt)
		}
		return rawNodes[i].ID > rawNodes[j].ID
	})
	out := make([]types.Node, 0, len(rawNodes))
	for _, n := range rawNodes {
		out = append(out, s.toNodeDTO(n))
	}
	page, ok := paginateWithKey(w, r, s.cursorHMACKey(), out, func(n types.Node) string { return n.ID })
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) handleGetNode(w http.ResponseWriter, r *http.Request) {
	ses, err := s.resolveSession(r)
	if err != nil {
		writeErr(w, r, contracts.ErrCodeUnauthenticated, "authentication required", nil)
		return
	}
	id := r.PathValue("id")
	var dto *types.Node
	if err := s.Store.WithReadLock(func(tx *store.Tx) error {
		if n, ok := tx.Nodes[id]; ok && n.OwnerAccountID == ses.AccountID && n.RevokedAt == nil {
			d := s.toNodeDTO(n)
			dto = &d
		}
		return nil
	}); err != nil {
		writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage error", nil)
		return
	}
	if dto == nil {
		writeErr(w, r, contracts.ErrCodeNotFound, "node not found", nil)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

func (s *Server) handleCreateEnrollment(w http.ResponseWriter, r *http.Request) {
	var req struct {
		HWIDHash    string `json:"hwid_hash"`
		NodeVersion string `json:"node_version"`
		DeviceName  string `json:"device_name"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeDecodeErr(w, r, err)
		return
	}
	if s.Limits != nil {
		srcHash := limits.EphemeralSourceHash(r, s.Auth.Pepper)
		if err := s.Limits.CheckEnrollmentCreateRate(r.Context(), srcHash); err != nil {
			w.Header().Set("Retry-After", "60")
			writeErr(w, r, contracts.ErrCodeRateLimited, "too many enrollment requests", nil)
			return
		}
	}
	if _, err := contracts.ParseHash(req.HWIDHash); err != nil {
		writeErr(w, r, contracts.ErrCodeInvalidRequest, "hwid_hash must be 64 lowercase hex chars", types.ErrPtr("hwid_hash"))
		return
	}
	req.NodeVersion = strings.TrimSpace(req.NodeVersion)
	req.DeviceName = strings.TrimSpace(req.DeviceName)
	if req.NodeVersion == "" {
		writeErr(w, r, contracts.ErrCodeInvalidRequest, "node_version is required", types.ErrPtr("node_version"))
		return
	}
	if len(req.DeviceName) > 64 {
		writeErr(w, r, contracts.ErrCodeInvalidRequest, "device_name exceeds 64 characters", types.ErrPtr("device_name"))
		return
	}
	rawUC, err := auth.RandomHex(4)
	if err != nil {
		writeErr(w, r, "server_error", "internal error", nil)
		return
	}
	userCode := strings.ToUpper(rawUC[:4] + "-" + rawUC[4:8])
	deviceCode, err := auth.RandomHex(32) // 256 random bits
	if err != nil {
		writeErr(w, r, "server_error", "internal error", nil)
		return
	}
	now := s.Store.Now()
	exp := now.Add(10 * time.Minute)
	id := uuid.NewString()
	enr := &store.Enrollment{
		ID:             id,
		UserCode:       userCode,
		DeviceCodeHash: auth.SHA256Hex(deviceCode),
		HWIDHash:       req.HWIDHash,
		NodeVersion:    req.NodeVersion,
		DeviceName:     req.DeviceName,
		ExpiresAt:      exp,
		CreatedAt:      now,
	}
	if err := s.Store.WithLock(func(tx *store.Tx) error {
		pruneExpiredEnrollmentsLocked(tx, now)
		tx.Enrollments[id] = enr
		tx.UserCodeIndex[userCode] = id
		tx.DeviceCodeIdx[enr.DeviceCodeHash] = id
		return nil
	}); err != nil {
		writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage error", nil)
		return
	}
	origin := s.serverOrigin(r)
	writeJSON(w, http.StatusCreated, map[string]any{
		"enrollment_id":         id,
		"user_code":             userCode,
		"device_code":           deviceCode,
		"verification_uri":      origin + "/dashboard/nodes?code=" + userCode,
		"expires_at":            types.FormatTS(exp),
		"poll_interval_seconds": 5,
	})
}

func pruneExpiredEnrollmentsLocked(tx *store.Tx, now time.Time) {
	for eid, enr := range tx.Enrollments {
		if enr == nil {
			delete(tx.Enrollments, eid)
			continue
		}
		expiredPending := enr.ApprovedBy == nil && now.After(enr.ExpiresAt)
		expiredToken := enr.TokenReadUntil != nil && now.After(*enr.TokenReadUntil)
		if expiredPending || expiredToken {
			delete(tx.UserCodeIndex, enr.UserCode)
			delete(tx.DeviceCodeIdx, enr.DeviceCodeHash)
			delete(tx.Enrollments, eid)
		}
	}
}

func (s *Server) approveEnrollmentByCode(w http.ResponseWriter, r *http.Request, ses *store.Session, rawUserCode, rawName string, wantDTO bool) {
	uc := strings.ToUpper(strings.TrimSpace(rawUserCode))
	if uc == "" {
		writeErr(w, r, contracts.ErrCodeInvalidRequest, "user_code is required", types.ErrPtr("user_code"))
		return
	}
	now := s.Store.Now()
	// Pre-validate user_code before consuming daily approval quota (GOC-L2).
	var preStatus string
	if err := s.Store.WithReadLock(func(tx *store.Tx) error {
		eid, exists := tx.UserCodeIndex[uc]
		if !exists {
			preStatus = "not_found"
			return nil
		}
		enr := tx.Enrollments[eid]
		if enr == nil {
			preStatus = "not_found"
			return nil
		}
		if now.After(enr.ExpiresAt) {
			preStatus = "expired"
			return nil
		}
		if enr.ApprovedBy != nil {
			preStatus = "conflict"
			return nil
		}
		preStatus = "ok"
		return nil
	}); err != nil {
		writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage error", nil)
		return
	}
	switch preStatus {
	case "not_found":
		writeErr(w, r, contracts.ErrCodeNotFound, "invalid or expired user_code", nil)
		return
	case "expired":
		if !wantDTO {
			writeJSON(w, http.StatusGone, types.APIError{
				Error: types.APIErrorBody{
					Message: "user_code expired",
					Type:    contracts.ErrTypeInvalidRequest,
					Code:    contracts.ErrCodeNotFound,
				},
				RequestID: w.Header().Get("X-Request-ID"),
			})
			return
		}
		writeErr(w, r, contracts.ErrCodeNotFound, "invalid or expired user_code", nil)
		return
	case "conflict":
		writeErr(w, r, contracts.ErrCodeConflict, "enrollment already linked", nil)
		return
	}
	if s.Limits != nil {
		if err := s.Limits.CheckEnrollmentApprovalDaily(r.Context(), ses.AccountID); err != nil {
			w.Header().Set("Retry-After", "60")
			writeErr(w, r, contracts.ErrCodeRateLimited, "daily node enrollment approval limit reached", nil)
			return
		}
	}
	nodeSecret, err := auth.RandomHex(32)
	if err != nil {
		writeErr(w, r, "server_error", "internal error", nil)
		return
	}
	encSecret, err := s.Auth.EncryptNodeSecret(nodeSecret)
	if err != nil {
		writeErr(w, r, "server_error", "internal error", nil)
		return
	}
	nodeID := uuid.NewString()
	var dto types.Node
	err = s.Store.WithLock(func(tx *store.Tx) error {
		pruneExpiredEnrollmentsLocked(tx, now)
		eid, exists := tx.UserCodeIndex[uc]
		if !exists {
			return store.ErrNotFound
		}
		enr := tx.Enrollments[eid]
		if enr == nil || now.After(enr.ExpiresAt) {
			return store.ErrNotFound
		}
		if enr.ApprovedBy != nil {
			return store.ErrConflict
		}
		name := strings.TrimSpace(rawName)
		if name == "" {
			name = enr.DeviceName
		}
		if name == "" {
			name = "node-" + nodeID[:8]
		}
		if len(name) > 64 {
			name = name[:64]
		}
		rec := &store.NodeRecord{
			ID:             nodeID,
			OwnerAccountID: ses.AccountID,
			Name:           name,
			SecretHash:     encSecret,
			SecretVersion:  1,
			HWIDHash:       enr.HWIDHash,
			NodeVersion:    enr.NodeVersion,
			Hardware:       nil,
			Models:         []types.NodeModel{},
			Status:         "offline",
			RankScore:      1.0,
			CreatedAt:      now,
		}
		tx.Nodes[nodeID] = rec
		enr.ApprovedBy = &ses.AccountID
		enr.NodeID = &nodeID
		enr.NodeSecretEnc = &encSecret
		readUntil := now.Add(10 * time.Minute)
		enr.TokenReadUntil = &readUntil
		store.EmitEventLocked(tx, ses.AccountID, "nodes", nodeID)
		dto = s.toNodeDTO(rec)
		return nil
	})
	if err == store.ErrNotFound {
		writeErr(w, r, contracts.ErrCodeNotFound, "invalid or expired user_code", nil)
		return
	}
	if err == store.ErrConflict {
		writeErr(w, r, contracts.ErrCodeConflict, "enrollment already linked", nil)
		return
	}
	if err != nil {
		writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage error", nil)
		return
	}
	s.Hub.NotifyAccount(ses.AccountID, "nodes", nodeID)
	if !wantDTO {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusCreated, dto)
}

func (s *Server) handleApproveEnrollment(w http.ResponseWriter, r *http.Request) {
	ses, ok := s.requireSessionCSRF(w, r)
	if !ok {
		return
	}
	var req struct {
		UserCode string `json:"user_code"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeDecodeErr(w, r, err)
		return
	}
	s.approveEnrollmentByCode(w, r, ses, req.UserCode, "", false)
}

func (s *Server) handleLinkNode(w http.ResponseWriter, r *http.Request) {
	ses, ok := s.requireSessionCSRF(w, r)
	if !ok {
		return
	}
	var req struct {
		UserCode string `json:"user_code"`
		Name     string `json:"name"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeDecodeErr(w, r, err)
		return
	}
	s.approveEnrollmentByCode(w, r, ses, req.UserCode, req.Name, true)
}

func (s *Server) handlePollEnrollmentToken(w http.ResponseWriter, r *http.Request) {
	var bearerCode string
	if ah := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(ah, "Bearer ") {
		bearerCode = strings.TrimSpace(strings.TrimPrefix(ah, "Bearer "))
	}
	var req struct {
		DeviceCode string `json:"device_code"`
	}
	if r.Body != nil {
		if err := decodeJSON(r, &req); err != nil && bearerCode == "" {
			writeErr(w, r, contracts.ErrCodeInvalidRequest, "device_code required", nil)
			return
		}
	}
	bodyCode := strings.TrimSpace(req.DeviceCode)
	if bearerCode != "" && bodyCode != "" && bearerCode != bodyCode {
		writeErr(w, r, contracts.ErrCodeUnauthenticated, "device_code mismatch", nil)
		return
	}
	deviceCode := bearerCode
	if deviceCode == "" {
		deviceCode = bodyCode
	}
	if deviceCode == "" {
		writeErr(w, r, contracts.ErrCodeInvalidRequest, "device_code required", nil)
		return
	}
	dch := auth.SHA256Hex(deviceCode)
	if s.Limits != nil {
		srcHash := limits.EphemeralSourceHash(r, s.Auth.Pepper)
		if err := s.Limits.CheckEnrollmentTokenRate(r.Context(), srcHash, dch); err != nil {
			w.Header().Set("Retry-After", "60")
			writeErr(w, r, contracts.ErrCodeRateLimited, "too many enrollment poll requests", nil)
			return
		}
	}
	now := s.Store.Now()
	var nodeID, nodeSecretEnc string
	var status string
	var needsWipe bool
	if err := s.Store.WithReadLock(func(tx *store.Tx) error {
		eid, ok := tx.DeviceCodeIdx[dch]
		if !ok {
			status = "not_found"
			return nil
		}
		enr := tx.Enrollments[eid]
		if enr == nil || (now.After(enr.ExpiresAt) && enr.ApprovedBy == nil) {
			status = "not_found"
			return nil
		}
		if enr.ApprovedBy == nil {
			status = "pending"
			return nil
		}
		if enr.TokenReadUntil != nil && now.After(*enr.TokenReadUntil) {
			needsWipe = enr.NodeSecretEnc != nil
			status = "not_found"
			return nil
		}
		if enr.NodeSecretEnc == nil || enr.NodeID == nil {
			status = "not_found"
			return nil
		}
		nodeID = *enr.NodeID
		nodeSecretEnc = *enr.NodeSecretEnc
		status = "ok"
		return nil
	}); err != nil {
		writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage error", nil)
		return
	}
	if needsWipe {
		_ = s.Store.WithLock(func(tx *store.Tx) error {
			if eid, ok := tx.DeviceCodeIdx[dch]; ok {
				if enr := tx.Enrollments[eid]; enr != nil && enr.TokenReadUntil != nil && now.After(*enr.TokenReadUntil) {
					enr.NodeSecretEnc = nil
					delete(tx.DeviceCodeIdx, dch)
				}
			}
			return nil
		})
	}
	switch status {
	case "pending":
		writeErr(w, r, contracts.ErrCodeEnrollmentPending, "waiting for owner approval", nil)
	case "ok":
		nodeSecret, err := s.Auth.DecryptNodeSecret(nodeSecretEnc)
		if err != nil {
			writeErr(w, r, "server_error", "failed to unwrap node secret", nil)
			return
		}
		_ = s.Store.WithLock(func(tx *store.Tx) error {
			if eid, ok := tx.DeviceCodeIdx[dch]; ok {
				if enr := tx.Enrollments[eid]; enr != nil {
					enr.NodeSecretEnc = nil
					delete(tx.UserCodeIndex, enr.UserCode)
				}
				delete(tx.DeviceCodeIdx, dch)
			}
			return nil
		})
		writeJSON(w, http.StatusOK, map[string]any{
			"node_id":       nodeID,
			"node_secret":   nodeSecret,
			"server_origin": s.serverOrigin(r),
		})
	default:
		writeErr(w, r, contracts.ErrCodeNotFound, "enrollment not found or expired", nil)
	}
}

func (s *Server) handlePatchNode(w http.ResponseWriter, r *http.Request) {
	ses, ok := s.requireSessionCSRF(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	var req struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeDecodeErr(w, r, err)
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || len(req.Name) > 64 {
		writeErr(w, r, contracts.ErrCodeInvalidRequest, "name must be 1-64 characters", types.ErrPtr("name"))
		return
	}
	var dto *types.Node
	if err := s.Store.WithLock(func(tx *store.Tx) error {
		if n, exists := tx.Nodes[id]; exists && n.OwnerAccountID == ses.AccountID && n.RevokedAt == nil {
			n.Name = req.Name
			d := s.toNodeDTO(n)
			dto = &d
			store.EmitEventLocked(tx, ses.AccountID, "nodes", id)
		}
		return nil
	}); err != nil {
		writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage error", nil)
		return
	}
	if dto == nil {
		writeErr(w, r, contracts.ErrCodeNotFound, "node not found", nil)
		return
	}
	s.Hub.NotifyAccount(ses.AccountID, "nodes", id)
	writeJSON(w, http.StatusOK, dto)
}

func (s *Server) handleRevokeNode(w http.ResponseWriter, r *http.Request) {
	ses, ok := s.requireSessionCSRF(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	now := s.Store.Now()
	var found bool
	if err := s.Store.WithLock(func(tx *store.Tx) error {
		if n, exists := tx.Nodes[id]; exists && n.OwnerAccountID == ses.AccountID && n.RevokedAt == nil {
			found = true
			n.RevokedAt = &now
			n.Status = "offline"
			n.SecretVersion++
			store.EmitEventLocked(tx, ses.AccountID, "nodes", id)
		}
		return nil
	}); err != nil {
		writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage error", nil)
		return
	}
	if !found {
		writeErr(w, r, contracts.ErrCodeNotFound, "node not found", nil)
		return
	}
	s.Hub.RevokeNode(id)
	s.Hub.NotifyAccount(ses.AccountID, "nodes", id)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleNodeChallenge(w http.ResponseWriter, r *http.Request) {
	var req struct {
		NodeID string `json:"node_id"`
	}
	if err := decodeJSON(r, &req); err != nil || req.NodeID == "" {
		writeErr(w, r, contracts.ErrCodeInvalidRequest, "node_id required", nil)
		return
	}
	if s.Limits != nil {
		srcHash := limits.EphemeralSourceHash(r, s.Auth.Pepper)
		if err := s.Limits.CheckNodeAuthRate(r.Context(), "node-chal", srcHash, req.NodeID); err != nil {
			w.Header().Set("Retry-After", "60")
			writeErr(w, r, contracts.ErrCodeRateLimited, "too many node challenge requests", nil)
			return
		}
	}
	nonce, err := auth.RandomHex(32) // 256 bits
	if err != nil {
		writeErr(w, r, "server_error", "internal error", nil)
		return
	}
	now := s.Store.Now()
	exp := now.Add(60 * time.Second)
	exists, err := store.CreateNodeChallenge(r.Context(), s.Store, req.NodeID, nonce, now, exp)
	if err != nil {
		writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage error", nil)
		return
	}
	if !exists {
		writeErr(w, r, contracts.ErrCodeUnauthenticated, "unknown or revoked node", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"nonce":      nonce,
		"expires_at": types.FormatTS(exp),
	})
}

func (s *Server) handleNodeAuthToken(w http.ResponseWriter, r *http.Request) {
	var req struct {
		NodeID string `json:"node_id"`
		Nonce  string `json:"nonce"`
		Proof  string `json:"proof"`
	}
	if err := decodeJSON(r, &req); err != nil || req.NodeID == "" || req.Nonce == "" || req.Proof == "" {
		writeErr(w, r, contracts.ErrCodeInvalidRequest, "node_id, nonce, proof required", nil)
		return
	}
	if s.Limits != nil {
		srcHash := limits.EphemeralSourceHash(r, s.Auth.Pepper)
		if err := s.Limits.CheckNodeAuthRate(r.Context(), "node-tok", srcHash, req.NodeID); err != nil {
			w.Header().Set("Retry-After", "60")
			writeErr(w, r, contracts.ErrCodeRateLimited, "too many node token requests", nil)
			return
		}
	}
	now := s.Store.Now()
	nodeRec, err := store.ConsumeNodeChallengeAndGetNode(r.Context(), s.Store, req.NodeID, req.Nonce, now)
	if err != nil {
		writeErr(w, r, contracts.ErrCodeUnauthenticated, "invalid node proof or expired challenge", nil)
		return
	}
	plainSecret, err := s.Auth.DecryptNodeSecret(nodeRec.SecretHash)
	if err != nil || !auth.VerifyNodeProof(plainSecret, req.NodeID, req.Nonce, req.Proof) {
		writeErr(w, r, contracts.ErrCodeUnauthenticated, "invalid node proof or expired challenge", nil)
		return
	}
	secretVer := nodeRec.SecretVersion
	jti := uuid.NewString()
	tok, exp, err := s.Auth.MintNodeJWT(req.NodeID, secretVer, jti, now)
	if err != nil {
		writeErr(w, r, "server_error", "internal error", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": tok,
		"expires_at":   types.FormatTS(exp),
	})
}
