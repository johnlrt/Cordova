package ranking

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	contracts "github.com/johnlrt/deliciouscow/contracts/generated/go"
	"github.com/johnlrt/deliciouscow/server/internal/events"
	"github.com/johnlrt/deliciouscow/server/internal/storage/redis/lua"
	"github.com/johnlrt/deliciouscow/server/internal/store"
)

const (
	FormulaVersion   = "c6-v1"
	ProvisionalRank  = 10
	capacityCap24GiB = float64(24 << 30)
)

type AttemptSample struct {
	At      time.Time `json:"at"`
	Success bool      `json:"success"`
}

type LatencySample struct {
	At time.Time `json:"at"`
	MS int64     `json:"ms"`
}

// NodeMetrics captures the 24h C6 ranking inputs for a node.
type NodeMetrics struct {
	NodeID              string
	SessionID           string
	LastSeq             int64
	TestedCapacityBytes uint64
	MeasuredTPS         float64
	ConnectedIntervals  int
	ExpectedIntervals   int
	P50LatencyMS        int64
	SuccessfulAttempts  int
	FinishedAttempts    int
	Benchmarked         bool
	Quarantined         bool
	Revoked             bool
	LatenciesMS         []int64
	WindowStart         time.Time       `json:"window_start,omitempty"`
	HeartbeatSamples    []time.Time     `json:"heartbeat_samples,omitempty"`
	AttemptSamples      []AttemptSample `json:"attempt_samples,omitempty"`
	LatencySamples      []LatencySample `json:"latency_samples,omitempty"`
}

const rankingWindowDuration = 24 * time.Hour

func (m *NodeMetrics) syncRolling24h(now time.Time, hbInterval time.Duration) {
	if hbInterval <= 0 {
		hbInterval = time.Duration(contracts.HeartbeatIntervalMS) * time.Millisecond
		if hbInterval <= 0 {
			hbInterval = 15 * time.Second
		}
	}
	cutoff := now.Add(-rankingWindowDuration)
	if m.WindowStart.IsZero() {
		m.WindowStart = now
	}
	effStart := m.WindowStart
	if effStart.Before(cutoff) {
		effStart = cutoff
	}

	if m.HeartbeatSamples != nil {
		kept := m.HeartbeatSamples[:0]
		for _, ts := range m.HeartbeatSamples {
			if !ts.Before(cutoff) {
				kept = append(kept, ts)
			}
		}
		m.HeartbeatSamples = kept
		m.ConnectedIntervals = len(kept)
	}
	if !effStart.After(now) {
		expected := int(now.Sub(effStart)/hbInterval) + 1
		if expected < m.ConnectedIntervals {
			expected = m.ConnectedIntervals
		}
		if expected < 1 {
			expected = 1
		}
		maxExpected := int(rankingWindowDuration/hbInterval) + 1
		if m.ConnectedIntervals <= maxExpected && expected > maxExpected {
			expected = maxExpected
		}
		m.ExpectedIntervals = expected
	}

	if m.AttemptSamples != nil {
		kept := m.AttemptSamples[:0]
		succ := 0
		for _, a := range m.AttemptSamples {
			if !a.At.Before(cutoff) {
				kept = append(kept, a)
				if a.Success {
					succ++
				}
			}
		}
		m.AttemptSamples = kept
		m.FinishedAttempts = len(kept)
		m.SuccessfulAttempts = succ
	}

	if m.LatencySamples != nil {
		kept := m.LatencySamples[:0]
		for _, l := range m.LatencySamples {
			if !l.At.Before(cutoff) {
				kept = append(kept, l)
			}
		}
		if len(kept) > 200 {
			kept = kept[len(kept)-200:]
		}
		m.LatencySamples = kept
		vals := make([]int64, len(kept))
		for i, l := range kept {
			vals[i] = l.MS
		}
		m.LatenciesMS = vals
		m.P50LatencyMS = computeP50(vals)
	}
}

func clamp01(v float64) float64 {
	if math.IsNaN(v) || v <= 0 {
		return 0
	}
	if v >= 1 {
		return 1
	}
	return v
}

// ComputeC6Rank implements the canonical C6 formula:
// - Quarantined/revoked nodes get 0 immediately.
// - Unbenchmarked or <10 finished attempts get provisional rank 10.
// - Otherwise floor(100 * (0.20*C + 0.30*T + 0.20*U + 0.10*L + 0.20*S)) clamped to 0..100.
func ComputeC6Rank(m NodeMetrics) int {
	if m.Quarantined || m.Revoked {
		return 0
	}
	if !m.Benchmarked || m.FinishedAttempts < 10 {
		return ProvisionalRank
	}
	c := clamp01(float64(m.TestedCapacityBytes) / capacityCap24GiB)
	t := clamp01(m.MeasuredTPS / 100.0)
	exp := m.ExpectedIntervals
	if exp < 1 {
		exp = 1
	}
	u := clamp01(float64(m.ConnectedIntervals) / float64(exp))
	l := clamp01(1.0 - float64(m.P50LatencyMS)/2000.0)
	s := clamp01(float64(m.SuccessfulAttempts+1) / float64(m.FinishedAttempts+2))

	raw := 100.0 * (0.20*c + 0.30*t + 0.20*u + 0.10*l + 0.20*s)
	rank := int(math.Floor(raw))
	if rank < 0 {
		return 0
	}
	if rank > 100 {
		return 100
	}
	return rank
}

// ComputeRankScore calculates a normalized router score from node state, anchored on C6 rank.
func ComputeRankScore(n *store.NodeRecord, now time.Time) float64 {
	if n == nil || n.RevokedAt != nil || n.Status == "quarantined" || n.Status != "online" {
		return 0
	}
	if n.Rank != nil && *n.Rank >= 0 {
		return float64(*n.Rank)
	}
	score := float64(ProvisionalRank)
	if n.LastSeenAt != nil && now.Sub(*n.LastSeenAt) > 30*time.Second {
		score *= 0.5
	}
	return score
}

// SortNodeIDs orders node IDs by descending RankScore.
func SortNodeIDs(ids []string, nodes map[string]*store.NodeRecord) {
	sort.SliceStable(ids, func(i, j int) bool {
		ni := nodes[ids[i]]
		nj := nodes[ids[j]]
		var si, sj float64
		if ni != nil {
			si = ni.RankScore
		}
		if nj != nil {
			sj = nj.RankScore
		}
		return si > sj
	})
}

func boolStr(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func computeP50(vals []int64) int64 {
	if len(vals) == 0 {
		return 0
	}
	cp := make([]int64, len(vals))
	copy(cp, vals)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	return cp[len(cp)/2]
}

// Processor consumes C7 cordova.node.events.v1 messages, maintains 24h metrics, writes rank projections +
// consumer offsets atomically in Redis (or MemoryStore), and emits cordova.node.rank.v1 on changes.
type Processor struct {
	st    store.Store
	rs    *store.RedisStore
	bus   events.Bus
	group string

	mu     sync.Mutex
	state  map[string]*NodeMetrics
	nodeMu map[string]*sync.Mutex
}

func NewProcessor(st store.Store, bus events.Bus, group string) *Processor {
	if group == "" {
		group = "ranker-v1"
	}
	rs, _ := st.(*store.RedisStore)
	return &Processor{
		st:     st,
		rs:     rs,
		bus:    bus,
		group:  group,
		state:  make(map[string]*NodeMetrics),
		nodeMu: make(map[string]*sync.Mutex),
	}
}

func (p *Processor) lockNode(nodeID string) func() {
	p.mu.Lock()
	m := p.nodeMu[nodeID]
	if m == nil {
		m = &sync.Mutex{}
		p.nodeMu[nodeID] = m
	}
	p.mu.Unlock()
	m.Lock()
	return m.Unlock
}

func cloneNodeMetrics(m *NodeMetrics) *NodeMetrics {
	if m == nil {
		return nil
	}
	cp := *m
	cp.LatenciesMS = append([]int64(nil), m.LatenciesMS...)
	cp.HeartbeatSamples = append([]time.Time(nil), m.HeartbeatSamples...)
	cp.AttemptSamples = append([]AttemptSample(nil), m.AttemptSamples...)
	cp.LatencySamples = append([]LatencySample(nil), m.LatencySamples...)
	return &cp
}

func appendDedupHeartbeat(samples []time.Time, ts time.Time, interval time.Duration) []time.Time {
	if interval <= 0 {
		interval = 15 * time.Second
	}
	if len(samples) > 0 && ts.Sub(samples[len(samples)-1]) < interval {
		return samples
	}
	return append(samples, ts)
}

// HandleRawEvent processes one Kafka record (validating envelope/sequence, updating rank + offset, emitting rank_changed or DLQ).
func (p *Processor) HandleRawEvent(ctx context.Context, topic string, partition int32, offset int64, raw []byte) (applied bool, newRank int, err error) {
	now := time.Now().UTC()
	if p.st != nil {
		now = p.st.Now().UTC()
	}

	var env events.EventEnvelope
	if uErr := json.Unmarshal(raw, &env); uErr != nil {
		_ = p.sendDLQ(ctx, topic, partition, offset, "malformed_json", "", now)
		return false, 0, nil
	}
	if vErr := events.ValidateEnvelope(&env); vErr != nil {
		_ = p.sendDLQ(ctx, topic, partition, offset, "invalid_envelope", env.EventID, now)
		return false, 0, nil
	}
	if env.NodeID == nil || *env.NodeID == "" {
		_ = p.sendDLQ(ctx, topic, partition, offset, "missing_node_id", env.EventID, now)
		return false, 0, nil
	}
	nodeID := *env.NodeID
	sessID, _ := env.Payload["session_id"].(string)
	unlockNode := p.lockNode(nodeID)
	defer unlockNode()

	var redisLoaded *NodeMetrics
	if p.rs != nil {
		if rawState, gErr := p.rs.Client().Get(ctx, p.rs.KeyPrefix()+"rank-state:"+nodeID).Result(); gErr == nil && rawState != "" {
			var parsed NodeMetrics
			if json.Unmarshal([]byte(rawState), &parsed) == nil {
				redisLoaded = &parsed
			}
		}
	}

	p.mu.Lock()
	base := p.state[nodeID]
	var cand *NodeMetrics
	if base != nil {
		cand = cloneNodeMetrics(base)
	} else if redisLoaded != nil {
		cand = cloneNodeMetrics(redisLoaded)
		cand.NodeID = nodeID
	} else {
		cand = &NodeMetrics{NodeID: nodeID}
	}
	p.mu.Unlock()

	// Sync quarantine/revoked flags and persisted ranking state from authoritative store if present.
	if p.st != nil {
		if nodes, gErr := store.GetNodesByIDs(ctx, p.st, []string{nodeID}); gErr == nil {
			if rec, ok := nodes[nodeID]; ok && rec != nil {
				if base == nil && redisLoaded == nil && len(rec.RankStateJSON) > 0 && cand.WindowStart.IsZero() && len(cand.HeartbeatSamples) == 0 && len(cand.AttemptSamples) == 0 {
					var persisted NodeMetrics
					if json.Unmarshal(rec.RankStateJSON, &persisted) == nil {
						cand = &persisted
						cand.NodeID = nodeID
					}
				}
				if cand.WindowStart.IsZero() && !rec.CreatedAt.IsZero() {
					cand.WindowStart = rec.CreatedAt.UTC()
				}
				if env.EventType != "node.hold_released" {
					cand.Quarantined = cand.Quarantined || rec.Status == "quarantined"
				}
				cand.Revoked = cand.Revoked || rec.RevokedAt != nil
				if rec.VerifiedCapacityBytes != nil && *rec.VerifiedCapacityBytes > cand.TestedCapacityBytes {
					cand.TestedCapacityBytes = *rec.VerifiedCapacityBytes
					cand.Benchmarked = true
				}
				if rec.ThroughputTPS != nil && *rec.ThroughputTPS > cand.MeasuredTPS {
					cand.MeasuredTPS = *rec.ThroughputTPS
				}
			}
		}
	}

	// Reject out-of-order stale sequences for the same session.
	if sessID != "" && cand.SessionID == sessID && env.Sequence > 0 && env.Sequence <= cand.LastSeq {
		return false, ComputeC6Rank(*cand), nil
	}
	if sessID != "" {
		if cand.SessionID != sessID {
			cand.SessionID = sessID
			cand.LastSeq = 0
		}
		if env.Sequence > cand.LastSeq {
			cand.LastSeq = env.Sequence
		}
	}

	var succInc, finInc, hbInc, releaseQuar bool
	var latSample int64 = -1
	hbInterval := time.Duration(contracts.HeartbeatIntervalMS) * time.Millisecond
	if hbInterval <= 0 {
		hbInterval = 15 * time.Second
	}

	switch env.EventType {
	case "node.join":
		prevLen := len(cand.HeartbeatSamples)
		cand.HeartbeatSamples = appendDedupHeartbeat(cand.HeartbeatSamples, now, hbInterval)
		hbInc = len(cand.HeartbeatSamples) > prevLen
	case "node.heartbeat":
		prevLen := len(cand.HeartbeatSamples)
		cand.HeartbeatSamples = appendDedupHeartbeat(cand.HeartbeatSamples, now, hbInterval)
		hbInc = len(cand.HeartbeatSamples) > prevLen
		if l, ok := asFloat(env.Payload["latency_ms"]); ok && l >= 0 {
			latSample = int64(l)
			cand.LatencySamples = append(cand.LatencySamples, LatencySample{At: now, MS: latSample})
		}
	case "node.benchmark":
		passed, _ := env.Payload["passed"].(bool)
		if passed {
			if capB, ok := asFloat(env.Payload["tested_capacity_bytes"]); ok && capB > 0 {
				cand.TestedCapacityBytes = uint64(capB)
			}
			if tok, ok := asFloat(env.Payload["verified_output_tokens"]); ok {
				if el, ok2 := asFloat(env.Payload["elapsed_ms"]); ok2 && el > 0 {
					cand.MeasuredTPS = (tok * 1000.0) / el
				}
			}
			cand.Benchmarked = true
		}
	case "node.request_outcome":
		outcome, _ := env.Payload["outcome"].(string)
		switch outcome {
		case "success":
			cand.AttemptSamples = append(cand.AttemptSamples, AttemptSample{At: now, Success: true})
			finInc = true
			succInc = true
		case "failure":
			cand.AttemptSamples = append(cand.AttemptSamples, AttemptSample{At: now, Success: false})
			finInc = true
		}
		if ft, ok := asFloat(env.Payload["first_token_ms"]); ok && ft >= 0 {
			latSample = int64(ft)
			cand.LatencySamples = append(cand.LatencySamples, LatencySample{At: now, MS: latSample})
		}
		if claimDev, _ := env.Payload["claim_deviation"].(bool); claimDev {
			cand.Quarantined = true
		}
		if sig, _ := env.Payload["throughput_signal"].(string); sig != "" {
			switch sig {
			case "t03_inflated_tps":
				// Fabricated speed signal: count as a failed attempt signal for ranking penalty without auto-quarantine.
				cand.AttemptSamples = append(cand.AttemptSamples, AttemptSample{At: now, Success: false})
				finInc = true
			case "t03_stalled_quality":
				// Quality/latency degradation signal: record degraded latency sample without auto-confiscation.
				cand.LatencySamples = append(cand.LatencySamples, LatencySample{At: now, MS: 2000})
			}
		}
	case "node.quarantined":
		cand.Quarantined = true
	case "node.hold_released":
		cand.Quarantined = false
		releaseQuar = true
	case "node.leave":
		// Preserve metrics on clean disconnect.
	}

	cand.syncRolling24h(now, hbInterval)
	rank := ComputeC6Rank(*cand)
	snap := *cloneNodeMetrics(cand)
	stateBytes, _ := json.Marshal(snap)

	nowISO := now.Format(time.RFC3339)

	if p.rs != nil {
		offKey := fmt.Sprintf("%sconsumer-offset:%s:%s:%d", p.rs.KeyPrefix(), p.group, topic, partition)
		rankKey := p.rs.KeyPrefix() + "rank:" + nodeID
		winKey := p.rs.KeyPrefix() + "rank-window:" + nodeID + ":" + now.Format("200601021504")
		res, lErr := lua.ApplyNodeRankEventScript.Run(ctx, p.rs.Client(), []string{offKey, rankKey, winKey},
			strconv.FormatInt(offset, 10),
			snap.SessionID,
			strconv.FormatInt(snap.LastSeq, 10),
			strconv.Itoa(rank),
			FormulaVersion,
			nowISO,
			boolStr(snap.Benchmarked),
			boolStr(snap.Quarantined),
			strconv.FormatUint(snap.TestedCapacityBytes, 10),
			strconv.FormatFloat(snap.MeasuredTPS, 'f', 2, 64),
			strconv.Itoa(snap.ConnectedIntervals),
			strconv.Itoa(snap.ExpectedIntervals),
			strconv.FormatInt(snap.P50LatencyMS, 10),
			strconv.Itoa(snap.SuccessfulAttempts),
			strconv.Itoa(snap.FinishedAttempts),
			boolStr(succInc),
			boolStr(finInc),
			strconv.FormatInt(latSample, 10),
			boolStr(hbInc),
			boolStr(releaseQuar),
		).Result()
		if lErr != nil {
			return false, rank, lErr
		}
		arr, _ := res.([]any)
		if len(arr) >= 1 {
			if code, ok := arr[0].(int64); ok && code == 0 {
				return false, rank, nil
			}
			if len(arr) >= 2 {
				if effRankStr, ok := arr[1].(string); ok {
					if effRank, pErr := strconv.Atoi(effRankStr); pErr == nil {
						rank = effRank
						if rank == 0 && cand.Quarantined == false {
							// Respect sticky Redis quarantine
							if qVal, _ := p.rs.Client().HGet(ctx, rankKey, "quarantined").Result(); qVal == "1" {
								cand.Quarantined = true
								snap.Quarantined = true
								stateBytes, _ = json.Marshal(snap)
							}
						}
					}
				}
			}
		}
		_ = p.rs.Client().Set(ctx, p.rs.KeyPrefix()+"rank-state:"+nodeID, stateBytes, rankingWindowDuration).Err()
	}

	p.mu.Lock()
	p.state[nodeID] = cand
	p.mu.Unlock()

	if p.st != nil {
		if wErr := p.st.WithLock(func(tx *store.Tx) error {
			if rec, ok := tx.Nodes[nodeID]; ok {
				r := rank
				rec.Rank = &r
				t := now
				rec.RankUpdatedAt = &t
				rec.RankScore = float64(rank)
				rec.RankStateJSON = stateBytes
				if snap.Quarantined {
					rec.Status = "quarantined"
					rec.ActiveSlots = 0
				} else if releaseQuar && rec.Status == "quarantined" {
					rec.Status = "offline"
				}
				if snap.Benchmarked && snap.TestedCapacityBytes > 0 {
					capCopy := snap.TestedCapacityBytes
					rec.VerifiedCapacityBytes = &capCopy
				}
				if snap.MeasuredTPS > 0 {
					tpsCopy := snap.MeasuredTPS
					rec.ThroughputTPS = &tpsCopy
				}
				if snap.P50LatencyMS > 0 {
					lat := uint64(snap.P50LatencyMS)
					rec.LatencyMS = &lat
				}
				if snap.ExpectedIntervals > 0 {
					u := float64(snap.ConnectedIntervals) / float64(snap.ExpectedIntervals)
					rec.UptimeRatio = &u
				}
				if snap.FinishedAttempts > 0 {
					sr := float64(snap.SuccessfulAttempts) / float64(snap.FinishedAttempts)
					rec.SuccessRatio = &sr
				}
			}
			return nil
		}); wErr != nil {
			return false, rank, wErr
		}
	}

	if p.bus != nil {
		rankEnv := events.EventEnvelope{
			V:          1,
			EventID:    uuid.NewSHA1(uuid.NameSpaceOID, []byte(fmt.Sprintf("rank:%s:%d:%s", topic, offset, nodeID))).String(),
			EventType:  "node.rank_changed",
			OccurredAt: now.Format(time.RFC3339Nano),
			ObservedAt: now.Format(time.RFC3339Nano),
			NodeID:     &nodeID,
			Sequence:   env.Sequence,
			Payload: map[string]any{
				"rank":            rank,
				"formula_version": FormulaVersion,
				"updated_at":      nowISO,
			},
		}
		_ = p.bus.Publish(ctx, events.TopicNodeRank, nodeID, rankEnv)
	}
	return true, rank, nil
}

// DecayAll periodically recomputes 24h rolling windows and decayed C6 ranks for nodes
// even when no new Kafka events arrive (for example while offline).
func (p *Processor) DecayAll(ctx context.Context) error {
	if p == nil || p.st == nil {
		return nil
	}
	now := p.st.Now().UTC()
	hbInterval := time.Duration(contracts.HeartbeatIntervalMS) * time.Millisecond
	if hbInterval <= 0 {
		hbInterval = 15 * time.Second
	}

	nodeSet := make(map[string]bool)
	if p.rs != nil {
		if ids, sErr := p.rs.Client().SMembers(ctx, p.rs.KeyPrefix()+"nodes:idx").Result(); sErr == nil {
			for _, id := range ids {
				nodeSet[id] = true
			}
		}
	} else {
		if rErr := p.st.WithReadLock(func(tx *store.Tx) error {
			for id := range tx.Nodes {
				nodeSet[id] = true
			}
			return nil
		}); rErr != nil {
			return rErr
		}
	}
	p.mu.Lock()
	for id := range p.state {
		nodeSet[id] = true
	}
	p.mu.Unlock()

	type decayedUpdate struct {
		nodeID     string
		rank       int
		uptime     float64
		succRatio  float64
		hasUptime  bool
		hasSucc    bool
		quar       bool
		stateBytes []byte
		cand       *NodeMetrics
	}
	var updates []decayedUpdate

	for id := range nodeSet {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		unlockNode := p.lockNode(id)
		p.mu.Lock()
		base := p.state[id]
		var cand *NodeMetrics
		if base != nil {
			cand = cloneNodeMetrics(base)
		}
		p.mu.Unlock()

		var existsInStore bool
		if nodes, gErr := store.GetNodesByIDs(ctx, p.st, []string{id}); gErr == nil {
			if rec, ok := nodes[id]; ok && rec != nil {
				existsInStore = true
				if cand == nil {
					if len(rec.RankStateJSON) > 0 {
						var parsed NodeMetrics
						if json.Unmarshal(rec.RankStateJSON, &parsed) == nil {
							cand = &parsed
						}
					}
					if cand == nil {
						cand = &NodeMetrics{NodeID: id}
					}
					cand.NodeID = id
				}
				if cand.WindowStart.IsZero() && !rec.CreatedAt.IsZero() {
					cand.WindowStart = rec.CreatedAt.UTC()
				}
				cand.Quarantined = cand.Quarantined || rec.Status == "quarantined"
				cand.Revoked = cand.Revoked || rec.RevokedAt != nil
				if rec.VerifiedCapacityBytes != nil && *rec.VerifiedCapacityBytes > cand.TestedCapacityBytes {
					cand.TestedCapacityBytes = *rec.VerifiedCapacityBytes
					cand.Benchmarked = true
				}
				if rec.ThroughputTPS != nil && *rec.ThroughputTPS > cand.MeasuredTPS {
					cand.MeasuredTPS = *rec.ThroughputTPS
				}
			}
		}
		if !existsInStore || cand == nil {
			unlockNode()
			continue
		}
		cand.syncRolling24h(now, hbInterval)
		rank := ComputeC6Rank(*cand)
		b, _ := json.Marshal(cand)
		u := decayedUpdate{
			nodeID:     id,
			rank:       rank,
			quar:       cand.Quarantined,
			stateBytes: b,
			cand:       cand,
		}
		if cand.ExpectedIntervals > 0 {
			u.uptime = float64(cand.ConnectedIntervals) / float64(cand.ExpectedIntervals)
			u.hasUptime = true
		}
		if cand.FinishedAttempts > 0 {
			u.succRatio = float64(cand.SuccessfulAttempts) / float64(cand.FinishedAttempts)
			u.hasSucc = true
		}
		p.mu.Lock()
		p.state[id] = cand
		p.mu.Unlock()
		if p.rs != nil {
			nowISO := now.Format(time.RFC3339)
			rankKey := p.rs.KeyPrefix() + "rank:" + id
			_ = p.rs.Client().HSet(ctx, rankKey,
				"rank", strconv.Itoa(u.rank),
				"updated_at", nowISO,
				"quarantined", boolStr(u.quar),
				"uptime_connected", strconv.Itoa(u.cand.ConnectedIntervals),
				"uptime_expected", strconv.Itoa(u.cand.ExpectedIntervals),
			).Err()
			_ = p.rs.Client().Set(ctx, p.rs.KeyPrefix()+"rank-state:"+id, u.stateBytes, rankingWindowDuration).Err()
		}
		unlockNode()
		updates = append(updates, u)
	}

	if len(updates) == 0 {
		return nil
	}
	return p.st.WithLock(func(tx *store.Tx) error {
		for _, u := range updates {
			if rec, ok := tx.Nodes[u.nodeID]; ok && rec != nil {
				r := u.rank
				rec.Rank = &r
				t := now
				rec.RankUpdatedAt = &t
				rec.RankScore = ComputeRankScore(rec, now)
				rec.RankStateJSON = u.stateBytes
				if u.quar {
					rec.Status = "quarantined"
					rec.ActiveSlots = 0
					rec.RankScore = 0
				}
				if u.hasUptime {
					up := u.uptime
					rec.UptimeRatio = &up
				}
				if u.hasSucc {
					sr := u.succRatio
					rec.SuccessRatio = &sr
				}
			}
		}
		return nil
	})
}

func (p *Processor) sendDLQ(ctx context.Context, topic string, partition int32, offset int64, errCode, srcID string, now time.Time) error {
	if p.bus == nil {
		return nil
	}
	ts := now.Format(time.RFC3339Nano)
	dlqEnv := events.EventEnvelope{
		V:          1,
		EventID:    uuid.NewString(),
		EventType:  "event.invalid",
		OccurredAt: ts,
		ObservedAt: ts,
		Sequence:   1,
		Payload: map[string]any{
			"source_topic":    topic,
			"partition":       partition,
			"offset":          offset,
			"error_code":      errCode,
			"source_event_id": srcID,
		},
	}
	return p.bus.Publish(ctx, events.TopicEventsDLQ, dlqEnv.EventID, dlqEnv)
}

func asFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int64:
		return float64(x), true
	case int:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	}
	return 0, false
}
