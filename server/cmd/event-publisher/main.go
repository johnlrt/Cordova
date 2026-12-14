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
	"github.com/johnlrt/deliciouscow/server/internal/events"
	"github.com/johnlrt/deliciouscow/server/internal/store"
)

func main() {
	var st store.Store
	var rs *store.RedisStore
	if redisAddr := os.Getenv("REDIS_ADDR"); redisAddr != "" {
		var err error
		rs, err = store.NewRedisStore(redisAddr, os.Getenv("REDIS_PASSWORD"), 0, false, nil)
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

	var bus events.Bus = events.NoopBus{}
	if brokers := os.Getenv("KAFKA_BROKERS"); brokers != "" {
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
		pub := events.NewOutboxPublisher(rs, bus, events.DefaultOutboxGroup, "event-publisher")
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
			_ = st.WithReadLock(func(tx *store.Tx) error {
				for lastIdx < len(tx.Ledger) {
					e := tx.Ledger[lastIdx]
					env := events.EventEnvelope{
						V:          1,
						EventID:    uuid.NewSHA1(uuid.NameSpaceOID, []byte("ledger:"+e.OperationID)).String(),
						EventType:  "financial." + e.Kind,
						OccurredAt: e.CreatedAt.UTC().Format(time.RFC3339Nano),
						ObservedAt: time.Now().UTC().Format(time.RFC3339Nano),
						RequestID:  e.RequestID,
						AttemptID:  e.AttemptID,
						Sequence:   int64(lastIdx + 1),
						Payload: map[string]any{
							"ledger_id":    e.LedgerID,
							"operation_id": e.OperationID,
							"kind":         e.Kind,
						},
					}
					_ = bus.Publish(ctx, events.TopicAccountUsage, e.OperationID, env)
					lastIdx++
				}
				return nil
			})
		}
	}
}
