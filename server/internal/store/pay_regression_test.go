package store

import (
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestPAYH5_MigrateUsesTxPipelinedAndVerifiesBeforeDelete(t *testing.T) {
	raw, err := os.ReadFile("migrate.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	if strings.Contains(src, "conn.Pipelined(ctx, func(pipe redis.Pipeliner)") &&
		strings.Contains(src, "pipe.Del(ctx, legacyKey)") {
		// Ensure Del(legacyKey) is strictly AFTER verifyLegacyMigration.
		verifyIdx := strings.Index(src, "r.verifyLegacyMigration(")
		delIdx := strings.Index(src, "pipe.Del(ctx, legacyKey)")
		if verifyIdx < 0 || delIdx < 0 || delIdx < verifyIdx {
			t.Fatal("legacyKey must only be deleted AFTER verifyLegacyMigration succeeds")
		}
	} else {
		t.Fatal("migrate.go missing verifyLegacyMigration or legacyKey deletion guard")
	}
	if !strings.Contains(src, "conn.TxPipelined(") {
		t.Fatal("migrate.go must use conn.TxPipelined for transactional migration")
	}
}

func TestPAYH6_DirectRedisScriptsBumpMetaSeq(t *testing.T) {
	for name, s := range map[string]string{
		"TouchAPIKeyLastUsedLua": reflect.ValueOf(TouchAPIKeyLastUsedLua).Elem().FieldByName("src").String(),
		"UpdateNodeHeartbeatLua": reflect.ValueOf(UpdateNodeHeartbeatLua).Elem().FieldByName("src").String(),
	} {
		if !strings.Contains(s, "HINCRBY") || !strings.Contains(s, "'seq'") {
			t.Fatalf("%s must atomically HINCRBY meta seq for WithLock CAS", name)
		}
		if !strings.Contains(s, "cjson.empty_array") {
			t.Fatalf("%s must normalize empty Lua tables to cjson.empty_array before cjson.encode", name)
		}
	}
	raw, err := os.ReadFile("redis.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "json.Unmarshal([]byte(raw), &a) == nil") {
		t.Fatal("loadTx must return json.Unmarshal errors instead of swallowing them")
	}
	hraw, err := os.ReadFile("helpers.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(hraw), "json.Unmarshal([]byte(raw), &ar); err == nil") {
		t.Fatal("ListActiveRequests must return json.Unmarshal errors instead of swallowing them")
	}
}
