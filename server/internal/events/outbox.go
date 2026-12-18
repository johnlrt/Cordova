package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/redis/go-redis/v9"
)

const (
	StreamOutboxNode      = "outbox:node"
	StreamOutboxUsage     = "outbox:usage"
	StreamOutboxFinancial = "outbox:financial"
	DefaultOutboxGroup    = "outbox-publisher-v1"
	DefaultOutboxMaxBytes = int64(1) << 30 // 1 GiB pilot cap per C7
)

var ErrOutboxBackpressure = errors.New("outbox headroom limit exceeded")

func maxOutboxBytes() int64 {
	if raw := strings.TrimSpace(os.Getenv("OUTBOX_MAX_BYTES")); raw != "" {
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil && v > 0 {
			return v
		}
	}
	return DefaultOutboxMaxBytes
}

// CheckOutboxHeadroom verifies total unconsumed/pending outbox backlog does not threaten the 1 GiB cap.
func CheckOutboxHeadroom(ctx context.Context, rs *store.RedisStore) (int64, error) {
	if rs == nil {
		return 0, nil
	}
	var totalBytes int64
	for _, stream := range []string{StreamOutboxNode, StreamOutboxUsage, StreamOutboxFinancial} {
		streamKey := rs.KeyPrefix() + stream
		var backlog int64
		groups, gErr := rs.Client().XInfoGroups(ctx, streamKey).Result()
		if gErr == nil && len(groups) > 0 {
			hasExactLag := false
			for _, g := range groups {
				lag := g.Pending
				if g.Lag >= 0 {
					lag += g.Lag
					hasExactLag = true
				}
				if lag > backlog {
					backlog = lag
				}
			}
			if !hasExactLag {
				if n, err := rs.Client().XLen(ctx, streamKey).Result(); err == nil && n > backlog {
					backlog = n
				}
			}
		} else {
			n, err := rs.Client().XLen(ctx, streamKey).Result()
			if err != nil && !errors.Is(err, redis.Nil) {
				return totalBytes, err
			}
			backlog = n
		}
		// Conservative estimate 512 bytes/entry for stream metadata + radix tree node.
		totalBytes += backlog * 512
	}
	if totalBytes >= maxOutboxBytes() {
		_ = store.SetControl(ctx, rs, "inference", "closed:outbox_backpressure")
		return totalBytes, ErrOutboxBackpressure
	}
	return totalBytes, nil
}

// AppendOutbox validates a C7 EventEnvelope, rejects forbidden content, assigns a monotonic
// per-(topic, partKey) sequence when RedisStore is backing the store, and writes to the durable
// Redis Stream (or directly publishes to bus when running in-memory).
func AppendOutbox(ctx context.Context, st store.Store, bus Bus, streamName, topic, partKey string, env EventEnvelope) error {
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	if st != nil {
		nowStr = st.Now().UTC().Format(time.RFC3339Nano)
	}
	if env.V == 0 {
		env.V = 1
	}
	if env.EventID == "" {
		env.EventID = uuid.NewString()
	}
	if env.OccurredAt == "" {
		env.OccurredAt = nowStr
	}
	if env.ObservedAt == "" {
		env.ObservedAt = nowStr
	}
	if env.Payload == nil {
		env.Payload = map[string]any{}
	}
	if err := ValidateEnvelope(&env); err != nil {
		return err
	}

	rs, ok := st.(*store.RedisStore)
	if !ok || rs == nil {
		if bus != nil {
			return bus.Publish(ctx, topic, partKey, env)
		}
		return nil
	}

	if streamName != StreamOutboxFinancial {
		if _, err := CheckOutboxHeadroom(ctx, rs); err != nil {
			return err
		}
	}

	if env.Sequence == 0 {
		seqKey := rs.KeyPrefix() + "outbox-seq:" + topic + ":" + partKey
		seq, err := rs.Client().Incr(ctx, seqKey).Result()
		if err != nil {
			return err
		}
		env.Sequence = seq
	}

	raw, err := json.Marshal(env)
	if err != nil {
		return err
	}
	if err := ValidateJSONPrivacy(raw); err != nil {
		return err
	}

	return rs.Client().XAdd(ctx, &redis.XAddArgs{
		Stream: rs.KeyPrefix() + streamName,
		Values: map[string]any{
			"topic":    topic,
			"key":      partKey,
			"event_id": env.EventID,
			"payload":  string(raw),
		},
	}).Err()
}

type OutboxPublisher struct {
	rs    *store.RedisStore
	bus   Bus
	group string
	name  string
}

func defaultConsumerName() string {
	if h, err := os.Hostname(); err == nil && strings.TrimSpace(h) != "" {
		return "event-publisher-" + strings.TrimSpace(h)
	}
	return "event-publisher"
}

func NewOutboxPublisher(rs *store.RedisStore, bus Bus, group, consumerName string) *OutboxPublisher {
	if group == "" {
		group = DefaultOutboxGroup
	}
	if strings.TrimSpace(consumerName) == "" {
		consumerName = defaultConsumerName()
	}
	return &OutboxPublisher{
		rs:    rs,
		bus:   bus,
		group: group,
		name:  consumerName,
	}
}

func (p *OutboxPublisher) EnsureGroups(ctx context.Context) error {
	for _, s := range []string{StreamOutboxNode, StreamOutboxUsage, StreamOutboxFinancial} {
		err := p.rs.Client().XGroupCreateMkStream(ctx, p.rs.KeyPrefix()+s, p.group, "0").Err()
		if err != nil && !strings.Contains(err.Error(), "BUSYGROUP") {
			return err
		}
	}
	return nil
}

func (p *OutboxPublisher) processBatch(ctx context.Context, streamName, streamKey string, msgs []redis.XMessage) (int, int, error) {
	var published, dlq int
	var ackedIDs []string
	for _, msg := range msgs {
		isDLQ, handleErr := p.processMessage(ctx, streamName, streamKey, msg)
		if handleErr != nil {
			if len(ackedIDs) > 0 {
				_ = p.rs.Client().XDel(ctx, streamKey, ackedIDs...).Err()
			}
			return published, dlq, handleErr
		}
		if err := p.rs.Client().XAck(ctx, streamKey, p.group, msg.ID).Err(); err != nil {
			if len(ackedIDs) > 0 {
				_ = p.rs.Client().XDel(ctx, streamKey, ackedIDs...).Err()
			}
			return published, dlq, err
		}
		ackedIDs = append(ackedIDs, msg.ID)
		if isDLQ {
			dlq++
		} else {
			published++
		}
	}
	if len(ackedIDs) > 0 {
		_ = p.rs.Client().XDel(ctx, streamKey, ackedIDs...).Err()
	}
	return published, dlq, nil
}

func (p *OutboxPublisher) RunOnce(ctx context.Context) (published int, dlq int, err error) {
	if err := p.EnsureGroups(ctx); err != nil {
		return 0, 0, err
	}
	streams := []string{StreamOutboxNode, StreamOutboxUsage, StreamOutboxFinancial}
	for _, s := range streams {
		streamKey := p.rs.KeyPrefix() + s

		// 1. Reclaim orphaned PEL messages abandoned by dead/restarted consumers.
		claimed, _, claimErr := p.rs.Client().XAutoClaim(ctx, &redis.XAutoClaimArgs{
			Stream:   streamKey,
			Group:    p.group,
			Consumer: p.name,
			MinIdle:  30 * time.Second,
			Start:    "0-0",
			Count:    100,
		}).Result()
		if claimErr != nil && !errors.Is(claimErr, redis.Nil) {
			return published, dlq, claimErr
		}
		if len(claimed) > 0 {
			pub, d, bErr := p.processBatch(ctx, s, streamKey, claimed)
			published += pub
			dlq += d
			if bErr != nil {
				return published, dlq, bErr
			}
		}

		// 2. Recover own unacked entries ("0") then consume new entries (">").
		for _, cursor := range []string{"0", ">"} {
			res, err := p.rs.Client().XReadGroup(ctx, &redis.XReadGroupArgs{
				Group:    p.group,
				Consumer: p.name,
				Streams:  []string{streamKey, cursor},
				Count:    100,
				Block:    10 * time.Millisecond,
			}).Result()
			if err != nil {
				if errors.Is(err, redis.Nil) {
					continue
				}
				return published, dlq, err
			}
			for _, xstream := range res {
				pub, d, bErr := p.processBatch(ctx, s, streamKey, xstream.Messages)
				published += pub
				dlq += d
				if bErr != nil {
					return published, dlq, bErr
				}
			}
		}
	}
	return published, dlq, nil
}

func (p *OutboxPublisher) processMessage(ctx context.Context, streamName, _ string, msg redis.XMessage) (bool, error) {
	nowStr := p.rs.Now().UTC().Format(time.RFC3339Nano)
	topic, _ := msg.Values["topic"].(string)
	key, _ := msg.Values["key"].(string)
	rawPayload, hasPayload := msg.Values["payload"].(string)

	// Financial Lua scripts write structured flat metadata fields into outbox:financial.
	if !hasPayload && streamName == StreamOutboxFinancial {
		opID, _ := msg.Values["op_id"].(string)
		kind, _ := msg.Values["kind"].(string)
		reqID, _ := msg.Values["req_id"].(string)
		amt, _ := msg.Values["amount"].(string)
		ts, _ := msg.Values["ts"].(string)
		if ts == "" {
			ts = nowStr
		}
		if topic == "" {
			topic = TopicAccountUsage
		}
		if key == "" {
			key = opID
		}
		if opID == "" || kind == "" {
			return true, p.sendDLQ(ctx, streamName, "missing_financial_fields", opID, nowStr)
		}
		var reqPtr *string
		if reqID != "" {
			reqPtr = &reqID
		}
		env := EventEnvelope{
			V:          1,
			EventID:    uuid.NewSHA1(uuid.NameSpaceOID, []byte("fin:"+msg.ID+":"+opID)).String(),
			EventType:  "financial." + kind,
			OccurredAt: ts,
			ObservedAt: nowStr,
			RequestID:  reqPtr,
			Sequence:   1,
			Payload: map[string]any{
				"op_id":  opID,
				"kind":   kind,
				"amount": amt,
			},
		}
		return false, p.bus.Publish(ctx, topic, key, env)
	}

	if topic == "" {
		switch streamName {
		case StreamOutboxNode:
			topic = TopicNodeEvents
		default:
			topic = TopicAccountUsage
		}
	}

	var env EventEnvelope
	if !hasPayload || json.Unmarshal([]byte(rawPayload), &env) != nil {
		srcID, _ := msg.Values["event_id"].(string)
		return true, p.sendDLQ(ctx, topic, "malformed_json", srcID, nowStr)
	}
	if err := ValidateEnvelope(&env); err != nil {
		code := "invalid_envelope"
		if errors.Is(err, ErrPrivacyViolation) {
			code = "privacy_violation"
		}
		return true, p.sendDLQ(ctx, topic, code, env.EventID, nowStr)
	}
	if key == "" {
		if env.NodeID != nil && *env.NodeID != "" {
			key = *env.NodeID
		} else {
			key = env.EventID
		}
	}
	if err := p.bus.Publish(ctx, topic, key, env); err != nil {
		return false, fmt.Errorf("kafka publish %s/%s: %w", topic, env.EventID, err)
	}
	return false, nil
}

func (p *OutboxPublisher) sendDLQ(ctx context.Context, sourceTopic, errorCode, sourceEventID, nowStr string) error {
	dlqEnv := EventEnvelope{
		V:          1,
		EventID:    uuid.NewString(),
		EventType:  "event.invalid",
		OccurredAt: nowStr,
		ObservedAt: nowStr,
		Sequence:   1,
		Payload: map[string]any{
			"source_topic":    sourceTopic,
			"partition":       0,
			"offset":          0,
			"error_code":      errorCode,
			"source_event_id": sourceEventID,
		},
	}
	return p.bus.Publish(ctx, TopicEventsDLQ, dlqEnv.EventID, dlqEnv)
}
