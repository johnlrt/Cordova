package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/johnlrt/deliciouscow/server/cmd/internal/redisenv"
	"github.com/johnlrt/deliciouscow/server/internal/auth"
	"github.com/johnlrt/deliciouscow/server/internal/events"
	"github.com/johnlrt/deliciouscow/server/internal/store"
)

func main() {
	devMode := os.Getenv("DEV_MODE") == "1"
	redisAddr := strings.TrimSpace(os.Getenv("REDIS_ADDR"))
	if !devMode && redisAddr == "" {
		log.Fatal("REDIS_ADDR is required when DEV_MODE=0")
	}
	redisPassword, err := auth.ReadSecretEnv("REDIS_PASSWORD")
	if err != nil {
		log.Fatalf("read REDIS_PASSWORD: %v", err)
	}
	var st store.Store
	var rs *store.RedisStore
	if redisAddr != "" {
		var err error
		rs, err = store.NewRedisStore(redisAddr, redisPassword, 0, redisenv.RequireReplicaFromEnv(), nil)
		if err != nil {
			log.Fatalf("redis init: %v", err)
		}
		defer rs.Close()
		st = rs
	} else {
		ms, err := store.NewMemoryStore(".local/state.json", nil)
		if err != nil {
			log.Fatalf("store init: %v", err)
		}
		st = ms
	}

	brokers := strings.TrimSpace(os.Getenv("KAFKA_BROKERS"))
	if !devMode && brokers == "" {
		log.Fatal("KAFKA_BROKERS is required when DEV_MODE=0")
	}
	var bus events.Bus = events.NoopBus{}
	if brokers != "" {
		kb, err := events.NewKafkaBus(strings.Split(brokers, ","))
		if err != nil {
			log.Fatalf("kafka init: %v", err)
		}
		defer kb.Close()
		bus = kb
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	log.Println("cordova-event-publisher started")

	if rs != nil {
		consumerName := strings.TrimSpace(os.Getenv("OUTBOX_CONSUMER_NAME"))
		if consumerName == "" {
			if host, hErr := os.Hostname(); hErr == nil && strings.TrimSpace(host) != "" {
				consumerName = "event-publisher-" + strings.TrimSpace(host)
			} else {
				consumerName = "event-publisher-" + uuid.NewString()[:8]
			}
		}
		pub := events.NewOutboxPublisher(rs, bus, events.DefaultOutboxGroup, consumerName)
		if err := pub.EnsureGroups(ctx); err != nil {
			log.Fatalf("ensure outbox groups: %v", err)
		}
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				pubCtx, pCancel := context.WithTimeout(ctx, 10*time.Second)
				_, _, err := pub.RunOnce(pubCtx)
				pCancel()
				if err != nil && ctx.Err() == nil {
					log.Printf("outbox publish warning: %v", err)
				}
			}
		}
	}

	var lastIdx int
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			var batch []store.LedgerEntry
			startIdx := lastIdx
			_ = st.WithReadLock(func(tx *store.Tx) error {
				if startIdx < len(tx.Ledger) {
					batch = append(batch, tx.Ledger[startIdx:]...)
				}
				return nil
			})
			for i, e := range batch {
				seq := int64(startIdx + i + 1)
				env := events.EventEnvelope{
					V:          1,
					EventID:    uuid.NewSHA1(uuid.NameSpaceOID, []byte("ledger:"+e.OperationID)).String(),
					EventType:  "financial." + e.Kind,
					OccurredAt: e.CreatedAt.UTC().Format(time.RFC3339Nano),
					ObservedAt: time.Now().UTC().Format(time.RFC3339Nano),
					RequestID:  e.RequestID,
					AttemptID:  e.AttemptID,
					Sequence:   seq,
					Payload: map[string]any{
						"ledger_id":    e.LedgerID,
						"operation_id": e.OperationID,
						"kind":         e.Kind,
					},
				}
				if pErr := bus.Publish(ctx, events.TopicAccountUsage, e.OperationID, env); pErr != nil {
					log.Printf("event-publisher memory publish error (will retry at idx=%d): %v", lastIdx, pErr)
					break
				}
				lastIdx++
			}
		}
	}
}
