package ws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/johnlrt/deliciouscow/server/internal/events"
	"github.com/johnlrt/deliciouscow/server/internal/store"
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
			if err := json.Unmarshal(reply.Payload, &out); err != nil {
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
				if err := json.Unmarshal(reply.Payload, &out); err != nil {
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
				_ = json.Unmarshal(reply.Payload, &rej)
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
	_ = nc.sendEnvelope(context.Background(), "inference.cancel", nil, map[string]any{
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
		var cmd struct {
			CommandID *string `json:"command_id"`
		}
		if err := json.Unmarshal(msg.Payload, &cmd); err == nil && cmd.CommandID != nil && *cmd.CommandID != "" {
			if v, ok := nc.pendingRPCs.Load("cmd:" + *cmd.CommandID); ok {
				ch := v.(chan Envelope)
				select {
				case ch <- *msg:
				default:
				}
			}
		}
	}
}

func (h *Hub) handleControlMessage(nc *nodeConn, msg *Envelope) bool {
	switch msg.Type {
	case "model.state":
		var p ModelStateResp
		if err := json.Unmarshal(msg.Payload, &p); err == nil && p.ModelID != "" {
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
		if err := json.Unmarshal(msg.Payload, &p); err == nil && p.ModelID != "" {
			nowStr := h.store.Now().UTC().Format(time.RFC3339)
			var vcap uint64
			if p.VerifiedCapacityBytes > 0 {
				vcap = uint64(p.VerifiedCapacityBytes)
			}
			var updatedModels []types.NodeModel
			var status string
			_ = h.store.WithLock(func(tx *store.Tx) error {
				if rec, ok := tx.Nodes[nc.nodeID]; ok {
					status = rec.Status
					found := false
					maxS := p.MaxSlots
					if maxS <= 0 {
						maxS = 1
					}
					for i := range rec.Models {
						if rec.Models[i].ModelID == p.ModelID {
							rec.Models[i].State = "loaded"
							rec.Models[i].MaxSlots = maxS
							rec.Models[i].VerifiedCapacityBytes = vcap
							rec.Models[i].UpdatedAt = nowStr
							found = true
							break
						}
					}
					if !found {
						rec.Models = append(rec.Models, types.NodeModel{
							ModelID:               p.ModelID,
							State:                 "loaded",
							ActiveSlots:           0,
							MaxSlots:              maxS,
							VerifiedCapacityBytes: vcap,
							UpdatedAt:             nowStr,
						})
					}
					updatedModels = rec.Models
					store.EmitEventLocked(tx, rec.OwnerAccountID, "nodes", rec.ID)
				}
				return nil
			})
			h.NotifyAccount(nc.ownerID, "nodes", nc.nodeID)
			h.notifyNodeStateChange(nc.nodeID, nc.sessionID, nc.ownerID, status, updatedModels)
		}
		h.resolveControlRPC(nc, msg)
		return true

	case "model.reject":
		var p struct {
			ModelID string `json:"model_id"`
			Code    string `json:"code"`
		}
		if err := json.Unmarshal(msg.Payload, &p); err == nil && p.ModelID != "" {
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
		return true

	case "benchmark.result":
		var p struct {
			BenchmarkID string `json:"benchmark_id"`
			Slots       []struct {
				ClaimedOutputTokens int     `json:"claimed_output_tokens"`
				ElapsedMS           float64 `json:"elapsed_ms"`
			} `json:"slots"`
			ReportedPeakVRAMBytes int64 `json:"reported_peak_vram_bytes"`
			CompletedSlots        int   `json:"completed_slots"`
		}
		if err := json.Unmarshal(msg.Payload, &p); err == nil {
			var totalTok float64
			var maxMS float64
			for _, s := range p.Slots {
				totalTok += float64(s.ClaimedOutputTokens)
				if s.ElapsedMS > maxMS {
					maxMS = s.ElapsedMS
				}
			}
			var tps *float64
			if maxMS > 0 && totalTok > 0 {
				v := totalTok / (maxMS / 1000.0)
				tps = &v
			}
			now := h.store.Now()
			_ = h.store.WithLock(func(tx *store.Tx) error {
				if rec, ok := tx.Nodes[nc.nodeID]; ok {
					if p.ReportedPeakVRAMBytes > 0 {
						v := uint64(p.ReportedPeakVRAMBytes)
						rec.VerifiedCapacityBytes = &v
					}
					if tps != nil {
						rec.ThroughputTPS = tps
					}
					rec.LastSeenAt = &now
					store.EmitEventLocked(tx, rec.OwnerAccountID, "nodes", rec.ID)
				}
				return nil
			})
			h.NotifyAccount(nc.ownerID, "nodes", nc.nodeID)
			nodeIDCopy := nc.nodeID
			var seq int64
			sess := nc.sessionID
			_ = events.AppendOutbox(context.Background(), h.store, h.bus, events.StreamOutboxNode, events.TopicNodeEvents, nodeIDCopy, events.EventEnvelope{
				V:          1,
				EventID:    uuid.NewString(),
				EventType:  "node.benchmark",
				OccurredAt: now.UTC().Format(time.RFC3339Nano),
				ObservedAt: now.UTC().Format(time.RFC3339Nano),
				NodeID:     &nodeIDCopy,
				Sequence:   seq,
				Payload: map[string]any{
					"session_id":             sess,
					"benchmark_id":           p.BenchmarkID,
					"completed_slots":        p.CompletedSlots,
					"tested_capacity_bytes":  p.ReportedPeakVRAMBytes,
					"verified_output_tokens": int64(totalTok),
					"elapsed_ms":             maxMS,
					"passed":                 p.CompletedSlots > 0,
				},
			})
		}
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

