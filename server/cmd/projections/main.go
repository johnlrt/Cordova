package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/johnlrt/deliciouscow/server/internal/auth"
	"github.com/johnlrt/deliciouscow/server/internal/events"
	"github.com/johnlrt/deliciouscow/server/internal/projections"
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
	if redisAddr != "" {
		rs, err := store.NewRedisStore(redisAddr, redisPassword, 0, os.Getenv("REDIS_REQUIRE_REPLICA") == "1", nil)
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
	bEnv := strings.TrimSpace(os.Getenv("KAFKA_BROKERS"))
	if !devMode && bEnv == "" {
		log.Fatal("KAFKA_BROKERS is required when DEV_MODE=0")
	}
	if bEnv != "" {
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
		cfg, err := events.FranzConfigFromEnv(brokers)
		if err != nil {
			log.Fatalf("kafka config: %v", err)
		}
		errCh := make(chan error, 2)
		var wg sync.WaitGroup
		for _, topic := range []string{events.TopicAccountUsage, events.TopicNodeRank} {
			topic := topic
			wg.Add(1)
			go func() {
				defer wg.Done()
				cons, err := events.NewConsumer(cfg, "projections-v1", topic)
				if err != nil {
					select {
					case errCh <- fmt.Errorf("projections consumer init (%s): %w", topic, err):
					default:
					}
					cancel()
					return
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
						cons.AllowRebalance()
						time.Sleep(500 * time.Millisecond)
						continue
					}
					for _, rec := range recs {
						if _, hErr := proj.HandleRawEvent(ctx, rec.Topic, rec.Partition, rec.Offset, rec.Value); hErr != nil {
							log.Printf("projections handle error (%s[%d]@%d): %v", topic, rec.Partition, rec.Offset, hErr) // #nosec G706 -- static topic loop variable and numeric offset
							cons.SeekToRecord(rec)
							break
						}
						if cErr := cons.Commit(ctx, rec); cErr != nil {
							log.Printf("projections commit error (%s): %v", topic, cErr)
						}
					}
					cons.AllowRebalance()
				}
			}()
		}
		select {
		case <-ctx.Done():
			wg.Wait()
		case err := <-errCh:
			cancel()
			wg.Wait()
			log.Fatal(err)
		}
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
