package tokenizer

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/google/uuid"
	contracts "github.com/johnlrt/deliciouscow/contracts/generated/go"
)

// ServerBackend is implemented by LlamaTokenizerManager (real/pinned child) and dev fallback adapters.
type ServerBackend interface {
	CatalogVersion() string
	ReadyStatus() (ready bool, status string, models []string)
	Prepare(ctx context.Context, modelID, catalogVer string, messages []ChatMessage) (PrepareResponseDetailed, error)
	Count(ctx context.Context, modelID, catalogVer, text string) (int, error)
}

// DevFallbackBackend adapts SimpleEstimator to C9 ServerBackend exclusively for unconfigured DEV_MODE=1.
type DevFallbackBackend struct {
	CatalogVer string
	Models     []string
}

func (d *DevFallbackBackend) CatalogVersion() string {
	return d.CatalogVer
}

func (d *DevFallbackBackend) ReadyStatus() (bool, string, []string) {
	out := make([]string, len(d.Models))
	copy(out, d.Models)
	return true, "ready", out
}

func (d *DevFallbackBackend) Prepare(_ context.Context, modelID, catalogVer string, messages []ChatMessage) (PrepareResponseDetailed, error) {
	if _, err := contracts.ParseID(catalogVer); err != nil {
		return PrepareResponseDetailed{}, fmt.Errorf("%w: invalid catalog_version", ErrInvalidRequest)
	}
	if catalogVer != d.CatalogVer {
		return PrepareResponseDetailed{}, fmt.Errorf("%w: catalog_version mismatch", ErrCatalogConflict)
	}
	if !contracts.IsValidModelSlug(modelID) {
		return PrepareResponseDetailed{}, fmt.Errorf("%w: invalid model_id", ErrInvalidRequest)
	}
	ctxTok := 8192
	found := false
	for _, m := range d.Models {
		if m == modelID {
			found = true
			break
		}
	}
	for _, cm := range DefaultCatalog() {
		if cm.ID == modelID {
			ctxTok = cm.ContextTokens
			break
		}
	}
	if !found {
		return PrepareResponseDetailed{}, fmt.Errorf("%w: unknown model", ErrModelNotFound)
	}
	if err := ValidatePrepareMessages(messages); err != nil {
		return PrepareResponseDetailed{}, err
	}
	n, ids, err := SimpleEstimator{}.CountInput(modelID, messages)
	if err != nil {
		return PrepareResponseDetailed{}, err
	}
	if n > ctxTok {
		return PrepareResponseDetailed{}, ErrContextExceeded
	}
	// Non-hex marker ensures HelperClient with real SHA-256 pins NEVER marks SimpleEstimator Verified.
	return PrepareResponseDetailed{
		InputTokenIDs:   ids,
		InputTokens:     n,
		ContextTokens:   ctxTok,
		TokenizerSHA256: "0000000000000000000000000000000000000000000000000000000000000000",
		TemplateSHA256:  "0000000000000000000000000000000000000000000000000000000000000000",
	}, nil
}

func (d *DevFallbackBackend) Count(_ context.Context, modelID, catalogVer, text string) (int, error) {
	if _, err := contracts.ParseID(catalogVer); err != nil {
		return 0, fmt.Errorf("%w: invalid catalog_version", ErrInvalidRequest)
	}
	if catalogVer != d.CatalogVer {
		return 0, fmt.Errorf("%w: catalog_version mismatch", ErrCatalogConflict)
	}
	if !contracts.IsValidModelSlug(modelID) {
		return 0, fmt.Errorf("%w: invalid model_id", ErrInvalidRequest)
	}
	found := false
	for _, m := range d.Models {
		if m == modelID {
			found = true
			break
		}
	}
	if !found {
		return 0, fmt.Errorf("%w: unknown model", ErrModelNotFound)
	}
	if len(text) > 1048576 {
		return 0, fmt.Errorf("%w: text exceeds 1 MiB", ErrInvalidRequest)
	}
	return SimpleEstimator{}.CountOutput(modelID, text)
}

func writeTokenizerJSON(w http.ResponseWriter, status int, payload any) {
	b, _ := json.Marshal(payload)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func writeTokenizerError(w http.ResponseWriter, reqID string, status int, errType string, param *string, code, msg string) {
	if status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "1")
	}
	writeTokenizerJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    errType,
			"param":   param,
			"code":    code,
		},
		"request_id": reqID,
	})
}

func mapBackendError(w http.ResponseWriter, reqID string, err error) {
	switch {
	case errors.Is(err, ErrContextExceeded):
		writeTokenizerError(w, reqID, http.StatusBadRequest, "invalid_request_error", strPtr("messages"), "context_exceeded", "prompt exceeds model context window")
	case errors.Is(err, ErrInvalidRequest):
		writeTokenizerError(w, reqID, http.StatusBadRequest, "invalid_request_error", nil, "invalid_request", err.Error())
	case errors.Is(err, ErrModelNotFound):
		writeTokenizerError(w, reqID, http.StatusNotFound, "invalid_request_error", strPtr("model_id"), "not_found", "unknown model")
	case errors.Is(err, ErrCatalogConflict):
		writeTokenizerError(w, reqID, http.StatusConflict, "invalid_request_error", strPtr("catalog_version"), "conflict", "catalog version mismatch")
	default:
		writeTokenizerError(w, reqID, http.StatusServiceUnavailable, "server_error", nil, "tokenizer_unavailable", "tokenizer service unavailable")
	}
}

func strPtr(s string) *string { return &s }

// NewHTTPHandler constructs the private C9 tokenizer service HTTP mux.
func NewHTTPHandler(backend ServerBackend, secret string) http.Handler {
	authOK := func(r *http.Request) bool {
		if secret == "" {
			return true
		}
		const prefix = "Bearer "
		ah := r.Header.Get("Authorization")
		if !strings.HasPrefix(ah, prefix) {
			return false
		}
		got := strings.TrimPrefix(ah, prefix)
		return subtle.ConstantTimeCompare([]byte(got), []byte(secret)) == 1
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeTokenizerJSON(w, http.StatusOK, map[string]any{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if backend == nil {
			writeTokenizerJSON(w, http.StatusServiceUnavailable, map[string]any{
				"status":          "not_ready",
				"catalog_version": nil,
				"models":          []string{},
			})
			return
		}
		ready, status, models := backend.ReadyStatus()
		code := http.StatusOK
		if !ready {
			code = http.StatusServiceUnavailable
		}
		var cv any = backend.CatalogVersion()
		if cv == "" {
			cv = nil
		}
		if models == nil {
			models = []string{}
		}
		writeTokenizerJSON(w, code, map[string]any{
			"status":          status,
			"catalog_version": cv,
			"models":          models,
		})
	})

	mux.HandleFunc("POST /internal/tokenizer/prepare", func(w http.ResponseWriter, r *http.Request) {
		reqID := uuid.NewString()
		if !authOK(r) {
			writeTokenizerError(w, reqID, http.StatusUnauthorized, "authentication_error", nil, "unauthenticated", "invalid or missing tokenizer secret")
			return
		}
		if backend == nil {
			writeTokenizerError(w, reqID, http.StatusServiceUnavailable, "server_error", nil, "tokenizer_unavailable", "tokenizer backend not ready")
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, contracts.MaxBodyBytes+1))
		if err != nil {
			writeTokenizerError(w, reqID, http.StatusBadRequest, "invalid_request_error", nil, "invalid_request", "failed to read request body")
			return
		}
		if len(raw) > contracts.MaxBodyBytes {
			writeTokenizerError(w, reqID, http.StatusRequestEntityTooLarge, "invalid_request_error", nil, "invalid_request", "request body exceeds 1 MiB")
			return
		}
		var req struct {
			ModelID        string        `json:"model_id"`
			CatalogVersion string        `json:"catalog_version"`
			Messages       []ChatMessage `json:"messages"`
		}
		if err := contracts.DecodeStrictJSON(raw, contracts.MaxBodyBytes, &req); err != nil {
			writeTokenizerError(w, reqID, http.StatusBadRequest, "invalid_request_error", nil, "invalid_request", "invalid JSON payload")
			return
		}
		if !contracts.IsValidModelSlug(req.ModelID) {
			writeTokenizerError(w, reqID, http.StatusBadRequest, "invalid_request_error", strPtr("model_id"), "invalid_request", "invalid model_id")
			return
		}
		res, err := backend.Prepare(r.Context(), req.ModelID, req.CatalogVersion, req.Messages)
		if err != nil {
			mapBackendError(w, reqID, err)
			return
		}
		writeTokenizerJSON(w, http.StatusOK, res)
	})

	mux.HandleFunc("POST /internal/tokenizer/count", func(w http.ResponseWriter, r *http.Request) {
		reqID := uuid.NewString()
		if !authOK(r) {
			writeTokenizerError(w, reqID, http.StatusUnauthorized, "authentication_error", nil, "unauthenticated", "invalid or missing tokenizer secret")
			return
		}
		if backend == nil {
			writeTokenizerError(w, reqID, http.StatusServiceUnavailable, "server_error", nil, "tokenizer_unavailable", "tokenizer backend not ready")
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, contracts.MaxBodyBytes+1))
		if err != nil {
			writeTokenizerError(w, reqID, http.StatusBadRequest, "invalid_request_error", nil, "invalid_request", "failed to read request body")
			return
		}
		if len(raw) > contracts.MaxBodyBytes {
			writeTokenizerError(w, reqID, http.StatusRequestEntityTooLarge, "invalid_request_error", nil, "invalid_request", "request body exceeds 1 MiB")
			return
		}
		var req struct {
			ModelID        string  `json:"model_id"`
			CatalogVersion string  `json:"catalog_version"`
			Text           *string `json:"text"`
		}
		if err := contracts.DecodeStrictJSON(raw, contracts.MaxBodyBytes, &req); err != nil || req.Text == nil {
			writeTokenizerError(w, reqID, http.StatusBadRequest, "invalid_request_error", nil, "invalid_request", "invalid JSON payload")
			return
		}
		if !contracts.IsValidModelSlug(req.ModelID) {
			writeTokenizerError(w, reqID, http.StatusBadRequest, "invalid_request_error", strPtr("model_id"), "invalid_request", "invalid model_id")
			return
		}
		tokens, err := backend.Count(r.Context(), req.ModelID, req.CatalogVersion, *req.Text)
		if err != nil {
			mapBackendError(w, reqID, err)
			return
		}
		writeTokenizerJSON(w, http.StatusOK, map[string]any{"tokens": tokens})
	})

	return mux
}
