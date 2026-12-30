package system_test

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/twmb/franz-go/pkg/kgo"
)

func sentinelEncodings(s string) map[string]string {
	return map[string]string{
		"raw":        s,
		"base64":     base64.StdEncoding.EncodeToString([]byte(s)),
		"base64_raw": base64.RawStdEncoding.EncodeToString([]byte(s)),
		"hex":        hex.EncodeToString([]byte(s)),
		"url":        url.QueryEscape(s),
	}
}

func assertNoSentinels(t *testing.T, sourceName string, data []byte, sentinels []string) {
	t.Helper()
	text := string(data)
	lowerHexText := strings.ToLower(text)
	for _, s := range sentinels {
		for encName, needle := range sentinelEncodings(s) {
			if needle == "" {
				continue
			}
			hay := text
			if encName == "hex" {
				hay = lowerHexText
				needle = strings.ToLower(needle)
			}
			if strings.Contains(hay, needle) || strings.Contains(text, needle) {
				t.Fatalf("PRIVACY VIOLATION: %s encoded (%s) leaked into %s (length=%d)", s[:12], encName, sourceName, len(data))
			}
		}
	}
}

func TestEndToEndPrivacySentinel(t *testing.T) {
	redisAddr := os.Getenv("REDIS_ADDR")
	kafkaBrokers := os.Getenv("KAFKA_BROKERS")
	if redisAddr == "" || kafkaBrokers == "" {
		t.Skip("set REDIS_ADDR and KAFKA_BROKERS via scripts/test-privacy.sh")
	}

	root := repoRoot(t)
	tmpDir := t.TempDir()
	staticDir := filepath.Join(tmpDir, "static")
	_ = os.MkdirAll(staticDir, 0755)
	_ = os.WriteFile(filepath.Join(staticDir, "index.html"), []byte("<!doctype html><html><body>Cordova</body></html>"), 0644)

	port := freePort(t)
	metricsPort := freePort(t)
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	metricsURL := fmt.Sprintf("http://127.0.0.1:%d/metrics", metricsPort)

	env := []string{
		fmt.Sprintf("ADDR=127.0.0.1:%d", port),
		fmt.Sprintf("METRICS_ADDR=127.0.0.1:%d", metricsPort),
		"REDIS_ADDR=" + redisAddr,
		"KAFKA_BROKERS=" + kafkaBrokers,
		"DEV_MODE=1",
		"DEV_INSECURE_COOKIES=1",
		"AUTO_MIGRATE=1",
		"STATIC_DIR=" + staticDir,
		"API_KEY_PEPPER=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"NODE_SECRET_MASTER_KEY=fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210",
		"HOME=" + tmpDir,
		"TMPDIR=" + tmpDir,
	}

	srvProc := startBinary(t, filepath.Join(root, "server", "bin", "cordova-server"), env)
	pubProc := startBinary(t, filepath.Join(root, "server", "bin", "cordova-event-publisher"), env)
	waitHealthy(t, baseURL, srvProc)

	promptSentinel := "SENTINEL-PROMPT-ΔЖ中🧪-" + uuid.NewString()
	outputSentinel := "SENTINEL-OUTPUT-ΩБ日🚀-" + uuid.NewString()
	sentinels := []string{promptSentinel, outputSentinel}
	honestOutTok := (utf8.RuneCountInString(outputSentinel) + 3) / 4

	uc, apiKey := registerUserAndKey(t, baseURL, "privuser-"+uuid.NewString()[:8], "100000000000")

	var mode string
	enrollAndConnectNode(t, uc, baseURL, "priv-node", func(ctx context.Context, send func(string, *string, any, map[string]any), reqID *string, attemptID, leaseID string) {
		send("inference.accepted", reqID, map[string]any{"attempt_id": attemptID, "lease_id": leaseID}, nil)
		switch mode {
		case "error":
			time.Sleep(20 * time.Millisecond)
			send("error", reqID, map[string]any{
				"operation_type": "inference", "attempt_id": attemptID, "lease_id": leaseID,
			}, map[string]any{"code": "node_failed", "message": "simulated node runtime error", "retryable": false})
		case "slow_cancel":
			send("inference.delta", reqID, map[string]any{
				"attempt_id": attemptID, "lease_id": leaseID, "chunk_index": 0, "text": outputSentinel + " part",
			}, nil)
			time.Sleep(2 * time.Second)
		default:
			send("inference.delta", reqID, map[string]any{
				"attempt_id": attemptID, "lease_id": leaseID, "chunk_index": 0, "text": outputSentinel,
			}, nil)
			send("inference.complete", reqID, map[string]any{
				"attempt_id": attemptID, "lease_id": leaseID, "finish_reason": "stop",
				"last_chunk_index":     0,
				"claimed_input_tokens": 15, "claimed_output_tokens": honestOutTok,
			}, nil)
		}
	})

	// 1. Streaming success path
	mode = "success"
	code, body, _ := doChatCompletion(t, baseURL, apiKey, true, promptSentinel)
	if code != 200 || !strings.Contains(body, outputSentinel) {
		t.Fatalf("streaming chat unexpected status=%d body=%s server_logs:\n%s", code, body, srvProc.out.String())
	}

	// 2. Non-streaming success path
	code, body, _ = doChatCompletion(t, baseURL, apiKey, false, promptSentinel+" nonstream")
	if code != 200 || !strings.Contains(body, outputSentinel) {
		t.Fatalf("non-streaming chat unexpected status=%d body=%s server_logs:\n%s", code, body, srvProc.out.String())
	}

	// 3. Client cancel mid-stream
	mode = "slow_cancel"
	cCtx, cCancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	req, _ := http.NewRequestWithContext(cCtx, http.MethodPost, baseURL+"/v1/chat/completions", strings.NewReader(
		fmt.Sprintf(`{"model":"cordova-chat-small-v1","stream":true,"messages":[{"role":"user","content":%q}]}`, promptSentinel+" cancel"),
	))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	if resp, err := (&http.Client{}).Do(req); err == nil {
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
	}
	cCancel()

	// 4. Node failure mid-stream
	mode = "error"
	_, _, _ = doChatCompletion(t, baseURL, apiKey, true, promptSentinel+" fail")

	// 5. Invalid schema rejection path
	badReq, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/chat/completions", strings.NewReader(
		fmt.Sprintf(`{"model":"cordova-chat-small-v1","unknown_field":%q,"messages":[{"role":"user","content":"ok"}]}`, promptSentinel),
	))
	badReq.Header.Set("Authorization", "Bearer "+apiKey)
	badReq.Header.Set("Content-Type", "application/json")
	if resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(badReq); err == nil {
		_ = resp.Body.Close()
	}

	// Allow event publisher & async settlement a moment to flush to Redis & Kafka
	time.Sleep(1500 * time.Millisecond)

	// Audit 1: Server & event-publisher logs
	assertNoSentinels(t, "cordova-server logs", []byte(srvProc.out.String()), sentinels)
	assertNoSentinels(t, "cordova-event-publisher logs", []byte(pubProc.out.String()), sentinels)

	// Audit 2: Prometheus metrics output
	mResp, err := http.Get(metricsURL)
	if err != nil {
		t.Fatalf("GET %s failed: %v", metricsURL, err)
	}
	mb, readErr := io.ReadAll(mResp.Body)
	_ = mResp.Body.Close()
	if readErr != nil {
		t.Fatalf("read %s body failed: %v", metricsURL, readErr)
	}
	if mResp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s returned status %d", metricsURL, mResp.StatusCode)
	}
	assertNoSentinels(t, "/metrics endpoint", mb, sentinels)

	// Audit 3: Every single key & serialized value in live Redis
	rdb := redis.NewClient(&redis.Options{Addr: redisAddr})
	defer rdb.Close()
	keys, err := rdb.Keys(context.Background(), "*").Result()
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		assertNoSentinels(t, "redis key name "+k, []byte(k), sentinels)
		dump, err := rdb.Dump(context.Background(), k).Result()
		if err != nil {
			if errors.Is(err, redis.Nil) {
				continue
			}
			t.Fatalf("redis DUMP %s failed: %v", k, err)
		}
		assertNoSentinels(t, "redis DUMP "+k, []byte(dump), sentinels)
	}

	// Audit 4: Every message published to all Kafka C7 topics
	kcli, err := kgo.NewClient(
		kgo.SeedBrokers(strings.Split(kafkaBrokers, ",")...),
		kgo.ConsumeTopics("cordova.node.events.v1", "cordova.node.rank.v1", "cordova.account.usage.v1", "cordova.events.dlq.v1"),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer kcli.Close()
	pollCtx, pollCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer pollCancel()
	for pollCtx.Err() == nil {
		fetches := kcli.PollFetches(pollCtx)
		fetches.EachRecord(func(rec *kgo.Record) {
			assertNoSentinels(t, "kafka topic "+rec.Topic, rec.Value, sentinels)
			assertNoSentinels(t, "kafka key "+rec.Topic, rec.Key, sentinels)
		})
		if len(fetches.Records()) == 0 {
			break
		}
	}

	// Audit 5: Encrypted backup snapshot + decrypted RDB & ledger stream + tmpDir scan
	snapDir := filepath.Join(tmpDir, "backup-out")
	restoreDir := filepath.Join(tmpDir, "backup-restored")
	snapCmd := exec.Command("bash", filepath.Join(root, "infra", "backup", "snapshot.sh"), snapDir)
	snapCmd.Env = append(os.Environ(), "REDIS_ADDR="+redisAddr, "BACKUP_ENC_PASSPHRASE=privacy-test-pass")
	if out, err := snapCmd.CombinedOutput(); err != nil {
		t.Fatalf("backup snapshot failed: %v\n%s", err, string(out))
	}
	matches, _ := filepath.Glob(filepath.Join(snapDir, "cordova-snapshot-*.tar.gz.enc"))
	if len(matches) != 1 {
		t.Fatalf("expected 1 encrypted snapshot, got %v", matches)
	}
	restCmd := exec.Command("bash", filepath.Join(root, "infra", "backup", "restore.sh"), matches[0], restoreDir)
	restCmd.Env = append(os.Environ(), "BACKUP_ENC_PASSPHRASE=privacy-test-pass")
	if out, err := restCmd.CombinedOutput(); err != nil {
		t.Fatalf("backup restore failed: %v\n%s", err, string(out))
	}
	_ = filepath.Walk(tmpDir, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil || info == nil || info.IsDir() {
			return nil
		}
		if b, rErr := os.ReadFile(path); rErr == nil {
			assertNoSentinels(t, "disk file "+filepath.Base(path), b, sentinels)
		}
		return nil
	})
}
