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

	mu    sync.Mutex
	state map[string]*NodeMetrics
}

func NewProcessor(st store.Store, bus events.Bus, group string) *Processor {
	if group == "" {
		group = "ranker-v1"
	}
	rs, _ := st.(*store.RedisStore)
	return &Processor{
		st:    st,
		rs:    rs,
		bus:   bus,
		group: group,
		state: make(map[string]*NodeMetrics),
	}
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
	m := p.state[nodeID]
	if m == nil {
		if redisLoaded != nil {
			m = redisLoaded
			m.NodeID = nodeID
		} else {
			m = &NodeMetrics{NodeID: nodeID}
		}
		p.state[nodeID] = m
	}

	// Sync quarantine/revoked flags and persisted ranking state from authoritative store if present.
	if p.st != nil {
		_ = p.st.WithReadLock(func(tx *store.Tx) error {
			if rec, ok := tx.Nodes[nodeID]; ok {
				if redisLoaded == nil && len(rec.RankStateJSON) > 0 && m.WindowStart.IsZero() && len(m.HeartbeatSamples) == 0 && len(m.AttemptSamples) == 0 {
					var persisted NodeMetrics
					if json.Unmarshal(rec.RankStateJSON, &persisted) == nil {
						*m = persisted
						m.NodeID = nodeID
					}
				}
				if m.WindowStart.IsZero() && !rec.CreatedAt.IsZero() {
					m.WindowStart = rec.CreatedAt.UTC()
				}
				m.Quarantined = rec.Status == "quarantined"
				m.Revoked = rec.RevokedAt != nil
				if rec.VerifiedCapacityBytes != nil && *rec.VerifiedCapacityBytes > m.TestedCapacityBytes {
					m.TestedCapacityBytes = *rec.VerifiedCapacityBytes
					m.Benchmarked = true
				}
				if rec.ThroughputTPS != nil && *rec.ThroughputTPS > m.MeasuredTPS {
					m.MeasuredTPS = *rec.ThroughputTPS
				}
			}
			return nil
		})
	}

	// Reject out-of-order stale sequences for the same session.
	if sessID != "" && m.SessionID == sessID && env.Sequence > 0 && env.Sequence <= m.LastSeq {
		p.mu.Unlock()
		return false, ComputeC6Rank(*m), nil
	}
	if sessID != "" {
		if m.SessionID != sessID {
			m.SessionID = sessID
			m.LastSeq = 0
		}
		if env.Sequence > m.LastSeq {
			m.LastSeq = env.Sequence
		}
	}

	var succInc, finInc, hbInc bool
	var latSample int64 = -1
	hbInterval := time.Duration(contracts.HeartbeatIntervalMS) * time.Millisecond

	switch env.EventType {
	case "node.join":
		m.HeartbeatSamples = append(m.HeartbeatSamples, now)
		hbInc = true
	case "node.heartbeat":
		m.HeartbeatSamples = append(m.HeartbeatSamples, now)
		hbInc = true
		if l, ok := asFloat(env.Payload["latency_ms"]); ok && l >= 0 {
			latSample = int64(l)
			m.LatencySamples = append(m.LatencySamples, LatencySample{At: now, MS: latSample})
		}
	case "node.benchmark":
		passed, _ := env.Payload["passed"].(bool)
		if capB, ok := asFloat(env.Payload["tested_capacity_bytes"]); ok && capB > 0 {
			m.TestedCapacityBytes = uint64(capB)
		}
		if tok, ok := asFloat(env.Payload["verified_output_tokens"]); ok {
			if el, ok2 := asFloat(env.Payload["elapsed_ms"]); ok2 && el > 0 {
				m.MeasuredTPS = (tok * 1000.0) / el
			}
		}
		if passed {
			m.Benchmarked = true
		}
	case "node.request_outcome":
		outcome, _ := env.Payload["outcome"].(string)
		switch outcome {
		case "success":
			m.AttemptSamples = append(m.AttemptSamples, AttemptSample{At: now, Success: true})
			finInc = true
			succInc = true
		case "failure":
			m.AttemptSamples = append(m.AttemptSamples, AttemptSample{At: now, Success: false})
			finInc = true
		}
		if ft, ok := asFloat(env.Payload["first_token_ms"]); ok && ft >= 0 {
			latSample = int64(ft)
			m.LatencySamples = append(m.LatencySamples, LatencySample{At: now, MS: latSample})
		}
		if claimDev, _ := env.Payload["claim_deviation"].(bool); claimDev {
			m.Quarantined = true
		}
	case "node.quarantined":
		m.Quarantined = true
	case "node.leave":
		// Preserve metrics on clean disconnect.
	}

	m.syncRolling24h(now, hbInterval)
	rank := ComputeC6Rank(*m)
	snap := *m
	stateBytes, _ := json.Marshal(snap)
	p.mu.Unlock()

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
		).Result()
		if lErr != nil {
			return false, rank, lErr
		}
		arr, _ := res.([]any)
		if len(arr) >= 1 {
			if code, ok := arr[0].(int64); ok && code == 0 {
				return false, rank, nil
			}
		}
		_ = p.rs.Client().Set(ctx, p.rs.KeyPrefix()+"rank-state:"+nodeID, stateBytes, rankingWindowDuration).Err()
	}

	if p.st != nil {
		_ = p.st.WithLock(func(tx *store.Tx) error {
			if rec, ok := tx.Nodes[nodeID]; ok {
				r := rank
				rec.Rank = &r
				t := now
				rec.RankUpdatedAt = &t
				rec.RankScore = float64(rank)
				rec.RankStateJSON = stateBytes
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
		})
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
