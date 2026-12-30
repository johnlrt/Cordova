package ws

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	contracts "github.com/johnlrt/deliciouscow/contracts/generated/go"
	"github.com/johnlrt/deliciouscow/server/internal/auth"
	"github.com/johnlrt/deliciouscow/server/internal/events"
	"github.com/johnlrt/deliciouscow/server/internal/ranking"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/tokenizer"
	"github.com/johnlrt/deliciouscow/server/internal/types"
	"github.com/redis/go-redis/v9"
)

const MaxFrameBytes = contracts.MaxWSFrameBytes

type EnvelopeError struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

type Envelope struct {
	V         int             `json:"v"`
	Type      string          `json:"type"`
	MessageID string          `json:"message_id"`
	RequestID *string         `json:"request_id"`
	SessionID *string         `json:"session_id"`
	Seq       uint32          `json:"seq"`
	SentAt    string          `json:"sent_at"`
	Payload   json.RawMessage `json:"payload"`
	Error     *EnvelopeError  `json:"error"`
}

type InferenceEvent struct {
	Kind                string // "accepted", "delta", "complete", "error", "cancelled"
	ChunkIndex          int
	Text                string
	FinishReason        string
	ClaimedInputTokens  int
	ClaimedOutputTokens int
	ErrCode             string
	ErrMsg              string
}

type InferenceStartReq struct {
	RequestID            string
	AttemptID            string
	LeaseID              string
	ModelID              string
	CatalogVersion       string
	InputTokenIDs        []int
	InputTokens          int
	TokenizationVerified bool
	MaxTokens            int
	Temperature          float64
	TopP                 float64
	Stop                 []string
	Seed                 *int
	DeadlineAt           time.Time
	Kind                 string // "user" (default) or "shadow"
	DevMessages          []tokenizer.ChatMessage
}

// BenchmarkEvalInput holds server-observed metrics from a completed C6 benchmark challenge.
type BenchmarkEvalInput struct {
	BenchmarkID           string
	NodeID                string
	ModelID               string
	CatalogVersion        string
	RequiredConcurrency   int
	CompletedSlots        int
	VerifiedOutputTokens  int
	TotalElapsed          time.Duration
	FirstTokenElapsed     time.Duration
	ReportedPeakVRAMBytes uint64
	EstimatedPerSlotBytes uint64
	SlotOutputs           []string
}

// BenchmarkEvalOutcome summarizes verified C6 benchmark evaluation results.
type BenchmarkEvalOutcome struct {
	Passed             bool
	Disqualified       bool
	VerifiedTPS        float64
	CalibratedMaxSlots int
	SafeCapacityBytes  uint64
	FailureReason      string
}

// BenchmarkEvaluator evaluates C6 node benchmarks using trusted server timings and token counts.
type BenchmarkEvaluator interface {
	EvaluateBenchmark(ctx context.Context, in BenchmarkEvalInput) (*BenchmarkEvalOutcome, error)
}

type activeAttempt struct {
	requestID string
	attemptID string
	leaseID   string
	mu        sync.Mutex
	closed    bool
	accepted  atomic.Bool
	nextChunk int
	done      chan struct{}
	sendWG    sync.WaitGroup
	ch        chan InferenceEvent
}

func (a *activeAttempt) markAccepted() bool {
	return a.accepted.CompareAndSwap(false, true)
}

func newActiveAttempt(requestID, attemptID, leaseID string) *activeAttempt {
	return &activeAttempt{
		requestID: requestID,
		attemptID: attemptID,
		leaseID:   leaseID,
		done:      make(chan struct{}),
		ch:        make(chan InferenceEvent, 64),
	}
}

func (a *activeAttempt) validateAndAdvanceChunk(leaseID string, chunkIndex int) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || leaseID == "" || leaseID != a.leaseID || chunkIndex != a.nextChunk {
		return false
	}
	a.nextChunk++
	return true
}

func (a *activeAttempt) matchesLeaseAndLastChunk(leaseID string, lastChunk *int) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || leaseID == "" || leaseID != a.leaseID {
		return false
	}
	if lastChunk != nil {
		if a.nextChunk == 0 || *lastChunk != a.nextChunk-1 {
			return false
		}
		return true
	}
	return a.nextChunk == 0
}

func (a *activeAttempt) send(ev InferenceEvent) bool {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return false
	}
	a.sendWG.Add(1)
	a.mu.Unlock()
	defer a.sendWG.Done()

	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case a.ch <- ev:
		return true
	case <-a.done:
		return false
	case <-timer.C:
		return false
	}
}

func (a *activeAttempt) finish(ev InferenceEvent) {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return
	}
	a.closed = true
	close(a.done)
	a.mu.Unlock()

	// Wait for any in-flight send to drain before writing the terminal event and closing a.ch.
	a.sendWG.Wait()

	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case a.ch <- ev:
	case <-timer.C:
		// Never silently drop terminal completion/error even if consumer stalled permanently:
		// evict one buffered item so terminal status reaches the stream handler cleanly.
		select {
		case <-a.ch:
		default:
		}
		select {
		case a.ch <- ev:
		default:
		}
	}
	close(a.ch)
}

type nodeConn struct {
	nodeID         string
	ownerID        string
	sessionID      string
	conn           *websocket.Conn
	connDeadline   time.Time
	sendMu         sync.Mutex
	outSeq         uint32
	inSeq          uint32
	attempts       sync.Map // attemptID -> *activeAttempt
	pendingRPCs    sync.Map // rpcID / "cmd:"+commandID -> chan Envelope
	benchmarks     sync.Map // benchmarkID -> *activeBenchmark
	verifiedModels sync.Map // modelID -> bool (verified via model.ready in current session)
	closed         chan struct{}
	closeOnce      sync.Once
}

func (nc *nodeConn) isModelVerified(modelID string) bool {
	if nc == nil || modelID == "" {
		return false
	}
	v, ok := nc.verifiedModels.Load(modelID)
	return ok && v.(bool)
}

func (nc *nodeConn) markModelVerified(modelID string) {
	if nc == nil || modelID == "" {
		return
	}
	nc.verifiedModels.Store(modelID, true)
}

func (nc *nodeConn) clearModelVerified(modelID string) {
	if nc == nil || modelID == "" {
		return
	}
	nc.verifiedModels.Delete(modelID)
}

func (nc *nodeConn) close(code websocket.StatusCode, reason string) {
	nc.closeOnce.Do(func() {
		close(nc.closed)
		if nc.conn != nil {
			_ = nc.conn.Close(code, reason)
			_ = nc.conn.CloseNow()
		}
		nc.attempts.Range(func(k, v any) bool {
			att := v.(*activeAttempt)
			att.finish(InferenceEvent{Kind: "error", ErrCode: "node_failed", ErrMsg: "node disconnected"})
			return true
		})
	})
}

func (nc *nodeConn) sendEnvelope(ctx context.Context, msgType string, reqID *string, payload any, envErr *EnvelopeError) error {
	if nc.conn == nil {
		return errors.New("connection closed")
	}
	nc.sendMu.Lock()
	defer nc.sendMu.Unlock()
	nc.outSeq++
	pb, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	sid := nc.sessionID
	env := Envelope{
		V:         1,
		Type:      msgType,
		MessageID: uuid.NewString(),
		RequestID: reqID,
		SessionID: &sid,
		Seq:       nc.outSeq,
		SentAt:    time.Now().UTC().Format(time.RFC3339),
		Payload:   pb,
		Error:     envErr,
	}
	b, err := json.Marshal(env)
	if err != nil {
		return err
	}
	return nc.conn.Write(ctx, websocket.MessageText, b)
}

const (
	MaxLiveConnsPerAccount = 8
	liveNotifyBufferSize   = 64
	maxLiveReplayCount     = 500
)

type liveClient struct {
	accountID string
	sessionID string
	conn      *websocket.Conn
	sendMu    sync.Mutex
	outSeq    uint32
	topicsMu  sync.RWMutex
	topics    map[string]bool
	notifyCh  chan liveEventWire
	done      chan struct{}
	closeOnce sync.Once
}

func (lc *liveClient) enqueueEvent(wire liveEventWire) {
	if lc.notifyCh == nil {
		return
	}
	select {
	case lc.notifyCh <- wire:
	default:
		// Non-blocking drop when slow client's bounded buffer is full.
	}
}

func (lc *liveClient) runNotifier(ctx context.Context) {
	if lc.notifyCh == nil || lc.done == nil {
		return
	}
	for {
		select {
		case <-lc.done:
			return
		case <-ctx.Done():
			return
		case wire := <-lc.notifyCh:
			wCtx, wCancel := context.WithTimeout(ctx, 5*time.Second)
			err := lc.sendEnvelope(wCtx, "live.event", nil, wire, nil)
			wCancel()
			if err != nil {
				lc.close(websocket.StatusNormalClosure, "write failed")
				return
			}
		}
	}
}

func (lc *liveClient) hasTopic(t string) bool {
	lc.topicsMu.RLock()
	defer lc.topicsMu.RUnlock()
	return len(lc.topics) > 0 && lc.topics[t]
}

func (lc *liveClient) setTopics(ts []string) {
	lc.topicsMu.Lock()
	defer lc.topicsMu.Unlock()
	next := make(map[string]bool, len(ts))
	for _, t := range ts {
		next[t] = true
	}
	lc.topics = next
}

func (lc *liveClient) close(code websocket.StatusCode, reason string) {
	lc.closeOnce.Do(func() {
		if lc.done != nil {
			close(lc.done)
		}
		_ = lc.conn.Close(code, reason)
	})
}

func (lc *liveClient) sendEnvelope(ctx context.Context, msgType string, reqID *string, payload any, envErr *EnvelopeError) error {
	lc.sendMu.Lock()
	defer lc.sendMu.Unlock()
	lc.outSeq++
	pb, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	var sidPtr *string
	if lc.sessionID != "" {
		sid := lc.sessionID
		sidPtr = &sid
	}
	env := Envelope{
		V:         1,
		Type:      msgType,
		MessageID: uuid.NewString(),
		RequestID: reqID,
		SessionID: sidPtr,
		Seq:       lc.outSeq,
		SentAt:    time.Now().UTC().Format(time.RFC3339),
		Payload:   pb,
		Error:     envErr,
	}
	b, err := json.Marshal(env)
	if err != nil {
		return err
	}
	return lc.conn.Write(ctx, websocket.MessageText, b)
}

type Hub struct {
	store                       store.Store
	authCfg                     *auth.Config
	bus                         events.Bus
	catalog                     []types.Model
	catalogManifests            []contracts.CatalogManifest
	catalogVer                  string
	modelPins                   map[string]tokenizer.ModelPin
	tok                         tokenizer.Tokenizer
	benchEval                   BenchmarkEvaluator
	devAllowUnverifiedHeartbeat bool
	MaxConnAge                  time.Duration
	nodesMu                     sync.RWMutex
	nodes                       map[string]*nodeConn
	onNodeStateChange           NodeStateCallback
	liveMu                      sync.RWMutex
	liveClients                 map[string]map[*liveClient]struct{} // accountID -> set
	autoBenchMu                 sync.Mutex
	autoBenchLast               map[string]time.Time
}

func NewHub(st store.Store, authCfg *auth.Config, catalog []types.Model, bus ...events.Bus) *Hub {
	var b events.Bus = events.NoopBus{}
	if len(bus) > 0 && bus[0] != nil {
		b = bus[0]
	}
	return &Hub{
		store:         st,
		authCfg:       authCfg,
		bus:           b,
		catalog:       catalog,
		catalogVer:    "00000000-0000-4000-8000-000000000001",
		nodes:         make(map[string]*nodeConn),
		liveClients:   make(map[string]map[*liveClient]struct{}),
		autoBenchLast: make(map[string]time.Time),
	}
}

func (h *Hub) SetCatalogVersion(ver string) {
	if strings.TrimSpace(ver) == "" {
		return
	}
	h.nodesMu.Lock()
	h.catalogVer = strings.TrimSpace(ver)
	h.nodesMu.Unlock()
}

// SetDevAllowUnverifiedHeartbeatLoaded enables accepting state:"loaded" in heartbeat
// without a prior model.ready frame. Strictly for DEV_MODE=1 && DEV_PASSTHROUGH_MESSAGES=1
// mock-node smoke runs; forbidden in production.
func (h *Hub) SetDevAllowUnverifiedHeartbeatLoaded(allow bool) {
	h.nodesMu.Lock()
	h.devAllowUnverifiedHeartbeat = allow
	h.nodesMu.Unlock()
}

func (h *Hub) allowsUnverifiedHeartbeatLoaded() bool {
	h.nodesMu.RLock()
	defer h.nodesMu.RUnlock()
	return h.devAllowUnverifiedHeartbeat
}

func (h *Hub) catalogVersion() string {
	h.nodesMu.RLock()
	defer h.nodesMu.RUnlock()
	return h.catalogVer
}

// SetCatalogManifests validates and stores the signed CatalogManifest slice served in catalog.snapshot.
func (h *Hub) SetCatalogManifests(manifests []contracts.CatalogManifest) error {
	cp := make([]contracts.CatalogManifest, len(manifests))
	seen := make(map[string]struct{}, len(manifests))
	for i, m := range manifests {
		if err := ValidateCatalogManifest(m); err != nil {
			return err
		}
		if _, dup := seen[m.Model.ID]; dup {
			return errors.New("duplicate catalog manifest model id: " + m.Model.ID)
		}
		seen[m.Model.ID] = struct{}{}
		cp[i] = m
	}
	h.nodesMu.Lock()
	h.catalogManifests = cp
	h.nodesMu.Unlock()
	return nil
}

// CatalogManifests returns a non-nil copy of the configured signed catalog manifests.
func (h *Hub) CatalogManifests() []contracts.CatalogManifest {
	h.nodesMu.RLock()
	defer h.nodesMu.RUnlock()
	out := make([]contracts.CatalogManifest, len(h.catalogManifests))
	copy(out, h.catalogManifests)
	return out
}

func (h *Hub) SetTokenizer(tok tokenizer.Tokenizer) {
	h.nodesMu.Lock()
	h.tok = tok
	h.nodesMu.Unlock()
}

func (h *Hub) tokenizer() tokenizer.Tokenizer {
	h.nodesMu.RLock()
	defer h.nodesMu.RUnlock()
	return h.tok
}

func (h *Hub) SetBenchmarkEvaluator(ev BenchmarkEvaluator) {
	h.nodesMu.Lock()
	h.benchEval = ev
	h.nodesMu.Unlock()
}

func (h *Hub) benchmarkEvaluator() BenchmarkEvaluator {
	h.nodesMu.RLock()
	defer h.nodesMu.RUnlock()
	return h.benchEval
}

func (h *Hub) maxConnAge() time.Duration {
	if h.MaxConnAge > 0 {
		return h.MaxConnAge
	}
	return 24 * time.Hour
}

func (h *Hub) ConnectedCount() int {
	h.nodesMu.RLock()
	defer h.nodesMu.RUnlock()
	return len(h.nodes)
}

func (h *Hub) SetModelPins(pins map[string]tokenizer.ModelPin) {
	h.nodesMu.Lock()
	defer h.nodesMu.Unlock()
	cp := make(map[string]tokenizer.ModelPin, len(pins))
	for k, v := range pins {
		cp[k] = v
	}
	h.modelPins = cp
}

func (h *Hub) isCatalogModel(modelID string) bool {
	if len(h.catalog) == 0 {
		return true
	}
	for _, m := range h.catalog {
		if m.ID == modelID {
			return true
		}
	}
	return false
}

func (h *Hub) IsModelVerifiedInSession(nodeID, sessionID, modelID string) bool {
	h.nodesMu.RLock()
	nc := h.nodes[nodeID]
	h.nodesMu.RUnlock()
	if nc == nil || (sessionID != "" && nc.sessionID != sessionID) {
		return false
	}
	return nc.isModelVerified(modelID)
}

func isValidNodeModelState(state string) bool {
	switch state {
	case "absent", "downloading", "on_disk", "loading", "loaded", "failed":
		return true
	default:
		return false
	}
}

func (h *Hub) sanitizeHeartbeatModels(existing []types.NodeModel, reported []types.NodeModel) []types.NodeModel {
	return h.sanitizeHeartbeatModelsForSession(nil, existing, reported)
}

func (h *Hub) sanitizeHeartbeatModelsForSession(nc *nodeConn, existing []types.NodeModel, reported []types.NodeModel) []types.NodeModel {
	byID := make(map[string]types.NodeModel, len(existing))
	for _, m := range existing {
		byID[m.ModelID] = m
	}
	sanitized := make([]types.NodeModel, 0, len(reported))
	seen := make(map[string]bool, len(reported))
	for _, m := range reported {
		if !h.isCatalogModel(m.ModelID) || seen[m.ModelID] || !isValidNodeModelState(m.State) {
			continue
		}
		seen[m.ModelID] = true
		prev, had := byID[m.ModelID]
		// Forbid transitioning or claiming "loaded" via heartbeat unless verified by model.ready in this session
		// (or explicitly opted-in for DEV_MODE=1 && DEV_PASSTHROUGH_MESSAGES=1 mock smoke runs).
		if m.State == "loaded" && (nc == nil || !nc.isModelVerified(m.ModelID)) {
			if nc != nil && h.allowsUnverifiedHeartbeatLoaded() {
				nc.markModelVerified(m.ModelID)
			} else {
				m.State = "on_disk"
			}
		}
		// Never trust heartbeat to inflate MaxSlots above server-calibrated bound or forge ActiveSlots/VerifiedCapacityBytes.
		maxSlots := 1
		if had && prev.MaxSlots > 0 {
			maxSlots = prev.MaxSlots
		}
		activeSlots := 0
		if had {
			activeSlots = prev.ActiveSlots
		}
		var vcap uint64
		if had {
			vcap = prev.VerifiedCapacityBytes
		}
		m.MaxSlots = maxSlots
		m.ActiveSlots = activeSlots
		m.VerifiedCapacityBytes = vcap
		sanitized = append(sanitized, m)
	}
	return sanitized
}

func (h *Hub) IsNodeConnected(nodeID string) bool {
	h.nodesMu.RLock()
	defer h.nodesMu.RUnlock()
	_, ok := h.nodes[nodeID]
	return ok
}

func (h *Hub) RevokeNode(nodeID string) {
	h.nodesMu.RLock()
	nc := h.nodes[nodeID]
	h.nodesMu.RUnlock()
	if nc != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = nc.sendEnvelope(ctx, "drain", nil, map[string]any{
			"deadline_at": time.Now().UTC().Add(2 * time.Second).Format(time.RFC3339),
			"reason":      "revoked",
		}, nil)
		cancel()
		nc.close(websocket.StatusCode(4001), "node revoked")
	}
}

func (h *Hub) RevokeSession(sessionID string) {
	h.liveMu.RLock()
	var targets []*liveClient
	for _, set := range h.liveClients {
		for lc := range set {
			if lc.sessionID == sessionID {
				targets = append(targets, lc)
			}
		}
	}
	h.liveMu.RUnlock()
	for _, lc := range targets {
		_ = lc.sendEnvelope(context.Background(), "error", nil, map[string]any{
			"operation_type": "live.auth",
			"attempt_id":     nil,
			"lease_id":       nil,
			"command_id":     nil,
		}, &EnvelopeError{Code: contracts.ErrCodeUnauthenticated, Message: "session revoked", Retryable: false})
		lc.close(websocket.StatusCode(4001), "session revoked")
	}
}

func (h *Hub) RevokeAccountSessions(accountID string) {
	h.liveMu.RLock()
	set := h.liveClients[accountID]
	targets := make([]*liveClient, 0, len(set))
	for lc := range set {
		targets = append(targets, lc)
	}
	h.liveMu.RUnlock()
	for _, lc := range targets {
		_ = lc.sendEnvelope(context.Background(), "error", nil, map[string]any{
			"operation_type": "live.auth",
			"attempt_id":     nil,
			"lease_id":       nil,
			"command_id":     nil,
		}, &EnvelopeError{Code: contracts.ErrCodeUnauthenticated, Message: "account sessions revoked", Retryable: false})
		lc.close(websocket.StatusCode(4001), "account sessions revoked")
	}
}

func (h *Hub) CandidateNodesForModel(modelID string) []string {
	var candidates []string
	now := h.store.Now().UTC()
	h.nodesMu.RLock()
	nodeIDs := make([]string, 0, len(h.nodes))
	for nodeID := range h.nodes {
		nodeIDs = append(nodeIDs, nodeID)
	}
	h.nodesMu.RUnlock()
	if len(nodeIDs) == 0 {
		return candidates
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	nodesMap, err := store.GetNodesByIDs(ctx, h.store, nodeIDs)
	cancel()
	if err != nil {
		return candidates
	}
	for _, nodeID := range nodeIDs {
		rec, ok := nodesMap[nodeID]
		if !ok || rec == nil || rec.RevokedAt != nil || rec.Status == "revoked" || rec.Status == "draining" || rec.Status == "quarantined" || (rec.Rank != nil && *rec.Rank == 0) {
			continue
		}
		if rec.LastSeenAt == nil || now.Sub(*rec.LastSeenAt) > 45*time.Second {
			continue
		}
		if rec.LastBenchmarkAt == nil || now.Sub(*rec.LastBenchmarkAt) > 24*time.Hour {
			continue
		}
		eligible := len(rec.Models) == 0
		for _, m := range rec.Models {
			if m.ModelID == modelID && m.State == "loaded" && m.ActiveSlots < m.MaxSlots {
				eligible = true
				break
			}
		}
		if eligible {
			candidates = append(candidates, nodeID)
		}
	}
	ranking.SortNodeIDs(candidates, nodesMap)
	return candidates
}

func (h *Hub) ModelAvailability(modelID string) string {
	if len(h.CandidateNodesForModel(modelID)) > 0 {
		return "ready"
	}
	h.nodesMu.RLock()
	nodeIDs := make([]string, 0, len(h.nodes))
	for nodeID := range h.nodes {
		nodeIDs = append(nodeIDs, nodeID)
	}
	h.nodesMu.RUnlock()
	if len(nodeIDs) == 0 {
		return "unavailable"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	nodesMap, err := store.GetNodesByIDs(ctx, h.store, nodeIDs)
	cancel()
	if err != nil {
		return "unavailable"
	}
	for _, nodeID := range nodeIDs {
		rec, ok := nodesMap[nodeID]
		if !ok || rec == nil || rec.RevokedAt != nil || rec.Status == "revoked" || rec.Status == "draining" || rec.Status == "quarantined" || (rec.Rank != nil && *rec.Rank == 0) {
			continue
		}
		for _, m := range rec.Models {
			if m.ModelID == modelID && (m.State == "loaded" || m.State == "on_disk" || m.State == "loading" || m.State == "downloading") {
				return "warming"
			}
		}
	}
	return "unavailable"
}

func (h *Hub) StartAttempt(ctx context.Context, nodeID string, req InferenceStartReq) (<-chan InferenceEvent, func(reason string), error) {
	h.nodesMu.RLock()
	nc := h.nodes[nodeID]
	h.nodesMu.RUnlock()
	if nc == nil {
		return nil, nil, errors.New("node_offline")
	}
	att := newActiveAttempt(req.RequestID, req.AttemptID, req.LeaseID)
	nc.attempts.Store(req.AttemptID, att)

	kind := req.Kind
	if kind != "shadow" {
		kind = "user"
	}
	reqID := req.RequestID
	inputTokenIDs := req.InputTokenIDs
	if inputTokenIDs == nil {
		inputTokenIDs = []int{}
	}
	stop := req.Stop
	if stop == nil {
		stop = []string{}
	}
	payload := map[string]any{
		"attempt_id":            req.AttemptID,
		"lease_id":              req.LeaseID,
		"model_id":              req.ModelID,
		"catalog_version":       h.catalogVersion(),
		"input_token_ids":       inputTokenIDs,
		"input_tokens":          req.InputTokens,
		"tokenization_verified": req.TokenizationVerified,
		"max_tokens":            req.MaxTokens,
		"parameters": map[string]any{
			"temperature": req.Temperature,
			"top_p":       req.TopP,
			"stop":        stop,
			"seed":        req.Seed,
		},
		"deadline_at": req.DeadlineAt.UTC().Format(time.RFC3339),
		"kind":        kind,
	}
	if len(req.DevMessages) > 0 {
		payload["dev_messages"] = req.DevMessages
	}
	if err := nc.sendEnvelope(ctx, "inference.start", &reqID, payload, nil); err != nil {
		nc.attempts.Delete(req.AttemptID)
		return nil, nil, err
	}
	cancelFn := func(reason string) {
		cCtx, cCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = nc.sendEnvelope(cCtx, "inference.cancel", &reqID, map[string]any{
			"attempt_id": req.AttemptID,
			"lease_id":   req.LeaseID,
			"reason":     sanitizeCancelReason(reason),
		}, nil)
		cCancel()
	}
	return att.ch, cancelFn, nil
}

type liveEventWire struct {
	EventID    string `json:"event_id"`
	Topic      string `json:"topic"`
	ResourceID string `json:"resource_id"`
	Revision   int64  `json:"revision"`
	Action     string `json:"action"`
}

func toLiveEventWire(ev store.LiveEvent) liveEventWire {
	return liveEventWire{
		EventID:    ev.EventID,
		Topic:      ev.Topic,
		ResourceID: ev.ResourceID,
		Revision:   ev.Revision,
		Action:     ev.Action,
	}
}

func liveEventFromStream(msg redis.XMessage) (store.LiveEvent, bool) {
	evID, _ := msg.Values["event_id"].(string)
	topic, _ := msg.Values["topic"].(string)
	resID, _ := msg.Values["resource_id"].(string)
	action, _ := msg.Values["action"].(string)
	revStr, _ := msg.Values["revision"].(string)
	rev, _ := strconv.ParseInt(revStr, 10, 64)
	if evID == "" || topic == "" {
		return store.LiveEvent{}, false
	}
	return store.LiveEvent{
		EventID:    evID,
		Topic:      topic,
		ResourceID: resID,
		Revision:   rev,
		Action:     action,
	}, true
}

func (h *Hub) NotifyAccount(accountID, topic, resourceID string) {
	h.liveMu.RLock()
	clients := h.liveClients[accountID]
	list := make([]*liveClient, 0, len(clients))
	for c := range clients {
		list = append(list, c)
	}
	h.liveMu.RUnlock()
	if len(list) == 0 {
		return
	}

	var matched *store.LiveEvent
	if rs, ok := h.store.(*store.RedisStore); ok && rs != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		msgs, err := rs.Client().XRevRangeN(ctx, rs.KeyPrefix()+"live:"+accountID, "+", "-", 20).Result()
		cancel()
		if err == nil {
			for _, msg := range msgs {
				ev, ok := liveEventFromStream(msg)
				if !ok || ev.Topic != topic {
					continue
				}
				if resourceID != "" && ev.ResourceID != resourceID {
					continue
				}
				matched = &ev
				break
			}
		}
	} else {
		_ = h.store.WithReadLock(func(tx *store.Tx) error {
			evs := tx.LiveEvents[accountID]
			for i := len(evs) - 1; i >= 0; i-- {
				ev := evs[i]
				if ev.Topic != topic {
					continue
				}
				if resourceID != "" && ev.ResourceID != resourceID {
					continue
				}
				matched = &ev
				break
			}
			return nil
		})
	}
	if matched == nil {
		return
	}

	wire := toLiveEventWire(*matched)
	for _, c := range list {
		if c.hasTopic(matched.Topic) {
			c.enqueueEvent(wire)
		}
	}
}

func (h *Hub) ServeNodeWS(w http.ResponseWriter, r *http.Request) {
	bearer := ""
	if ah := r.Header.Get("Authorization"); strings.HasPrefix(ah, "Bearer ") {
		bearer = strings.TrimPrefix(ah, "Bearer ")
	}
	if bearer == "" {
		http.Error(w, "missing token", http.StatusUnauthorized)
		return
	}
	claims, err := h.authCfg.VerifyNodeJWT(bearer, h.store.Now())
	if err != nil {
		http.Error(w, "invalid token", http.StatusUnauthorized)
		return
	}

	nowAuth := h.store.Now()
	ownerID, isQuarantined, err := store.ConsumeNodeJTIAndLoad(r.Context(), h.store, claims.Sub, claims.JTI, claims.SecretVersion, nowAuth)
	if err != nil {
		if isQuarantined {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		return
	}
	conn.SetReadLimit(MaxFrameBytes)

	sessionID := uuid.NewString()
	nc := &nodeConn{
		nodeID:    claims.Sub,
		ownerID:   ownerID,
		sessionID: sessionID,
		conn:      conn,
		closed:    make(chan struct{}),
	}

	// Read hello within 5s
	helloCtx, cancelHello := context.WithTimeout(r.Context(), 5*time.Second)
	mt, data, err := conn.Read(helloCtx)
	cancelHello()
	if err != nil || mt != websocket.MessageText {
		nc.close(websocket.StatusPolicyViolation, "expected hello")
		return
	}
	var env Envelope
	if err := contracts.DecodeStrictJSON(data, MaxFrameBytes, &env); err != nil || env.V != 1 || env.Type != "hello" || env.Seq != 1 || env.SessionID != nil {
		nc.close(websocket.StatusProtocolError, "invalid hello envelope")
		return
	}
	var helloPayload struct {
		NodeID           string         `json:"node_id"`
		NodeVersion      string         `json:"node_version"`
		ProtocolVersions []int          `json:"protocol_versions"`
		Hardware         types.Hardware `json:"hardware"`
		HWIDHash         string         `json:"hwid_hash"`
	}
	if err := contracts.DecodeStrictJSON(env.Payload, MaxFrameBytes, &helloPayload); err != nil || helloPayload.NodeID != claims.Sub {
		nc.close(websocket.StatusPolicyViolation, "node_id mismatch")
		return
	}
	supportsV1 := false
	for _, pv := range helloPayload.ProtocolVersions {
		if pv == 1 {
			supportsV1 = true
			break
		}
	}
	if !supportsV1 || !tokenizer.IsSHA256Hex(helloPayload.HWIDHash) {
		nc.close(websocket.StatusPolicyViolation, "unsupported protocol version or invalid hwid_hash")
		return
	}
	if nv := strings.TrimSpace(helloPayload.NodeVersion); nv == "" || len(nv) > 64 {
		nc.close(websocket.StatusPolicyViolation, "invalid node_version")
		return
	}
	if helloPayload.Hardware.ReportedFreeVRAMBytes > helloPayload.Hardware.ReportedTotalVRAMBytes {
		nc.close(websocket.StatusPolicyViolation, "invalid hardware vram bounds")
		return
	}
	nc.inSeq = 1

	now := h.store.Now()
	hwCopy := helloPayload.Hardware

	// Verify node state and send welcome BEFORE registering nc in h.nodes so Router cannot
	// dispatch inference.start ahead of the welcome frame and welcome failure leaves no ghost session.
	preNodes, _ := store.GetNodesByIDs(r.Context(), h.store, []string{nc.nodeID})
	if preRec, ok := preNodes[nc.nodeID]; ok {
		if preRec.Status == "quarantined" || preRec.RevokedAt != nil {
			nc.close(websocket.StatusPolicyViolation, "node quarantined")
			return
		}
		if preRec.HWIDHash != "" && helloPayload.HWIDHash != preRec.HWIDHash {
			nc.close(websocket.StatusPolicyViolation, "hwid_hash mismatch")
			return
		}
	}
	connDeadline := now.Add(h.maxConnAge())
	nc.connDeadline = connDeadline
	welcomePayload := map[string]any{
		"session_id":            sessionID,
		"heartbeat_interval_ms": contracts.HeartbeatIntervalMS,
		"heartbeat_timeout_ms":  contracts.HeartbeatTimeoutMS,
		"catalog_version":       h.catalogVersion(),
		"max_frame_bytes":       MaxFrameBytes,
		"connection_expires_at": connDeadline.Format(time.RFC3339),
	}
	if err := nc.sendEnvelope(r.Context(), "welcome", env.RequestID, welcomePayload, nil); err != nil {
		nc.close(websocket.StatusInternalError, "welcome failed")
		return
	}

	// Register node session, fencing any prior session, and ensure cleanup runs on every subsequent return path.
	h.nodesMu.Lock()
	old := h.nodes[nc.nodeID]
	h.nodes[nc.nodeID] = nc
	h.nodesMu.Unlock()
	if old != nil {
		old.close(websocket.StatusCode(4001), "superseded by new session")
	}
	defer func() {
		var wasCurrent bool
		h.nodesMu.Lock()
		if h.nodes[nc.nodeID] == nc {
			delete(h.nodes, nc.nodeID)
			wasCurrent = true
		}
		h.nodesMu.Unlock()
		nc.close(websocket.StatusNormalClosure, "bye")
		log.Printf("node disconnected: node_id=%s session_id=%s", nc.nodeID, sessionID)
		t := h.store.Now()
		if wasCurrent {
			_ = store.UpdateNodeHeartbeat(context.Background(), h.store, nc.nodeID, func(rec *store.NodeRecord) {
				if rec.RevokedAt == nil && rec.Status != "quarantined" {
					rec.Status = "offline"
				}
				rec.LastSeenAt = &t
			})
			_ = store.EmitLiveEvent(context.Background(), h.store, ownerID, "nodes", nc.nodeID)
			h.notifyNodeStateChange(nc.nodeID, sessionID, ownerID, "offline", nil)
			h.NotifyAccount(ownerID, "nodes", nc.nodeID)
		}
		nidLeave := nc.nodeID
		_ = events.AppendOutbox(context.Background(), h.store, h.bus, events.StreamOutboxNode, events.TopicNodeEvents, nidLeave, events.EventEnvelope{
			V:          1,
			EventID:    uuid.NewString(),
			EventType:  "node.leave",
			OccurredAt: t.UTC().Format(time.RFC3339Nano),
			ObservedAt: t.UTC().Format(time.RFC3339Nano),
			NodeID:     &nidLeave,
			Payload: map[string]any{
				"session_id": sessionID,
				"reason":     "disconnect",
			},
		})
	}()

	var currentModels []types.NodeModel
	var quarantinedDuringHello bool
	_ = store.UpdateNodeHeartbeat(context.Background(), h.store, nc.nodeID, func(rec *store.NodeRecord) {
		if rec.Status == "quarantined" || rec.RevokedAt != nil {
			quarantinedDuringHello = true
			return
		}
		rec.Status = "online"
		rec.NodeVersion = helloPayload.NodeVersion
		rec.Hardware = &hwCopy
		rec.LastSeenAt = &now
		currentModels = rec.Models
	})
	if quarantinedDuringHello {
		nc.close(websocket.StatusPolicyViolation, "node quarantined")
		return
	}
	_ = store.EmitLiveEvent(context.Background(), h.store, ownerID, "nodes", nc.nodeID)
	h.notifyNodeStateChange(nc.nodeID, sessionID, ownerID, "online", currentModels)
	h.NotifyAccount(ownerID, "nodes", nc.nodeID)
	nodeIDCopy := nc.nodeID
	_ = events.AppendOutbox(context.Background(), h.store, h.bus, events.StreamOutboxNode, events.TopicNodeEvents, nodeIDCopy, events.EventEnvelope{
		V:          1,
		EventID:    uuid.NewString(),
		EventType:  "node.join",
		OccurredAt: now.UTC().Format(time.RFC3339Nano),
		ObservedAt: now.UTC().Format(time.RFC3339Nano),
		NodeID:     &nodeIDCopy,
		Payload: map[string]any{
			"session_id": sessionID,
		},
	})
	log.Printf("node connected: node_id=%s session_id=%s", nc.nodeID, sessionID)

	for {
		remaining := connDeadline.Sub(h.store.Now())
		if remaining <= 0 {
			nc.close(websocket.StatusPolicyViolation, "connection max lifetime reached")
			return
		}
		readTimeout := 45 * time.Second
		if remaining < readTimeout {
			readTimeout = remaining
		}
		readCtx, cancelRead := context.WithTimeout(r.Context(), readTimeout)
		mt, raw, err := conn.Read(readCtx)
		cancelRead()
		if err != nil {
			if !h.store.Now().Before(connDeadline) {
				nc.close(websocket.StatusPolicyViolation, "connection max lifetime reached")
			}
			return
		}
		if !h.store.Now().Before(connDeadline) {
			nc.close(websocket.StatusPolicyViolation, "connection max lifetime reached")
			return
		}
		if mt != websocket.MessageText {
			nc.close(websocket.StatusPolicyViolation, "binary frames forbidden")
			return
		}
		var msg Envelope
		if err := contracts.DecodeStrictJSON(raw, MaxFrameBytes, &msg); err != nil || msg.V != 1 {
			nc.close(websocket.StatusProtocolError, "bad envelope")
			return
		}
		if contracts.IsLiveMessageType(msg.Type) && msg.Type != "error" {
			nc.close(websocket.StatusCode(4000), "live message forbidden on node socket")
			return
		}
		if msg.SessionID == nil || *msg.SessionID != sessionID {
			nc.close(websocket.StatusPolicyViolation, "stale session")
			return
		}
		if msg.Seq != nc.inSeq+1 {
			nc.close(websocket.StatusProtocolError, "invalid seq")
			return
		}
		nc.inSeq = msg.Seq

		h.handleNodeMessage(nc, &msg)
	}
}

func (h *Hub) handleNodeMessage(nc *nodeConn, msg *Envelope) {
	switch msg.Type {
	case "heartbeat":
		var p struct {
			ActiveLeases []string          `json:"active_leases"`
			Hardware     types.Hardware    `json:"hardware"`
			Models       []types.NodeModel `json:"models"`
		}
		if err := contracts.DecodeStrictJSON(msg.Payload, MaxFrameBytes, &p); err != nil {
			nc.close(websocket.StatusProtocolError, "bad heartbeat payload")
			return
		}
		now := h.store.Now()
		hwCopy := p.Hardware
		recStatus := "online"
		var sanitizedModels []types.NodeModel
		prevModelsLen := 0
		var benchFresh bool
		_ = store.UpdateNodeHeartbeat(context.Background(), h.store, nc.nodeID, func(rec *store.NodeRecord) {
			recStatus = rec.Status
			prevModelsLen = len(rec.Models)
			rec.LastSeenAt = &now
			rec.Hardware = &hwCopy
			sanitizedModels = h.sanitizeHeartbeatModelsForSession(nc, rec.Models, p.Models)
			rec.Models = sanitizedModels
			maxS := 0
			actS := 0
			for _, m := range sanitizedModels {
				maxS += m.MaxSlots
				actS += m.ActiveSlots
			}
			if maxS > 0 {
				rec.MaxSlots = maxS
				rec.ActiveSlots = actS
			}
			if rec.LastBenchmarkAt != nil && now.Sub(*rec.LastBenchmarkAt) <= 23*time.Hour {
				benchFresh = true
			}
		})
		if prevModelsLen == 0 && len(sanitizedModels) > 0 {
			log.Printf("node models ready: node_id=%s models=%d", nc.nodeID, len(sanitizedModels))
		}
		h.notifyNodeStateChange(nc.nodeID, nc.sessionID, nc.ownerID, recStatus, sanitizedModels)
		hbNodeID := nc.nodeID
		var latVal any
		_ = events.AppendOutbox(context.Background(), h.store, h.bus, events.StreamOutboxNode, events.TopicNodeEvents, hbNodeID, events.EventEnvelope{
			V:          1,
			EventID:    uuid.NewString(),
			EventType:  "node.heartbeat",
			OccurredAt: now.UTC().Format(time.RFC3339Nano),
			ObservedAt: now.UTC().Format(time.RFC3339Nano),
			NodeID:     &hbNodeID,
			Payload: map[string]any{
				"session_id":   nc.sessionID,
				"latency_ms":   latVal,
				"model_states": sanitizedModels,
			},
		})
		wCtx, wCancel := context.WithTimeout(context.Background(), 5*time.Second)
		sessionExp := nc.connDeadline
		if sessionExp.IsZero() {
			sessionExp = now.Add(h.maxConnAge())
		}
		_ = nc.sendEnvelope(wCtx, "heartbeat.ack", msg.RequestID, map[string]any{
			"server_time":        now.Format(time.RFC3339),
			"session_expires_at": sessionExp.Format(time.RFC3339),
		}, nil)
		wCancel()
		if !benchFresh && recStatus != "quarantined" && recStatus != "revoked" && recStatus != "draining" {
			for _, m := range sanitizedModels {
				if m.State == "loaded" {
					h.maybeAutoBenchmark(nc.nodeID, m.ModelID)
					break
				}
			}
		}

	case "catalog.get":
		manifests := h.CatalogManifests()
		wCtx, wCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = nc.sendEnvelope(wCtx, "catalog.snapshot", msg.RequestID, contracts.WsCatalogSnapshotPayload{
			Version: h.catalogVersion(),
			Models:  manifests,
		}, nil)
		wCancel()

	case "inference.accepted":
		var p struct {
			AttemptID string `json:"attempt_id"`
			LeaseID   string `json:"lease_id"`
		}
		if err := contracts.DecodeStrictJSON(msg.Payload, MaxFrameBytes, &p); err != nil {
			nc.close(websocket.StatusProtocolError, "invalid inference.accepted payload")
			return
		}
		if v, ok := nc.attempts.Load(p.AttemptID); ok {
			att := v.(*activeAttempt)
			if p.LeaseID == "" || p.LeaseID != att.leaseID {
				nc.attempts.Delete(p.AttemptID)
				att.finish(InferenceEvent{Kind: "error", ErrCode: "protocol_error", ErrMsg: "lease_id mismatch on inference.accepted"})
				h.CancelLease(nc.nodeID, p.AttemptID, att.leaseID, "client_cancelled")
				return
			}
			if !att.markAccepted() {
				// Ignore duplicate inference.accepted so malicious nodes cannot reset first-token deadlines.
				return
			}
			att.send(InferenceEvent{Kind: "accepted"})
		}

	case "inference.delta":
		var p struct {
			AttemptID  string `json:"attempt_id"`
			LeaseID    string `json:"lease_id"`
			ChunkIndex int    `json:"chunk_index"`
			Text       string `json:"text"`
		}
		if err := contracts.DecodeStrictJSON(msg.Payload, MaxFrameBytes, &p); err != nil {
			nc.close(websocket.StatusProtocolError, "invalid inference.delta payload")
			return
		}
		if v, ok := nc.attempts.Load(p.AttemptID); ok {
			att := v.(*activeAttempt)
			if !att.validateAndAdvanceChunk(p.LeaseID, p.ChunkIndex) {
				nc.attempts.Delete(p.AttemptID)
				att.finish(InferenceEvent{Kind: "error", ErrCode: "protocol_error", ErrMsg: "invalid lease_id or non-monotonic chunk_index"})
				h.CancelLease(nc.nodeID, p.AttemptID, att.leaseID, "client_cancelled")
				return
			}
			if !att.send(InferenceEvent{Kind: "delta", ChunkIndex: p.ChunkIndex, Text: p.Text}) {
				nc.attempts.Delete(p.AttemptID)
				att.finish(InferenceEvent{Kind: "error", ErrCode: "backpressure_timeout", ErrMsg: "stream consumer backpressure timeout"})
				h.CancelLease(nc.nodeID, p.AttemptID, att.leaseID, "client_cancelled")
			}
		}

	case "inference.complete":
		var p struct {
			AttemptID           string `json:"attempt_id"`
			LeaseID             string `json:"lease_id"`
			LastChunkIndex      *int   `json:"last_chunk_index"`
			FinishReason        string `json:"finish_reason"`
			ClaimedInputTokens  int    `json:"claimed_input_tokens"`
			ClaimedOutputTokens int    `json:"claimed_output_tokens"`
		}
		if err := contracts.DecodeStrictJSON(msg.Payload, MaxFrameBytes, &p); err != nil {
			nc.close(websocket.StatusProtocolError, "invalid inference.complete payload")
			return
		}
		if v, ok := nc.attempts.Load(p.AttemptID); ok {
			att := v.(*activeAttempt)
			if !att.matchesLeaseAndLastChunk(p.LeaseID, p.LastChunkIndex) {
				nc.attempts.Delete(p.AttemptID)
				att.finish(InferenceEvent{Kind: "error", ErrCode: "protocol_error", ErrMsg: "lease_id or last_chunk_index mismatch on inference.complete"})
				h.CancelLease(nc.nodeID, p.AttemptID, att.leaseID, "client_cancelled")
				return
			}
			nc.attempts.Delete(p.AttemptID)
			att.finish(InferenceEvent{
				Kind:                "complete",
				FinishReason:        p.FinishReason,
				ClaimedInputTokens:  p.ClaimedInputTokens,
				ClaimedOutputTokens: p.ClaimedOutputTokens,
			})
		}

	case "inference.cancelled":
		var p struct {
			AttemptID string `json:"attempt_id"`
			LeaseID   string `json:"lease_id"`
		}
		if err := contracts.DecodeStrictJSON(msg.Payload, MaxFrameBytes, &p); err != nil {
			nc.close(websocket.StatusProtocolError, "invalid inference.cancelled payload")
			return
		}
		if v, ok := nc.attempts.Load(p.AttemptID); ok {
			att := v.(*activeAttempt)
			if p.LeaseID == "" || p.LeaseID != att.leaseID {
				nc.attempts.Delete(p.AttemptID)
				att.finish(InferenceEvent{Kind: "error", ErrCode: "protocol_error", ErrMsg: "lease_id mismatch on inference.cancelled"})
				return
			}
			nc.attempts.Delete(p.AttemptID)
			att.finish(InferenceEvent{Kind: "cancelled"})
		}

	case "error":
		var p struct {
			OperationType string  `json:"operation_type"`
			AttemptID     *string `json:"attempt_id"`
			LeaseID       *string `json:"lease_id"`
			CommandID     *string `json:"command_id"`
		}
		if err := contracts.DecodeStrictJSON(msg.Payload, MaxFrameBytes, &p); err == nil && p.AttemptID != nil {
			if v, ok := nc.attempts.Load(*p.AttemptID); ok {
				att := v.(*activeAttempt)
				if p.LeaseID == nil || *p.LeaseID == "" || *p.LeaseID != att.leaseID {
					nc.attempts.Delete(*p.AttemptID)
					att.finish(InferenceEvent{Kind: "error", ErrCode: "protocol_error", ErrMsg: "lease_id mismatch on error frame"})
					h.CancelLease(nc.nodeID, *p.AttemptID, att.leaseID, "client_cancelled")
					return
				}
				nc.attempts.Delete(*p.AttemptID)
				code, message := "node_failed", "node error"
				if msg.Error != nil {
					code = msg.Error.Code
					message = msg.Error.Message
				}
				att.finish(InferenceEvent{Kind: "error", ErrCode: code, ErrMsg: message})
			}
		}
		h.resolveControlRPC(nc, msg)

	case "goodbye":
		nc.close(websocket.StatusNormalClosure, "goodbye")

	default:
		_ = h.handleControlMessage(nc, msg)
	}
}

// escapeOriginPattern escapes glob metacharacters so literal hosts like IPv6 [::1]:8443 match accurately.
func escapeOriginPattern(host string) string {
	var b strings.Builder
	b.Grow(len(host) + 4)
	for i := 0; i < len(host); i++ {
		switch host[i] {
		case '\\', '*', '?', '[', ']':
			b.WriteByte('\\')
		}
		b.WriteByte(host[i])
	}
	return b.String()
}

func (nc *nodeConn) pruneStaleBenchmarks(now time.Time, maxAge time.Duration) {
	if nc == nil || maxAge <= 0 {
		return
	}
	nc.benchmarks.Range(func(k, v any) bool {
		if b, ok := v.(*activeBenchmark); ok && b != nil && now.Sub(b.startedAt) > maxAge {
			nc.benchmarks.Delete(k)
		}
		return true
	})
}

// ServeLiveWS fails closed when called without an authenticated dashboard session.
func (h *Hub) ServeLiveWS(w http.ResponseWriter, r *http.Request) {
	http.Error(w, "authentication required", http.StatusUnauthorized)
}

// ServeLiveWSWithSession implements C4 Dashboard Live WebSocket on /api/live
// bound to a validated dashboard session and Origin host.
func (h *Hub) ServeLiveWSWithSession(w http.ResponseWriter, r *http.Request, expectedSessionID, expectedAccountID, originHost string) {
	if r.URL.Query().Has("token") || r.URL.Query().Has("ticket") || r.URL.Query().Has("auth") {
		http.Error(w, "query token authentication is forbidden; use live.auth ticket", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(expectedSessionID) == "" || strings.TrimSpace(expectedAccountID) == "" {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}
	if strings.TrimSpace(originHost) == "" {
		http.Error(w, "forbidden origin", http.StatusForbidden)
		return
	}
	h.liveMu.RLock()
	atCap := len(h.liveClients[expectedAccountID]) >= MaxLiveConnsPerAccount
	h.liveMu.RUnlock()
	if atCap {
		http.Error(w, "too many live connections", http.StatusTooManyRequests)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		CompressionMode: websocket.CompressionDisabled,
		OriginPatterns:  []string{escapeOriginPattern(originHost)},
	})
	if err != nil {
		return
	}
	conn.SetReadLimit(MaxFrameBytes)

	lc := &liveClient{
		conn:     conn,
		topics:   make(map[string]bool),
		notifyCh: make(chan liveEventWire, liveNotifyBufferSize),
		done:     make(chan struct{}),
	}

	// C4: wait up to 5s for the first live.auth frame carrying a valid 30s single-use ticket.
	authCtx, cancelAuth := context.WithTimeout(r.Context(), 5*time.Second)
	mt, rawAuth, err := conn.Read(authCtx)
	cancelAuth()
	if err != nil || mt != websocket.MessageText {
		_ = lc.sendEnvelope(context.Background(), "error", nil, map[string]any{
			"operation_type": "live.auth",
			"attempt_id":     nil,
			"lease_id":       nil,
			"command_id":     nil,
		}, &EnvelopeError{Code: contracts.ErrCodeUnauthenticated, Message: "expected live.auth text frame", Retryable: false})
		lc.close(websocket.StatusCode(4001), "expected live.auth")
		return
	}
	var authEnv Envelope
	if err := contracts.DecodeStrictJSON(rawAuth, MaxFrameBytes, &authEnv); err != nil || authEnv.V != 1 || authEnv.Type != "live.auth" || authEnv.Seq != 1 || authEnv.SessionID != nil {
		_ = lc.sendEnvelope(context.Background(), "error", nil, map[string]any{
			"operation_type": "live.auth",
			"attempt_id":     nil,
			"lease_id":       nil,
			"command_id":     nil,
		}, &EnvelopeError{Code: contracts.ErrCodeUnauthenticated, Message: "invalid live.auth frame", Retryable: false})
		lc.close(websocket.StatusCode(4001), "invalid live.auth")
		return
	}
	var authPayload struct {
		Ticket string `json:"ticket"`
	}
	if err := contracts.DecodeStrictJSON(authEnv.Payload, MaxFrameBytes, &authPayload); err != nil || strings.TrimSpace(authPayload.Ticket) == "" {
		_ = lc.sendEnvelope(context.Background(), "error", authEnv.RequestID, map[string]any{
			"operation_type": "live.auth",
			"attempt_id":     nil,
			"lease_id":       nil,
			"command_id":     nil,
		}, &EnvelopeError{Code: contracts.ErrCodeUnauthenticated, Message: "ticket required", Retryable: false})
		lc.close(websocket.StatusCode(4001), "missing ticket")
		return
	}

	now := h.store.Now()
	th := auth.SHA256Hex(authPayload.Ticket)
	var sessionID, accountID string
	err = h.store.WithLock(func(tx *store.Tx) error {
		for k, v := range tx.LiveTickets {
			if v.Used || now.After(v.ExpiresAt) {
				delete(tx.LiveTickets, k)
			}
		}
		tk, ok := tx.LiveTickets[th]
		if !ok || tk.Used || now.After(tk.ExpiresAt) || tk.SessionID != expectedSessionID || tk.AccountID != expectedAccountID {
			return errors.New("invalid or expired live ticket")
		}
		var sesActive bool
		for _, ses := range tx.Sessions {
			if ses.ID == tk.SessionID && ses.AccountID == tk.AccountID && !now.After(ses.ExpiresAt) && !now.After(ses.AbsExpiry) {
				sesActive = true
				break
			}
		}
		if !sesActive {
			return errors.New("session expired")
		}
		tk.Used = true
		sessionID = tk.SessionID
		accountID = tk.AccountID
		return nil
	})
	if err != nil {
		_ = lc.sendEnvelope(context.Background(), "error", authEnv.RequestID, map[string]any{
			"operation_type": "live.auth",
			"attempt_id":     nil,
			"lease_id":       nil,
			"command_id":     nil,
		}, &EnvelopeError{Code: contracts.ErrCodeUnauthenticated, Message: err.Error(), Retryable: false})
		lc.close(websocket.StatusCode(4001), "invalid ticket")
		return
	}

	lc.sessionID = sessionID
	lc.accountID = accountID

	if err := lc.sendEnvelope(r.Context(), "live.ready", authEnv.RequestID, map[string]any{
		"session_id":            sessionID,
		"account_id":            accountID,
		"heartbeat_interval_ms": contracts.HeartbeatIntervalMS,
	}, nil); err != nil {
		lc.close(websocket.StatusInternalError, "live.ready failed")
		return
	}

	h.liveMu.Lock()
	if len(h.liveClients[accountID]) >= MaxLiveConnsPerAccount {
		h.liveMu.Unlock()
		_ = lc.sendEnvelope(context.Background(), "error", authEnv.RequestID, map[string]any{
			"operation_type": "live.auth",
			"attempt_id":     nil,
			"lease_id":       nil,
			"command_id":     nil,
		}, &EnvelopeError{Code: contracts.ErrCodeRateLimited, Message: "too many live connections for account", Retryable: true})
		lc.close(websocket.StatusCode(4008), "too many live connections")
		return
	}
	if h.liveClients[accountID] == nil {
		h.liveClients[accountID] = make(map[*liveClient]struct{})
	}
	h.liveClients[accountID][lc] = struct{}{}
	h.liveMu.Unlock()
	go lc.runNotifier(r.Context())

	defer func() {
		h.liveMu.Lock()
		if set := h.liveClients[accountID]; set != nil {
			delete(set, lc)
			if len(set) == 0 {
				delete(h.liveClients, accountID)
			}
		}
		h.liveMu.Unlock()
		lc.close(websocket.StatusNormalClosure, "closed")
	}()

	connDeadline := now.Add(h.maxConnAge())
	var inSeq uint32 = authEnv.Seq
	for {
		remaining := connDeadline.Sub(h.store.Now())
		if remaining <= 0 {
			lc.close(websocket.StatusPolicyViolation, "connection max lifetime reached")
			return
		}
		readTimeout := 45 * time.Second
		if remaining < readTimeout {
			readTimeout = remaining
		}
		ctx, cancel := context.WithTimeout(r.Context(), readTimeout)
		mt, raw, err := conn.Read(ctx)
		cancel()
		if err != nil {
			return
		}
		if !h.store.Now().Before(connDeadline) {
			lc.close(websocket.StatusPolicyViolation, "connection max lifetime reached")
			return
		}
		if mt != websocket.MessageText {
			lc.close(websocket.StatusCode(4000), "binary frames forbidden")
			return
		}
		var msg Envelope
		if err := contracts.DecodeStrictJSON(raw, MaxFrameBytes, &msg); err != nil || msg.V != 1 {
			lc.close(websocket.StatusCode(4000), "bad envelope")
			return
		}
		if !contracts.IsLiveMessageType(msg.Type) {
			lc.close(websocket.StatusCode(4000), "forbidden message type on live socket")
			return
		}
		if msg.SessionID == nil || *msg.SessionID != sessionID {
			lc.close(websocket.StatusCode(4000), "stale or missing session_id")
			return
		}
		if msg.Seq != inSeq+1 {
			lc.close(websocket.StatusCode(4000), "non-sequential seq")
			return
		}
		inSeq = msg.Seq

		switch msg.Type {
		case "live.ping":
			_ = lc.sendEnvelope(r.Context(), "live.pong", msg.RequestID, map[string]any{
				"time": h.store.Now().UTC().Format(time.RFC3339),
			}, nil)
		case "live.pong":
			// heartbeat acknowledged
		case "live.subscribe":
			var p struct {
				Topics      []string `json:"topics"`
				LastEventID *string  `json:"last_event_id"`
			}
			if err := contracts.DecodeStrictJSON(msg.Payload, MaxFrameBytes, &p); err != nil {
				lc.close(websocket.StatusCode(4000), "bad live.subscribe payload")
				return
			}
			validTopics := len(p.Topics) > 0
			seenTopics := make(map[string]struct{}, len(p.Topics))
			for _, t := range p.Topics {
				if t != "nodes" && t != "usage" && t != "billing" {
					validTopics = false
					break
				}
				if _, dup := seenTopics[t]; dup {
					validTopics = false
					break
				}
				seenTopics[t] = struct{}{}
			}
			if !validTopics {
				_ = lc.sendEnvelope(r.Context(), "error", msg.RequestID, map[string]any{
					"operation_type": "live.subscribe",
					"attempt_id":     nil,
					"lease_id":       nil,
					"command_id":     nil,
				}, &EnvelopeError{Code: "invalid_message", Message: "topics must be non-empty unique values in [nodes, usage, billing]", Retryable: false})
				continue
			}
			if p.LastEventID != nil && *p.LastEventID != "" {
				var replay []store.LiveEvent
				found := false
				if rs, ok := h.store.(*store.RedisStore); ok && rs != nil {
					msgs, err := rs.Client().XRevRangeN(r.Context(), rs.KeyPrefix()+"live:"+accountID, "+", "-", maxLiveReplayCount).Result()
					if err == nil && len(msgs) > 0 {
						for i := len(msgs) - 1; i >= 0; i-- {
							ev, valid := liveEventFromStream(msgs[i])
							if !valid || ev.EventID != *p.LastEventID {
								continue
							}
							found = true
							for j := i - 1; j >= 0; j-- {
								nextEv, validNext := liveEventFromStream(msgs[j])
								_, wantTopic := seenTopics[nextEv.Topic]
								if validNext && wantTopic {
									replay = append(replay, nextEv)
								}
							}
							break
						}
					}
				} else {
					_ = h.store.WithReadLock(func(tx *store.Tx) error {
						evs := tx.LiveEvents[accountID]
						for i, ev := range evs {
							if ev.EventID == *p.LastEventID {
								found = true
								for _, nextEv := range evs[i+1:] {
									if _, wantTopic := seenTopics[nextEv.Topic]; wantTopic {
										replay = append(replay, nextEv)
									}
								}
								break
							}
						}
						return nil
					})
				}
				if !found {
					_ = lc.sendEnvelope(r.Context(), "live.resync", nil, map[string]any{
						"reason": "cursor_expired",
					}, nil)
				} else {
					for _, ev := range replay {
						_ = lc.sendEnvelope(r.Context(), "live.event", nil, toLiveEventWire(ev), nil)
					}
				}
			}
			lc.setTopics(p.Topics)
		default:
			lc.close(websocket.StatusCode(4000), "unexpected message type from client")
			return
		}
	}
}
