package events_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/johnlrt/deliciouscow/server/internal/events"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/redis/go-redis/v9"
)

func TestEventEnvelopePrivacyValidation(t *testing.T) {
	bus := events.NewMemoryBus()
	defer bus.Close()

	nodeID := "node-1"
	valid := events.EventEnvelope{
		V:          1,
		EventID:    uuid.NewString(),
		EventType:  "node.join",
		OccurredAt: time.Now().UTC().Format(time.RFC3339),
		ObservedAt: time.Now().UTC().Format(time.RFC3339),
		NodeID:     &nodeID,
		Sequence:   1,
		Payload:    map[string]any{"session_id": "sess-1"},
	}
	if err := bus.Publish(context.Background(), events.TopicNodeEvents, nodeID, valid); err != nil {
		t.Fatalf("expected valid C7 envelope to publish, got %v", err)
	}

	for _, badKey := range []string{"prompt", "messages", "content", "output", "token_ids", "delta", "secret"} {
		bad := valid
		bad.EventID = uuid.NewString()
		bad.Payload = map[string]any{
			"nested": map[string]any{badKey: "sensitive"},
		}
		if err := bus.Publish(context.Background(), events.TopicNodeEvents, nodeID, bad); !errors.Is(err, events.ErrPrivacyViolation) {
			t.Fatalf("expected ErrPrivacyViolation for forbidden key %q, got %v", badKey, err)
		}
	}

	if got := len(bus.Snapshot()); got != 1 {
		t.Fatalf("expected only 1 valid event stored, got %d", got)
	}
}

type failingBus struct{}

func (failingBus) Publish(_ context.Context, _, _ string, _ any) error {
	return errors.New("broker down")
}
func (failingBus) Close() {}

func TestRedisOutboxPublisherAckAndDLQ(t *testing.T) {
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR not set")
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr, Password: os.Getenv("REDIS_PASSWORD")})
	prefix := "test:outbox:" + uuid.NewString() + ":"
	rs := store.NewRedisStoreFromClient(rdb, prefix, false, nil)
	ctx := context.Background()
	t.Cleanup(func() {
		cCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		keys, _ := rdb.Keys(cCtx, prefix+"*").Result()
		if len(keys) > 0 {
			_ = rdb.Del(cCtx, keys...).Err()
		}
		_ = rdb.Close()
	})

	nodeID := "n1"
	err := events.AppendOutbox(ctx, rs, nil, events.StreamOutboxNode, events.TopicNodeEvents, nodeID, events.EventEnvelope{
		EventType: "node.join",
		NodeID:    &nodeID,
		Payload:   map[string]any{"session_id": "s1"},
	})
	if err != nil {
		t.Fatalf("AppendOutbox failed: %v", err)
	}

	// Poison message injected directly into Redis Stream with forbidden content field & bad JSON
	_ = rdb.XAdd(ctx, &redis.XAddArgs{
		Stream: prefix + events.StreamOutboxNode,
		Values: map[string]any{
			"topic":    events.TopicNodeEvents,
			"key":      nodeID,
			"event_id": "poison-1",
			"payload":  `{"v":1,"event_id":"poison-1","event_type":"bad","occurred_at":"2026-12-14T00:00:00Z","observed_at":"2026-12-14T00:00:00Z","sequence":1,"payload":{"prompt":"secret-sentinel"}}`,
		},
	}).Err()

	// 1. Failing broker MUST NOT XACK messages
	failPub := events.NewOutboxPublisher(rs, failingBus{}, "pub-grp", "pub-1")
	if _, _, err := failPub.RunOnce(ctx); err == nil {
		t.Fatal("expected error when broker fails")
	}
	pend, err := rdb.XPending(ctx, prefix+events.StreamOutboxNode, "pub-grp").Result()
	if err != nil || pend.Count == 0 {
		t.Fatalf("expected pending messages preserved on broker failure, got %+v err=%v", pend, err)
	}

	// 2. Healthy MemoryBus recovers pending messages, publishes valid, routes poison metadata to DLQ without raw prompt, and XACKs
	memBus := events.NewMemoryBus()
	okPub := events.NewOutboxPublisher(rs, memBus, "pub-grp", "pub-1")
	pubCount, dlqCount, err := okPub.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce failed: %v", err)
	}
	if pubCount != 1 || dlqCount != 1 {
		t.Fatalf("expected published=1 dlq=1, got published=%d dlq=%d", pubCount, dlqCount)
	}
	pend2, err := rdb.XPending(ctx, prefix+events.StreamOutboxNode, "pub-grp").Result()
	if err != nil || pend2.Count != 0 {
		t.Fatalf("expected 0 pending after broker ack, got %+v err=%v", pend2, err)
	}
	snap := memBus.Snapshot()
	if len(snap) != 2 || snap[1].Topic != events.TopicEventsDLQ {
		t.Fatalf("expected 2 events with 2nd on DLQ, got %+v", snap)
	}
	if strings.Contains(string(snap[1].Value), "secret-sentinel") {
		t.Fatalf("DLQ event leaked raw prompt payload: %s", string(snap[1].Value))
	}
	// Delivered entries are XDEL'd from outbox:node and headroom reports 0 pending lag (LOG-H10).
	xlen, err := rdb.XLen(ctx, prefix+events.StreamOutboxNode).Result()
	if err != nil || xlen != 0 {
		t.Fatalf("expected delivered outbox entries trimmed (XLen=0), got %d err=%v", xlen, err)
	}
	lagBytes, err := events.CheckOutboxHeadroom(ctx, rs)
	if err != nil || lagBytes != 0 {
		t.Fatalf("expected 0 headroom bytes after delivery, got %d err=%v", lagBytes, err)
	}
}

func TestFranzGoLiveKafkaRoundTrip(t *testing.T) {
	brokersEnv := strings.TrimSpace(os.Getenv("KAFKA_BROKERS"))
	if brokersEnv == "" {
		t.Skip("KAFKA_BROKERS not set; skipping live Kafka 4.0.0 produce/consume test")
	}
	brokers := strings.Split(brokersEnv, ",")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := events.EnsureTopics(ctx, brokers, 1, 1); err != nil {
		t.Fatalf("EnsureTopics failed: %v", err)
	}

	bus, err := events.NewKafkaBus(brokers)
	if err != nil {
		t.Fatalf("NewKafkaBus failed: %v", err)
	}
	defer bus.Close()

	nodeID := "kafka-node-" + uuid.NewString()[:8]
	env := events.EventEnvelope{
		V:          1,
		EventID:    uuid.NewString(),
		EventType:  "node.join",
		OccurredAt: time.Now().UTC().Format(time.RFC3339),
		ObservedAt: time.Now().UTC().Format(time.RFC3339),
		NodeID:     &nodeID,
		Sequence:   1,
		Payload:    map[string]any{"session_id": "sess-live"},
	}
	if err := bus.Publish(ctx, events.TopicNodeEvents, nodeID, env); err != nil {
		t.Fatalf("Publish to Kafka 4.0.0 failed: %v", err)
	}

	group := "test-grp-" + uuid.NewString()[:8]
	cons, err := events.NewConsumer(events.FranzConfig{Brokers: brokers}, group, events.TopicNodeEvents)
	if err != nil {
		t.Fatalf("NewConsumer failed: %v", err)
	}
	defer cons.Close()

	found := false
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) && !found {
		recs, err := cons.Poll(ctx)
		if err != nil {
			cons.AllowRebalance()
			continue
		}
		for _, r := range recs {
			var got events.EventEnvelope
			if json.Unmarshal(r.Value, &got) == nil && got.EventID == env.EventID {
				found = true
			}
		}
		if len(recs) > 0 {
			if err := cons.Commit(ctx, recs...); err != nil {
				cons.AllowRebalance()
				t.Fatalf("Commit failed: %v", err)
			}
		}
		cons.AllowRebalance()
	}
	if !found {
		t.Fatalf("did not consume published event %s from live Kafka 4.0.0", env.EventID)
	}
}

func TestFranzConfigFromEnvReadsSecretFileAndTLSCA(t *testing.T) {
	dir := t.TempDir()
	passFile := dir + "/kafka_sasl_pass"
	if err := os.WriteFile(passFile, []byte("super-secret-sasl\n"), 0600); err != nil {
		t.Fatal(err)
	}
	caFile := dir + "/kafka-ca.crt"
	if err := os.WriteFile(caFile, []byte("-----BEGIN CERTIFICATE-----\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KAFKA_SASL_USER", "cordova-publisher")
	t.Setenv("KAFKA_SASL_PASSWORD", "")
	t.Setenv("KAFKA_SASL_PASSWORD_FILE", passFile)
	t.Setenv("KAFKA_TLS_CA", caFile)

	cfg, err := events.FranzConfigFromEnv([]string{"kafka:9092"})
	if err != nil {
		t.Fatalf("FranzConfigFromEnv failed: %v", err)
	}
	if cfg.SASLUser != "cordova-publisher" || cfg.SASLPassword != "super-secret-sasl" || cfg.TLSCAFile != caFile {
		t.Fatalf("unexpected FranzConfig: %+v", cfg)
	}
}
