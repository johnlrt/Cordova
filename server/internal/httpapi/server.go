package httpapi

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	contracts "github.com/johnlrt/deliciouscow/contracts/generated/go"
	"github.com/johnlrt/deliciouscow/server/internal/antifraud"
	"github.com/johnlrt/deliciouscow/server/internal/auth"
	"github.com/johnlrt/deliciouscow/server/internal/limits"
	"github.com/johnlrt/deliciouscow/server/internal/observability"
	"github.com/johnlrt/deliciouscow/server/internal/router"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/tokenizer"
	"github.com/johnlrt/deliciouscow/server/internal/types"
	"github.com/johnlrt/deliciouscow/server/internal/wallet"
	"github.com/johnlrt/deliciouscow/server/internal/ws"
)

var (
	errBodyTooLarge         = errors.New("request body exceeds 1 MiB")
	errUnsupportedMediaType = errors.New("Content-Type must be application/json")
	errKeyRevoked           = errors.New("api key revoked")
	errRequestTimeout       = errors.New("request exceeded deadline")
)

type Server struct {
	Store                  store.Store
	Auth                   *auth.Config
	Tok                    tokenizer.Tokenizer
	Wallet                 wallet.Wallet
	Network                string
	PublicOrigin           string
	Hub                    *ws.Hub
	Router                 *router.Router
	Limits                 *limits.Limiter
	Catalog                []types.Model
	DevMode                bool
	DevPassthroughMessages bool
	StaticDir              string
	Metrics                *observability.Metrics
	ShadowSampler          *antifraud.ShadowSampler
	Ready                  atomic.Bool
	cancelMu               sync.Mutex
	keyCancels             map[string]map[string]context.CancelCauseFunc
	mux                    *http.ServeMux
}

func NewServer(st store.Store, authCfg *auth.Config, tok tokenizer.Tokenizer, wal wallet.Wallet, hub *ws.Hub, catalog []types.Model, devMode bool, staticDir string) *Server {
	netName := "stagenet"
	if wal != nil && wal.Network() != "" {
		netName = wal.Network()
	} else if envNet := strings.TrimSpace(os.Getenv("MONERO_NETWORK")); envNet != "" {
		netName = envNet
	}
	var rtr *router.Router
	if hub != nil {
		if tok != nil {
			hub.SetTokenizer(tok)
		}
		rtr = router.New(st, hub)
	}
	s := &Server{
		Store:        st,
		Auth:         authCfg,
		Tok:          tok,
		Wallet:       wal,
		Network:      netName,
		PublicOrigin: strings.TrimRight(os.Getenv("PUBLIC_ORIGIN"), "/"),
		Hub:          hub,
		Router:       rtr,
		Limits:       limits.New(st),
		Catalog:      catalog,
		DevMode:      devMode,
		StaticDir:    staticDir,
		Metrics:      &observability.Metrics{},
		keyCancels:   make(map[string]map[string]context.CancelCauseFunc),
		mux:          http.NewServeMux(),
	}
	s.Ready.Store(true)
	s.routes()
	return s
}

func (s *Server) SetReady(v bool) {
	s.Ready.Store(v)
}

func (s *Server) registerRequestCancel(keyID, reqID string, cancel context.CancelCauseFunc) {
	s.cancelMu.Lock()
	defer s.cancelMu.Unlock()
	if s.keyCancels[keyID] == nil {
		s.keyCancels[keyID] = make(map[string]context.CancelCauseFunc)
	}
	s.keyCancels[keyID][reqID] = cancel
}

func (s *Server) unregisterRequestCancel(keyID, reqID string) {
	s.cancelMu.Lock()
	defer s.cancelMu.Unlock()
	if m := s.keyCancels[keyID]; m != nil {
		delete(m, reqID)
		if len(m) == 0 {
			delete(s.keyCancels, keyID)
		}
	}
}

func (s *Server) cancelKeyRequests(keyID string) {
	s.cancelMu.Lock()
	var cancels []context.CancelCauseFunc
	if m := s.keyCancels[keyID]; m != nil {
		for _, fn := range m {
			cancels = append(cancels, fn)
		}
	}
	s.cancelMu.Unlock()
	for _, fn := range cancels {
		fn(errKeyRevoked)
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

func (sr *statusRecorder) Flush() {
	if f, ok := sr.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (sr *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := sr.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, errors.New("hijack unsupported")
}

func (sr *statusRecorder) Unwrap() http.ResponseWriter {
	return sr.ResponseWriter
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Always mint an authoritative server-side UUIDv4; never trust client X-Request-ID.
	reqID := uuid.NewString()
	w.Header().Set("X-Request-ID", reqID)
	if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/v1/") {
		w.Header().Set("Cache-Control", "no-store")
	}
	rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	s.mux.ServeHTTP(rec, r)
	if s.Metrics != nil && rec.status >= 500 {
		s.Metrics.Requests5xx.Add(1)
	}
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", s.handleHealth)
	s.mux.HandleFunc("GET /readyz", s.handleReady)

	// Auth
	s.mux.HandleFunc("POST /api/auth/register", s.handleRegister)
	s.mux.HandleFunc("POST /api/auth/login", s.handleLogin)
	s.mux.HandleFunc("POST /api/auth/recover", s.handleRecover)
	s.mux.HandleFunc("GET /api/session", s.handleGetSession)
	s.mux.HandleFunc("POST /api/auth/logout", s.handleLogout)
	s.mux.HandleFunc("POST /api/auth/totp/setup", s.handleTOTPSetup)
	s.mux.HandleFunc("POST /api/auth/totp/confirm", s.handleTOTPConfirm)
	s.mux.HandleFunc("POST /api/auth/step-up", s.handleStepUp)
	s.mux.HandleFunc("POST /api/live-ticket", s.handleLiveTicket)

	// API Keys
	s.mux.HandleFunc("GET /api/keys", s.handleListKeys)
	s.mux.HandleFunc("POST /api/keys", s.handleCreateKey)
	s.mux.HandleFunc("DELETE /api/keys/{id}", s.handleDeleteKey)

	// Nodes & Enrollment
	s.mux.HandleFunc("GET /api/nodes", s.handleListNodes)
	s.mux.HandleFunc("GET /api/nodes/{id}", s.handleGetNode)
	s.mux.HandleFunc("POST /api/nodes/link", s.handleLinkNode)
	s.mux.HandleFunc("PATCH /api/nodes/{id}", s.handlePatchNode)
	s.mux.HandleFunc("POST /api/nodes/{id}/revoke", s.handleRevokeNode)
	s.mux.HandleFunc("POST /api/node/enrollments", s.handleCreateEnrollment)
	s.mux.HandleFunc("POST /api/node/enrollments/approve", s.handleApproveEnrollment)
	s.mux.HandleFunc("POST /api/node/enrollments/token", s.handlePollEnrollmentToken)
	s.mux.HandleFunc("POST /api/node/auth/challenge", s.handleNodeChallenge)
	s.mux.HandleFunc("POST /api/node/auth/token", s.handleNodeAuthToken)
	s.mux.HandleFunc("GET /api/node/ws", s.Hub.ServeNodeWS)

	// Live Dashboard WS (C4 cookie-authenticated + Origin-verified + ticketed handshake)
	s.mux.HandleFunc("GET /api/live", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("token") || r.URL.Query().Has("ticket") || r.URL.Query().Has("auth") {
			writeErr(w, r, contracts.ErrCodeInvalidRequest, "query token authentication is forbidden; use live.auth ticket", nil)
			return
		}
		ses, err := s.resolveSession(r)
		if err != nil {
			writeErr(w, r, contracts.ErrCodeUnauthenticated, "authentication required", nil)
			return
		}
		originHost, msg, ok := s.validateOrigin(r, true)
		if !ok {
			writeErr(w, r, contracts.ErrCodeCSRFFailed, msg, nil)
			return
		}
		s.Hub.ServeLiveWSWithSession(w, r, ses.ID, ses.AccountID, originHost)
	})

	// Billing
	s.mux.HandleFunc("GET /api/billing/address", s.handleBillingAddress)
	s.mux.HandleFunc("GET /api/billing/balance", s.handleBillingBalance)
	s.mux.HandleFunc("GET /api/billing/deposits", s.handleBillingDeposits)
	s.mux.HandleFunc("GET /api/billing/history", s.handleBillingHistory)
	s.mux.HandleFunc("GET /api/billing/payout-settings", s.handleGetPayoutSettings)
	s.mux.HandleFunc("PUT /api/billing/payout-settings", s.handlePutPayoutSettings)
	s.mux.HandleFunc("GET /api/billing/payouts", s.handleBillingPayouts)
	if s.DevMode {
		s.mux.HandleFunc("POST /api/dev/deposit", s.handleDevDeposit)
	}

	// Usage & Analytics
	s.mux.HandleFunc("GET /api/usage", s.handleUsage)
	s.mux.HandleFunc("GET /api/requests/{id}", s.handleGetRequest)
	s.mux.HandleFunc("GET /api/analytics", s.handleAnalytics)

	// OpenAI API
	s.mux.HandleFunc("GET /v1/models", s.handleModels)
	s.mux.HandleFunc("POST /v1/chat/completions", s.handleChatCompletions)

	// Static frontend (if built)
	if s.StaticDir != "" {
		s.mux.HandleFunc("/", s.handleStatic)
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, contracts.Health{Status: "ok"})
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	if !s.Ready.Load() {
		writeJSON(w, http.StatusServiceUnavailable, contracts.ReadyResponse{Status: "not_ready", Ready: false})
		return
	}
	if err := s.Store.WithReadLock(func(_ *store.Tx) error { return nil }); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, contracts.ReadyResponse{Status: "not_ready", Ready: false})
		return
	}
	writeJSON(w, http.StatusOK, contracts.ReadyResponse{Status: "ready", Ready: true})
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/v1/") {
		writeErr(w, r, contracts.ErrCodeNotFound, "unknown endpoint", nil)
		return
	}
	if s.StaticDir == "" {
		http.NotFound(w, r)
		return
	}
	root, err := os.OpenRoot(s.StaticDir)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer func() { _ = root.Close() }()
	rootFS := root.FS()

	clean := path.Clean("/" + r.URL.Path)
	rel := strings.TrimPrefix(clean, "/")
	if rel == "" {
		rel = "index.html"
	}
	if fs.ValidPath(rel) {
		if st, err := fs.Stat(rootFS, rel); err == nil && !st.IsDir() {
			http.ServeFileFS(w, r, rootFS, rel) // #nosec G703 -- rootFS is confined via os.OpenRoot(s.StaticDir) and rel validated via fs.ValidPath
			return
		}
		// Try .html for SvelteKit static prerendered routes
		if st, err := fs.Stat(rootFS, rel+".html"); err == nil && !st.IsDir() {
			http.ServeFileFS(w, r, rootFS, rel+".html") // #nosec G703 -- rootFS is confined via os.OpenRoot(s.StaticDir) and rel validated via fs.ValidPath
			return
		}
	}
	// Fallback to index.html for SPA routes
	if st, err := fs.Stat(rootFS, "index.html"); err == nil && !st.IsDir() {
		http.ServeFileFS(w, r, rootFS, "index.html")
		return
	}
	http.NotFound(w, r)
}

func (s *Server) isHTTPSRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	return limits.IsTrustedProxyRequest(r) && strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

func (s *Server) cookieName(r *http.Request) string {
	if s.Auth.InsecureCookies && !s.isHTTPSRequest(r) {
		return "cordova_session"
	}
	return "__Host-cordova_session"
}

func (s *Server) setSessionCookie(w http.ResponseWriter, r *http.Request, token string) {
	secure := !(s.Auth.InsecureCookies && !s.isHTTPSRequest(r))
	if secure {
		http.SetCookie(w, &http.Cookie{
			Name:     s.cookieName(r),
			Value:    token,
			Path:     "/",
			HttpOnly: true,
			Secure:   true,
			SameSite: http.SameSiteLaxMode,
			MaxAge:   7 * 24 * 3600,
		})
		return
	}
	http.SetCookie(w, &http.Cookie{ // #nosec G124 -- dev-only HTTP cookie gated by DEV_INSECURE_COOKIES=1
		Name:     s.cookieName(r),
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   false,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   7 * 24 * 3600,
	})
}

func (s *Server) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	secure := !(s.Auth.InsecureCookies && !s.isHTTPSRequest(r))
	if secure {
		http.SetCookie(w, &http.Cookie{
			Name:     s.cookieName(r),
			Value:    "",
			Path:     "/",
			HttpOnly: true,
			Secure:   true,
			SameSite: http.SameSiteLaxMode,
			MaxAge:   -1,
		})
		return
	}
	http.SetCookie(w, &http.Cookie{ // #nosec G124 -- dev-only HTTP cookie gated by DEV_INSECURE_COOKIES=1
		Name:     s.cookieName(r),
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   false,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
}

func (s *Server) readSessionCookie(r *http.Request) string {
	if c, err := r.Cookie("__Host-cordova_session"); err == nil && c.Value != "" {
		return c.Value
	}
	if s.Auth.InsecureCookies {
		if c, err := r.Cookie("cordova_session"); err == nil && c.Value != "" {
			return c.Value
		}
	}
	return ""
}

func (s *Server) resolveSession(r *http.Request) (*store.Session, error) {
	raw := s.readSessionCookie(r)
	if raw == "" {
		return nil, store.ErrNotFound
	}
	th := auth.SHA256Hex(raw)
	now := s.Store.Now()
	var out *store.Session
	var expired bool
	var needsTouch bool
	err := s.Store.WithReadLock(func(tx *store.Tx) error {
		ses, ok := tx.Sessions[th]
		if !ok {
			return store.ErrNotFound
		}
		if now.After(ses.ExpiresAt) || now.After(ses.AbsExpiry) {
			expired = true
			return store.ErrNotFound
		}
		if now.Sub(ses.LastSeen) >= 5*time.Minute {
			needsTouch = true
		}
		cp := *ses
		out = &cp
		return nil
	})
	if expired {
		_ = s.Store.WithLock(func(tx *store.Tx) error {
			if ses, ok := tx.Sessions[th]; ok && (now.After(ses.ExpiresAt) || now.After(ses.AbsExpiry)) {
				delete(tx.Sessions, th)
			}
			return nil
		})
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if needsTouch {
		_ = s.Store.WithLock(func(tx *store.Tx) error {
			ses, ok := tx.Sessions[th]
			if !ok {
				return nil
			}
			if now.After(ses.ExpiresAt) || now.After(ses.AbsExpiry) {
				delete(tx.Sessions, th)
				return store.ErrNotFound
			}
			// Sliding 12h idle expiry, bounded by 7d absolute expiry
			nextIdle := now.Add(12 * 3600 * 1e9)
			if nextIdle.After(ses.AbsExpiry) {
				nextIdle = ses.AbsExpiry
			}
			ses.LastSeen = now
			ses.ExpiresAt = nextIdle
			cp := *ses
			out = &cp
			return nil
		})
	}
	return out, nil
}

func (s *Server) validateOrigin(r *http.Request, requireHeader bool) (string, string, bool) {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		if requireHeader {
			return "", "Origin header required", false
		}
		return "", "", true
	}
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return "", "invalid Origin header", false
	}
	expectedHost := r.Host
	expectedScheme := "http"
	if s.isHTTPSRequest(r) {
		expectedScheme = "https"
	}
	if s.PublicOrigin != "" {
		if pubURL, err := url.Parse(s.PublicOrigin); err == nil && pubURL.Host != "" {
			if s.DevMode || strings.EqualFold(pubURL.Scheme, "https") {
				expectedHost = pubURL.Host
				if pubURL.Scheme != "" {
					expectedScheme = pubURL.Scheme
				}
			}
		}
	}
	if !strings.EqualFold(parsed.Scheme, expectedScheme) || !strings.EqualFold(parsed.Host, expectedHost) {
		return "", "cross-origin request blocked", false
	}
	return parsed.Host, "", true
}

func (s *Server) requireSessionCSRF(w http.ResponseWriter, r *http.Request) (*store.Session, bool) {
	if _, msg, ok := s.validateOrigin(r, true); !ok {
		writeErr(w, r, contracts.ErrCodeCSRFFailed, msg, nil)
		return nil, false
	}
	ses, err := s.resolveSession(r)
	if err != nil {
		writeErr(w, r, contracts.ErrCodeUnauthenticated, "authentication required", nil)
		return nil, false
	}
	csrf := r.Header.Get("X-CSRF-Token")
	if csrf == "" || subtle.ConstantTimeCompare([]byte(csrf), []byte(ses.CSRFToken)) != 1 {
		writeErr(w, r, contracts.ErrCodeCSRFFailed, "invalid csrf token", nil)
		return nil, false
	}
	return ses, true
}

func readLimitBody(r *http.Request, maxBytes int) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r.Body, int64(maxBytes)+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxBytes {
		return nil, errBodyTooLarge
	}
	return b, nil
}

func decodeJSON(r *http.Request, dst any) error {
	ct := r.Header.Get("Content-Type")
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil || !strings.EqualFold(mediaType, "application/json") {
		return errUnsupportedMediaType
	}
	b, err := readLimitBody(r, contracts.MaxBodyBytes)
	if err != nil {
		return err
	}
	return contracts.DecodeStrictJSON(b, contracts.MaxBodyBytes, dst)
}

func writeDecodeErr(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errUnsupportedMediaType) {
		reqID := w.Header().Get("X-Request-ID")
		if reqID == "" {
			reqID = uuid.NewString()
		}
		writeJSON(w, http.StatusUnsupportedMediaType, types.APIError{
			Error: types.APIErrorBody{
				Message: "Content-Type must be application/json",
				Type:    contracts.ErrTypeInvalidRequest,
				Param:   nil,
				Code:    contracts.ErrCodeInvalidRequest,
			},
			RequestID: reqID,
		})
		return
	}
	if errors.Is(err, errBodyTooLarge) {
		reqID := w.Header().Get("X-Request-ID")
		if reqID == "" {
			reqID = uuid.NewString()
		}
		writeJSON(w, http.StatusRequestEntityTooLarge, types.APIError{
			Error: types.APIErrorBody{
				Message: "request body exceeds 1 MiB limit",
				Type:    contracts.ErrTypeInvalidRequest,
				Param:   nil,
				Code:    contracts.ErrCodeInvalidRequest,
			},
			RequestID: reqID,
		})
		return
	}
	writeErr(w, r, contracts.ErrCodeInvalidRequest, "invalid json", nil)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, r *http.Request, code, msg string, param *string) {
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
		RequestID: reqID,
	})
}
