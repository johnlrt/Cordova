package antifraud

import (
	"context"
	"errors"
	"hash/fnv"
	"math"
	"strings"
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
	DailyBudgetCap          types.Money // optional daily cap enforced atomically via cv:v1:verif-budget:<YYYY-MM-DD>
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

	// Validate shadow output structure & non-degeneracy BEFORE paying the foreign shadow node (MESH-H4).
	if valid, reason := ValidateShadowOutput(shadowOutput); !valid {
		out.Plausible = false
		out.ShortfallReason = "invalid_shadow_output:" + reason
		return out, nil
	}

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

	applied, err := ledger.ExecPayShadowWithBudget(ctx, st, "shadow:"+requestID, claim.OwnerAccountID, requestID, shadowCredit, s.SeedBudget, s.DailyBudgetCap, now)
	if errors.Is(err, ledger.ErrBudgetExhausted) {
		s.ShortfallBudget.Add(1)
		out.ShortfallReason = "budget_exhausted"
		return out, nil
	}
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

// ValidateShadowOutput verifies that a shadow node returned non-empty, valid UTF-8, non-degenerate text
// before crediting verification compensation (MESH-H4).
func ValidateShadowOutput(shadowOut string) (bool, string) {
	sh := strings.TrimSpace(shadowOut)
	if !utf8.ValidString(sh) {
		return false, "invalid_utf8"
	}
	if len(sh) == 0 {
		return false, "empty"
	}
	if isDegenerateRepetition(sh) {
		return false, "degenerate_repetition"
	}
	return true, ""
}

// ComparePlausibility checks semantic/structural plausibility in RAM while tolerating
// legitimate stochastic generation divergence, batching differences, and Tor latency.
func ComparePlausibility(primaryOut, shadowOut string, elapsed time.Duration, viaTor bool) (plausible bool, suspicious bool) {
	p := strings.TrimSpace(primaryOut)
	sh := strings.TrimSpace(shadowOut)
	if !utf8.ValidString(p) || !utf8.ValidString(sh) {
		return false, true
	}
	// If primary emitted empty output while foreign node generated substantial coherent text, flag signal.
	if len(p) == 0 && len(sh) >= 24 {
		return false, true
	}
	// Detect extreme truncation / stubbing when shadow output is substantial.
	if len(sh) >= 120 && len(p)*10 < len(sh) {
		return false, true
	}
	// Detect degenerate repeated character/token fabrication.
	if len(p) >= 24 && isDegenerateRepetition(p) && !isDegenerateRepetition(sh) {
		return false, true
	}
	// Detect very low rune entropy fabrication on long outputs.
	if len(p) >= 64 && runeEntropy(p) < 1.5 && runeEntropy(sh) >= 2.5 {
		return false, true
	}
	pToks := normalizedTokens(p)
	shToks := normalizedTokens(sh)
	if len(pToks) >= 24 && len(shToks) >= 24 {
		if tokenDiversity(pToks) < 0.2 && tokenDiversity(shToks) >= 0.5 {
			return false, true
		}
		if jaccardOverlap(pToks, shToks) == 0 && jaccardOverlap(bigrams(pToks), bigrams(shToks)) == 0 {
			return false, true
		}
	}
	// Legitimate stochastic divergence & slow Tor latencies MUST NOT be treated as automatic theft.
	_ = elapsed
	_ = viaTor
	return true, false
}

func isDegenerateRepetition(s string) bool {
	if len(s) >= 24 && uniqueRunes(s) <= 2 {
		return true
	}
	toks := normalizedTokens(s)
	if len(toks) >= 8 {
		freq := make(map[string]int, len(toks))
		maxFreq := 0
		for _, tok := range toks {
			freq[tok]++
			if freq[tok] > maxFreq {
				maxFreq = freq[tok]
			}
		}
		if len(freq) == 1 || (float64(maxFreq)/float64(len(toks)) >= 0.85 && len(freq) <= 3) {
			return true
		}
	}
	if len(s) >= 64 && runeEntropy(s) < 1.0 {
		return true
	}
	return false
}

func runeEntropy(s string) float64 {
	counts := make(map[rune]int)
	total := 0
	for _, r := range s {
		counts[r]++
		total++
	}
	if total == 0 {
		return 0
	}
	var h float64
	ft := float64(total)
	for _, c := range counts {
		p := float64(c) / ft
		h -= p * math.Log2(p)
	}
	return h
}

func normalizedTokens(s string) []string {
	raw := strings.Fields(strings.ToLower(s))
	out := make([]string, 0, len(raw))
	for _, t := range raw {
		t = strings.Trim(t, ".,!?;:\"'()[]{}<>`~")
		if t != "" {
			out = append(out, t)
		}
	}
	return out
}

func tokenDiversity(toks []string) float64 {
	if len(toks) == 0 {
		return 0
	}
	seen := make(map[string]struct{}, len(toks))
	for _, t := range toks {
		seen[t] = struct{}{}
	}
	return float64(len(seen)) / float64(len(toks))
}

func bigrams(toks []string) []string {
	if len(toks) < 2 {
		return nil
	}
	out := make([]string, 0, len(toks)-1)
	for i := 0; i < len(toks)-1; i++ {
		out = append(out, toks[i]+" "+toks[i+1])
	}
	return out
}

func jaccardOverlap(a, b []string) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	setA := make(map[string]struct{}, len(a))
	for _, s := range a {
		setA[s] = struct{}{}
	}
	setB := make(map[string]struct{}, len(b))
	for _, s := range b {
		setB[s] = struct{}{}
	}
	inter := 0
	for s := range setA {
		if _, ok := setB[s]; ok {
			inter++
		}
	}
	union := len(setA) + len(setB) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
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
