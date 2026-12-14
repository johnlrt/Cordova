package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/johnlrt/deliciouscow/server/internal/events"
	"github.com/johnlrt/deliciouscow/server/internal/projections"
	"github.com/johnlrt/deliciouscow/server/internal/store"
)

func main() {
	var st store.Store
	if redisAddr := os.Getenv("REDIS_ADDR"); redisAddr != "" {
		rs, err := store.NewRedisStore(redisAddr, os.Getenv("REDIS_PASSWORD"), 0, false, nil)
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
	var brokers []string
	if bEnv := strings.TrimSpace(os.Getenv("KAFKA_BROKERS")); bEnv != "" {
		brokers = strings.Split(bEnv, ",")
		kb, err := events.NewKafkaBus(brokers)
		if err != nil {
			log.Fatalf("kafka init: %v", err)
		}
		defer kb.Close()
		bus = kb
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	proj := projections.New(st, bus, "projections-v1")
	log.Println("cordova-projections worker started")

	if len(brokers) > 0 {
		cfg := events.FranzConfig{
			Brokers:      brokers,
			SASLUser:     os.Getenv("KAFKA_SASL_USER"),
			SASLPassword: os.Getenv("KAFKA_SASL_PASSWORD"),
			TLSCAFile:    os.Getenv("KAFKA_TLS_CA"),
		}
		var wg sync.WaitGroup
		for _, topic := range []string{events.TopicAccountUsage, events.TopicNodeRank} {
			topic := topic
			wg.Add(1)
			go func() {
				defer wg.Done()
				cons, err := events.NewConsumer(cfg, "projections-v1", topic)
				if err != nil {
					log.Fatalf("projections consumer init (%s): %v", topic, err)
				}
				defer cons.Close()
				for {
					if ctx.Err() != nil {
						return
					}
					recs, err := cons.Poll(ctx)
					if err != nil {
						if ctx.Err() != nil {
							return
						}
						log.Printf("projections poll error (%s): %v", topic, err)
						time.Sleep(500 * time.Millisecond)
						continue
					}
					for _, rec := range recs {
						if _, hErr := proj.HandleRawEvent(ctx, rec.Topic, rec.Partition, rec.Offset, rec.Value); hErr != nil {
							log.Printf("projections handle error (%s): %v", topic, hErr)
							break
						}
						if cErr := cons.Commit(ctx, rec); cErr != nil {
							log.Printf("projections commit error (%s): %v", topic, cErr)
						}
					}
				}
			}()
		}
		<-ctx.Done()
		wg.Wait()
		return
	}

	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = st.WithReadLock(func(tx *store.Tx) error { return nil })
		}
	}
}
