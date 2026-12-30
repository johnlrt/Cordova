package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/johnlrt/deliciouscow/server/cmd/internal/redisenv"
	"github.com/johnlrt/deliciouscow/server/internal/auth"
	"github.com/johnlrt/deliciouscow/server/internal/events"
	"github.com/johnlrt/deliciouscow/server/internal/ranking"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/twmb/franz-go/pkg/kgo"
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
		rs, err := store.NewRedisStore(redisAddr, redisPassword, 0, redisenv.RequireReplicaFromEnv(), nil)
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

		var errBackoff time.Duration
		for {
			if ctx.Err() != nil {
				return
			}
			batches, err := cons.PollPartitions(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				log.Printf("ranker poll error: %v", err)
				cons.AllowRebalance()
				errBackoff = events.NextBackoff(errBackoff)
				if !events.SleepContext(ctx, errBackoff) {
					return
				}
				continue
			}
			batchErr := events.ProcessPartitionBatches(ctx, batches,
				func(ctx context.Context, rec *kgo.Record) error {
					_, _, hErr := proc.HandleRawEvent(ctx, rec.Topic, rec.Partition, rec.Offset, rec.Value)
					if hErr != nil {
						cleanTopic := strings.NewReplacer("\r", "", "\n", "").Replace(rec.Topic)
						log.Printf("ranker handle error (offset NOT committed, seeking %s[%d]@%d): %v", cleanTopic, rec.Partition, rec.Offset, hErr) // #nosec G706 -- sanitized topic name and numeric offset
					}
					return hErr
				},
				cons.SeekToRecord,
				cons.Commit,
			)
			cons.AllowRebalance()
			if batchErr != nil {
				errBackoff = events.NextBackoff(errBackoff)
				if !events.SleepContext(ctx, errBackoff) {
					return
				}
			} else {
				errBackoff = 0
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
