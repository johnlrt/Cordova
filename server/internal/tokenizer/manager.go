package tokenizer

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	contracts "github.com/johnlrt/deliciouscow/contracts/generated/go"
)

var (
	ErrInvalidRequest       = errors.New("tokenizer: invalid request")
	ErrModelNotFound        = errors.New("tokenizer: model not found")
	ErrCatalogConflict      = errors.New("tokenizer: catalog version mismatch")
	ErrContextExceeded      = errors.New("tokenizer: context limit exceeded")
	ErrTokenizerUnavailable = errors.New("tokenizer: service unavailable")
)

const (
	DefaultMaxConcurrentPerModel = 2
	DefaultMaxQueuePerModel      = 100
	DefaultQueueTimeout          = 500 * time.Millisecond
	DefaultOperationDeadline     = 2000 * time.Millisecond
	DefaultStartupTimeout        = 15 * time.Second
)

// ManagedModelSpec pins a single admitted GGUF model served by an isolated llama-server child.
type ManagedModelSpec struct {
	ModelID              string `json:"model_id"`
	GGUFPath             string `json:"gguf_path"`
	ArtifactSHA256       string `json:"artifact_sha256"`
	TokenizerSHA256      string `json:"tokenizer_sha256"`
	TemplateSHA256       string `json:"template_sha256"`
	ContextTokens        int    `json:"context_tokens"`
	AddBOS               bool   `json:"add_bos"`
	ParseTemplateSpecial bool   `json:"parse_template_special,omitempty"`
}

// ManagerConfig configures LlamaTokenizerManager (C9).
type ManagerConfig struct {
	LlamaBin              string             `json:"llama_bin"`
	CatalogVersion        string             `json:"catalog_version"`
	Models                []ManagedModelSpec `json:"models"`
	StartupTimeout        time.Duration      `json:"-"`
	QueueTimeout          time.Duration      `json:"-"`
	OperationDeadline     time.Duration      `json:"-"`
	MaxConcurrentPerModel int                `json:"-"`
	MaxQueuePerModel      int                `json:"-"`
	ExtraEnv              []string           `json:"-"`
}

// LoadManagerModelsFile reads an operator JSON config of managed tokenizer models.
func LoadManagerModelsFile(path string) ([]ManagedModelSpec, error) {
	cleanPath := filepath.Clean(path)
	info, err := os.Lstat(cleanPath)
	if err != nil {
		return nil, fmt.Errorf("stat tokenizer models config %q: %w", cleanPath, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("tokenizer models config %q must be a regular non-symlink file", cleanPath)
	}
	f, err := os.Open(cleanPath) // #nosec G304 G703 -- operator-configured tokenizer models config path
	if err != nil {
		return nil, err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	var doc struct {
		Models []ManagedModelSpec `json:"models"`
	}
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("decode tokenizer models config: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, fmt.Errorf("unexpected trailing JSON in tokenizer models config")
	}
	return doc.Models, nil
}

// VerifyRegularFileSHA256 ensures path is a regular non-symlink file matching expectedHex.
func VerifyRegularFileSHA256(path, expectedHex string) (string, error) {
	if !IsSHA256Hex(expectedHex) {
		return "", fmt.Errorf("invalid expected artifact sha256 %q", expectedHex)
	}
	clean := filepath.Clean(path)
	info, err := os.Lstat(clean)
	if err != nil {
		return "", fmt.Errorf("lstat %q: %w", clean, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("artifact %q must be a regular non-symlink file", clean)
	}
	f, err := os.Open(clean)
	if err != nil {
		return "", fmt.Errorf("open artifact %q: %w", clean, err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("hash artifact %q: %w", clean, err)
	}
	actual := hex.EncodeToString(h.Sum(nil))
	if actual != expectedHex {
		return "", fmt.Errorf("artifact SHA-256 mismatch for %q: got %s want %s", clean, actual, expectedHex)
	}
	return clean, nil
}

type childProc struct {
	mu      sync.Mutex
	spec    ManagedModelSpec
	cmd     *exec.Cmd
	baseURL string
	apiKey  string
	slotDir string
	doneCh  chan struct{}
}

type managedModel struct {
	spec       ManagedModelSpec
	llamaBin   string
	extraEnv   []string
	startupTO  time.Duration
	queueTO    time.Duration
	opTO       time.Duration
	queueSlots chan struct{}
	execSlots  chan struct{}

	slotMu   sync.Mutex
	slotBusy []bool

	client *http.Client

	procMu  sync.Mutex
	proc    *childProc
	closed  bool
	closeCh chan struct{}
}

// LlamaTokenizerManager manages one isolated llama-server subprocess per admitted model (C9).
type LlamaTokenizerManager struct {
	cfg    ManagerConfig
	models map[string]*managedModel
	order  []string
	mu     sync.RWMutex
	closed bool
}

// NewLlamaTokenizerManager validates config, verifies every model artifact SHA-256,
// and starts isolated loopback subprocesses. Call Close() when shutting down.
func NewLlamaTokenizerManager(ctx context.Context, cfg ManagerConfig) (*LlamaTokenizerManager, error) {
	if strings.TrimSpace(cfg.LlamaBin) == "" {
		return nil, fmt.Errorf("llama_bin is required")
	}
	if _, err := contracts.ParseID(cfg.CatalogVersion); err != nil {
		return nil, fmt.Errorf("catalog_version must be a UUIDv4: %w", err)
	}
	if cfg.StartupTimeout <= 0 {
		cfg.StartupTimeout = DefaultStartupTimeout
	}
	if cfg.QueueTimeout <= 0 {
		cfg.QueueTimeout = DefaultQueueTimeout
	}
	if cfg.OperationDeadline <= 0 {
		cfg.OperationDeadline = DefaultOperationDeadline
	}
	if cfg.MaxConcurrentPerModel <= 0 {
		cfg.MaxConcurrentPerModel = DefaultMaxConcurrentPerModel
	}
	if cfg.MaxQueuePerModel <= 0 {
		cfg.MaxQueuePerModel = DefaultMaxQueuePerModel
	}
	if len(cfg.Models) == 0 {
		return nil, fmt.Errorf("at least one managed model is required")
	}

	mgr := &LlamaTokenizerManager{
		cfg:    cfg,
		models: make(map[string]*managedModel, len(cfg.Models)),
		order:  make([]string, 0, len(cfg.Models)),
	}

	for _, spec := range cfg.Models {
		if !contracts.IsValidModelSlug(spec.ModelID) {
			_ = mgr.Close()
			return nil, fmt.Errorf("invalid model_id %q", spec.ModelID)
		}
		if _, dup := mgr.models[spec.ModelID]; dup {
			_ = mgr.Close()
			return nil, fmt.Errorf("duplicate model_id %q", spec.ModelID)
		}
		if spec.ContextTokens < 1 || spec.ContextTokens > 32768 {
			_ = mgr.Close()
			return nil, fmt.Errorf("model %q: context_tokens %d out of bounds [1, 32768]", spec.ModelID, spec.ContextTokens)
		}
		if !IsSHA256Hex(spec.TokenizerSHA256) || !IsSHA256Hex(spec.TemplateSHA256) {
			_ = mgr.Close()
			return nil, fmt.Errorf("model %q: tokenizer_sha256 and template_sha256 must be 64-char hex", spec.ModelID)
		}
		cleanPath, err := VerifyRegularFileSHA256(spec.GGUFPath, spec.ArtifactSHA256)
		if err != nil {
			_ = mgr.Close()
			return nil, fmt.Errorf("model %q: %w", spec.ModelID, err)
		}
		spec.GGUFPath = cleanPath

		mm := &managedModel{
			spec:       spec,
			llamaBin:   cfg.LlamaBin,
			extraEnv:   append([]string(nil), cfg.ExtraEnv...),
			startupTO:  cfg.StartupTimeout,
			queueTO:    cfg.QueueTimeout,
			opTO:       cfg.OperationDeadline,
			queueSlots: make(chan struct{}, cfg.MaxQueuePerModel),
			execSlots:  make(chan struct{}, cfg.MaxConcurrentPerModel),
			slotBusy:   make([]bool, cfg.MaxConcurrentPerModel),
			closeCh:    make(chan struct{}),
			client: &http.Client{
				Timeout: cfg.OperationDeadline + 250*time.Millisecond,
			},
		}
		if _, err := mm.ensureChild(ctx); err != nil {
			_ = mgr.Close()
			return nil, fmt.Errorf("start model %q tokenizer child: %w", spec.ModelID, err)
		}
		mgr.models[spec.ModelID] = mm
		mgr.order = append(mgr.order, spec.ModelID)
	}
	return mgr, nil
}

func (mgr *LlamaTokenizerManager) Close() error {
	mgr.mu.Lock()
	mgr.closed = true
	mods := make([]*managedModel, 0, len(mgr.models))
	for _, mm := range mgr.models {
		mods = append(mods, mm)
	}
	mgr.mu.Unlock()
	for _, mm := range mods {
		mm.close()
	}
	return nil
}

func (mgr *LlamaTokenizerManager) ReadyStatus() (bool, string, []string) {
	mgr.mu.RLock()
	defer mgr.mu.RUnlock()
	if mgr.closed || len(mgr.order) == 0 {
		return false, "not_ready", []string{}
	}
	models := make([]string, len(mgr.order))
	copy(models, mgr.order)
	for _, id := range mgr.order {
		if !mgr.models[id].isAlive() {
			return false, "not_ready", models
		}
	}
	return true, "ready", models
}

func (mgr *LlamaTokenizerManager) CatalogVersion() string {
	return mgr.cfg.CatalogVersion
}

func (mgr *LlamaTokenizerManager) lookupModel(modelID, catalogVer string) (*managedModel, error) {
	if _, err := contracts.ParseID(catalogVer); err != nil {
		return nil, fmt.Errorf("%w: invalid catalog_version", ErrInvalidRequest)
	}
	if catalogVer != mgr.cfg.CatalogVersion {
		return nil, fmt.Errorf("%w: catalog mismatch", ErrCatalogConflict)
	}
	mgr.mu.RLock()
	closed := mgr.closed
	mm := mgr.models[modelID]
	mgr.mu.RUnlock()
	if closed {
		return nil, ErrTokenizerUnavailable
	}
	if mm == nil {
		return nil, fmt.Errorf("%w: unknown model", ErrModelNotFound)
	}
	return mm, nil
}

// ValidatePrepareMessages checks C9 message array invariants without logging contents.
func ValidatePrepareMessages(messages []ChatMessage) error {
	if len(messages) < 1 || len(messages) > 128 {
		return fmt.Errorf("%w: messages must contain 1..128 items", ErrInvalidRequest)
	}
	hasUser := false
	for _, msg := range messages {
		switch msg.Role {
		case "system", "user", "assistant":
		default:
			return fmt.Errorf("%w: invalid message role", ErrInvalidRequest)
		}
		if msg.Role == "user" {
			hasUser = true
		}
		if len(msg.Content) > 262144 || !utf8.ValidString(msg.Content) {
			return fmt.Errorf("%w: message content exceeds 256 KiB or invalid UTF-8", ErrInvalidRequest)
		}
	}
	if !hasUser {
		return fmt.Errorf("%w: at least one user message is required", ErrInvalidRequest)
	}
	return nil
}

// PrepareResponseDetailed matches C9 PrepareResponse payload.
type PrepareResponseDetailed struct {
	InputTokenIDs   []int  `json:"input_token_ids"`
	InputTokens     int    `json:"input_tokens"`
	ContextTokens   int    `json:"context_tokens"`
	TokenizerSHA256 string `json:"tokenizer_sha256"`
	TemplateSHA256  string `json:"template_sha256"`
}

// Prepare applies the catalog chat template, tokenizes via the isolated llama-server,
// erases the slot, and validates context limits.
func (mgr *LlamaTokenizerManager) Prepare(ctx context.Context, modelID, catalogVer string, messages []ChatMessage) (PrepareResponseDetailed, error) {
	mm, err := mgr.lookupModel(modelID, catalogVer)
	if err != nil {
		return PrepareResponseDetailed{}, err
	}
	if err := ValidatePrepareMessages(messages); err != nil {
		return PrepareResponseDetailed{}, err
	}

	slotID, release, err := mm.acquireSlot(ctx)
	if err != nil {
		return PrepareResponseDetailed{}, err
	}
	defer release()

	proc, err := mm.ensureChild(ctx)
	if err != nil {
		return PrepareResponseDetailed{}, ErrTokenizerUnavailable
	}

	opCtx, cancel := context.WithTimeout(ctx, mm.opTO)
	defer cancel()

	// Best-effort slot erase before releasing slot; restart child if erase fails.
	eraseNeeded := true
	defer func() {
		if eraseNeeded {
			mm.eraseOrRestart(proc, slotID)
		}
	}()

	rendered, err := mm.applyTemplate(opCtx, proc, messages)
	if err != nil {
		return PrepareResponseDetailed{}, ErrTokenizerUnavailable
	}
	defer func() { rendered = "" }()

	ids, err := mm.tokenize(opCtx, proc, rendered, mm.spec.AddBOS, mm.spec.ParseTemplateSpecial)
	rendered = ""
	if err != nil {
		return PrepareResponseDetailed{}, ErrTokenizerUnavailable
	}
	if len(ids) == 0 {
		return PrepareResponseDetailed{}, ErrTokenizerUnavailable
	}
	for _, id := range ids {
		if id < 0 || id > 2147483647 {
			return PrepareResponseDetailed{}, ErrTokenizerUnavailable
		}
	}
	if len(ids) > mm.spec.ContextTokens {
		return PrepareResponseDetailed{}, fmt.Errorf("%w: %d > %d", ErrContextExceeded, len(ids), mm.spec.ContextTokens)
	}
	if err := mm.eraseSlot(opCtx, proc, slotID); err != nil {
		mm.restartChild(proc)
		eraseNeeded = false
		return PrepareResponseDetailed{}, ErrTokenizerUnavailable
	}
	eraseNeeded = false

	return PrepareResponseDetailed{
		InputTokenIDs:   ids,
		InputTokens:     len(ids),
		ContextTokens:   mm.spec.ContextTokens,
		TokenizerSHA256: mm.spec.TokenizerSHA256,
		TemplateSHA256:  mm.spec.TemplateSHA256,
	}, nil
}

// Count tokenizes complete decoded text using add_special=false and parse_special=false (C9).
func (mgr *LlamaTokenizerManager) Count(ctx context.Context, modelID, catalogVer, text string) (int, error) {
	mm, err := mgr.lookupModel(modelID, catalogVer)
	if err != nil {
		return 0, err
	}
	if len(text) > 1048576 || !utf8.ValidString(text) {
		return 0, fmt.Errorf("%w: text exceeds 1 MiB or invalid UTF-8", ErrInvalidRequest)
	}
	if text == "" {
		return 0, nil
	}

	slotID, release, err := mm.acquireSlot(ctx)
	if err != nil {
		return 0, err
	}
	defer release()

	proc, err := mm.ensureChild(ctx)
	if err != nil {
		return 0, ErrTokenizerUnavailable
	}

	opCtx, cancel := context.WithTimeout(ctx, mm.opTO)
	defer cancel()

	eraseNeeded := true
	defer func() {
		if eraseNeeded {
			mm.eraseOrRestart(proc, slotID)
		}
	}()

	ids, err := mm.tokenize(opCtx, proc, text, false, false)
	if err != nil {
		return 0, ErrTokenizerUnavailable
	}
	if err := mm.eraseSlot(opCtx, proc, slotID); err != nil {
		mm.restartChild(proc)
		eraseNeeded = false
		return 0, ErrTokenizerUnavailable
	}
	eraseNeeded = false
	return len(ids), nil
}

// Implement Tokenizer & VerifiedTokenizer so LlamaTokenizerManager can also be embedded directly.
func (mgr *LlamaTokenizerManager) PrepareInput(modelID string, messages []ChatMessage) (PrepareResult, error) {
	res, err := mgr.Prepare(context.Background(), modelID, mgr.cfg.CatalogVersion, messages)
	if err != nil {
		return PrepareResult{}, err
	}
	return PrepareResult{
		InputTokens:     res.InputTokens,
		InputTokenIDs:   res.InputTokenIDs,
		Verified:        true,
		TokenizerSHA256: res.TokenizerSHA256,
		TemplateSHA256:  res.TemplateSHA256,
	}, nil
}

func (mgr *LlamaTokenizerManager) CountInput(modelID string, messages []ChatMessage) (int, []int, error) {
	res, err := mgr.PrepareInput(modelID, messages)
	if err != nil {
		return 0, nil, err
	}
	return res.InputTokens, res.InputTokenIDs, nil
}

func (mgr *LlamaTokenizerManager) CountOutput(modelID string, text string) (int, error) {
	return mgr.Count(context.Background(), modelID, mgr.cfg.CatalogVersion, text)
}

func (mm *managedModel) acquireSlot(ctx context.Context) (int, func(), error) {
	select {
	case mm.queueSlots <- struct{}{}:
	default:
		return 0, nil, ErrTokenizerUnavailable
	}

	timer := time.NewTimer(mm.queueTO)
	defer timer.Stop()

	select {
	case mm.execSlots <- struct{}{}:
	case <-timer.C:
		<-mm.queueSlots
		return 0, nil, ErrTokenizerUnavailable
	case <-ctx.Done():
		<-mm.queueSlots
		return 0, nil, ErrTokenizerUnavailable
	}

	mm.slotMu.Lock()
	slotID := 0
	for i, busy := range mm.slotBusy {
		if !busy {
			mm.slotBusy[i] = true
			slotID = i
			break
		}
	}
	mm.slotMu.Unlock()

	var once sync.Once
	release := func() {
		once.Do(func() {
			mm.slotMu.Lock()
			if slotID >= 0 && slotID < len(mm.slotBusy) {
				mm.slotBusy[slotID] = false
			}
			mm.slotMu.Unlock()
			<-mm.execSlots
			<-mm.queueSlots
		})
	}
	return slotID, release, nil
}

func (mm *managedModel) isAlive() bool {
	mm.procMu.Lock()
	defer mm.procMu.Unlock()
	if mm.closed || mm.proc == nil {
		return false
	}
	select {
	case <-mm.proc.doneCh:
		return false
	default:
		return true
	}
}

func (mm *managedModel) close() {
	mm.procMu.Lock()
	alreadyClosed := mm.closed
	mm.closed = true
	if !alreadyClosed && mm.closeCh != nil {
		close(mm.closeCh)
	}
	proc := mm.proc
	mm.proc = nil
	mm.procMu.Unlock()
	if proc != nil {
		killChildProcess(proc)
	}
}

func (mm *managedModel) restartChild(stale *childProc) {
	mm.procMu.Lock()
	if mm.proc == stale {
		mm.proc = nil
	}
	mm.procMu.Unlock()
	if stale != nil {
		killChildProcess(stale)
	}
}

func (mm *managedModel) eraseOrRestart(proc *childProc, slotID int) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if err := mm.eraseSlot(ctx, proc, slotID); err != nil {
		mm.restartChild(proc)
	}
}

func (mm *managedModel) ensureChild(ctx context.Context) (*childProc, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ErrTokenizerUnavailable
	}
	mm.procMu.Lock()
	defer mm.procMu.Unlock()
	if mm.closed {
		return nil, ErrTokenizerUnavailable
	}
	if mm.proc != nil {
		select {
		case <-mm.proc.doneCh:
			mm.proc = nil
		default:
			return mm.proc, nil
		}
	}

	// Decouple subprocess startup timeout from short per-request opCtx (2s) while still honoring manager Close().
	startupCtx, cancelStartup := context.WithTimeout(context.Background(), mm.startupTO)
	defer cancelStartup()
	if mm.closeCh != nil {
		go func() {
			select {
			case <-mm.closeCh:
				cancelStartup()
			case <-startupCtx.Done():
			}
		}()
	}

	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if mm.closed {
			return nil, ErrTokenizerUnavailable
		}
		proc, err := mm.spawnChildLocked(startupCtx)
		if err == nil {
			mm.proc = proc
			return proc, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

func (mm *managedModel) spawnChildLocked(ctx context.Context) (*childProc, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	keyBytes := make([]byte, 32)
	if _, err := rand.Read(keyBytes); err != nil {
		return nil, err
	}
	apiKey := hex.EncodeToString(keyBytes)

	slotDir, err := os.MkdirTemp("", "cordova-tok-slots-*")
	if err != nil {
		return nil, err
	}

	args := []string{
		"--model", mm.spec.GGUFPath,
		"--host", "127.0.0.1",
		"--port", strconv.Itoa(port),
		"--ctx-size", strconv.Itoa(mm.spec.ContextTokens),
		"--parallel", strconv.Itoa(len(mm.slotBusy)),
		"--cache-reuse", "0",
		"--slots",
		"--slot-save-path", slotDir,
		"--log-disable",
		"--no-webui",
	}
	cmd := exec.Command(mm.llamaBin, args...) // #nosec G204,G702 -- operator-pinned SHA-256 verified llama-server binary and GGUF
	cmd.Env = minimalChildEnv(apiKey, mm.extraEnv...)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	configureChildProcAttr(cmd)

	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(slotDir)
		return nil, err
	}

	proc := &childProc{
		spec:    mm.spec,
		cmd:     cmd,
		baseURL: fmt.Sprintf("http://127.0.0.1:%d", port),
		apiKey:  apiKey,
		slotDir: slotDir,
		doneCh:  make(chan struct{}),
	}
	go func() {
		_ = cmd.Wait()
		close(proc.doneCh)
	}()

	waitCtx, cancel := context.WithTimeout(ctx, mm.startupTO)
	defer cancel()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()

	for {
		select {
		case <-proc.doneCh:
			if proc.slotDir != "" {
				_ = os.RemoveAll(proc.slotDir)
			}
			return nil, fmt.Errorf("llama-server exited during startup")
		case <-waitCtx.Done():
			killChildProcess(proc)
			return nil, fmt.Errorf("llama-server health timeout: %w", waitCtx.Err())
		case <-tick.C:
			req, _ := http.NewRequestWithContext(waitCtx, http.MethodGet, proc.baseURL+"/health", nil)
			req.Header.Set("Authorization", "Bearer "+proc.apiKey)
			resp, err := mm.client.Do(req)
			if err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					return proc, nil
				}
			}
		}
	}
}

func (mm *managedModel) applyTemplate(ctx context.Context, proc *childProc, messages []ChatMessage) (string, error) {
	body, err := json.Marshal(map[string]any{"messages": messages})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, proc.baseURL+"/apply-template", bytes.NewReader(body)) // #nosec G704 -- loopback-only managed llama-server child process (127.0.0.1)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+proc.apiKey)

	resp, err := mm.client.Do(req) // #nosec G704 -- loopback-only managed llama-server child process (127.0.0.1)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
		return "", fmt.Errorf("apply-template status %d", resp.StatusCode)
	}
	var out struct {
		Prompt string `json:"prompt"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out); err != nil {
		return "", err
	}
	if out.Prompt == "" {
		return "", fmt.Errorf("empty prompt returned by apply-template")
	}
	return out.Prompt, nil
}

func (mm *managedModel) tokenize(ctx context.Context, proc *childProc, content string, addSpecial, parseSpecial bool) ([]int, error) {
	body, err := json.Marshal(map[string]any{
		"content":       content,
		"add_special":   addSpecial,
		"parse_special": parseSpecial,
		"with_pieces":   false,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, proc.baseURL+"/tokenize", bytes.NewReader(body)) // #nosec G704 -- loopback-only managed llama-server child process (127.0.0.1)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+proc.apiKey)

	resp, err := mm.client.Do(req) // #nosec G704 -- loopback-only managed llama-server child process (127.0.0.1)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, fmt.Errorf("tokenize status %d", resp.StatusCode)
	}
	var out struct {
		Tokens []int `json:"tokens"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out); err != nil {
		return nil, err
	}
	return out.Tokens, nil
}

func (mm *managedModel) eraseSlot(ctx context.Context, proc *childProc, slotID int) error {
	url := fmt.Sprintf("%s/slots/%d?action=erase", proc.baseURL, slotID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, nil) // #nosec G704 -- loopback-only managed llama-server child process (127.0.0.1)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+proc.apiKey)
	resp, err := mm.client.Do(req) // #nosec G704 -- loopback-only managed llama-server child process (127.0.0.1)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("slot erase status %d", resp.StatusCode)
	}
	return nil
}

var childEnvAllowlist = []string{
	"PATH",
	"HOME",
	"TMPDIR",
	"TEMP",
	"TMP",
	"LD_LIBRARY_PATH",
	"DYLD_LIBRARY_PATH",
	"CUDA_VISIBLE_DEVICES",
	"SystemRoot",
	"WINDIR",
	"LOCALAPPDATA",
	"USERPROFILE",
	"APPDATA",
	"NUMBER_OF_PROCESSORS",
}

func minimalChildEnv(apiKey string, extra ...string) []string {
	env := make([]string, 0, len(childEnvAllowlist)+len(extra)+1)
	for _, k := range childEnvAllowlist {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	env = append(env, extra...)
	env = append(env, "LLAMA_API_KEY="+apiKey)
	return env
}
