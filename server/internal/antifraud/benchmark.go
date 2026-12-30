package antifraud

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/johnlrt/deliciouscow/server/internal/events"
	"github.com/johnlrt/deliciouscow/server/internal/observability"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/ws"
)

const (
	BenchmarkVersion      = "bench-v1"
	BenchmarkMaxTokens    = 256
	MinVerifiedTPS        = 2.0
	MaxVerifiedFirstTok   = 30 * time.Second
	CapacityHeadroomRatio = 0.80 // 20% memory headroom per C6
	MaxVerifiedCapBytes   = uint64(24) << 30
)

var (
	ErrModelDisqualified = errors.New("model failed two consecutive benchmark challenges")
)

type BenchmarkChallenge struct {
	BenchmarkID         string
	Version             string
	NodeID              string
	ModelID             string
	CatalogVersion      string
	PromptNonce         string
	MaxTokens           int
	RequiredConcurrency int
	LeaseIDs            []string
}

type BenchmarkOutcome struct {
	Passed             bool
	Disqualified       bool
	VerifiedTPS        float64
	CalibratedMaxSlots int
	SafeCapacityBytes  uint64
	FailureReason      string
}

// BenchmarkTracker evaluates C6 capacity/speed benchmarks using server-measured timings & token counts,
// reserving 20% memory headroom and disqualifying models after 2 consecutive <2 tok/s or >30s TTFT runs.
type BenchmarkTracker struct {
	st                store.Store
	bus               events.Bus
	Metrics           *observability.Metrics
	BenchmarkFailures atomic.Int64

	mu          sync.Mutex
	consecFails map[string]int // nodeID:modelID -> consecutive failure count
}

func NewBenchmarkTracker(st store.Store, bus events.Bus) *BenchmarkTracker {
	return &BenchmarkTracker{
		st:          st,
		bus:         bus,
		consecFails: make(map[string]int),
	}
}

func NewChallenge(nodeID, modelID, catalogVer string, requiredConcurrency int, leaseIDs []string) BenchmarkChallenge {
	if requiredConcurrency < 1 {
		requiredConcurrency = 1
	}
	var nonceBytes [8]byte
	_, _ = rand.Read(nonceBytes[:])
	return BenchmarkChallenge{
		BenchmarkID:         uuid.NewString(),
		Version:             BenchmarkVersion,
		NodeID:              nodeID,
		ModelID:             modelID,
		CatalogVersion:      catalogVer,
		PromptNonce:         hex.EncodeToString(nonceBytes[:]),
		MaxTokens:           BenchmarkMaxTokens,
		RequiredConcurrency: requiredConcurrency,
		LeaseIDs:            leaseIDs,
	}
}

func (b *BenchmarkTracker) EvaluateBenchmark(ctx context.Context, in ws.BenchmarkEvalInput) (*ws.BenchmarkEvalOutcome, error) {
	ch := BenchmarkChallenge{
		BenchmarkID:         in.BenchmarkID,
		Version:             BenchmarkVersion,
		NodeID:              in.NodeID,
		ModelID:             in.ModelID,
		CatalogVersion:      in.CatalogVersion,
		MaxTokens:           BenchmarkMaxTokens,
		RequiredConcurrency: in.RequiredConcurrency,
	}
	res, err := b.RecordResultWithOutputs(ctx, ch, in.CompletedSlots, in.VerifiedOutputTokens, in.TotalElapsed, in.FirstTokenElapsed, in.ReportedPeakVRAMBytes, in.EstimatedPerSlotBytes, in.SlotOutputs)
	if err != nil || res == nil {
		return nil, err
	}
	return &ws.BenchmarkEvalOutcome{
		Passed:             res.Passed,
		Disqualified:       res.Disqualified,
		VerifiedTPS:        res.VerifiedTPS,
		CalibratedMaxSlots: res.CalibratedMaxSlots,
		SafeCapacityBytes:  res.SafeCapacityBytes,
		FailureReason:      res.FailureReason,
	}, nil
}

func verifyBenchmarkOutputCoherence(slotOutputs []string) (bool, string) {
	for _, raw := range slotOutputs {
		if !utf8.ValidString(raw) {
			return false, "invalid_utf8_output"
		}
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return false, "empty_benchmark_output"
		}
		toks := strings.Fields(trimmed)
		var nums []int
		for _, tok := range toks {
			clean := strings.Trim(tok, ",.;:()[]{}")
			if n, err := strconv.Atoi(clean); err == nil {
				nums = append(nums, n)
			}
		}
		if len(nums) >= 8 {
			uniq := make(map[int]struct{}, len(nums))
			for _, n := range nums {
				uniq[n] = struct{}{}
			}
			if len(uniq) <= 2 {
				return false, "incoherent_numeric_sequence"
			}
		}
		if isDegenerateRepetition(trimmed) {
			return false, "degenerate_output_repetition"
		}
	}
	return true, ""
}

func (b *BenchmarkTracker) RecordResult(
	ctx context.Context,
	ch BenchmarkChallenge,
	completedSlots int,
	verifiedOutputTokens int,
	totalElapsed time.Duration,
	firstTokenElapsed time.Duration,
	reportedPeakVRAM uint64,
	estimatedPerSlotBytes uint64,
) (*BenchmarkOutcome, error) {
	return b.RecordResultWithOutputs(ctx, ch, completedSlots, verifiedOutputTokens, totalElapsed, firstTokenElapsed, reportedPeakVRAM, estimatedPerSlotBytes, nil)
}

func (b *BenchmarkTracker) RecordResultWithOutputs(
	ctx context.Context,
	ch BenchmarkChallenge,
	completedSlots int,
	verifiedOutputTokens int,
	totalElapsed time.Duration,
	firstTokenElapsed time.Duration,
	reportedPeakVRAM uint64,
	estimatedPerSlotBytes uint64,
	slotOutputs []string,
) (*BenchmarkOutcome, error) {
	now := time.Now().UTC()
	if b.st != nil {
		now = b.st.Now().UTC()
	}

	out := &BenchmarkOutcome{}
	if totalElapsed <= 0 {
		totalElapsed = time.Millisecond
	}
	tps := float64(verifiedOutputTokens) / totalElapsed.Seconds()
	out.VerifiedTPS = tps

	safeCap := uint64(math.Floor(float64(reportedPeakVRAM) * CapacityHeadroomRatio))
	if safeCap > MaxVerifiedCapBytes {
		safeCap = MaxVerifiedCapBytes
	}
	if estimatedPerSlotBytes > 0 && completedSlots > 0 {
		demonstratedCap := uint64(completedSlots) * estimatedPerSlotBytes
		if safeCap > demonstratedCap {
			safeCap = demonstratedCap
		}
	}
	out.SafeCapacityBytes = safeCap

	failReason := ""
	if completedSlots < ch.RequiredConcurrency {
		failReason = "incomplete_concurrent_slots"
	} else if tps < MinVerifiedTPS {
		failReason = "throughput_below_2_tps"
	} else if firstTokenElapsed > MaxVerifiedFirstTok {
		failReason = "first_token_latency_exceeded_30s"
	} else if len(slotOutputs) > 0 {
		if ok, reason := verifyBenchmarkOutputCoherence(slotOutputs); !ok {
			failReason = reason
		}
	}

	key := ch.NodeID + ":" + ch.ModelID
	if failReason != "" {
		var count int
		if rs, ok := b.st.(*store.RedisStore); ok && rs != nil {
			if n, rErr := rs.Client().HIncrBy(ctx, rs.KeyPrefix()+"benchmark-fails", key, 1).Result(); rErr == nil {
				count = int(n)
			}
		}
		b.mu.Lock()
		if count > 0 {
			b.consecFails[key] = count
		} else {
			b.consecFails[key]++
			count = b.consecFails[key]
		}
		b.mu.Unlock()
		out.Passed = false
		out.FailureReason = failReason
		if count >= 2 {
			out.Disqualified = true
		}
		b.BenchmarkFailures.Add(1)
	} else {
		if rs, ok := b.st.(*store.RedisStore); ok && rs != nil {
			_ = rs.Client().HDel(ctx, rs.KeyPrefix()+"benchmark-fails", key).Err()
		}
		b.mu.Lock()
		b.consecFails[key] = 0
		b.mu.Unlock()
		out.Passed = true
		slots := completedSlots
		if estimatedPerSlotBytes > 0 && safeCap > 0 {
			if q := safeCap / estimatedPerSlotBytes; q <= math.MaxInt && int(q) < slots {
				slots = int(q)
			}
		}
		if slots < 1 {
			slots = 1
		}
		out.CalibratedMaxSlots = slots
	}

	if b.st != nil {
		if wErr := b.st.WithLock(func(tx *store.Tx) error {
			rec, ok := tx.Nodes[ch.NodeID]
			if !ok {
				return nil
			}
			if out.Passed {
				benchAt := now
				rec.LastBenchmarkAt = &benchAt
				capCopy := safeCap
				rec.VerifiedCapacityBytes = &capCopy
				tpsCopy := out.VerifiedTPS
				rec.ThroughputTPS = &tpsCopy
				for i := range rec.Models {
					if rec.Models[i].ModelID == ch.ModelID {
						rec.Models[i].MaxSlots = out.CalibratedMaxSlots
						rec.Models[i].VerifiedCapacityBytes = safeCap
						break
					}
				}
			} else if out.Disqualified {
				for i := range rec.Models {
					if rec.Models[i].ModelID == ch.ModelID {
						rec.Models[i].State = "failed"
						rec.Models[i].MaxSlots = 0
						break
					}
				}
			}
			store.EmitEventLocked(tx, rec.OwnerAccountID, "nodes", rec.ID)
			return nil
		}); wErr != nil {
			return nil, wErr
		}
	}

	nodeCopy := ch.NodeID
	_ = events.AppendOutbox(ctx, b.st, b.bus, events.StreamOutboxNode, events.TopicNodeEvents, ch.NodeID, events.EventEnvelope{
		V:          1,
		EventID:    uuid.NewString(),
		EventType:  "node.benchmark",
		OccurredAt: now.Format(time.RFC3339Nano),
		ObservedAt: now.Format(time.RFC3339Nano),
		NodeID:     &nodeCopy,
		Payload: map[string]any{
			"benchmark_id":           ch.BenchmarkID,
			"model_id":               ch.ModelID,
			"tested_capacity_bytes":  out.SafeCapacityBytes,
			"verified_slots":         out.CalibratedMaxSlots,
			"verified_output_tokens": verifiedOutputTokens,
			"elapsed_ms":             totalElapsed.Milliseconds(),
			"passed":                 out.Passed,
			"disqualified":           out.Disqualified,
		},
	})
	return out, nil
}
