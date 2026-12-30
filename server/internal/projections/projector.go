package projections

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/johnlrt/deliciouscow/server/internal/events"
	"github.com/johnlrt/deliciouscow/server/internal/storage/redis/lua"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/types"
)

// Projector consumes C7 cordova.account.usage.v1 and cordova.node.rank.v1 events,
// updating analytics:<account>:<hour>, live:<account>, and consumer-offset:* atomically.
type Projector struct {
	st    store.Store
	rs    *store.RedisStore
	bus   events.Bus
	group string
}

func New(st store.Store, bus events.Bus, group string) *Projector {
	if group == "" {
		group = "projections-v1"
	}
	rs, _ := st.(*store.RedisStore)
	return &Projector{
		st:    st,
		rs:    rs,
		bus:   bus,
		group: group,
	}
}

func (p *Projector) HandleRawEvent(ctx context.Context, topic string, partition int32, offset int64, raw []byte) (bool, error) {
	now := time.Now().UTC()
	if p.st != nil {
		now = p.st.Now().UTC()
	}

	var env events.EventEnvelope
	if uErr := json.Unmarshal(raw, &env); uErr != nil {
		_ = p.sendDLQ(ctx, topic, partition, offset, "malformed_json", "", now)
		return false, nil
	}
	if vErr := events.ValidateEnvelope(&env); vErr != nil {
		_ = p.sendDLQ(ctx, topic, partition, offset, "invalid_envelope", env.EventID, now)
		return false, nil
	}

	nowISO := now.Format(time.RFC3339Nano)
	eventTime := now
	if env.OccurredAt != "" {
		if ts, pErr := time.Parse(time.RFC3339Nano, env.OccurredAt); pErr == nil {
			eventTime = ts.UTC()
		} else if ts2, pErr2 := time.Parse(time.RFC3339, env.OccurredAt); pErr2 == nil {
			eventTime = ts2.UTC()
		}
	}
	hourBucket := eventTime.Format("2006010215")

	switch topic {
	case events.TopicAccountUsage:
		if env.EventType != "request.updated" {
			return false, nil
		}
		accountID, _ := env.Payload["account_id"].(string)
		if accountID == "" {
			_ = p.sendDLQ(ctx, topic, partition, offset, "missing_account_id", env.EventID, now)
			return false, nil
		}
		status, _ := env.Payload["status"].(string)
		isSuccess := status == "settled"
		isFailure := status == "refunded" || status == "failed"
		inTok := int64Field(env.Payload["input_tokens"])
		outTok := int64Field(env.Payload["output_tokens"])
		spendStr, _ := env.Payload["charged_piconero"].(string)
		if spendStr == "" {
			spendStr = "0"
		}
		if _, err := types.ParseMoney(spendStr); err != nil {
			_ = p.sendDLQ(ctx, topic, partition, offset, "invalid_money", env.EventID, now)
			return false, nil
		}
		latMS := int64(-1)
		if l := int64Field(env.Payload["latency_ms"]); l >= 0 {
			latMS = l
		}
		resID := env.EventID
		if env.RequestID != nil && *env.RequestID != "" {
			resID = *env.RequestID
		}

		if p.rs != nil {
			offKey := fmt.Sprintf("%sconsumer-offset:%s:%s:%d", p.rs.KeyPrefix(), p.group, topic, partition)
			anaKey := fmt.Sprintf("%sanalytics:%s:%s", p.rs.KeyPrefix(), accountID, hourBucket)
			liveKey := p.rs.KeyPrefix() + "live:" + accountID
			liveSet := p.rs.KeyPrefix() + "live:accounts"
			revKey := p.rs.KeyPrefix() + "resource-rev"

			res, err := lua.ApplyUsageProjectionScript.Run(ctx, p.rs.Client(),
				[]string{offKey, anaKey, liveKey, liveSet, revKey},
				strconv.FormatInt(offset, 10),
				accountID,
				"usage",
				resID,
				env.EventID,
				"1",
				bStr(isSuccess),
				bStr(isFailure),
				strconv.FormatInt(inTok, 10),
				strconv.FormatInt(outTok, 10),
				spendStr,
				strconv.FormatInt(latMS, 10),
				nowISO,
			).Result()
			if err != nil {
				return false, err
			}
			arr, _ := res.([]any)
			if len(arr) >= 1 {
				if code, ok := arr[0].(int64); ok && code == 0 {
					return false, nil
				}
				if code, ok := arr[0].(int64); ok && code < 0 {
					msg, _ := arr[1].(string)
					return false, fmt.Errorf("projection script failed: %s", msg)
				}
			}
			if spendStr != "0" {
				_ = store.EmitLiveEvent(ctx, p.st, accountID, "billing", resID)
			}
			return true, nil
		}

		if p.st != nil {
			_ = p.st.WithLock(func(tx *store.Tx) error {
				store.EmitEventLocked(tx, accountID, "usage", resID)
				if spendStr != "0" {
					store.EmitEventLocked(tx, accountID, "billing", resID)
				}
				return nil
			})
		}
		return true, nil

	case events.TopicNodeRank:
		if env.NodeID == nil || *env.NodeID == "" {
			return false, nil
		}
		nodeID := *env.NodeID
		var ownerID string
		if p.st != nil {
			if nodes, gErr := store.GetNodesByIDs(ctx, p.st, []string{nodeID}); gErr == nil {
				if rec := nodes[nodeID]; rec != nil {
					ownerID = rec.OwnerAccountID
				}
			}
		}
		if ownerID == "" {
			return false, nil
		}
		if p.rs != nil {
			offKey := fmt.Sprintf("%sconsumer-offset:%s:%s:%d", p.rs.KeyPrefix(), p.group, topic, partition)
			liveKey := p.rs.KeyPrefix() + "live:" + ownerID
			liveSet := p.rs.KeyPrefix() + "live:accounts"
			revKey := p.rs.KeyPrefix() + "resource-rev"
			res, err := lua.ApplyUsageProjectionScript.Run(ctx, p.rs.Client(),
				[]string{offKey, "", liveKey, liveSet, revKey},
				strconv.FormatInt(offset, 10),
				ownerID,
				"nodes",
				nodeID,
				env.EventID,
				"0", "0", "0", "0", "0", "0", "-1", nowISO,
			).Result()
			if err != nil {
				return false, err
			}
			arr, _ := res.([]any)
			if len(arr) >= 1 {
				if code, ok := arr[0].(int64); ok && code == 0 {
					return false, nil
				}
			}
			return true, nil
		}
		if p.st != nil {
			_ = p.st.WithLock(func(tx *store.Tx) error {
				store.EmitEventLocked(tx, ownerID, "nodes", nodeID)
				return nil
			})
		}
		return true, nil
	}
	return false, nil
}

func (p *Projector) sendDLQ(ctx context.Context, topic string, partition int32, offset int64, errCode, srcID string, now time.Time) error {
	if p.bus == nil {
		return nil
	}
	ts := now.Format(time.RFC3339Nano)
	return p.bus.Publish(ctx, events.TopicEventsDLQ, uuid.NewString(), events.EventEnvelope{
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
	})
}

func int64Field(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case int64:
		return x
	case int:
		return int64(x)
	case json.Number:
		n, _ := x.Int64()
		return n
	}
	return 0
}

func bStr(b bool) string {
	if b {
		return "1"
	}
	return "0"
}
