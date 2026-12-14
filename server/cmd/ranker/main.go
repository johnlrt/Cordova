package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/johnlrt/deliciouscow/server/internal/events"
	"github.com/johnlrt/deliciouscow/server/internal/ranking"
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
		snap := os.Getenv("SNAP_PATH")
		if snap == "" {
			snap = ".local/state.json"
		}
		ms, err := store.NewMemoryStore(snap, nil)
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

	proc := ranking.NewProcessor(st, bus, "ranker-v1")
	log.Println("cordova-ranker worker started")

	if len(brokers) > 0 {
		cons, err := events.NewConsumer(events.FranzConfig{
			Brokers:      brokers,
			SASLUser:     os.Getenv("KAFKA_SASL_USER"),
			SASLPassword: os.Getenv("KAFKA_SASL_PASSWORD"),
			TLSCAFile:    os.Getenv("KAFKA_TLS_CA"),
		}, "ranker-v1", events.TopicNodeEvents)
		if err != nil {
			log.Fatalf("kafka consumer init: %v", err)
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
				log.Printf("ranker poll error: %v", err)
				time.Sleep(500 * time.Millisecond)
				continue
			}
			for _, rec := range recs {
				if _, _, hErr := proc.HandleRawEvent(ctx, rec.Topic, rec.Partition, rec.Offset, rec.Value); hErr != nil {
					log.Printf("ranker handle error (offset NOT committed): %v", hErr)
					break
				}
				if cErr := cons.Commit(ctx, rec); cErr != nil {
					log.Printf("ranker commit error: %v", cErr)
				}
			}
		}
	}

	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			now := st.Now()
			_ = st.WithLock(func(tx *store.Tx) error {
				for _, n := range tx.Nodes {
					n.RankScore = ranking.ComputeRankScore(n, now)
				}
				return nil
			})
		}
	}
}
