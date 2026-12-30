package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/johnlrt/deliciouscow/server/cmd/internal/redisenv"
	"github.com/johnlrt/deliciouscow/server/internal/auth"
	"github.com/johnlrt/deliciouscow/server/internal/store"
)

func main() {
	redisAddr := os.Getenv("REDIS_ADDR")
	if redisAddr == "" {
		log.Fatalf("REDIS_ADDR is required for cordova-migrate")
	}
	redisPassword, err := auth.ReadSecretEnv("REDIS_PASSWORD")
	if err != nil {
		log.Fatalf("read REDIS_PASSWORD: %v", err)
	}
	requireReplica := redisenv.RequireReplicaFromEnv()
	rs, err := store.NewRedisStore(redisAddr, redisPassword, 0, requireReplica, nil)
	if err != nil {
		log.Fatalf("connect redis: %v", err)
	}
	defer rs.Close()

	if p := os.Getenv("REDIS_KEY_PREFIX"); p != "" {
		rs = store.NewRedisStoreFromClient(rs.Client(), p, requireReplica, nil)
	}

	legacyKey := os.Getenv("LEGACY_STATE_KEY")
	if legacyKey == "" {
		legacyKey = store.LegacyStateKey
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	migrated, err := rs.MigrateFromLegacy(ctx, legacyKey)
	if err != nil {
		log.Fatalf("migrate failed: %v", err)
	}
	if err := rs.EnsureSchemaVersion(ctx, store.SchemaVersion); err != nil {
		log.Fatalf("schema verification failed: %v", err)
	}

	out, _ := json.Marshal(map[string]any{
		"status":         "ok",
		"schema_version": store.SchemaVersion,
		"migrated":       migrated,
		"prefix":         rs.KeyPrefix(),
	})
	fmt.Println(string(out))
}
