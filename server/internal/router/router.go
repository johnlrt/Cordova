package router

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/johnlrt/deliciouscow/server/internal/storage/redis/lua"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/types"
	"github.com/johnlrt/deliciouscow/server/internal/ws"
	"github.com/redis/go-redis/v9"
)

var (
	ErrModelWarming    = errors.New("model_warming")
	ErrNoCapacity      = errors.New("no_capacity")
	ErrSlotUnavailable = errors.New("slot_unavailable")
)

type RouteRequest struct {
	ModelID       string
	RequestID     string
	AttemptID     string
	LeaseID       string
	LeaseTTL      time.Duration
	ExcludeNodes  map[string]bool
	ExcludeOwners map[string]bool
}

type ClaimedRoute struct {
	NodeID         string
	OwnerAccountID string
	SessionID      string
	LeaseID        string
	Tier           int
}

type ReapedLease struct {
	LeaseID   string
	NodeID    string
	ModelID   string
	RequestID string
	AttemptID string
	Kind      string
}

type LeaseStore interface {
	SyncNodeSession(ctx context.Context, nodeID, sessionID, ownerID, status string, rank int, p50MS int64, models []types.NodeModel, ttl time.Duration) error
	MarkNodeOffline(ctx context.Context, nodeID, sessionID string) error
	ClaimInferenceLease(ctx context.Context, nodeID, sessionID, modelID, leaseID, requestID, attemptID string, ttl time.Duration) error
	ClaimLoadLease(ctx context.Context, nodeID, sessionID, modelID, leaseID, requestID, attemptID string, ttl time.Duration) error
	ConvertLoadToInference(ctx context.Context, nodeID, sessionID, modelID, loadLeaseID, infLeaseID, requestID, attemptID string, maxSlots int, ttl time.Duration) error
	ReleaseLease(ctx context.Context, leaseID, restoreState string) (bool, error)
	ReapExpired(ctx context.Context, limit int) ([]ReapedLease, error)
}

// ---------- MemoryLeaseStore ----------

type memSession struct {
	sessionID string
	status    string
	ownerID   string
	rank      int
	p50MS     int64
}

type memModel struct {
	state          string
	activeSlots    int
	maxSlots       int
	loadingLeaseID string
}

type memLease struct {
	leaseID   string
	nodeID    string
	sessionID string
	modelID   string
	requestID string
	attemptID string
	kind      string // "inference" | "load"
	state     string // "active" | "released" | "expired"
	expiresAt time.Time
}

type MemoryLeaseStore struct {
	mu       sync.Mutex
	clock    func() time.Time
	sessions map[string]*memSession
	models   map[string]map[string]*memModel // nodeID -> modelID -> state
	leases   map[string]*memLease
}

func NewMemoryLeaseStore(clock func() time.Time) *MemoryLeaseStore {
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	return &MemoryLeaseStore{
		clock:    clock,
		sessions: make(map[string]*memSession),
		models:   make(map[string]map[string]*memModel),
		leases:   make(map[string]*memLease),
	}
}

func (m *MemoryLeaseStore) SyncNodeSession(_ context.Context, nodeID, sessionID, ownerID, status string, rank int, p50MS int64, models []types.NodeModel, _ time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if status == "" {
		status = "online"
	}
	m.sessions[nodeID] = &memSession{
		sessionID: sessionID,
		status:    status,
		ownerID:   ownerID,
		rank:      rank,
		p50MS:     p50MS,
	}
	nm := m.models[nodeID]
	if nm == nil {
		nm = make(map[string]*memModel)
		m.models[nodeID] = nm
	}
	for _, rm := range models {
		cur, exists := nm[rm.ModelID]
		if !exists {
			nm[rm.ModelID] = &memModel{
				state:    rm.State,
				maxSlots: rm.MaxSlots,
			}
			continue
		}
		if cur.loadingLeaseID != "" && rm.State != "loaded" && rm.State != "failed" {
			continue
		}
		if rm.State != "loaded" {
			cur.activeSlots = 0
		}
		cur.state = rm.State
		cur.maxSlots = rm.MaxSlots
	}
	return nil
}

func (m *MemoryLeaseStore) MarkNodeOffline(_ context.Context, nodeID, sessionID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	sess, ok := m.sessions[nodeID]
	if !ok {
		return nil
	}
	if sessionID != "" && sess.sessionID != "" && sess.sessionID != sessionID {
		return nil
	}
	sess.status = "offline"
	for _, l := range m.leases {
		if l.nodeID == nodeID && l.state == "active" && (sessionID == "" || l.sessionID == sessionID) {
			l.state = "expired"
			m.restoreLeaseSlotLocked(l, "on_disk")
		}
	}
	return nil
}

func (m *MemoryLeaseStore) restoreLeaseSlotLocked(l *memLease, restoreState string) {
	nm := m.models[l.nodeID]
	if nm == nil {
		return
	}
	mod := nm[l.modelID]
	if mod == nil {
		return
	}
	switch l.kind {
	case "inference":
		if mod.activeSlots > 0 {
			mod.activeSlots--
		}
	case "load":
		if mod.loadingLeaseID == l.leaseID {
			if restoreState == "" {
				restoreState = "on_disk"
			}
			mod.state = restoreState
			mod.loadingLeaseID = ""
		}
	}
}

func isUnavailableStatus(status string) bool {
	switch status {
	case "offline", "draining", "quarantined", "revoked":
		return true
	default:
		return false
	}
}

func (m *MemoryLeaseStore) ClaimInferenceLease(_ context.Context, nodeID, sessionID, modelID, leaseID, requestID, attemptID string, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.leases[leaseID]; exists {
		return fmt.Errorf("%w: lease_exists", ErrSlotUnavailable)
	}
	sess := m.sessions[nodeID]
	if sess == nil || sess.sessionID != sessionID {
		return fmt.Errorf("%w: session_stale", ErrSlotUnavailable)
	}
	if isUnavailableStatus(sess.status) {
		return fmt.Errorf("%w: node_unavailable", ErrSlotUnavailable)
	}
	var mod *memModel
	if nm := m.models[nodeID]; nm != nil {
		mod = nm[modelID]
	}
	if mod == nil || mod.state != "loaded" {
		return fmt.Errorf("%w: model_not_loaded", ErrSlotUnavailable)
	}
	if mod.maxSlots <= 0 || mod.activeSlots >= mod.maxSlots {
		return fmt.Errorf("%w: no_spare_slot", ErrSlotUnavailable)
	}
	mod.activeSlots++
	if ttl <= 0 {
		ttl = 120 * time.Second
	}
	m.leases[leaseID] = &memLease{
		leaseID:   leaseID,
		nodeID:    nodeID,
		sessionID: sessionID,
		modelID:   modelID,
		requestID: requestID,
		attemptID: attemptID,
		kind:      "inference",
		state:     "active",
		expiresAt: m.clock().Add(ttl),
	}
	return nil
}

func (m *MemoryLeaseStore) ClaimLoadLease(_ context.Context, nodeID, sessionID, modelID, leaseID, requestID, attemptID string, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.leases[leaseID]; exists {
		return fmt.Errorf("%w: lease_exists", ErrSlotUnavailable)
	}
	sess := m.sessions[nodeID]
	if sess == nil || sess.sessionID != sessionID {
		return fmt.Errorf("%w: session_stale", ErrSlotUnavailable)
	}
	if isUnavailableStatus(sess.status) {
		return fmt.Errorf("%w: node_unavailable", ErrSlotUnavailable)
	}
	var mod *memModel
	if nm := m.models[nodeID]; nm != nil {
		mod = nm[modelID]
	}
	if mod == nil || mod.state != "on_disk" {
		return fmt.Errorf("%w: model_not_on_disk", ErrSlotUnavailable)
	}
	if mod.loadingLeaseID != "" {
		return fmt.Errorf("%w: load_in_progress", ErrSlotUnavailable)
	}
	mod.state = "loading"
	mod.loadingLeaseID = leaseID
	if ttl <= 0 {
		ttl = 15 * time.Second
	}
	m.leases[leaseID] = &memLease{
		leaseID:   leaseID,
		nodeID:    nodeID,
		sessionID: sessionID,
		modelID:   modelID,
		requestID: requestID,
		attemptID: attemptID,
		kind:      "load",
		state:     "active",
		expiresAt: m.clock().Add(ttl),
	}
	return nil
}

func (m *MemoryLeaseStore) ConvertLoadToInference(_ context.Context, nodeID, sessionID, modelID, loadLeaseID, infLeaseID, requestID, attemptID string, maxSlots int, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.leases[infLeaseID]; exists {
		return fmt.Errorf("%w: lease_exists", ErrSlotUnavailable)
	}
	sess := m.sessions[nodeID]
	if sess == nil || sess.sessionID != sessionID {
		return fmt.Errorf("%w: session_stale", ErrSlotUnavailable)
	}
	if isUnavailableStatus(sess.status) {
		return fmt.Errorf("%w: node_unavailable", ErrSlotUnavailable)
	}
	ll := m.leases[loadLeaseID]
	var mod *memModel
	if nm := m.models[nodeID]; nm != nil {
		mod = nm[modelID]
	}
	if ll == nil || ll.state != "active" || ll.kind != "load" || ll.nodeID != nodeID || ll.modelID != modelID || mod == nil || mod.loadingLeaseID != loadLeaseID {
		return fmt.Errorf("%w: load_lease_invalid", ErrSlotUnavailable)
	}
	ms := maxSlots
	if ms <= 0 {
		ms = mod.maxSlots
		if ms <= 0 {
			ms = 1
		}
	}
	if mod.activeSlots >= ms {
		return fmt.Errorf("%w: no_spare_slot", ErrSlotUnavailable)
	}
	ll.state = "released"
	mod.state = "loaded"
	mod.loadingLeaseID = ""
	mod.maxSlots = ms
	mod.activeSlots++
	if ttl <= 0 {
		ttl = 120 * time.Second
	}
	m.leases[infLeaseID] = &memLease{
		leaseID:   infLeaseID,
		nodeID:    nodeID,
		sessionID: sessionID,
		modelID:   modelID,
		requestID: requestID,
		attemptID: attemptID,
		kind:      "inference",
		state:     "active",
		expiresAt: m.clock().Add(ttl),
	}
	return nil
}

func (m *MemoryLeaseStore) ReleaseLease(_ context.Context, leaseID, restoreState string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.leases[leaseID]
	if !ok || l.state != "active" {
		return false, nil
	}
	l.state = "released"
	m.restoreLeaseSlotLocked(l, restoreState)
	return true, nil
}

func (m *MemoryLeaseStore) ReapExpired(_ context.Context, limit int) ([]ReapedLease, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if limit <= 0 {
		limit = 100
	}
	now := m.clock()
	var out []ReapedLease
	for id, l := range m.leases {
		if l.state != "active" && !l.expiresAt.After(now.Add(-1*time.Minute)) {
			delete(m.leases, id)
			continue
		}
		if len(out) >= limit {
			continue
		}
		if l.state == "active" && !l.expiresAt.After(now) {
			l.state = "expired"
			m.restoreLeaseSlotLocked(l, "on_disk")
			out = append(out, ReapedLease{
				LeaseID:   l.leaseID,
				NodeID:    l.nodeID,
				ModelID:   l.modelID,
				RequestID: l.requestID,
				AttemptID: l.attemptID,
				Kind:      l.kind,
			})
		}
	}
	return out, nil
}

// ---------- RedisLeaseStore ----------

type RedisLeaseStore struct {
	client *redis.Client
	prefix string
	clock  func() time.Time
}

func NewRedisLeaseStore(rs *store.RedisStore) *RedisLeaseStore {
	return &RedisLeaseStore{
		client: rs.Client(),
		prefix: rs.KeyPrefix(),
		clock:  rs.Now,
	}
}

func (r *RedisLeaseStore) SyncNodeSession(ctx context.Context, nodeID, sessionID, ownerID, status string, rank int, p50MS int64, models []types.NodeModel, ttl time.Duration) error {
	if status == "" {
		status = "online"
	}
	nowMS := r.clock().UnixMilli()
	expMS := int64(0)
	if ttl > 0 {
		expMS = r.clock().Add(ttl).UnixMilli()
	}
	sessKey := r.prefix + "node-session:" + nodeID
	if err := r.client.HSet(ctx, sessKey,
		"session_id", sessionID,
		"status", status,
		"owner_id", ownerID,
		"rank", rank,
		"p50_ms", p50MS,
		"expires_at_ms", expMS,
		"updated_at_ms", nowMS,
	).Err(); err != nil {
		return err
	}
	if ttl > 0 {
		_ = r.client.PExpire(ctx, sessKey, ttl).Err()
	}
	for _, m := range models {
		nmKey := r.prefix + "node-model:" + nodeID + ":" + m.ModelID
		if err := lua.SyncNodeModelScript.Run(ctx, r.client, []string{nmKey}, m.State, m.MaxSlots, nowMS).Err(); err != nil {
			return err
		}
	}
	return nil
}

func (r *RedisLeaseStore) MarkNodeOffline(ctx context.Context, nodeID, sessionID string) error {
	nowMS := r.clock().UnixMilli()
	return lua.MarkNodeOfflineScript.Run(ctx, r.client, []string{
		r.prefix + "node-session:" + nodeID,
		r.prefix + "node-leases:" + nodeID,
		r.prefix + "leases:due",
	}, sessionID, r.prefix, nowMS).Err()
}

func (r *RedisLeaseStore) ClaimInferenceLease(ctx context.Context, nodeID, sessionID, modelID, leaseID, requestID, attemptID string, ttl time.Duration) error {
	if ttl <= 0 {
		ttl = 120 * time.Second
	}
	now := r.clock()
	res, err := lua.ClaimInferenceLeaseScript.Run(ctx, r.client, []string{
		r.prefix + "node-session:" + nodeID,
		r.prefix + "node-model:" + nodeID + ":" + modelID,
		r.prefix + "lease:" + leaseID,
		r.prefix + "node-leases:" + nodeID,
		r.prefix + "leases:due",
	}, sessionID, leaseID, nodeID, modelID, requestID, attemptID, now.UnixMilli(), now.Add(ttl).UnixMilli()).Text()
	if err != nil {
		return err
	}
	if res != "OK" {
		return fmt.Errorf("%w: %s", ErrSlotUnavailable, strings.ToLower(res))
	}
	return nil
}

func (r *RedisLeaseStore) ClaimLoadLease(ctx context.Context, nodeID, sessionID, modelID, leaseID, requestID, attemptID string, ttl time.Duration) error {
	if ttl <= 0 {
		ttl = 15 * time.Second
	}
	now := r.clock()
	res, err := lua.ClaimLoadLeaseScript.Run(ctx, r.client, []string{
		r.prefix + "node-session:" + nodeID,
		r.prefix + "node-model:" + nodeID + ":" + modelID,
		r.prefix + "lease:" + leaseID,
		r.prefix + "node-leases:" + nodeID,
		r.prefix + "leases:due",
	}, sessionID, leaseID, nodeID, modelID, requestID, attemptID, now.UnixMilli(), now.Add(ttl).UnixMilli()).Text()
	if err != nil {
		return err
	}
	if res != "OK" {
		return fmt.Errorf("%w: %s", ErrSlotUnavailable, strings.ToLower(res))
	}
	return nil
}

func (r *RedisLeaseStore) ConvertLoadToInference(ctx context.Context, nodeID, sessionID, modelID, loadLeaseID, infLeaseID, requestID, attemptID string, maxSlots int, ttl time.Duration) error {
	if ttl <= 0 {
		ttl = 120 * time.Second
	}
	now := r.clock()
	res, err := lua.ConvertLoadToInferenceLeaseScript.Run(ctx, r.client, []string{
		r.prefix + "node-session:" + nodeID,
		r.prefix + "node-model:" + nodeID + ":" + modelID,
		r.prefix + "lease:" + loadLeaseID,
		r.prefix + "lease:" + infLeaseID,
		r.prefix + "node-leases:" + nodeID,
		r.prefix + "leases:due",
	}, sessionID, loadLeaseID, infLeaseID, nodeID, modelID, requestID, attemptID, maxSlots, now.UnixMilli(), now.Add(ttl).UnixMilli()).Text()
	if err != nil {
		return err
	}
	if res != "OK" {
		return fmt.Errorf("%w: %s", ErrSlotUnavailable, strings.ToLower(res))
	}
	return nil
}

func (r *RedisLeaseStore) ReleaseLease(ctx context.Context, leaseID, restoreState string) (bool, error) {
	nowMS := r.clock().UnixMilli()
	res, err := lua.ReleaseLeaseScript.Run(ctx, r.client, []string{
		r.prefix + "lease:" + leaseID,
		r.prefix + "leases:due",
	}, leaseID, r.prefix, restoreState, nowMS).Text()
	if err != nil {
		return false, err
	}
	return res == "RELEASED", nil
}

func (r *RedisLeaseStore) ReapExpired(ctx context.Context, limit int) ([]ReapedLease, error) {
	if limit <= 0 {
		limit = 100
	}
	nowMS := r.clock().UnixMilli()
	rawSlice, err := lua.ReapExpiredLeasesScript.Run(ctx, r.client, []string{
		r.prefix + "leases:due",
	}, r.prefix, nowMS, limit, "on_disk").StringSlice()
	if err != nil && !errors.Is(err, redis.Nil) {
		return nil, err
	}
	out := make([]ReapedLease, 0, len(rawSlice))
	for _, entry := range rawSlice {
		parts := strings.SplitN(entry, "|", 6)
		if len(parts) != 6 {
			continue
		}
		out = append(out, ReapedLease{
			LeaseID:   parts[0],
			NodeID:    parts[1],
			ModelID:   parts[2],
			RequestID: parts[3],
			AttemptID: parts[4],
			Kind:      parts[5],
		})
	}
	return out, nil
}

// ---------- Router (C6 5-tier model-aware router) ----------

type leaseRef struct {
	nodeID  string
	modelID string
}

type Router struct {
	store                  store.Store
	hub                    *ws.Hub
	leases                 LeaseStore
	LoadTimeout            time.Duration
	DownloadCooldown       time.Duration
	DeterministicTieBreak  bool
	AllowLegacyEmptyModels bool

	dlMu         sync.Mutex
	lastDL       map[string]time.Time // nodeID + ":" + modelID
	leaseMu      sync.Mutex
	activeLeases map[string]leaseRef // leaseID -> {nodeID, modelID}
	reaperOnce   sync.Once
}

func New(st store.Store, hub *ws.Hub, customLeases ...LeaseStore) *Router {
	var ls LeaseStore
	if len(customLeases) > 0 && customLeases[0] != nil {
		ls = customLeases[0]
	} else if rs, ok := st.(*store.RedisStore); ok && rs != nil {
		ls = NewRedisLeaseStore(rs)
	} else {
		var clk func() time.Time
		if st != nil {
			clk = st.Now
		}
		ls = NewMemoryLeaseStore(clk)
	}
	r := &Router{
		store:            st,
		hub:              hub,
		leases:           ls,
		LoadTimeout:      10 * time.Second,
		DownloadCooldown: 30 * time.Second,
		lastDL:           make(map[string]time.Time),
		activeLeases:     make(map[string]leaseRef),
	}
	if hub != nil {
		hub.SetNodeStateCallback(r.onNodeStateChange)
	}
	return r
}

func (r *Router) adjustNodeActiveSlots(ctx context.Context, nodeID, modelID string, delta int) {
	if r == nil || r.store == nil || nodeID == "" || delta == 0 {
		return
	}
	_ = store.UpdateNodeHeartbeat(ctx, r.store, nodeID, func(rec *store.NodeRecord) {
		var total int
		matched := false
		if len(rec.Models) > 0 {
			models := make([]types.NodeModel, len(rec.Models))
			copy(models, rec.Models)
			for i := range models {
				if models[i].ModelID == modelID {
					matched = true
					models[i].ActiveSlots += delta
					if models[i].ActiveSlots < 0 {
						models[i].ActiveSlots = 0
					}
				}
				total += models[i].ActiveSlots
			}
			rec.Models = models
		}
		if matched {
			rec.ActiveSlots = total
		} else {
			rec.ActiveSlots += delta
			if rec.ActiveSlots < 0 {
				rec.ActiveSlots = 0
			}
		}
	})
}

func (r *Router) recordActiveLease(ctx context.Context, leaseID, nodeID, modelID string) {
	r.leaseMu.Lock()
	r.activeLeases[leaseID] = leaseRef{nodeID: nodeID, modelID: modelID}
	r.leaseMu.Unlock()
	r.adjustNodeActiveSlots(ctx, nodeID, modelID, 1)
}

func (r *Router) clearNodeActiveSlots(ctx context.Context, nodeID string) {
	r.leaseMu.Lock()
	for id, ref := range r.activeLeases {
		if ref.nodeID == nodeID {
			delete(r.activeLeases, id)
		}
	}
	r.leaseMu.Unlock()
	if r.store == nil || nodeID == "" {
		return
	}
	_ = store.UpdateNodeHeartbeat(ctx, r.store, nodeID, func(rec *store.NodeRecord) {
		rec.ActiveSlots = 0
		if len(rec.Models) > 0 {
			models := make([]types.NodeModel, len(rec.Models))
			copy(models, rec.Models)
			for i := range models {
				models[i].ActiveSlots = 0
			}
			rec.Models = models
		}
	})
}

func (r *Router) Leases() LeaseStore { return r.leases }

func (r *Router) onNodeStateChange(nodeID, sessionID, ownerID, status string, models []types.NodeModel) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	if status == "offline" || status == "revoked" || status == "quarantined" {
		_ = r.leases.MarkNodeOffline(ctx, nodeID, sessionID)
		r.clearNodeActiveSlots(ctx, nodeID)
		return
	}

	rank := 10
	var p50MS int64 = 10000
	var storeModels []types.NodeModel
	if r.store != nil {
		if nodes, err := store.GetNodesByIDs(ctx, r.store, []string{nodeID}); err == nil {
			if rec, ok := nodes[nodeID]; ok && rec != nil {
				if ownerID == "" {
					ownerID = rec.OwnerAccountID
				}
				if status == "" {
					status = rec.Status
				}
				if rec.Rank != nil {
					rank = *rec.Rank
				}
				if rec.LatencyMS != nil && *rec.LatencyMS > 0 {
					p50MS = clampLatencyMS(*rec.LatencyMS)
				}
				storeModels = append([]types.NodeModel(nil), rec.Models...)
			}
		}
	}
	if len(models) == 0 {
		models = storeModels
	}
	_ = r.leases.SyncNodeSession(ctx, nodeID, sessionID, ownerID, status, rank, p50MS, models, 5*time.Minute)
}

func clampLatencyMS(v uint64) int64 {
	if v > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(v)
}

type nodeCandidate struct {
	nodeID             string
	ownerID            string
	sessionID          string
	rank               int
	p50MS              int64
	calibratedMaxSlots int
	tier               int
	implicitLegacy     bool
}

func (r *Router) sortCandidates(cands []nodeCandidate) {
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].rank != cands[j].rank {
			return cands[i].rank > cands[j].rank
		}
		if cands[i].p50MS != cands[j].p50MS {
			return cands[i].p50MS < cands[j].p50MS
		}
		return cands[i].nodeID < cands[j].nodeID
	})
	if r.DeterministicTieBreak || len(cands) <= 1 {
		return
	}
	for i := 0; i < len(cands); {
		j := i + 1
		for j < len(cands) {
			dr := cands[i].rank - cands[j].rank
			if dr < 0 {
				dr = -dr
			}
			dl := cands[j].p50MS - cands[i].p50MS
			if dl < 0 {
				dl = -dl
			}
			if dr <= 2 && dl <= 50 {
				j++
			} else {
				break
			}
		}
		if j-i > 1 {
			sub := cands[i:j]
			rand.Shuffle(len(sub), func(a, b int) {
				sub[a], sub[b] = sub[b], sub[a]
			})
		}
		i = j
	}
}

func (r *Router) syncNodeFromStore(ctx context.Context, nodeID, sessionID, reqModelID string, implicitLegacy bool) error {
	var recCopy *store.NodeRecord
	if nodes, err := store.GetNodesByIDs(ctx, r.store, []string{nodeID}); err == nil {
		if rec, ok := nodes[nodeID]; ok && rec != nil {
			cp := *rec
			cp.Models = append([]types.NodeModel(nil), rec.Models...)
			recCopy = &cp
		}
	}
	if recCopy == nil {
		return ErrNoCapacity
	}
	rank := 10
	if recCopy.Rank != nil {
		rank = *recCopy.Rank
	}
	p50 := int64(10000)
	if recCopy.LatencyMS != nil && *recCopy.LatencyMS > 0 {
		p50 = clampLatencyMS(*recCopy.LatencyMS)
	}
	models := recCopy.Models
	if implicitLegacy && len(models) == 0 {
		models = []types.NodeModel{{
			ModelID:   reqModelID,
			State:     "loaded",
			MaxSlots:  1,
			UpdatedAt: r.store.Now().UTC().Format(time.RFC3339),
		}}
	}
	return r.leases.SyncNodeSession(ctx, nodeID, sessionID, recCopy.OwnerAccountID, recCopy.Status, rank, p50, models, 5*time.Minute)
}

func (r *Router) RouteAndClaim(ctx context.Context, req RouteRequest) (*ClaimedRoute, error) {
	if r.hub == nil || r.store == nil {
		return nil, ErrNoCapacity
	}
	connected := r.hub.ConnectedNodes()
	if len(connected) == 0 {
		return nil, ErrNoCapacity
	}

	leaseID := req.LeaseID
	if leaseID == "" {
		leaseID = uuid.NewString()
	}
	attemptID := req.AttemptID
	if attemptID == "" {
		attemptID = uuid.NewString()
	}
	ttl := req.LeaseTTL
	if ttl <= 0 {
		ttl = 120 * time.Second
	}

	var tier1, tier2, tier3, tier4Absent, tier4Warming []nodeCandidate
	now := time.Now().UTC()
	if r.store != nil {
		now = r.store.Now().UTC()
	}

	nodeIDs := make([]string, 0, len(connected))
	for nodeID := range connected {
		if req.ExcludeNodes != nil && req.ExcludeNodes[nodeID] {
			continue
		}
		nodeIDs = append(nodeIDs, nodeID)
	}
	nodesByID, _ := store.GetNodesByIDs(ctx, r.store, nodeIDs)
	for _, nodeID := range nodeIDs {
		sid := connected[nodeID]
		rec, ok := nodesByID[nodeID]
		if !ok || rec.RevokedAt != nil || isUnavailableStatus(rec.Status) {
			continue
		}
		if req.ExcludeOwners != nil && req.ExcludeOwners[rec.OwnerAccountID] {
			continue
		}
		if rec.Rank != nil && *rec.Rank == 0 {
			continue // Quarantined rank 0
		}
		// C6 routing gates: enforce <45s heartbeat freshness and <24h benchmark validity.
		if rec.LastSeenAt == nil || now.Sub(*rec.LastSeenAt) > 45*time.Second {
			continue
		}
		if rec.LastBenchmarkAt == nil || now.Sub(*rec.LastBenchmarkAt) > 24*time.Hour {
			continue
		}
		rank := 10
		if rec.Rank != nil {
			rank = *rec.Rank
		}
		p50 := int64(10000)
		if rec.LatencyMS != nil && *rec.LatencyMS > 0 {
			p50 = clampLatencyMS(*rec.LatencyMS)
		}
		base := nodeCandidate{
			nodeID:             nodeID,
			ownerID:            rec.OwnerAccountID,
			sessionID:          sid,
			rank:               rank,
			p50MS:              p50,
			calibratedMaxSlots: 1,
		}

		if len(rec.Models) == 0 {
			if !r.AllowLegacyEmptyModels {
				continue
			}
			// Opt-in legacy mock compatibility only (disabled by default in production and tests).
			c := base
			c.tier = 1
			c.implicitLegacy = true
			tier1 = append(tier1, c)
			continue
		}

		var found *types.NodeModel
		for i := range rec.Models {
			if rec.Models[i].ModelID == req.ModelID {
				found = &rec.Models[i]
				break
			}
		}
		if found == nil {
			c := base
			c.tier = 4
			tier4Absent = append(tier4Absent, c)
			continue
		}
		if found.MaxSlots > 0 {
			base.calibratedMaxSlots = found.MaxSlots
		}
		switch found.State {
		case "loaded":
			if found.MaxSlots > 0 && found.ActiveSlots < found.MaxSlots {
				c := base
				if found.ActiveSlots == 0 {
					c.tier = 1
					tier1 = append(tier1, c)
				} else {
					c.tier = 2
					tier2 = append(tier2, c)
				}
			}
		case "on_disk":
			c := base
			c.tier = 3
			tier3 = append(tier3, c)
		case "loading", "downloading":
			c := base
			c.tier = 4
			tier4Warming = append(tier4Warming, c)
		case "absent":
			c := base
			c.tier = 4
			tier4Absent = append(tier4Absent, c)
		}
	}

	// Tier 1 (idle loaded) & Tier 2 (busy loaded with spare slot)
	tryClaimLoaded := func(cands []nodeCandidate, tier int) (*ClaimedRoute, bool) {
		r.sortCandidates(cands)
		for _, c := range cands {
			if c.implicitLegacy {
				_ = r.syncNodeFromStore(ctx, c.nodeID, c.sessionID, req.ModelID, true)
			}
			err := r.leases.ClaimInferenceLease(ctx, c.nodeID, c.sessionID, req.ModelID, leaseID, req.RequestID, attemptID, ttl)
			if err != nil && strings.Contains(err.Error(), "session_stale") {
				if errSync := r.syncNodeFromStore(ctx, c.nodeID, c.sessionID, req.ModelID, c.implicitLegacy); errSync == nil {
					err = r.leases.ClaimInferenceLease(ctx, c.nodeID, c.sessionID, req.ModelID, leaseID, req.RequestID, attemptID, ttl)
				}
			}
			if err == nil {
				r.recordActiveLease(ctx, leaseID, c.nodeID, req.ModelID)
				return &ClaimedRoute{
					NodeID:         c.nodeID,
					OwnerAccountID: c.ownerID,
					SessionID:      c.sessionID,
					LeaseID:        leaseID,
					Tier:           tier,
				}, true
			}
		}
		return nil, false
	}

	if res, ok := tryClaimLoaded(tier1, 1); ok {
		return res, nil
	}
	if res, ok := tryClaimLoaded(tier2, 2); ok {
		return res, nil
	}

	// Tier 3: on_disk -> claim load lease -> query + model.load <= 10s -> convert to inference lease
	if len(tier3) > 0 {
		r.sortCandidates(tier3)
		for _, c := range tier3 {
			loadLeaseID := "load-" + uuid.NewString()
			loadDur := r.LoadTimeout
			if loadDur <= 0 {
				loadDur = 10 * time.Second
			}
			err := r.leases.ClaimLoadLease(ctx, c.nodeID, c.sessionID, req.ModelID, loadLeaseID, req.RequestID, attemptID, loadDur+5*time.Second)
			if err != nil && strings.Contains(err.Error(), "session_stale") {
				if r.syncNodeFromStore(ctx, c.nodeID, c.sessionID, req.ModelID, false) == nil {
					err = r.leases.ClaimLoadLease(ctx, c.nodeID, c.sessionID, req.ModelID, loadLeaseID, req.RequestID, attemptID, loadDur+5*time.Second)
				}
			}
			if err != nil {
				if strings.Contains(err.Error(), "load_in_progress") {
					tier4Warming = append(tier4Warming, c)
				}
				continue
			}

			loadCtx, cancelLoad := context.WithTimeout(ctx, loadDur)
			stResp, qErr := r.hub.QueryModel(loadCtx, c.nodeID, req.ModelID)
			if qErr != nil {
				cancelLoad()
				relCtx, relCancel := context.WithTimeout(context.Background(), 3*time.Second)
				_, _ = r.leases.ReleaseLease(relCtx, loadLeaseID, "on_disk")
				relCancel()
				continue
			}
			if stResp.State == "absent" {
				cancelLoad()
				relCtx, relCancel := context.WithTimeout(context.Background(), 3*time.Second)
				_, _ = r.leases.ReleaseLease(relCtx, loadLeaseID, "absent")
				relCancel()
				c.tier = 4
				tier4Absent = append(tier4Absent, c)
				continue
			}
			if stResp.State == "loaded" && r.hub.IsModelVerifiedInSession(c.nodeID, c.sessionID, req.ModelID) {
				maxS := c.calibratedMaxSlots
				if maxS <= 0 {
					maxS = 1
				}
				if stResp.MaxSlots > 0 && stResp.MaxSlots < maxS {
					maxS = stResp.MaxSlots
				}
				convErr := r.leases.ConvertLoadToInference(loadCtx, c.nodeID, c.sessionID, req.ModelID, loadLeaseID, leaseID, req.RequestID, attemptID, maxS, ttl)
				cancelLoad()
				if convErr == nil {
					r.recordActiveLease(ctx, leaseID, c.nodeID, req.ModelID)
					return &ClaimedRoute{
						NodeID:         c.nodeID,
						OwnerAccountID: c.ownerID,
						SessionID:      c.sessionID,
						LeaseID:        leaseID,
						Tier:           3,
					}, nil
				}
				relCtx, relCancel := context.WithTimeout(context.Background(), 3*time.Second)
				_, _ = r.leases.ReleaseLease(relCtx, loadLeaseID, "loaded")
				relCancel()
				continue
			}

			readyResp, lErr := r.hub.LoadModel(loadCtx, c.nodeID, req.ModelID, uuid.NewString())
			cancelLoad()
			if lErr != nil {
				relCtx, relCancel := context.WithTimeout(context.Background(), 3*time.Second)
				_, _ = r.leases.ReleaseLease(relCtx, loadLeaseID, "on_disk")
				relCancel()
				continue
			}
			maxS := c.calibratedMaxSlots
			if maxS <= 0 {
				maxS = 1
			}
			if readyResp.MaxSlots > 0 && readyResp.MaxSlots < maxS {
				maxS = readyResp.MaxSlots
			}
			convErr := r.leases.ConvertLoadToInference(ctx, c.nodeID, c.sessionID, req.ModelID, loadLeaseID, leaseID, req.RequestID, attemptID, maxS, ttl)
			if convErr == nil {
				r.recordActiveLease(ctx, leaseID, c.nodeID, req.ModelID)
				return &ClaimedRoute{
					NodeID:         c.nodeID,
					OwnerAccountID: c.ownerID,
					SessionID:      c.sessionID,
					LeaseID:        leaseID,
					Tier:           3,
				}, nil
			}
			relCtx, relCancel := context.WithTimeout(context.Background(), 3*time.Second)
			_, _ = r.leases.ReleaseLease(relCtx, loadLeaseID, "loaded")
			relCancel()
		}
	}

	// Tier 4: background model.download on absent eligible node (deduped by cooldown) or already warming -> 503 model_warming
	if len(tier4Absent) > 0 {
		r.sortCandidates(tier4Absent)
		r.triggerBackgroundDownloads(tier4Absent, req.ModelID)
		return nil, ErrModelWarming
	}
	if len(tier4Warming) > 0 {
		return nil, ErrModelWarming
	}

	// Tier 5: No eligible capacity
	return nil, ErrNoCapacity
}

func (r *Router) triggerBackgroundDownloads(cands []nodeCandidate, modelID string) {
	cooldown := r.DownloadCooldown
	if cooldown <= 0 {
		cooldown = 30 * time.Second
	}
	now := time.Now().UTC()
	if r.store != nil {
		now = r.store.Now()
	}
	triggered := 0
	for _, c := range cands {
		key := c.nodeID + ":" + modelID
		r.dlMu.Lock()
		last, exists := r.lastDL[key]
		if exists && now.Sub(last) < cooldown {
			r.dlMu.Unlock()
			continue
		}
		r.lastDL[key] = now
		r.dlMu.Unlock()

		nodeID := c.nodeID
		cmdID := uuid.NewString()
		go func() {
			dlCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = r.hub.DownloadModel(dlCtx, nodeID, modelID, cmdID)
		}()
		triggered++
		if triggered >= 2 {
			break
		}
	}
}

// ClaimNodeLease directly claims a loaded slot on targetNodeID (used by targeted T02 canaries).
func (r *Router) ClaimNodeLease(ctx context.Context, targetNodeID string, req RouteRequest) (*ClaimedRoute, error) {
	if r == nil || r.hub == nil || r.store == nil || targetNodeID == "" {
		return nil, ErrNoCapacity
	}
	connected := r.hub.ConnectedNodes()
	sid, ok := connected[targetNodeID]
	if !ok || sid == "" {
		return nil, ErrNoCapacity
	}
	leaseID := req.LeaseID
	if leaseID == "" {
		leaseID = uuid.NewString()
	}
	attemptID := req.AttemptID
	if attemptID == "" {
		attemptID = uuid.NewString()
	}
	ttl := req.LeaseTTL
	if ttl <= 0 {
		ttl = 120 * time.Second
	}
	now := r.store.Now().UTC()
	var ownerID string
	var eligible bool
	if nodes, err := store.GetNodesByIDs(ctx, r.store, []string{targetNodeID}); err == nil {
		if rec, exists := nodes[targetNodeID]; exists && rec != nil && rec.RevokedAt == nil && !isUnavailableStatus(rec.Status) {
			if (rec.Rank == nil || *rec.Rank != 0) &&
				rec.LastSeenAt != nil && now.Sub(*rec.LastSeenAt) <= 45*time.Second &&
				rec.LastBenchmarkAt != nil && now.Sub(*rec.LastBenchmarkAt) <= 24*time.Hour {
				for _, m := range rec.Models {
					if m.ModelID == req.ModelID && m.State == "loaded" && m.MaxSlots > 0 && m.ActiveSlots < m.MaxSlots {
						ownerID = rec.OwnerAccountID
						eligible = true
						break
					}
				}
			}
		}
	}
	if !eligible {
		return nil, ErrNoCapacity
	}
	err := r.leases.ClaimInferenceLease(ctx, targetNodeID, sid, req.ModelID, leaseID, req.RequestID, attemptID, ttl)
	if err != nil && strings.Contains(err.Error(), "session_stale") {
		if r.syncNodeFromStore(ctx, targetNodeID, sid, req.ModelID, false) == nil {
			err = r.leases.ClaimInferenceLease(ctx, targetNodeID, sid, req.ModelID, leaseID, req.RequestID, attemptID, ttl)
		}
	}
	if err != nil {
		return nil, err
	}
	r.recordActiveLease(ctx, leaseID, targetNodeID, req.ModelID)
	return &ClaimedRoute{
		NodeID:         targetNodeID,
		OwnerAccountID: ownerID,
		SessionID:      sid,
		LeaseID:        leaseID,
		Tier:           1,
	}, nil
}

func (r *Router) ReleaseLease(ctx context.Context, leaseID string) error {
	if leaseID == "" || r == nil || r.leases == nil {
		return nil
	}
	released, err := r.leases.ReleaseLease(ctx, leaseID, "on_disk")
	if err != nil {
		return err
	}
	if released {
		r.leaseMu.Lock()
		ref, ok := r.activeLeases[leaseID]
		if ok {
			delete(r.activeLeases, leaseID)
		}
		r.leaseMu.Unlock()
		if ok {
			r.adjustNodeActiveSlots(ctx, ref.nodeID, ref.modelID, -1)
		}
	}
	return nil
}

func (r *Router) ReapOnce(ctx context.Context) ([]ReapedLease, error) {
	if r == nil || r.leases == nil {
		return nil, nil
	}
	reaped, err := r.leases.ReapExpired(ctx, 100)
	if err != nil {
		return nil, err
	}
	for _, rl := range reaped {
		if rl.Kind == "inference" {
			r.leaseMu.Lock()
			delete(r.activeLeases, rl.LeaseID)
			r.leaseMu.Unlock()
			r.adjustNodeActiveSlots(ctx, rl.NodeID, rl.ModelID, -1)
			if r.hub != nil && rl.AttemptID != "" {
				r.hub.CancelLease(rl.NodeID, rl.AttemptID, rl.LeaseID, "lease_expired")
			}
		}
	}
	return reaped, nil
}

func (r *Router) StartReaper(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	r.reaperOnce.Do(func() {
		go func() {
			t := time.NewTicker(interval)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					reapCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
					_, _ = r.ReapOnce(reapCtx)
					cancel()
				}
			}
		}()
	})
}

func ParseRetryAfter(err error) string {
	if errors.Is(err, ErrModelWarming) {
		return strconv.Itoa(10)
	}
	return strconv.Itoa(2)
}
