package httpapi

import (
	"crypto/subtle"
	"errors"
	"net/http"
	"regexp"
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

var usernameRe = regexp.MustCompile(`^[a-zA-Z0-9._-]{3,64}$`)

func buildSessionView(acc *store.Account, ses *store.Session) types.SessionView {
	return types.SessionView{
		Account: types.Account{
			ID:                   acc.ID,
			Username:             acc.Username,
			CreatedAt:            types.FormatTS(acc.CreatedAt),
			TOTPEnabled:          acc.TOTPEnabled,
			PrivacyNoticeVersion: acc.PrivacyNoticeVersion,
		},
		CSRFToken: ses.CSRFToken,
		ExpiresAt: types.FormatTS(ses.ExpiresAt),
	}
}

func totpStepKey(accountID, secretPlain string) string {
	return accountID + ":" + auth.SHA256Hex(secretPlain)[:16]
}

func (s *Server) decryptSecretOrLegacy(stored string) (string, error) {
	if stored == "" {
		return "", nil
	}
	if strings.HasPrefix(stored, "gcm1:") {
		return s.Auth.DecryptNodeSecret(stored)
	}
	return stored, nil
}

func pruneTransientAuthStateLocked(tx *store.Tx, now time.Time) {
	for k, s := range tx.Sessions {
		if now.After(s.ExpiresAt) || now.After(s.AbsExpiry) {
			delete(tx.Sessions, k)
		}
	}
	for k, lt := range tx.LiveTickets {
		if lt.Used || !lt.ExpiresAt.After(now) {
			delete(tx.LiveTickets, k)
		}
	}
	for k, st := range tx.StepUpTokens {
		if !st.ExpiresAt.After(now) {
			delete(tx.StepUpTokens, k)
		}
	}
	for k, ch := range tx.NodeChallenges {
		if !ch.ExpiresAt.After(now) {
			delete(tx.NodeChallenges, k)
		}
	}
	for eid, enr := range tx.Enrollments {
		if enr == nil {
			delete(tx.Enrollments, eid)
			continue
		}
		if enr.TokenReadUntil != nil && !enr.TokenReadUntil.After(now) {
			enr.NodeSecretEnc = nil
			delete(tx.DeviceCodeIdx, enr.DeviceCodeHash)
		}
		if enr.ApprovedBy == nil && now.After(enr.ExpiresAt) {
			enr.NodeSecretEnc = nil
			delete(tx.DeviceCodeIdx, enr.DeviceCodeHash)
			delete(tx.Enrollments, eid)
		} else if now.Sub(enr.CreatedAt) > 24*time.Hour {
			delete(tx.DeviceCodeIdx, enr.DeviceCodeHash)
			delete(tx.Enrollments, eid)
		}
	}
}

func (s *Server) createSessionLocked(tx *store.Tx, accountID string, now time.Time) (rawToken string, ses *store.Session, err error) {
	pruneTransientAuthStateLocked(tx, now)
	rawToken, err = auth.RandomHex(32)
	if err != nil {
		return "", nil, err
	}
	csrf, err := auth.RandomHex(24)
	if err != nil {
		return "", nil, err
	}
	ses = &store.Session{
		ID:        uuid.NewString(),
		AccountID: accountID,
		TokenHash: auth.SHA256Hex(rawToken),
		CSRFToken: csrf,
		CreatedAt: now,
		LastSeen:  now,
		ExpiresAt: now.Add(12 * time.Hour),
		AbsExpiry: now.Add(7 * 24 * time.Hour),
	}
	tx.Sessions[ses.TokenHash] = ses
	return rawToken, ses, nil
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	if _, msg, ok := s.validateOrigin(r, false); !ok {
		writeErr(w, r, contracts.ErrCodeCSRFFailed, msg, nil)
		return
	}
	var req struct {
		Username             string `json:"username"`
		Password             string `json:"password"`
		PrivacyNoticeVersion string `json:"privacy_notice_version"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeDecodeErr(w, r, err)
		return
	}
	if s.Limits != nil {
		srcHash := limits.EphemeralSourceHash(r, s.Auth.Pepper)
		if err := s.Limits.CheckRegisterRate(r.Context(), srcHash); err != nil {
			w.Header().Set("Retry-After", "60")
			writeErr(w, r, contracts.ErrCodeRateLimited, "too many registration requests", nil)
			return
		}
	}
	req.Username = strings.TrimSpace(req.Username)
	if !usernameRe.MatchString(req.Username) {
		writeErr(w, r, contracts.ErrCodeInvalidRequest, "username must be 3-64 chars (letters, digits, ., _, -)", types.ErrPtr("username"))
		return
	}
	if len(req.Password) < 12 || len(req.Password) > 128 {
		writeErr(w, r, contracts.ErrCodeInvalidRequest, "password must be 12-128 characters", types.ErrPtr("password"))
		return
	}
	if req.PrivacyNoticeVersion != contracts.PrivacyNoticeVersion {
		writeErr(w, r, contracts.ErrCodeInvalidRequest, "privacy_notice_version must be "+contracts.PrivacyNoticeVersion, types.ErrPtr("privacy_notice_version"))
		return
	}
	pwHash, err := auth.HashPasswordCtx(r.Context(), req.Password)
	if err != nil {
		if errors.Is(err, auth.ErrPasswordHashBusy) {
			w.Header().Set("Retry-After", "5")
			writeErr(w, r, contracts.ErrCodeRateLimited, "authentication server busy, retry shortly", nil)
			return
		}
		writeErr(w, r, "server_error", "internal error", nil)
		return
	}
	plainCodes, codeHashes, err := s.Auth.GenerateRecoveryCodes(8)
	if err != nil {
		writeErr(w, r, "server_error", "internal error", nil)
		return
	}
	now := s.Store.Now()
	var rawTok string
	var view types.SessionView
	err = s.Store.WithLock(func(tx *store.Tx) error {
		if _, exists := tx.UsernameIndex[strings.ToLower(req.Username)]; exists {
			return store.ErrAlreadyExists
		}
		accID := uuid.NewString()
		acc := &store.Account{
			ID:                   accID,
			Username:             req.Username,
			PasswordHash:         pwHash,
			PrivacyNoticeVersion: req.PrivacyNoticeVersion,
			RecoveryCodeHashes:   codeHashes,
			BalanceUpdatedAt:     now,
			CreatedAt:            now,
		}
		tx.Accounts[accID] = acc
		tx.UsernameIndex[strings.ToLower(req.Username)] = accID
		var ses *store.Session
		rawTok, ses, err = s.createSessionLocked(tx, accID, now)
		if err != nil {
			return err
		}
		view = buildSessionView(acc, ses)
		return nil
	})
	if err == store.ErrAlreadyExists {
		writeErr(w, r, contracts.ErrCodeConflict, "username already exists", types.ErrPtr("username"))
		return
	}
	if err != nil {
		writeErr(w, r, contracts.ErrCodeStorageUnavailable, "internal error", nil)
		return
	}
	view.RecoveryCodes = plainCodes
	s.setSessionCookie(w, r, rawTok)
	writeJSON(w, http.StatusCreated, view)
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if _, msg, ok := s.validateOrigin(r, false); !ok {
		writeErr(w, r, contracts.ErrCodeCSRFFailed, msg, nil)
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
		TOTPCode string `json:"totp_code"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeDecodeErr(w, r, err)
		return
	}
	uname := strings.ToLower(strings.TrimSpace(req.Username))
	if uname == "" || req.Password == "" {
		writeErr(w, r, contracts.ErrCodeUnauthenticated, "invalid credentials", nil)
		return
	}
	srcHash := limits.EphemeralSourceHash(r, s.Auth.Pepper)
	unameHash := s.Auth.HashWithPepper(uname)
	if s.Limits != nil {
		if err := s.Limits.CheckAuthFailureRate(r.Context(), srcHash, unameHash); err != nil {
			w.Header().Set("Retry-After", "60")
			writeErr(w, r, contracts.ErrCodeRateLimited, "too many authentication failures", nil)
			return
		}
		if err := s.Limits.CheckAuthAttemptRate(r.Context(), srcHash, unameHash); err != nil {
			w.Header().Set("Retry-After", "60")
			writeErr(w, r, contracts.ErrCodeRateLimited, "too many authentication attempts", nil)
			return
		}
	}

	var accID, pwHash, totpSecretEnc string
	var totpEnabled bool
	var found bool
	if err := s.Store.WithReadLock(func(tx *store.Tx) error {
		if id, ok := tx.UsernameIndex[uname]; ok {
			if acc := tx.Accounts[id]; acc != nil {
				found = true
				accID = id
				pwHash = acc.PasswordHash
				totpEnabled = acc.TOTPEnabled
				totpSecretEnc = acc.TOTPSecret
			}
		}
		return nil
	}); err != nil {
		writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage error", nil)
		return
	}

	if !found {
		if err := auth.DummyVerifyPasswordCtx(r.Context(), req.Password); err != nil {
			w.Header().Set("Retry-After", "5")
			writeErr(w, r, contracts.ErrCodeRateLimited, "authentication server busy, retry shortly", nil)
			return
		}
		if s.Limits != nil {
			s.Limits.RecordAuthFailure(r.Context(), srcHash, unameHash)
		}
		writeErr(w, r, contracts.ErrCodeUnauthenticated, "invalid credentials", nil)
		return
	}
	okPw, errPw := auth.VerifyPasswordCtx(r.Context(), req.Password, pwHash)
	if errPw != nil {
		w.Header().Set("Retry-After", "5")
		writeErr(w, r, contracts.ErrCodeRateLimited, "authentication server busy, retry shortly", nil)
		return
	}
	if !okPw {
		if s.Limits != nil {
			s.Limits.RecordAuthFailure(r.Context(), srcHash, unameHash)
		}
		writeErr(w, r, contracts.ErrCodeUnauthenticated, "invalid credentials", nil)
		return
	}

	now := s.Store.Now()
	var totpStep int64
	var totpPlain string
	if totpEnabled {
		if strings.TrimSpace(req.TOTPCode) == "" {
			if s.Limits != nil {
				s.Limits.RecordAuthFailure(r.Context(), srcHash, unameHash)
			}
			writeErr(w, r, contracts.ErrCodeUnauthenticated, "invalid credentials", nil)
			return
		}
		secret, err := s.decryptSecretOrLegacy(totpSecretEnc)
		if err != nil {
			if s.Limits != nil {
				s.Limits.RecordAuthFailure(r.Context(), srcHash, unameHash)
			}
			writeErr(w, r, contracts.ErrCodeUnauthenticated, "invalid credentials", nil)
			return
		}
		totpPlain = secret
		ok, step := auth.VerifyTOTP(secret, req.TOTPCode, now)
		if !ok {
			if s.Limits != nil {
				s.Limits.RecordAuthFailure(r.Context(), srcHash, unameHash)
			}
			writeErr(w, r, contracts.ErrCodeUnauthenticated, "invalid credentials", nil)
			return
		}
		totpStep = step
	}

	var rehashed string
	if auth.NeedsRehash(pwHash) {
		if h, err := auth.HashPasswordCtx(r.Context(), req.Password); err == nil {
			rehashed = h
		}
	}

	var oldCookieHash string
	if rawOld := s.readSessionCookie(r); rawOld != "" {
		oldCookieHash = auth.SHA256Hex(rawOld)
	}

	var rawTok string
	var view types.SessionView
	var revokedOldSessionID string
	err := s.Store.WithLock(func(tx *store.Tx) error {
		acc := tx.Accounts[accID]
		if acc == nil {
			return store.ErrNotFound
		}
		if totpEnabled {
			tKey := totpStepKey(accID, totpPlain)
			if prevStep, seen := tx.UsedTOTPSteps[tKey]; seen && totpStep <= prevStep {
				return store.ErrConflict
			}
			tx.UsedTOTPSteps[tKey] = totpStep
		}
		if oldCookieHash != "" {
			if oldSes, ok := tx.Sessions[oldCookieHash]; ok {
				revokedOldSessionID = oldSes.ID
				delete(tx.Sessions, oldCookieHash)
			}
		}
		if rehashed != "" {
			acc.PasswordHash = rehashed
		}
		var ses *store.Session
		var err error
		rawTok, ses, err = s.createSessionLocked(tx, accID, now)
		if err != nil {
			return err
		}
		view = buildSessionView(acc, ses)
		return nil
	})
	if err == nil && revokedOldSessionID != "" && s.Hub != nil {
		s.Hub.RevokeSession(revokedOldSessionID)
	}
	if err != nil {
		if s.Limits != nil {
			s.Limits.RecordAuthFailure(r.Context(), srcHash, unameHash)
		}
		writeErr(w, r, contracts.ErrCodeUnauthenticated, "invalid credentials", nil)
		return
	}
	s.setSessionCookie(w, r, rawTok)
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleRecover(w http.ResponseWriter, r *http.Request) {
	if _, msg, ok := s.validateOrigin(r, false); !ok {
		writeErr(w, r, contracts.ErrCodeCSRFFailed, msg, nil)
		return
	}
	var req struct {
		Username     string `json:"username"`
		RecoveryCode string `json:"recovery_code"`
		NewPassword  string `json:"new_password"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeDecodeErr(w, r, err)
		return
	}
	srcHash := limits.EphemeralSourceHash(r, s.Auth.Pepper)
	unameNorm := strings.ToLower(strings.TrimSpace(req.Username))
	unameHash := s.Auth.HashWithPepper(unameNorm)
	if s.Limits != nil {
		if err := s.Limits.CheckAuthFailureRate(r.Context(), srcHash, unameHash); err != nil {
			w.Header().Set("Retry-After", "60")
			writeErr(w, r, contracts.ErrCodeRateLimited, "too many authentication failures", nil)
			return
		}
		if err := s.Limits.CheckAuthAttemptRate(r.Context(), srcHash, unameHash); err != nil {
			w.Header().Set("Retry-After", "60")
			writeErr(w, r, contracts.ErrCodeRateLimited, "too many authentication attempts", nil)
			return
		}
	}
	if len(req.NewPassword) < 12 || len(req.NewPassword) > 128 {
		writeErr(w, r, contracts.ErrCodeInvalidRequest, "new_password must be 12-128 characters", types.ErrPtr("new_password"))
		return
	}
	pwHash, err := auth.HashPasswordCtx(r.Context(), req.NewPassword)
	if err != nil {
		if errors.Is(err, auth.ErrPasswordHashBusy) {
			w.Header().Set("Retry-After", "5")
			writeErr(w, r, contracts.ErrCodeRateLimited, "authentication server busy, retry shortly", nil)
			return
		}
		writeErr(w, r, "server_error", "internal error", nil)
		return
	}
	pepperedHash := s.Auth.HashRecoveryCode(req.RecoveryCode)
	legacySHA := auth.SHA256Hex(strings.TrimSpace(req.RecoveryCode))
	now := s.Store.Now()
	var accID, rawTok string
	var revokedKeyIDs []string
	var view types.SessionView
	err = s.Store.WithLock(func(tx *store.Tx) error {
		id, ok := tx.UsernameIndex[unameNorm]
		if !ok {
			return store.ErrNotFound
		}
		acc := tx.Accounts[id]
		if acc == nil {
			return store.ErrNotFound
		}
		matchedIdx := -1
		for i, h := range acc.RecoveryCodeHashes {
			if subtle.ConstantTimeCompare([]byte(h), []byte(pepperedHash)) == 1 ||
				subtle.ConstantTimeCompare([]byte(h), []byte(legacySHA)) == 1 {
				matchedIdx = i
				break
			}
		}
		if matchedIdx < 0 {
			return store.ErrNotFound
		}
		accID = id
		// Consume recovery code, revoke all existing sessions and API keys, reset TOTP, lock payouts 24h
		acc.RecoveryCodeHashes = append(acc.RecoveryCodeHashes[:matchedIdx], acc.RecoveryCodeHashes[matchedIdx+1:]...)
		acc.PasswordHash = pwHash
		acc.TOTPEnabled = false
		acc.TOTPSecret = ""
		acc.PendingTOTPSetupID = ""
		acc.PendingTOTPSecret = ""
		acc.PendingTOTPExpiresAt = nil
		elig := now.Add(24 * time.Hour)
		acc.PayoutEligibleAfter = &elig
		for th, ses := range tx.Sessions {
			if ses.AccountID == accID {
				delete(tx.Sessions, th)
			}
		}
		for kid, k := range tx.APIKeys {
			if k != nil && k.AccountID == accID && k.RevokedAt == nil {
				revokedAt := now
				k.RevokedAt = &revokedAt
				delete(tx.KeyHashIndex, k.VerifierHash)
				revokedKeyIDs = append(revokedKeyIDs, kid)
			}
		}
		var ses *store.Session
		rawTok, ses, err = s.createSessionLocked(tx, accID, now)
		if err != nil {
			return err
		}
		view = buildSessionView(acc, ses)
		return nil
	})
	if err != nil {
		if s.Limits != nil {
			s.Limits.RecordAuthFailure(r.Context(), srcHash, unameHash)
		}
		writeErr(w, r, contracts.ErrCodeUnauthenticated, "invalid username or recovery code", nil)
		return
	}
	for _, kid := range revokedKeyIDs {
		s.cancelKeyRequests(kid)
	}
	s.Hub.RevokeAccountSessions(accID)
	s.setSessionCookie(w, r, rawTok)
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	ses, err := s.resolveSession(r)
	if err != nil {
		writeErr(w, r, contracts.ErrCodeUnauthenticated, "session expired or missing", nil)
		return
	}
	var view types.SessionView
	var found bool
	if err := s.Store.WithReadLock(func(tx *store.Tx) error {
		if acc := tx.Accounts[ses.AccountID]; acc != nil {
			found = true
			view = buildSessionView(acc, ses)
		}
		return nil
	}); err != nil {
		writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage error", nil)
		return
	}
	if !found {
		writeErr(w, r, contracts.ErrCodeUnauthenticated, "account missing", nil)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	ses, ok := s.requireSessionCSRF(w, r)
	if !ok {
		return
	}
	_ = s.Store.WithLock(func(tx *store.Tx) error {
		delete(tx.Sessions, ses.TokenHash)
		return nil
	})
	s.Hub.RevokeSession(ses.ID)
	s.clearSessionCookie(w, r)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleLiveTicket(w http.ResponseWriter, r *http.Request) {
	ses, ok := s.requireSessionCSRF(w, r)
	if !ok {
		return
	}
	rawTicket, err := auth.RandomHex(32)
	if err != nil {
		writeErr(w, r, "server_error", "internal error", nil)
		return
	}
	now := s.Store.Now()
	exp := now.Add(30 * time.Second)
	th := auth.SHA256Hex(rawTicket)
	if err := s.Store.WithLock(func(tx *store.Tx) error {
		pruneTransientAuthStateLocked(tx, now)
		tx.LiveTickets[th] = &store.LiveTicket{
			TokenHash: th,
			SessionID: ses.ID,
			AccountID: ses.AccountID,
			ExpiresAt: exp,
		}
		return nil
	}); err != nil {
		writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage error", nil)
		return
	}
	writeJSON(w, http.StatusOK, types.LiveTicket{
		Ticket:    rawTicket,
		ExpiresAt: types.FormatTS(exp),
	})
}

func (s *Server) handleTOTPSetup(w http.ResponseWriter, r *http.Request) {
	ses, ok := s.requireSessionCSRF(w, r)
	if !ok {
		return
	}
	if s.Limits != nil {
		srcHash := limits.EphemeralSourceHash(r, s.Auth.Pepper)
		if err := s.Limits.CheckTOTPActionRate(r.Context(), "totp-setup", srcHash, ses.AccountID); err != nil {
			w.Header().Set("Retry-After", "60")
			writeErr(w, r, contracts.ErrCodeRateLimited, "too many TOTP setup attempts", nil)
			return
		}
	}
	var req struct {
		Password string `json:"password"`
		TOTPCode string `json:"totp_code"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeDecodeErr(w, r, err)
		return
	}
	var pwHash, curSecretEnc, username string
	var curEnabled bool
	if err := s.Store.WithReadLock(func(tx *store.Tx) error {
		acc := tx.Accounts[ses.AccountID]
		if acc == nil {
			return store.ErrNotFound
		}
		pwHash = acc.PasswordHash
		curEnabled = acc.TOTPEnabled
		curSecretEnc = acc.TOTPSecret
		username = acc.Username
		return nil
	}); err != nil {
		writeErr(w, r, contracts.ErrCodeUnauthenticated, "invalid credentials", nil)
		return
	}
	okPw, errPw := auth.VerifyPasswordCtx(r.Context(), req.Password, pwHash)
	if errPw != nil {
		w.Header().Set("Retry-After", "5")
		writeErr(w, r, contracts.ErrCodeRateLimited, "authentication server busy, retry shortly", nil)
		return
	}
	if !okPw {
		writeErr(w, r, contracts.ErrCodeUnauthenticated, "invalid credentials", nil)
		return
	}
	now := s.Store.Now()
	var step int64
	var curPlain string
	if curEnabled {
		var err error
		curPlain, err = s.decryptSecretOrLegacy(curSecretEnc)
		if err != nil {
			writeErr(w, r, contracts.ErrCodeUnauthenticated, "invalid credentials", nil)
			return
		}
		var ok bool
		ok, step = auth.VerifyTOTP(curPlain, req.TOTPCode, now)
		if !ok {
			writeErr(w, r, contracts.ErrCodeUnauthenticated, "invalid totp code", nil)
			return
		}
	}

	secret, err := auth.RandomBase32(20)
	if err != nil {
		writeErr(w, r, "server_error", "internal error", nil)
		return
	}
	encSecret, err := s.Auth.EncryptNodeSecret(secret)
	if err != nil {
		writeErr(w, r, "server_error", "internal error", nil)
		return
	}
	setupID := uuid.NewString()
	expiresAt := now.Add(10 * time.Minute)
	uri := auth.BuildOTPAuthURI(username, secret)
	if err := s.Store.WithLock(func(tx *store.Tx) error {
		acc := tx.Accounts[ses.AccountID]
		if acc == nil || acc.TOTPEnabled != curEnabled || acc.TOTPSecret != curSecretEnc {
			return store.ErrConflict
		}
		if curEnabled {
			tKey := totpStepKey(ses.AccountID, curPlain)
			if prev, seen := tx.UsedTOTPSteps[tKey]; seen && step <= prev {
				return store.ErrConflict
			}
			tx.UsedTOTPSteps[tKey] = step
		}
		acc.PendingTOTPSetupID = setupID
		acc.PendingTOTPSecret = encSecret
		acc.PendingTOTPExpiresAt = &expiresAt
		return nil
	}); err != nil {
		writeErr(w, r, contracts.ErrCodeUnauthenticated, "invalid credentials", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"setup_id":    setupID,
		"otpauth_uri": uri,
		"expires_at":  types.FormatTS(expiresAt),
	})
}

func (s *Server) handleTOTPConfirm(w http.ResponseWriter, r *http.Request) {
	ses, ok := s.requireSessionCSRF(w, r)
	if !ok {
		return
	}
	if s.Limits != nil {
		srcHash := limits.EphemeralSourceHash(r, s.Auth.Pepper)
		if err := s.Limits.CheckTOTPActionRate(r.Context(), "totp-confirm", srcHash, ses.AccountID); err != nil {
			w.Header().Set("Retry-After", "60")
			writeErr(w, r, contracts.ErrCodeRateLimited, "too many TOTP confirmation attempts", nil)
			return
		}
	}
	var req struct {
		SetupID string `json:"setup_id"`
		Code    string `json:"code"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeDecodeErr(w, r, err)
		return
	}
	now := s.Store.Now()
	err := s.Store.WithLock(func(tx *store.Tx) error {
		acc := tx.Accounts[ses.AccountID]
		if acc == nil || acc.PendingTOTPSetupID == "" || acc.PendingTOTPSetupID != req.SetupID || acc.PendingTOTPExpiresAt == nil || now.After(*acc.PendingTOTPExpiresAt) {
			return store.ErrNotFound
		}
		pendingPlain, err := s.decryptSecretOrLegacy(acc.PendingTOTPSecret)
		if err != nil {
			return store.ErrConflict
		}
		ok, step := auth.VerifyTOTP(pendingPlain, req.Code, now)
		if !ok {
			return store.ErrConflict
		}
		tKey := totpStepKey(ses.AccountID, pendingPlain)
		if prev, seen := tx.UsedTOTPSteps[tKey]; seen && step <= prev {
			return store.ErrConflict
		}
		tx.UsedTOTPSteps[tKey] = step
		acc.TOTPEnabled = true
		acc.TOTPSecret = acc.PendingTOTPSecret
		acc.PendingTOTPSetupID = ""
		acc.PendingTOTPSecret = ""
		acc.PendingTOTPExpiresAt = nil
		return nil
	})
	if err != nil {
		writeErr(w, r, contracts.ErrCodeInvalidRequest, "invalid or expired totp setup/code", nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleStepUp(w http.ResponseWriter, r *http.Request) {
	ses, ok := s.requireSessionCSRF(w, r)
	if !ok {
		return
	}
	if s.Limits != nil {
		srcHash := limits.EphemeralSourceHash(r, s.Auth.Pepper)
		if err := s.Limits.CheckTOTPActionRate(r.Context(), "step-up", srcHash, ses.AccountID); err != nil {
			w.Header().Set("Retry-After", "60")
			writeErr(w, r, contracts.ErrCodeRateLimited, "too many step-up verification attempts", nil)
			return
		}
	}
	var req struct {
		Password string `json:"password"`
		TOTPCode string `json:"totp_code"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeDecodeErr(w, r, err)
		return
	}
	var pwHash, totpSecretEnc string
	var totpEnabled bool
	if err := s.Store.WithReadLock(func(tx *store.Tx) error {
		acc := tx.Accounts[ses.AccountID]
		if acc == nil {
			return store.ErrNotFound
		}
		pwHash = acc.PasswordHash
		totpEnabled = acc.TOTPEnabled
		totpSecretEnc = acc.TOTPSecret
		return nil
	}); err != nil {
		writeErr(w, r, contracts.ErrCodeUnauthenticated, "step-up verification failed", nil)
		return
	}
	if !totpEnabled {
		writeErr(w, r, contracts.ErrCodeVerificationRequired, "TOTP must be enabled for step-up verification", nil)
		return
	}
	okPw, errPw := auth.VerifyPasswordCtx(r.Context(), req.Password, pwHash)
	if errPw != nil {
		w.Header().Set("Retry-After", "5")
		writeErr(w, r, contracts.ErrCodeRateLimited, "authentication server busy, retry shortly", nil)
		return
	}
	if !okPw {
		writeErr(w, r, contracts.ErrCodeUnauthenticated, "step-up verification failed", nil)
		return
	}
	secretPlain, err := s.decryptSecretOrLegacy(totpSecretEnc)
	if err != nil {
		writeErr(w, r, contracts.ErrCodeUnauthenticated, "step-up verification failed", nil)
		return
	}
	now := s.Store.Now()
	validTOTP, step := auth.VerifyTOTP(secretPlain, req.TOTPCode, now)
	if !validTOTP {
		writeErr(w, r, contracts.ErrCodeUnauthenticated, "invalid or expired totp code", nil)
		return
	}
	raw, err := auth.RandomHex(24)
	if err != nil {
		writeErr(w, r, "server_error", "internal error", nil)
		return
	}
	exp := now.Add(5 * time.Minute)
	err = s.Store.WithLock(func(tx *store.Tx) error {
		pruneTransientAuthStateLocked(tx, now)
		acc := tx.Accounts[ses.AccountID]
		if acc == nil || !acc.TOTPEnabled || acc.TOTPSecret != totpSecretEnc {
			return store.ErrConflict
		}
		tKey := totpStepKey(ses.AccountID, secretPlain)
		if prev, seen := tx.UsedTOTPSteps[tKey]; seen && step <= prev {
			return store.ErrConflict
		}
		tx.UsedTOTPSteps[tKey] = step
		th := auth.SHA256Hex(raw)
		tx.StepUpTokens[th] = &store.StepUpToken{
			TokenHash: th,
			SessionID: ses.ID,
			AccountID: ses.AccountID,
			ExpiresAt: exp,
		}
		return nil
	})
	if err != nil {
		writeErr(w, r, contracts.ErrCodeUnauthenticated, "step-up verification failed", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"step_up_token": raw,
		"expires_at":    types.FormatTS(exp),
	})
}

func keyRecordCapDTO(capPtr *types.Money) contracts.Money {
	if capPtr == nil {
		return types.ContractMoney(types.Money(contracts.MaxPiconero))
	}
	return types.ContractMoney(*capPtr)
}

func (s *Server) handleListKeys(w http.ResponseWriter, r *http.Request) {
	ses, err := s.resolveSession(r)
	if err != nil {
		writeErr(w, r, contracts.ErrCodeUnauthenticated, "authentication required", nil)
		return
	}
	var rawKeys []*store.APIKeyRecord
	if err := s.Store.WithReadLock(func(tx *store.Tx) error {
		for _, k := range tx.APIKeys {
			if k.AccountID != ses.AccountID || k.RevokedAt != nil {
				continue
			}
			rawKeys = append(rawKeys, k)
		}
		return nil
	}); err != nil {
		writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage error", nil)
		return
	}
	sort.Slice(rawKeys, func(i, j int) bool {
		if !rawKeys[i].CreatedAt.Equal(rawKeys[j].CreatedAt) {
			return rawKeys[i].CreatedAt.After(rawKeys[j].CreatedAt)
		}
		return rawKeys[i].ID > rawKeys[j].ID
	})
	out := make([]types.APIKey, 0, len(rawKeys))
	for _, k := range rawKeys {
		perms := k.Permissions
		if perms == nil {
			perms = []string{}
		}
		mids := k.ModelIDs
		if mids == nil {
			mids = []string{}
		}
		out = append(out, types.APIKey{
			ID:                    k.ID,
			Name:                  k.Name,
			Prefix:                k.Prefix,
			Permissions:           perms,
			ModelIDs:              mids,
			DailySpendCapPiconero: keyRecordCapDTO(k.DailySpendCapPiconero),
			CreatedAt:             types.FormatTS(k.CreatedAt),
			LastUsedAt:            types.FormatTSPtr(k.LastUsedAt),
			RevokedAt:             types.FormatTSPtr(k.RevokedAt),
		})
	}
	page, ok := paginateWithKey(w, r, s.cursorHMACKey(), out, func(k types.APIKey) string { return k.ID })
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) handleCreateKey(w http.ResponseWriter, r *http.Request) {
	ses, ok := s.requireSessionCSRF(w, r)
	if !ok {
		return
	}
	var req struct {
		Name                  string           `json:"name"`
		Permissions           []string         `json:"permissions"`
		ModelIDs              []string         `json:"model_ids"`
		DailySpendCapPiconero *contracts.Money `json:"daily_spend_cap_piconero"`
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
	if len(req.Permissions) == 0 {
		writeErr(w, r, contracts.ErrCodeInvalidRequest, "permissions must be non-empty", types.ErrPtr("permissions"))
		return
	}
	permSeen := make(map[string]struct{}, len(req.Permissions))
	cleanPerms := make([]string, 0, len(req.Permissions))
	for _, p := range req.Permissions {
		switch p {
		case "chat:write", "models:read", "usage:read":
		default:
			writeErr(w, r, contracts.ErrCodeInvalidRequest, "unsupported permission", types.ErrPtr("permissions"))
			return
		}
		if _, dup := permSeen[p]; dup {
			writeErr(w, r, contracts.ErrCodeInvalidRequest, "duplicate permission", types.ErrPtr("permissions"))
			return
		}
		permSeen[p] = struct{}{}
		cleanPerms = append(cleanPerms, p)
	}
	if len(req.ModelIDs) == 0 {
		writeErr(w, r, contracts.ErrCodeInvalidRequest, "model_ids must be non-empty", types.ErrPtr("model_ids"))
		return
	}
	modelSeen := make(map[string]struct{}, len(req.ModelIDs))
	cleanModels := make([]string, 0, len(req.ModelIDs))
	for _, mid := range req.ModelIDs {
		if _, ok := s.findCatalogModel(mid); !ok {
			writeErr(w, r, contracts.ErrCodeInvalidRequest, "unknown model_id", types.ErrPtr("model_ids"))
			return
		}
		if _, dup := modelSeen[mid]; dup {
			writeErr(w, r, contracts.ErrCodeInvalidRequest, "duplicate model_id", types.ErrPtr("model_ids"))
			return
		}
		modelSeen[mid] = struct{}{}
		cleanModels = append(cleanModels, mid)
	}
	if req.DailySpendCapPiconero == nil {
		writeErr(w, r, contracts.ErrCodeInvalidRequest, "daily_spend_cap_piconero is required", types.ErrPtr("daily_spend_cap_piconero"))
		return
	}
	capVal, err := req.DailySpendCapPiconero.Int64()
	if err != nil {
		writeErr(w, r, contracts.ErrCodeInvalidRequest, "invalid daily_spend_cap_piconero", types.ErrPtr("daily_spend_cap_piconero"))
		return
	}
	capMoney := types.Money(capVal)

	randPart, err := auth.RandomHex(32)
	if err != nil {
		writeErr(w, r, "server_error", "internal error", nil)
		return
	}
	secret := "cvk_" + randPart
	verifier := s.Auth.HashWithPepper(secret)
	now := s.Store.Now()
	id := uuid.NewString()
	rec := &store.APIKeyRecord{
		ID:                    id,
		AccountID:             ses.AccountID,
		Name:                  req.Name,
		Prefix:                secret[:12],
		VerifierHash:          verifier,
		Permissions:           cleanPerms,
		ModelIDs:              cleanModels,
		DailySpendCapPiconero: &capMoney,
		CreatedAt:             now,
	}
	err = s.Store.WithLock(func(tx *store.Tx) error {
		acc := tx.Accounts[ses.AccountID]
		if acc == nil || acc.PrivacyNoticeVersion != contracts.PrivacyNoticeVersion {
			return store.ErrConflict
		}
		tx.APIKeys[id] = rec
		tx.KeyHashIndex[verifier] = id
		return nil
	})
	if err == store.ErrConflict {
		writeErr(w, r, contracts.ErrCodeForbidden, "privacy notice must be acknowledged", nil)
		return
	}
	if err != nil {
		writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage error", nil)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"key": types.APIKey{
			ID:                    rec.ID,
			Name:                  rec.Name,
			Prefix:                rec.Prefix,
			Permissions:           rec.Permissions,
			ModelIDs:              rec.ModelIDs,
			DailySpendCapPiconero: keyRecordCapDTO(rec.DailySpendCapPiconero),
			CreatedAt:             types.FormatTS(rec.CreatedAt),
			LastUsedAt:            nil,
			RevokedAt:             nil,
		},
		"secret": secret,
	})
}

func (s *Server) handleDeleteKey(w http.ResponseWriter, r *http.Request) {
	ses, ok := s.requireSessionCSRF(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	now := s.Store.Now()
	var found, newlyRevoked bool
	if err := s.Store.WithLock(func(tx *store.Tx) error {
		if k, exists := tx.APIKeys[id]; exists && k.AccountID == ses.AccountID {
			found = true
			if k.RevokedAt == nil {
				k.RevokedAt = &now
				delete(tx.KeyHashIndex, k.VerifierHash)
				newlyRevoked = true
			}
		}
		return nil
	}); err != nil {
		writeErr(w, r, contracts.ErrCodeStorageUnavailable, "storage error", nil)
		return
	}
	if !found {
		writeErr(w, r, contracts.ErrCodeNotFound, "api key not found", nil)
		return
	}
	if newlyRevoked {
		s.cancelKeyRequests(id)
	}
	w.WriteHeader(http.StatusNoContent)
}
