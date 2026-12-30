package events

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/johnlrt/deliciouscow/server/internal/auth"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sasl/scram"
)

const (
	TopicNodeEvents   = "cordova.node.events.v1"
	TopicNodeRank     = "cordova.node.rank.v1"
	TopicAccountUsage = "cordova.account.usage.v1"
	TopicEventsDLQ    = "cordova.events.dlq.v1"
)

var (
	ErrInvalidEnvelope  = errors.New("invalid C7 event envelope")
	ErrPrivacyViolation = errors.New("privacy violation: forbidden content field in event")
)

var forbiddenEventKeys = map[string]bool{
	"prompt":          true,
	"prompts":         true,
	"messages":        true,
	"content":         true,
	"output":          true,
	"output_text":     true,
	"response_text":   true,
	"token_ids":       true,
	"input_token_ids": true,
	"delta":           true,
	"authorization":   true,
	"password":        true,
	"recovery_codes":  true,
	"private_key":     true,
	"spend_key":       true,
	"tx_metadata":     true,
	"secret":          true,
}

// EventEnvelope implements the C7 Kafka JSON envelope:
// {v:1,event_id,event_type,occurred_at,observed_at,node_id,request_id,attempt_id,sequence,payload}
type EventEnvelope struct {
	V          int            `json:"v"`
	EventID    string         `json:"event_id"`
	EventType  string         `json:"event_type"`
	OccurredAt string         `json:"occurred_at"`
	ObservedAt string         `json:"observed_at"`
	NodeID     *string        `json:"node_id"`
	RequestID  *string        `json:"request_id"`
	AttemptID  *string        `json:"attempt_id"`
	Sequence   int64          `json:"sequence"`
	Payload    map[string]any `json:"payload"`
}

// ValidateJSONPrivacy parses raw JSON and recursively verifies no forbidden content/secret keys exist.
func ValidateJSONPrivacy(raw []byte) error {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return fmt.Errorf("%w: invalid json: %v", ErrInvalidEnvelope, err)
	}
	return walkPrivacyValue(v)
}

func walkPrivacyValue(v any) error {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			if forbiddenEventKeys[strings.ToLower(strings.TrimSpace(k))] {
				return fmt.Errorf("%w: key %q is forbidden", ErrPrivacyViolation, k)
			}
			if err := walkPrivacyValue(val); err != nil {
				return err
			}
		}
	case []any:
		for _, item := range x {
			if err := walkPrivacyValue(item); err != nil {
				return err
			}
		}
	}
	return nil
}

// ValidateEnvelope enforces the C7 schema and ensures zero prompt/output/secret fields appear.
func ValidateEnvelope(env *EventEnvelope) error {
	if env == nil || env.V != 1 || strings.TrimSpace(env.EventID) == "" || strings.TrimSpace(env.EventType) == "" {
		return fmt.Errorf("%w: missing v=1, event_id, or event_type", ErrInvalidEnvelope)
	}
	if strings.TrimSpace(env.OccurredAt) == "" || strings.TrimSpace(env.ObservedAt) == "" {
		return fmt.Errorf("%w: missing occurred_at or observed_at", ErrInvalidEnvelope)
	}
	if env.Sequence < 0 || env.Payload == nil {
		return fmt.Errorf("%w: invalid sequence or nil payload", ErrInvalidEnvelope)
	}
	return walkPrivacyValue(env.Payload)
}

type Bus interface {
	Publish(ctx context.Context, topic, key string, payload any) error
	Close()
}

type NoopBus struct{}

func (NoopBus) Publish(_ context.Context, _, _ string, _ any) error { return nil }
func (NoopBus) Close()                                              {}

type RecordedEvent struct {
	Topic string
	Key   string
	Value []byte
}

// MemoryBus is a thread-safe in-memory Kafka bus for deterministic unit tests.
type MemoryBus struct {
	mu     sync.Mutex
	Events []RecordedEvent
}

func NewMemoryBus() *MemoryBus {
	return &MemoryBus{}
}

func (m *MemoryBus) Publish(_ context.Context, topic, key string, payload any) error {
	b, err := marshalValidatedPayload(payload)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.Events = append(m.Events, RecordedEvent{Topic: topic, Key: key, Value: b})
	m.mu.Unlock()
	return nil
}

func (m *MemoryBus) Snapshot() []RecordedEvent {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]RecordedEvent, len(m.Events))
	copy(out, m.Events)
	return out
}

func (m *MemoryBus) Close() {}

func marshalValidatedPayload(payload any) ([]byte, error) {
	var b []byte
	switch p := payload.(type) {
	case []byte:
		b = p
	case json.RawMessage:
		b = p
	case EventEnvelope:
		if err := ValidateEnvelope(&p); err != nil {
			return nil, err
		}
		var err error
		b, err = json.Marshal(p)
		if err != nil {
			return nil, err
		}
	case *EventEnvelope:
		if err := ValidateEnvelope(p); err != nil {
			return nil, err
		}
		var err error
		b, err = json.Marshal(p)
		if err != nil {
			return nil, err
		}
	default:
		var err error
		b, err = json.Marshal(payload)
		if err != nil {
			return nil, err
		}
	}
	if err := ValidateJSONPrivacy(b); err != nil {
		return nil, err
	}
	return b, nil
}

type FranzConfig struct {
	Brokers      []string
	SASLUser     string
	SASLPassword string
	TLSCAFile    string
	TLSCertFile  string
	TLSKeyFile   string
}

func franzOptsFromConfig(cfg FranzConfig) ([]kgo.Opt, error) {
	opts := []kgo.Opt{
		kgo.SeedBrokers(cfg.Brokers...),
		kgo.RequiredAcks(kgo.AllISRAcks()),
		kgo.RecordRetries(5),
		kgo.ProduceRequestTimeout(10 * time.Second),
	}
	if user := strings.TrimSpace(cfg.SASLUser); user != "" {
		pass := cfg.SASLPassword
		opts = append(opts, kgo.SASL(scram.Auth{User: user, Pass: pass}.AsSha256Mechanism()))
	}
	caFile := strings.TrimSpace(cfg.TLSCAFile)
	certFile := strings.TrimSpace(cfg.TLSCertFile)
	keyFile := strings.TrimSpace(cfg.TLSKeyFile)
	if (certFile == "") != (keyFile == "") {
		return nil, errors.New("KAFKA_TLS_CERT and KAFKA_TLS_KEY must both be set")
	}
	if caFile != "" || certFile != "" {
		tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
		if caFile != "" {
			pem, err := os.ReadFile(filepath.Clean(caFile)) // #nosec G304 G703 -- operator-configured KAFKA_TLS_CA path
			if err != nil {
				return nil, fmt.Errorf("read KAFKA_TLS_CA: %w", err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pem) {
				return nil, errors.New("parse KAFKA_TLS_CA failed")
			}
			tlsCfg.RootCAs = pool
		}
		if certFile != "" {
			cert, err := tls.LoadX509KeyPair(filepath.Clean(certFile), filepath.Clean(keyFile)) // #nosec G304 G703 -- operator-configured KAFKA_TLS_CERT/KAFKA_TLS_KEY paths
			if err != nil {
				return nil, fmt.Errorf("load KAFKA_TLS_CERT/KAFKA_TLS_KEY: %w", err)
			}
			tlsCfg.Certificates = []tls.Certificate{cert}
		}
		opts = append(opts, kgo.DialTLSConfig(tlsCfg))
	}
	return opts, nil
}

// FranzBus implements C7 idempotent, acks=all Kafka production via github.com/twmb/franz-go.
type FranzBus struct {
	client *kgo.Client
}

// FranzConfigFromEnv builds FranzConfig from KAFKA_SASL_USER, KAFKA_SASL_PASSWORD/_FILE, KAFKA_TLS_CA, KAFKA_TLS_CERT, and KAFKA_TLS_KEY.
func FranzConfigFromEnv(brokers []string) (FranzConfig, error) {
	saslPass, err := auth.ReadSecretEnv("KAFKA_SASL_PASSWORD")
	if err != nil {
		return FranzConfig{}, err
	}
	return FranzConfig{
		Brokers:      brokers,
		SASLUser:     strings.TrimSpace(os.Getenv("KAFKA_SASL_USER")),
		SASLPassword: saslPass,
		TLSCAFile:    strings.TrimSpace(os.Getenv("KAFKA_TLS_CA")),
		TLSCertFile:  strings.TrimSpace(os.Getenv("KAFKA_TLS_CERT")),
		TLSKeyFile:   strings.TrimSpace(os.Getenv("KAFKA_TLS_KEY")),
	}, nil
}

func NewKafkaBus(brokers []string) (*FranzBus, error) {
	cfg, err := FranzConfigFromEnv(brokers)
	if err != nil {
		return nil, err
	}
	return NewFranzBus(cfg)
}

func NewFranzBus(cfg FranzConfig) (*FranzBus, error) {
	if len(cfg.Brokers) == 0 {
		return nil, errors.New("no kafka brokers configured")
	}
	opts, err := franzOptsFromConfig(cfg)
	if err != nil {
		return nil, err
	}
	cl, err := kgo.NewClient(opts...)
	if err != nil {
		return nil, fmt.Errorf("franz-go client init: %w", err)
	}
	return &FranzBus{client: cl}, nil
}

func (f *FranzBus) Ping(ctx context.Context) error {
	return f.client.Ping(ctx)
}

func (f *FranzBus) Publish(ctx context.Context, topic, key string, payload any) error {
	b, err := marshalValidatedPayload(payload)
	if err != nil {
		return err
	}
	rec := &kgo.Record{
		Topic: topic,
		Key:   []byte(key),
		Value: b,
	}
	res := f.client.ProduceSync(ctx, rec)
	return res.FirstErr()
}

func (f *FranzBus) Close() {
	if f != nil && f.client != nil {
		f.client.Close()
	}
}

// Consumer wraps franz-go with manual offset commits so consumers persist Redis offsets before committing.
type Consumer struct {
	client *kgo.Client
}

func NewConsumer(cfg FranzConfig, group, topic string) (*Consumer, error) {
	if len(cfg.Brokers) == 0 {
		return nil, errors.New("no kafka brokers configured")
	}
	opts, err := franzOptsFromConfig(cfg)
	if err != nil {
		return nil, err
	}
	opts = append(opts,
		kgo.ConsumerGroup(group),
		kgo.ConsumeTopics(topic),
		kgo.DisableAutoCommit(),
		kgo.BlockRebalanceOnPoll(),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
	)
	cl, err := kgo.NewClient(opts...)
	if err != nil {
		return nil, err
	}
	return &Consumer{client: cl}, nil
}

// PartitionRecords holds records fetched from a single Kafka topic-partition in offset order.
type PartitionRecords struct {
	Topic     string
	Partition int32
	Records   []*kgo.Record
}

func (c *Consumer) Poll(ctx context.Context) ([]*kgo.Record, error) {
	fetches := c.client.PollFetches(ctx)
	if errs := fetches.Errors(); len(errs) > 0 {
		c.client.AllowRebalance()
		return nil, fmt.Errorf("kafka poll error on %s[%d]: %w", errs[0].Topic, errs[0].Partition, errs[0].Err)
	}
	var out []*kgo.Record
	fetches.EachRecord(func(r *kgo.Record) {
		out = append(out, r)
	})
	return out, nil
}

// PollPartitions returns fetched records grouped by (topic, partition) so callers can seek and commit
// each partition independently without a failure in one partition dropping records from another.
func (c *Consumer) PollPartitions(ctx context.Context) ([]PartitionRecords, error) {
	fetches := c.client.PollFetches(ctx)
	if errs := fetches.Errors(); len(errs) > 0 {
		c.client.AllowRebalance()
		return nil, fmt.Errorf("kafka poll error on %s[%d]: %w", errs[0].Topic, errs[0].Partition, errs[0].Err)
	}
	var out []PartitionRecords
	fetches.EachPartition(func(p kgo.FetchTopicPartition) {
		if len(p.Records) == 0 {
			return
		}
		out = append(out, PartitionRecords{
			Topic:     p.Topic,
			Partition: p.Partition,
			Records:   p.Records,
		})
	})
	return out, nil
}

// ProcessPartitionBatches processes each partition strictly independently: on a handler error it seeks
// only the failing partition back to the failing record, commits previously succeeded records in that
// partition, and continues processing all other partitions. Returns the first error encountered.
func ProcessPartitionBatches(
	ctx context.Context,
	batches []PartitionRecords,
	handle func(ctx context.Context, rec *kgo.Record) error,
	seek func(rec *kgo.Record),
	commit func(ctx context.Context, recs ...*kgo.Record) error,
) error {
	var firstErr error
	for _, batch := range batches {
		for _, rec := range batch.Records {
			if err := handle(ctx, rec); err != nil {
				if seek != nil {
					seek(rec)
				}
				if firstErr == nil {
					firstErr = err
				}
				break
			}
			if commit != nil {
				if cErr := commit(ctx, rec); cErr != nil && firstErr == nil {
					firstErr = cErr
				}
			}
		}
	}
	return firstErr
}

// NextBackoff returns the next capped exponential backoff delay (min 200ms, max 30s).
func NextBackoff(cur time.Duration) time.Duration {
	const minDelay = 200 * time.Millisecond
	const maxDelay = 30 * time.Second
	if cur < minDelay {
		return minDelay
	}
	next := cur * 2
	if next > maxDelay {
		return maxDelay
	}
	return next
}

// SleepContext waits for d or returns false if ctx is cancelled first.
func SleepContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// SeekToRecord rewinds the in-memory cursor for rec's partition back to rec.Offset
// so failed records are redelivered instead of skipped on the next Poll.
func (c *Consumer) SeekToRecord(rec *kgo.Record) {
	if c == nil || c.client == nil || rec == nil {
		return
	}
	c.client.SetOffsets(map[string]map[int32]kgo.EpochOffset{
		rec.Topic: {
			rec.Partition: {
				Epoch:  rec.LeaderEpoch,
				Offset: rec.Offset,
			},
		},
	})
}

// AllowRebalance releases the rebalance block acquired by BlockRebalanceOnPoll.
func (c *Consumer) AllowRebalance() {
	if c != nil && c.client != nil {
		c.client.AllowRebalance()
	}
}

func (c *Consumer) Commit(ctx context.Context, recs ...*kgo.Record) error {
	if len(recs) == 0 {
		return nil
	}
	return c.client.CommitRecords(ctx, recs...)
}

func (c *Consumer) Close() {
	if c != nil && c.client != nil {
		// Unblock any pending BlockRebalanceOnPoll hold so LeaveGroupContext during Close never deadlocks.
		c.client.AllowRebalance()
		c.client.Close()
	}
}

// EnsureTopics creates C7 topics if absent when auto-topic creation is disabled.
func EnsureTopics(ctx context.Context, brokers []string, partitions int32, replicationFactor int16) error {
	cfg, err := FranzConfigFromEnv(brokers)
	if err != nil {
		return err
	}
	bus, err := NewFranzBus(cfg)
	if err != nil {
		return err
	}
	defer bus.Close()
	adm := kadm.NewClient(bus.client)
	defer adm.Close()

	type topicSpec struct {
		name  string
		parts int32
		cfg   map[string]*string
	}
	compact := "compact,delete"
	sevenDays := "604800000"
	thirtyDays := "2592000000"
	specs := []topicSpec{
		{name: TopicNodeEvents, parts: partitions, cfg: map[string]*string{"retention.ms": &sevenDays}},
		{name: TopicNodeRank, parts: 1, cfg: map[string]*string{"cleanup.policy": &compact, "retention.ms": &sevenDays}},
		{name: TopicAccountUsage, parts: partitions, cfg: map[string]*string{"retention.ms": &thirtyDays}},
		{name: TopicEventsDLQ, parts: 1, cfg: map[string]*string{"retention.ms": &sevenDays}},
	}
	existing, err := adm.ListTopics(ctx)
	if err != nil {
		return err
	}
	for _, s := range specs {
		if existing.Has(s.name) {
			continue
		}
		resp, err := adm.CreateTopics(ctx, s.parts, replicationFactor, s.cfg, s.name)
		if err != nil {
			return err
		}
		for _, r := range resp {
			if r.Err != nil && !strings.Contains(strings.ToLower(r.Err.Error()), "already exists") {
				return fmt.Errorf("create topic %s: %w", r.Topic, r.Err)
			}
		}
	}
	return nil
}
