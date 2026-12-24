package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/johnlrt/deliciouscow/server/internal/auth"
	"github.com/johnlrt/deliciouscow/server/internal/events"
	"github.com/johnlrt/deliciouscow/server/internal/ranking"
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

	proc := ranking.NewProcessor(st, bus, "ranker-v1")
	log.Println("cordova-ranker worker started")

	go func() {
		decayTicker := time.NewTicker(time.Minute)
		defer decayTicker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-decayTicker.C:
				if dErr := proc.DecayAll(ctx); dErr != nil && ctx.Err() == nil {
					log.Printf("ranker decay error: %v", dErr)
				}
			}
		}
	}()

	if len(brokers) > 0 {
		cfg, err := events.FranzConfigFromEnv(brokers)
		if err != nil {
			log.Fatalf("kafka config: %v", err)
		}
		cons, err := events.NewConsumer(cfg, "ranker-v1", events.TopicNodeEvents)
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
				cons.AllowRebalance()
				time.Sleep(500 * time.Millisecond)
				continue
			}
			for _, rec := range recs {
				if _, _, hErr := proc.HandleRawEvent(ctx, rec.Topic, rec.Partition, rec.Offset, rec.Value); hErr != nil {
					cleanTopic := strings.NewReplacer("\r", "", "\n", "").Replace(rec.Topic)
					log.Printf("ranker handle error (offset NOT committed, seeking %s[%d]@%d): %v", cleanTopic, rec.Partition, rec.Offset, hErr) // #nosec G706 -- sanitized topic name and numeric offset
					cons.SeekToRecord(rec)
					break
				}
				if cErr := cons.Commit(ctx, rec); cErr != nil {
					log.Printf("ranker commit error: %v", cErr)
				}
			}
			cons.AllowRebalance()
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
