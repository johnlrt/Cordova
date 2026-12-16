package ws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	contracts "github.com/johnlrt/deliciouscow/contracts/generated/go"
	"github.com/johnlrt/deliciouscow/server/internal/events"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/tokenizer"
	"github.com/johnlrt/deliciouscow/server/internal/types"
)

type NodeStateCallback func(nodeID, sessionID, ownerID, status string, models []types.NodeModel)

type ModelStateResp struct {
	ModelID        string  `json:"model_id"`
	State          string  `json:"state"`
	ArtifactSHA256 *string `json:"artifact_sha256"`
	ActiveSlots    int     `json:"active_slots"`
	MaxSlots       int     `json:"max_slots"`
	ReasonCode     *string `json:"reason_code"`
}

type ModelReadyResp struct {
	ModelID               string `json:"model_id"`
	CommandID             string `json:"command_id"`
	ArtifactSHA256        string `json:"artifact_sha256"`
	TokenizerSHA256       string `json:"tokenizer_sha256"`
	TemplateSHA256        string `json:"template_sha256"`
	MaxSlots              int    `json:"max_slots"`
	VerifiedCapacityBytes int64  `json:"verified_capacity_bytes"`
}

type ModelRejectError struct {
	ModelID   string
	CommandID string
	Code      string
	Retryable bool
}

func (e *ModelRejectError) Error() string {
	return fmt.Sprintf("model.reject (%s): %s", e.ModelID, e.Code)
}

func (h *Hub) SetNodeStateCallback(cb NodeStateCallback) {
	h.nodesMu.Lock()
	h.onNodeStateChange = cb
	h.nodesMu.Unlock()
}

func (h *Hub) notifyNodeStateChange(nodeID, sessionID, ownerID, status string, models []types.NodeModel) {
	h.nodesMu.RLock()
	cb := h.onNodeStateChange
	h.nodesMu.RUnlock()
	if cb != nil {
		modelsCopy := make([]types.NodeModel, len(models))
		copy(modelsCopy, models)
		cb(nodeID, sessionID, ownerID, status, modelsCopy)
	}
}

func (h *Hub) ConnectedNodes() map[string]string {
	h.nodesMu.RLock()
	defer h.nodesMu.RUnlock()
	out := make(map[string]string, len(h.nodes))
	for id, nc := range h.nodes {
		out[id] = nc.sessionID
	}
	return out
}

func (h *Hub) NodeSessionID(nodeID string) (string, bool) {
	h.nodesMu.RLock()
	defer h.nodesMu.RUnlock()
	nc, ok := h.nodes[nodeID]
	if !ok || nc == nil {
		return "", false
	}
	return nc.sessionID, true
}

func (h *Hub) QueryModel(ctx context.Context, nodeID, modelID string) (*ModelStateResp, error) {
	h.nodesMu.RLock()
	nc := h.nodes[nodeID]
	h.nodesMu.RUnlock()
	if nc == nil {
		return nil, errors.New("node_offline")
	}

	rpcID := uuid.NewString()
	ch := make(chan Envelope, 4)
	nc.pendingRPCs.Store(rpcID, ch)
	defer nc.pendingRPCs.Delete(rpcID)

	if err := nc.sendEnvelope(ctx, "model.query", &rpcID, map[string]any{
		"model_id": modelID,
	}, nil); err != nil {
		return nil, err
	}

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-nc.closed:
			return nil, errors.New("node_offline")
		case reply := <-ch:
			if reply.Type == "error" {
				code, msg := "node_failed", "model query failed"
				if reply.Error != nil {
					code = reply.Error.Code
					msg = reply.Error.Message
				}
				return nil, fmt.Errorf("%s: %s", code, msg)
			}
			if reply.Type != "model.state" {
				continue
			}
			var out ModelStateResp
			if err := contracts.DecodeStrictJSON(reply.Payload, MaxFrameBytes, &out); err != nil {
				return nil, err
			}
			return &out, nil
		}
	}
}

func (h *Hub) LoadModel(ctx context.Context, nodeID, modelID, commandID string) (*ModelReadyResp, error) {
	h.nodesMu.RLock()
	nc := h.nodes[nodeID]
	h.nodesMu.RUnlock()
	if nc == nil {
		return nil, errors.New("node_offline")
	}
	if commandID == "" {
		commandID = uuid.NewString()
	}

	rpcID := uuid.NewString()
	ch := make(chan Envelope, 8)
	nc.pendingRPCs.Store(rpcID, ch)
	nc.pendingRPCs.Store("cmd:"+commandID, ch)
	defer nc.pendingRPCs.Delete(rpcID)
	defer nc.pendingRPCs.Delete("cmd:" + commandID)

	if err := nc.sendEnvelope(ctx, "model.load", &rpcID, map[string]any{
		"model_id":        modelID,
		"catalog_version": h.catalogVer,
		"command_id":      commandID,
	}, nil); err != nil {
		return nil, err
	}

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-nc.closed:
			return nil, errors.New("node_offline")
		case reply := <-ch:
			switch reply.Type {
			case "model.accepted", "model.progress":
				continue
			case "model.ready":
				var out ModelReadyResp
				if err := contracts.DecodeStrictJSON(reply.Payload, MaxFrameBytes, &out); err != nil {
					return nil, err
				}
				return &out, nil
			case "model.reject":
				var rej struct {
					ModelID   string `json:"model_id"`
					CommandID string `json:"command_id"`
					Code      string `json:"code"`
					Retryable bool   `json:"retryable"`
				}
				_ = contracts.DecodeStrictJSON(reply.Payload, MaxFrameBytes, &rej)
				if rej.Code == "" {
					rej.Code = "load_failed"
				}
				return nil, &ModelRejectError{
					ModelID:   modelID,
					CommandID: rej.CommandID,
					Code:      rej.Code,
					Retryable: rej.Retryable,
				}
			case "error":
				code, msg := "load_failed", "model load failed"
				if reply.Error != nil {
					code = reply.Error.Code
					msg = reply.Error.Message
				}
				return nil, fmt.Errorf("%s: %s", code, msg)
			}
		}
	}
}

func (h *Hub) DownloadModel(ctx context.Context, nodeID, modelID, commandID string) error {
	h.nodesMu.RLock()
	nc := h.nodes[nodeID]
	h.nodesMu.RUnlock()
	if nc == nil {
		return errors.New("node_offline")
	}
	if commandID == "" {
		commandID = uuid.NewString()
	}
	rpcID := uuid.NewString()
	return nc.sendEnvelope(ctx, "model.download", &rpcID, map[string]any{
		"model_id":        modelID,
		"catalog_version": h.catalogVer,
		"command_id":      commandID,
	}, nil)
}

func (h *Hub) CancelLease(nodeID, attemptID, leaseID, reason string) {
	h.nodesMu.RLock()
	nc := h.nodes[nodeID]
	h.nodesMu.RUnlock()
	if nc == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = nc.sendEnvelope(ctx, "inference.cancel", nil, map[string]any{
		"attempt_id": attemptID,
		"lease_id":   leaseID,
		"reason":     reason,
	}, nil)
}

func (h *Hub) resolveControlRPC(nc *nodeConn, msg *Envelope) {
	delivered := false
	if msg.RequestID != nil && *msg.RequestID != "" {
		if v, ok := nc.pendingRPCs.Load(*msg.RequestID); ok {
			ch := v.(chan Envelope)
			select {
			case ch <- *msg:
				delivered = true
			default:
			}
		}
	}
	if !delivered {
		var m map[string]json.RawMessage
		if err := contracts.DecodeStrictJSON(msg.Payload, MaxFrameBytes, &m); err == nil {
			if rawCmd, ok := m["command_id"]; ok {
				var cmdID *string
				if json.Unmarshal(rawCmd, &cmdID) == nil && cmdID != nil && *cmdID != "" {
					if v, ok := nc.pendingRPCs.Load("cmd:" + *cmdID); ok {
						ch := v.(chan Envelope)
						select {
						case ch <- *msg:
						default:
						}
					}
				}
			}
		}
	}
}

type activeBenchmark struct {
	benchmarkID         string
	modelID             string
	requiredConcurrency int
	leaseIDs            map[int]string
	startedAt           time.Time
	mu                  sync.Mutex
	slotChunks          map[int]int
	slotText            map[int]*strings.Builder
}

// StartBenchmark issues a server-generated benchmark challenge with single-use lease IDs.
func (h *Hub) StartBenchmark(ctx context.Context, nodeID, modelID string, inputTokenIDs []int, requiredConcurrency int, seed int64, deadlineAt time.Time) (string, error) {
	if !h.isCatalogModel(modelID) {
		return "", fmt.Errorf("unknown model %q", modelID)
	}
	if requiredConcurrency <= 0 {
		requiredConcurrency = 1
	}
	h.nodesMu.RLock()
	nc := h.nodes[nodeID]
	h.nodesMu.RUnlock()
	if nc == nil {
		return "", errors.New("node_offline")
	}

	benchmarkID := uuid.NewString()
	leaseIDs := make(map[int]string, requiredConcurrency)
	leasesWire := make([]map[string]any, 0, requiredConcurrency)
	for i := 0; i < requiredConcurrency; i++ {
		lid := uuid.NewString()
		leaseIDs[i] = lid
		leasesWire = append(leasesWire, map[string]any{
			"slot_index": i,
			"lease_id":   lid,
		})
	}
	bench := &activeBenchmark{
		benchmarkID:         benchmarkID,
		modelID:             modelID,
		requiredConcurrency: requiredConcurrency,
		leaseIDs:            leaseIDs,
		startedAt:           h.store.Now(),
		slotChunks:          make(map[int]int),
		slotText:            make(map[int]*strings.Builder),
	}
	nc.benchmarks.Store(benchmarkID, bench)

	rpcID := uuid.NewString()
	if err := nc.sendEnvelope(ctx, "benchmark.start", &rpcID, map[string]any{
		"benchmark_id":         benchmarkID,
		"model_id":             modelID,
		"catalog_version":      h.catalogVer,
		"input_token_ids":      inputTokenIDs,
		"max_tokens":           256,
		"seed":                 seed,
		"required_concurrency": requiredConcurrency,
		"leases":               leasesWire,
		"deadline_at":          deadlineAt.UTC().Format(time.RFC3339),
	}, nil); err != nil {
		nc.benchmarks.Delete(benchmarkID)
		return "", err
	}
	return benchmarkID, nil
}

func (h *Hub) validateModelReady(p *ModelReadyResp) bool {
	if p == nil || p.ModelID == "" || !h.isCatalogModel(p.ModelID) {
		return false
	}
	if !tokenizer.IsSHA256Hex(p.ArtifactSHA256) || !tokenizer.IsSHA256Hex(p.TokenizerSHA256) || !tokenizer.IsSHA256Hex(p.TemplateSHA256) {
		return false
	}
	h.nodesMu.RLock()
	pin, pinned := h.modelPins[p.ModelID]
	h.nodesMu.RUnlock()
	if pinned {
		if p.TokenizerSHA256 != pin.TokenizerSHA256 || p.TemplateSHA256 != pin.TemplateSHA256 {
			return false
		}
	}
	return true
}

func (h *Hub) handleControlMessage(nc *nodeConn, msg *Envelope) bool {
	switch msg.Type {
	case "model.state":
		var p ModelStateResp
		if err := contracts.DecodeStrictJSON(msg.Payload, MaxFrameBytes, &p); err == nil && p.ModelID != "" {
			nowStr := h.store.Now().UTC().Format(time.RFC3339)
			var updatedModels []types.NodeModel
			var status string
			_ = h.store.WithLock(func(tx *store.Tx) error {
				if rec, ok := tx.Nodes[nc.nodeID]; ok {
					status = rec.Status
					found := false
					for i := range rec.Models {
						if rec.Models[i].ModelID == p.ModelID {
							rec.Models[i].State = p.State
							rec.Models[i].ActiveSlots = p.ActiveSlots
							rec.Models[i].MaxSlots = p.MaxSlots
							rec.Models[i].UpdatedAt = nowStr
							found = true
							break
						}
					}
					if !found {
						rec.Models = append(rec.Models, types.NodeModel{
							ModelID:     p.ModelID,
							State:       p.State,
							ActiveSlots: p.ActiveSlots,
							MaxSlots:    p.MaxSlots,
							UpdatedAt:   nowStr,
						})
					}
					updatedModels = rec.Models
				}
				return nil
			})
			h.notifyNodeStateChange(nc.nodeID, nc.sessionID, nc.ownerID, status, updatedModels)
		}
		h.resolveControlRPC(nc, msg)
		return true

	case "model.accepted", "model.progress":
		h.resolveControlRPC(nc, msg)
		return true

	case "model.ready":
		var p ModelReadyResp
		if err := contracts.DecodeStrictJSON(msg.Payload, MaxFrameBytes, &p); err == nil && h.validateModelReady(&p) {
			nowStr := h.store.Now().UTC().Format(time.RFC3339)
			var updatedModels []types.NodeModel
			var status string
			_ = h.store.WithLock(func(tx *store.Tx) error {
				if rec, ok := tx.Nodes[nc.nodeID]; ok {
					status = rec.Status
					found := false
					// Cap MaxSlots to server-calibrated value (default 1 until benchmarked).
					calibratedMax := 1
					for i := range rec.Models {
						if rec.Models[i].ModelID == p.ModelID {
							if rec.Models[i].MaxSlots > calibratedMax {
								calibratedMax = rec.Models[i].MaxSlots
							}
							maxS := p.MaxSlots
							if maxS <= 0 || maxS > calibratedMax {
								maxS = calibratedMax
							}
							rec.Models[i].State = "loaded"
							rec.Models[i].MaxSlots = maxS
							rec.Models[i].UpdatedAt = nowStr
							found = true
							break
						}
					}
					if !found {
						maxS := 1
						rec.Models = append(rec.Models, types.NodeModel{
							ModelID:     p.ModelID,
							State:       "loaded",
							ActiveSlots: 0,
							MaxSlots:    maxS,
							UpdatedAt:   nowStr,
						})
					}
					updatedModels = rec.Models
					store.EmitEventLocked(tx, rec.OwnerAccountID, "nodes", rec.ID)
				}
				return nil
			})
			h.NotifyAccount(nc.ownerID, "nodes", nc.nodeID)
			h.notifyNodeStateChange(nc.nodeID, nc.sessionID, nc.ownerID, status, updatedModels)
			h.resolveControlRPC(nc, msg)
		} else {
			h.resolveControlRPC(nc, &Envelope{
				RequestID: msg.RequestID,
				Type:      "error",
				Error:     &EnvelopeError{Code: contracts.ErrCodeInvalidRequest, Message: "catalog verification failed for model.ready"},
			})
		}
		return true

	case "model.reject":
		var p struct {
			ModelID   string  `json:"model_id"`
			CommandID *string `json:"command_id"`
			Code      string  `json:"code"`
			Retryable bool    `json:"retryable"`
		}
		if err := contracts.DecodeStrictJSON(msg.Payload, MaxFrameBytes, &p); err == nil && p.ModelID != "" {
			nowStr := h.store.Now().UTC().Format(time.RFC3339)
			var updatedModels []types.NodeModel
			var status string
			_ = h.store.WithLock(func(tx *store.Tx) error {
				if rec, ok := tx.Nodes[nc.nodeID]; ok {
					status = rec.Status
					for i := range rec.Models {
						if rec.Models[i].ModelID == p.ModelID {
							if p.Code == "out_of_memory" || p.Code == "load_failed" {
								rec.Models[i].State = "on_disk"
							} else {
								rec.Models[i].State = "failed"
							}
							rec.Models[i].UpdatedAt = nowStr
							break
						}
					}
					updatedModels = rec.Models
				}
				return nil
			})
			h.notifyNodeStateChange(nc.nodeID, nc.sessionID, nc.ownerID, status, updatedModels)
		}
		h.resolveControlRPC(nc, msg)
		return true

	case "benchmark.delta":
		var d struct {
			BenchmarkID string `json:"benchmark_id"`
			SlotIndex   int    `json:"slot_index"`
			LeaseID     string `json:"lease_id"`
			ChunkIndex  int    `json:"chunk_index"`
			Text        string `json:"text"`
		}
		if err := contracts.DecodeStrictJSON(msg.Payload, MaxFrameBytes, &d); err != nil {
			return true
		}
		if len(d.Text) > contracts.MaxDeltaTextBytes {
			return true
		}
		if v, ok := nc.benchmarks.Load(d.BenchmarkID); ok {
			b := v.(*activeBenchmark)
			b.mu.Lock()
			if expectedLease, okLease := b.leaseIDs[d.SlotIndex]; okLease && expectedLease == d.LeaseID {
				sb := b.slotText[d.SlotIndex]
				if sb == nil {
					sb = &strings.Builder{}
					b.slotText[d.SlotIndex] = sb
				}
				if sb.Len()+len(d.Text) <= contracts.MaxBodyBytes {
					sb.WriteString(d.Text)
					b.slotChunks[d.SlotIndex]++
				}
			}
			b.mu.Unlock()
		}
		return true

	case "benchmark.result":
		var p struct {
			BenchmarkID string `json:"benchmark_id"`
			Slots       []struct {
				SlotIndex           int     `json:"slot_index"`
				LeaseID             string  `json:"lease_id"`
				ClaimedOutputTokens int     `json:"claimed_output_tokens"`
				ElapsedMS           float64 `json:"elapsed_ms"`
				FinishReason        string  `json:"finish_reason"`
			} `json:"slots"`
			ReportedPeakVRAMBytes int64 `json:"reported_peak_vram_bytes"`
			CompletedSlots        int   `json:"completed_slots"`
		}
		if err := contracts.DecodeStrictJSON(msg.Payload, MaxFrameBytes, &p); err != nil || p.BenchmarkID == "" {
			return true
		}
		// Reject unsolicited benchmark.result frames that do not match an active server challenge.
		v, ok := nc.benchmarks.LoadAndDelete(p.BenchmarkID)
		if !ok {
			return true
		}
		bench := v.(*activeBenchmark)
		now := h.store.Now()
		serverElapsedMS := float64(now.Sub(bench.startedAt).Milliseconds())
		if serverElapsedMS <= 0 {
			serverElapsedMS = 1.0
		}

		bench.mu.Lock()
		verifiedSlots := 0
		var observedTextBytes int
		for _, sr := range p.Slots {
			if expectedLease, okLease := bench.leaseIDs[sr.SlotIndex]; okLease && expectedLease == sr.LeaseID {
				if bench.slotChunks[sr.SlotIndex] > 0 {
					verifiedSlots++
					if sb := bench.slotText[sr.SlotIndex]; sb != nil {
						observedTextBytes += sb.Len()
					}
				}
			}
		}
		bench.mu.Unlock()
		if verifiedSlots > p.CompletedSlots {
			verifiedSlots = p.CompletedSlots
		}
		if verifiedSlots > bench.requiredConcurrency {
			verifiedSlots = bench.requiredConcurrency
		}
		passed := verifiedSlots > 0 && verifiedSlots == bench.requiredConcurrency

		// Derive verified output token estimate conservatively from observed bytes unless tokenized,
		// and never trust arbitrary ReportedPeakVRAMBytes without a verified completed challenge.
		verifiedOutTok := (observedTextBytes + 3) / 4
		var tps *float64
		if verifiedSlots > 0 && verifiedOutTok > 0 {
			rate := float64(verifiedOutTok) / (serverElapsedMS / 1000.0)
			tps = &rate
		}
		const maxVerifiedCapacityCap = int64(24) << 30 // 24 GiB C6 upper reference bound
		var verifiedCapBytes uint64
		if passed && p.ReportedPeakVRAMBytes > 0 {
			capped := p.ReportedPeakVRAMBytes
			if capped > maxVerifiedCapacityCap {
				capped = maxVerifiedCapacityCap
			}
			verifiedCapBytes = uint64(capped)
		}

		_ = h.store.WithLock(func(tx *store.Tx) error {
			if rec, ok := tx.Nodes[nc.nodeID]; ok {
				if verifiedCapBytes > 0 {
					rec.VerifiedCapacityBytes = &verifiedCapBytes
				}
				if tps != nil {
					rec.ThroughputTPS = tps
				}
				if passed && verifiedSlots > 0 {
					for i := range rec.Models {
						if rec.Models[i].ModelID == bench.modelID {
							rec.Models[i].MaxSlots = verifiedSlots
							rec.Models[i].VerifiedCapacityBytes = verifiedCapBytes
						}
					}
				}
				rec.LastSeenAt = &now
				store.EmitEventLocked(tx, rec.OwnerAccountID, "nodes", rec.ID)
			}
			return nil
		})
		h.NotifyAccount(nc.ownerID, "nodes", nc.nodeID)
		nodeIDCopy := nc.nodeID
		sess := nc.sessionID
		_ = events.AppendOutbox(context.Background(), h.store, h.bus, events.StreamOutboxNode, events.TopicNodeEvents, nodeIDCopy, events.EventEnvelope{
			V:          1,
			EventID:    uuid.NewString(),
			EventType:  "node.benchmark",
			OccurredAt: now.UTC().Format(time.RFC3339Nano),
			ObservedAt: now.UTC().Format(time.RFC3339Nano),
			NodeID:     &nodeIDCopy,
			Payload: map[string]any{
				"session_id":             sess,
				"benchmark_id":           p.BenchmarkID,
				"completed_slots":        verifiedSlots,
				"tested_capacity_bytes":  verifiedCapBytes,
				"verified_output_tokens": verifiedOutTok,
				"elapsed_ms":             serverElapsedMS,
				"passed":                 passed,
			},
		})
		h.resolveControlRPC(nc, msg)
		return true

	case "drain.ack":
		return true

	default:
		return false
	}
}

func (h *Hub) Bus() events.Bus {
	if h == nil {
		return nil
	}
	return h.bus
}

func (h *Hub) DisconnectNode(nodeID, reason string) {
	if h == nil {
		return
	}
	h.nodesMu.Lock()
	nc := h.nodes[nodeID]
	delete(h.nodes, nodeID)
	h.nodesMu.Unlock()
	if nc != nil {
		nc.close(4001, reason)
	}
}
