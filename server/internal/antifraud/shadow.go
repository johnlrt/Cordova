package antifraud

import (
	"context"
	"errors"
	"hash/fnv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/johnlrt/deliciouscow/server/internal/events"
	"github.com/johnlrt/deliciouscow/server/internal/ledger"
	"github.com/johnlrt/deliciouscow/server/internal/observability"
	"github.com/johnlrt/deliciouscow/server/internal/router"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/types"
	"github.com/johnlrt/deliciouscow/server/internal/ws"
)

// verificationBudgetMu serializes remaining-budget check + ExecPayShadow across shadow and canary verification.
var verificationBudgetMu sync.Mutex

const (
	DefaultShadowSampleRate = 0.01                       // 1% dispatch-time verification sampling per PLAN/A11
	DefaultSeedBudget       = types.Money(1_000_000_000) // 1e9 piconero seed per A19
	RevenueBudgetRatio      = 0.05                       // 5% platform equity revenue allocation
)

var (
	ErrNoForeignOwner  = errors.New("no foreign owner node available for shadow sample")
	ErrBudgetExhausted = errors.New("a19 shadow verification budget exhausted")
)

type ShadowRunnerFunc func(ctx context.Context, targetNodeID, leaseID string) (shadowOutput string, outTokens int, elapsed time.Duration, viaTor bool, err error)

type ShadowOutcome struct {
	Sampled            bool
	PaidPiconero       types.Money
	Plausible          bool
	SuspiciousMismatch bool
	ShortfallReason    string
	ForeignNodeID      string
	ForeignOwnerID     string
}

type ShadowSampler struct {
	Rate                    float64
	SeedBudget              types.Money
	ShortfallNoForeignOwner atomic.Int64
	ShortfallBudget         atomic.Int64
	SamplesPaid             atomic.Int64
	Metrics                 *observability.Metrics
	OnMismatch              func(ctx context.Context, primaryNodeID, requestID string, outcome *ShadowOutcome)
}

// EscalateShadowMismatch quarantines and holds a node for a confirmed a11_shadow_mismatch.
func (s *ShadowSampler) EscalateShadowMismatch(
	ctx context.Context,
	st store.Store,
	rtr *router.Router,
	hub *ws.Hub,
	bus events.Bus,
	primaryNodeID string,
	requestID string,
) error {
	now := time.Now().UTC()
	if st != nil {
		now = st.Now().UTC()
	}
	_, err := QuarantineAndHoldNode(ctx, st, rtr, hub, bus, primaryNodeID, "system:a11", "a11_shadow_mismatch:"+requestID, now)
	return err
}

func NewShadowSampler(rate float64) *ShadowSampler {
	if rate <= 0 || rate > 1 {
		rate = DefaultShadowSampleRate
	}
	return &ShadowSampler{
		Rate:       rate,
		SeedBudget: DefaultSeedBudget,
	}
}

// ShouldSample selects A11 sampling deterministically at dispatch time based on rate (default 1%).
func (s *ShadowSampler) ShouldSample(requestID string) bool {
	if s == nil || s.Rate <= 0 {
		return false
	}
	if s.Rate >= 1.0 {
		return true
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(requestID))
	frac := float64(h.Sum64()%10000) / 10000.0
	return frac < s.Rate
}

// RemainingVerificationBudget computes the A19 verification budget:
// seed (1e9 piconero) + 5% of platform equity minus verification_expense using exact integer arithmetic.
func RemainingVerificationBudget(ctx context.Context, st store.Store, seedBudget types.Money) (types.Money, error) {
	if st == nil {
		return 0, errors.New("store is required")
	}
	if seedBudget < 0 || seedBudget > ledger.MaxMoney {
		return 0, ledger.ErrInvalidAmount
	}
	pb, err := ledger.GetPlatformBalances(ctx, st)
	if err != nil {
		return 0, err
	}
	revShare := types.Money(0)
	if pb.Equity > 0 {
		revShare = pb.Equity / 20
	}
	totalBudget := ledger.MaxMoney
	if seedBudget <= ledger.MaxMoney-revShare {
		totalBudget = seedBudget + revShare
	}
	if pb.VerificationExpense >= totalBudget {
		return 0, nil
	}
	return totalBudget - pb.VerificationExpense, nil
}

// RemainingBudget computes A19 budget: seed (1e9 piconero) + 5% of platform equity minus verification_expense.
func (s *ShadowSampler) RemainingBudget(ctx context.Context, st store.Store) (types.Money, error) {
	return RemainingVerificationBudget(ctx, st, s.SeedBudget)
}

// Execute runs in-RAM shadow sampling targeting a foreign-owner node without exposing output to the caller
// or persisting prompt/output text anywhere. Funds verified shadow work strictly from the A19 verification budget.
func (s *ShadowSampler) Execute(
	ctx context.Context,
	st store.Store,
	rtr *router.Router,
	model types.Model,
	requestID string,
	primaryNodeID string,
	primaryOwnerID string,
	primaryOutput string,
	inputTokens int,
	runner ShadowRunnerFunc,
) (*ShadowOutcome, error) {
	ch := make(chan string, 1)
	ch <- primaryOutput
	close(ch)
	return s.ExecuteConcurrent(ctx, st, rtr, model, requestID, primaryNodeID, primaryOwnerID, ch, inputTokens, runner)
}

// ExecuteConcurrent runs A11 shadow inference concurrently with the primary request and compares
// against primaryOutput delivered on primaryCh within the active request lifetime.
func (s *ShadowSampler) ExecuteConcurrent(
	ctx context.Context,
	st store.Store,
	rtr *router.Router,
	model types.Model,
	requestID string,
	primaryNodeID string,
	primaryOwnerID string,
	primaryCh <-chan string,
	inputTokens int,
	runner ShadowRunnerFunc,
) (*ShadowOutcome, error) {
	out := &ShadowOutcome{}
	var shadowOutput string
	defer func() {
		// Ensure shadow text is cleared from active scope before returning (no persistence).
		shadowOutput = ""
	}()

	if rtr == nil || runner == nil {
		s.ShortfallNoForeignOwner.Add(1)
		out.ShortfallReason = "no_router_or_runner"
		return out, nil
	}

	claim, err := rtr.RouteAndClaim(ctx, router.RouteRequest{
		ModelID:       model.ID,
		RequestID:     requestID,
		AttemptID:     uuid.NewString(),
		LeaseID:       uuid.NewString(),
		ExcludeNodes:  map[string]bool{primaryNodeID: true},
		ExcludeOwners: map[string]bool{primaryOwnerID: true},
	})
	if err != nil || claim == nil || claim.OwnerAccountID == primaryOwnerID {
		s.ShortfallNoForeignOwner.Add(1)
		out.ShortfallReason = "no_foreign_owner"
		return out, nil
	}
	defer func() {
		relCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = rtr.ReleaseLease(relCtx, claim.LeaseID)
		cancel()
	}()

	out.Sampled = true
	out.ForeignNodeID = claim.NodeID
	out.ForeignOwnerID = claim.OwnerAccountID

	shadowText, outTok, elapsed, viaTor, runErr := runner(ctx, claim.NodeID, claim.LeaseID)
	shadowOutput = shadowText
	if runErr != nil {
		return out, nil
	}

	var primaryOutput string
	if primaryCh != nil {
		select {
		case pOut, ok := <-primaryCh:
			if !ok {
				return out, nil
			}
			primaryOutput = pOut
		case <-ctx.Done():
			return out, nil
		}
	}
	defer func() {
		primaryOutput = ""
	}()

	// Validate plausibility before paying the foreign shadow node.
	plaus, suspicious := ComparePlausibility(primaryOutput, shadowOutput, elapsed, viaTor)
	out.Plausible = plaus
	out.SuspiciousMismatch = suspicious
	if suspicious && s.OnMismatch != nil {
		s.OnMismatch(ctx, primaryNodeID, requestID, out)
	}

	inRate, _ := types.ParseMoney(string(model.InputRatePiconeroPerMillion))
	outRate, _ := types.ParseMoney(string(model.OutputRatePiconeroPerMillion))
	_, shadowCredit, _, calcErr := ledger.ComputeSettlement(inputTokens, outTok, inRate, outRate, model.OwnerShareBps)
	if calcErr != nil || shadowCredit <= 0 {
		shadowCredit = 1
	}

	now := time.Now().UTC()
	if st != nil {
		now = st.Now().UTC()
	}

	verificationBudgetMu.Lock()
	rem, bErr := s.RemainingBudget(ctx, st)
	if bErr != nil || rem < shadowCredit {
		verificationBudgetMu.Unlock()
		s.ShortfallBudget.Add(1)
		out.ShortfallReason = "budget_exhausted"
		return out, nil
	}
	applied, err := ledger.ExecPayShadow(ctx, st, "shadow:"+requestID, claim.OwnerAccountID, requestID, shadowCredit, now)
	verificationBudgetMu.Unlock()
	if err != nil {
		return out, err
	}
	if applied && shadowCredit > 0 {
		if rErr := store.RecordEarningLot(ctx, st, &store.EarningLot{
			ID:             "shadow:" + requestID,
			SettlementID:   "shadow:" + requestID,
			NodeID:         claim.NodeID,
			OwnerAccountID: claim.OwnerAccountID,
			AmountPiconero: shadowCredit,
			Status:         "pending",
			MaturesAt:      now.Add(24 * time.Hour),
			CreatedAt:      now,
		}); rErr != nil {
			return out, rErr
		}
	}
	out.PaidPiconero = shadowCredit
	s.SamplesPaid.Add(1)
	if s.Metrics != nil {
		s.Metrics.ShadowSamplesTotal.Add(1)
	}
	return out, nil
}

// ComparePlausibility checks semantic/structural plausibility in RAM while tolerating
// legitimate stochastic generation divergence, batching differences, and Tor latency.
func ComparePlausibility(primaryOut, shadowOut string, elapsed time.Duration, viaTor bool) (plausible bool, suspicious bool) {
	p := strings.TrimSpace(primaryOut)
	sh := strings.TrimSpace(shadowOut)
	if !utf8.ValidString(p) {
		return false, true
	}
	// If primary emitted empty output while foreign node generated substantial coherent text, flag signal.
	if len(p) == 0 && len(sh) >= 24 {
		return false, true
	}
	// Detect degenerate repeated single-character fabrication (e.g., "aaaaaaaaaaaa...").
	if len(p) >= 24 && uniqueRunes(p) <= 2 && uniqueRunes(sh) >= 8 {
		return false, true
	}
	// Legitimate stochastic divergence & slow Tor latencies MUST NOT be treated as automatic theft.
	_ = elapsed
	_ = viaTor
	return true, false
}

func uniqueRunes(s string) int {
	seen := make(map[rune]struct{})
	for _, r := range s {
		seen[r] = struct{}{}
		if len(seen) > 16 {
			break
		}
	}
	return len(seen)
}
