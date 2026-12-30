package redisenv

import "os"

// RequireReplicaFromEnv returns true when REDIS_REQUIRE_REPLICA is set to "1",
// enabling Redis WAITAOF replica durability across control-plane and worker binaries.
func RequireReplicaFromEnv() bool {
	return os.Getenv("REDIS_REQUIRE_REPLICA") == "1"
}
