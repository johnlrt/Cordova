package antifraud

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/johnlrt/deliciouscow/server/internal/events"
	"github.com/johnlrt/deliciouscow/server/internal/ledger"
	"github.com/johnlrt/deliciouscow/server/internal/observability"
	"github.com/johnlrt/deliciouscow/server/internal/router"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/tokenizer"
	"github.com/johnlrt/deliciouscow/server/internal/types"
	"github.com/johnlrt/deliciouscow/server/internal/ws"
)

type Canary struct {
	ID             string
	Version        string
	A              int64
	B              int64
	C              int64
	ExpectedSum    int64
	ExpectedParity string
	Nonce          string
	Prompt         string
}

// GenerateCanary creates a randomized property-tested arithmetic + JSON canary (never fixed byte-identical prose).
func GenerateCanary(rngBytes []byte) Canary {
	if len(rngBytes) < 16 {
		rngBytes = make([]byte, 16)
		_, _ = rand.Read(rngBytes)
	}
	a := int64(binary.BigEndian.Uint16(rngBytes[0:2])%900) + 100
	b := int64(binary.BigEndian.Uint16(rngBytes[2:4])%90) + 10
	c := int64(binary.BigEndian.Uint16(rngBytes[4:6])%500) + 1
	nonce := hex.EncodeToString(rngBytes[6:12])
	sum := (a * b) + c
	parity := "odd"
	if sum%2 == 0 {
		parity = "even"
	}
	prompt := fmt.Sprintf(
		"Compute (%d * %d) + %d. Reply with strictly valid JSON matching {\"sum\": <integer>, \"parity\": \"even\"|\"odd\", \"nonce\": %q}.",
		a, b, c, nonce,
	)
	return Canary{
		ID:             uuid.NewString(),
		Version:        "canary-v1",
		A:              a,
		B:              b,
		C:              c,
		ExpectedSum:    sum,
		ExpectedParity: parity,
		Nonce:          nonce,
		Prompt:         prompt,
	}
}

// VerifyCanary checks semantic & syntactic JSON invariants rather than brittle string matching.
func VerifyCanary(c Canary, output string) (bool, string) {
	trimmed := strings.TrimSpace(output)
	start := strings.IndexByte(trimmed, '{')
	end := strings.LastIndexByte(trimmed, '}')
	if start < 0 || end <= start {
		return false, "no_json_object"
	}
	var parsed struct {
		Sum    *int64 `json:"sum"`
		Parity string `json:"parity"`
		Nonce  string `json:"nonce"`
	}
	if err := json.Unmarshal([]byte(trimmed[start:end+1]), &parsed); err != nil {
		return false, "invalid_json"
	}
	if parsed.Sum == nil || *parsed.Sum != c.ExpectedSum {
		return false, "wrong_sum"
	}
	if strings.ToLower(strings.TrimSpace(parsed.Parity)) != c.ExpectedParity {
		return false, "wrong_parity"
	}
	if strings.TrimSpace(parsed.Nonce) != c.Nonce {
		return false, "wrong_nonce"
	}
	return true, ""
}

// CanaryRunnerFunc executes a single in-RAM canary prompt against targetNodeID and returns output text and verified token count.
type CanaryRunnerFunc func(ctx context.Context, targetNodeID, leaseID string, model types.Model, prompt string) (output string, outTokens int, err error)

// CanaryScheduler periodically dispatches synthetic A19/T02 canaries to online nodes within the A19 verification budget.
type CanaryScheduler struct {
	Store          store.Store
	Router         *router.Router
	Hub            *ws.Hub
	Bus            events.Bus
	Metrics        *observability.Metrics
	Tokenizer      tokenizer.Tokenizer
	Catalog        []types.Model
	SeedBudget     types.Money
	DailyBudgetCap types.Money // optional daily cap enforced atomically via cv:v1:verif-budget:<YYYY-MM-DD>
	Interval       time.Duration
	Runner         CanaryRunnerFunc

	mu     sync.Mutex
	cursor int
}

func NewCanaryScheduler(
	st store.Store,
	rtr *router.Router,
	hub *ws.Hub,
	bus events.Bus,
	metrics *observability.Metrics,
	catalog []types.Model,
	runner CanaryRunnerFunc,
) *CanaryScheduler {
	return &CanaryScheduler{
		Store:      st,
		Router:     rtr,
		Hub:        hub,
		Bus:        bus,
		Metrics:    metrics,
		Catalog:    catalog,
		SeedBudget: DefaultSeedBudget,
		Interval:   5 * time.Minute,
		Runner:     runner,
	}
}

func (s *CanaryScheduler) RemainingBudget(ctx context.Context) (types.Money, error) {
	return RemainingVerificationBudget(ctx, s.Store, s.SeedBudget)
}

// CheckNode runs one synthetic canary check on nodeID under the A19 verification budget and quarantines on failure (T02).
func (s *CanaryScheduler) CheckNode(ctx context.Context, nodeID string, model types.Model) (passed bool, skipped bool, err error) {
	if s == nil || s.Store == nil || s.Runner == nil {
		return false, true, nil
	}
	rem, err := s.RemainingBudget(ctx)
	if err != nil || rem <= 0 {
		return false, true, err
	}

	var ownerID string
	var status string
	_ = s.Store.WithReadLock(func(tx *store.Tx) error {
		if rec, ok := tx.Nodes[nodeID]; ok && rec != nil && rec.RevokedAt == nil {
			ownerID = rec.OwnerAccountID
			status = rec.Status
		}
		return nil
	})
	if ownerID == "" || status != "online" {
		return false, true, nil
	}

	c := GenerateCanary(nil)
	var out string
	defer func() {
		c.Prompt = ""
		out = ""
	}()

	leaseID := uuid.NewString()
	requestID := uuid.NewString()
	attemptID := uuid.NewString()
	if s.Router != nil {
		claim, rErr := s.Router.ClaimNodeLease(ctx, nodeID, router.RouteRequest{
			ModelID:   model.ID,
			RequestID: requestID,
			AttemptID: attemptID,
			LeaseID:   leaseID,
		})
		if rErr != nil || claim == nil {
			return false, true, rErr
		}
		if claim.NodeID != nodeID {
			relCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = s.Router.ReleaseLease(relCtx, claim.LeaseID)
			cancel()
			return false, true, fmt.Errorf("claimed unexpected node %q for %q", claim.NodeID, nodeID)
		}
		ownerID = claim.OwnerAccountID
		leaseID = claim.LeaseID
		defer func() {
			relCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = s.Router.ReleaseLease(relCtx, leaseID)
			cancel()
		}()
	}

	out, outTok, runErr := s.Runner(ctx, nodeID, leaseID, model, c.Prompt)
	if runErr != nil {
		return false, true, runErr
	}

	now := s.Store.Now().UTC()
	ok, reason := VerifyCanary(c, out)
	if !ok {
		if s.Metrics != nil {
			s.Metrics.CanaryFailuresTotal.Add(1)
		}
		_, qErr := QuarantineAndHoldNode(ctx, s.Store, s.Router, s.Hub, s.Bus, nodeID, "system:t02", "t02_canary_failure:"+reason, now)
		if qErr != nil {
			return false, false, qErr
		}
		log.Printf("antifraud canary failed: node_id=%s reason=%s", nodeID, reason)
		return false, false, nil
	}

	inTok := (len(c.Prompt) + 3) / 4
	if s.Tokenizer != nil {
		if prep, pErr := tokenizer.PrepareInput(s.Tokenizer, model.ID, []tokenizer.ChatMessage{{Role: "user", Content: c.Prompt}}); pErr == nil && prep.InputTokens > 0 {
			inTok = prep.InputTokens
		}
	}
	inRate, _ := types.ParseMoney(string(model.InputRatePiconeroPerMillion))
	outRate, _ := types.ParseMoney(string(model.OutputRatePiconeroPerMillion))
	_, credit, _, calcErr := ledger.ComputeSettlement(inTok, outTok, inRate, outRate, model.OwnerShareBps)
	if calcErr != nil || credit <= 0 {
		credit = 1
	}

	applied, err := ledger.ExecPayShadowWithBudget(ctx, s.Store, "canary:"+c.ID, ownerID, "canary:"+c.ID, credit, s.SeedBudget, s.DailyBudgetCap, now)
	if errors.Is(err, ledger.ErrBudgetExhausted) {
		return false, true, nil
	}
	if err != nil {
		return false, true, err
	}
	if applied && credit > 0 {
		if rErr := store.RecordEarningLot(ctx, s.Store, &store.EarningLot{
			ID:             "canary:" + c.ID,
			SettlementID:   "canary:" + c.ID,
			NodeID:         nodeID,
			OwnerAccountID: ownerID,
			AmountPiconero: credit,
			Status:         "pending",
			MaturesAt:      now.Add(24 * time.Hour),
			CreatedAt:      now,
		}); rErr != nil {
			return false, true, rErr
		}
	}
	return true, false, nil
}

// RunOnce selects the next online node with a loaded catalog model and verifies one canary within A19 budget.
func (s *CanaryScheduler) RunOnce(ctx context.Context) {
	if s == nil || s.Store == nil || len(s.Catalog) == 0 {
		return
	}
	type candidate struct {
		nodeID string
		model  types.Model
	}
	catalogByID := make(map[string]types.Model, len(s.Catalog))
	for _, m := range s.Catalog {
		catalogByID[m.ID] = m
	}
	var list []candidate
	_ = s.Store.WithReadLock(func(tx *store.Tx) error {
		for nid, rec := range tx.Nodes {
			if rec == nil || rec.RevokedAt != nil || rec.Status != "online" {
				continue
			}
			for _, nm := range rec.Models {
				if nm.State == "loaded" {
					if m, ok := catalogByID[nm.ModelID]; ok {
						list = append(list, candidate{nodeID: nid, model: m})
						break
					}
				}
			}
		}
		return nil
	})
	if len(list) == 0 {
		return
	}
	sort.Slice(list, func(i, j int) bool { return list[i].nodeID < list[j].nodeID })
	s.mu.Lock()
	idx := s.cursor % len(list)
	s.cursor++
	s.mu.Unlock()
	runCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	_, _, _ = s.CheckNode(runCtx, list[idx].nodeID, list[idx].model)
}

// Start runs the periodic canary scheduler until ctx is canceled.
func (s *CanaryScheduler) Start(ctx context.Context) {
	if s == nil {
		return
	}
	interval := s.Interval
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.RunOnce(ctx)
		}
	}
}
