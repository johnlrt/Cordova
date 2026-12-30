package system_test

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func seedRedisLoadState(t *testing.T, redisAddr string, accountsSeed, nodesSeed map[string]any) {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{Addr: redisAddr})
	defer rdb.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := rdb.Ping(ctx).Err(); err != nil {
		t.Fatalf("seed redis ping %s: %v", redisAddr, err)
	}
	pipe := rdb.Pipeline()
	pipe.Set(ctx, "cv:v1:schema_version", "1", 0)
	pipe.SetNX(ctx, "cv:v1:control:billing", "open", 0)
	pipe.SetNX(ctx, "cv:v1:control:payouts", "open", 0)
	pipe.SetNX(ctx, "cv:v1:control:inference", "open", 0)
	for id, acc := range accountsSeed {
		raw, err := json.Marshal(acc)
		if err != nil {
			t.Fatalf("marshal account %s: %v", id, err)
		}
		pipe.SAdd(ctx, "cv:v1:accounts:idx", id)
		pipe.Set(ctx, "cv:v1:account:"+id, raw, 0)
	}
	for id, node := range nodesSeed {
		raw, err := json.Marshal(node)
		if err != nil {
			t.Fatalf("marshal node %s: %v", id, err)
		}
		pipe.SAdd(ctx, "cv:v1:nodes:idx", id)
		pipe.Set(ctx, "cv:v1:node:"+id, raw, 0)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		t.Fatalf("seed redis pipeline exec: %v", err)
	}
	t.Logf("load-pilot: seeded %d accounts and %d nodes into Redis %s", len(accountsSeed), len(nodesSeed), redisAddr)
}

func encryptLoadNodeSecret(key []byte, plain string) string {
	block, _ := aes.NewCipher(key)
	gcm, _ := cipher.NewGCM(block)
	nonce := make([]byte, gcm.NonceSize())
	_, _ = io.ReadFull(rand.Reader, nonce)
	sealed := gcm.Seal(nonce, nonce, []byte(plain), nil)
	return "gcm1:" + base64.RawURLEncoding.EncodeToString(sealed)
}

func TestLoadPilot100SocketsAnd20Streams(t *testing.T) {
	if os.Getenv("RUN_LOAD_PILOT") == "" {
		t.Skip("set RUN_LOAD_PILOT=1 via scripts/load-pilot.sh")
	}

	dur := 15 * time.Second
	if raw := strings.TrimSpace(os.Getenv("LOAD_DURATION")); raw != "" {
		if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
			dur = time.Duration(secs) * time.Second
		} else if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			dur = d
		}
	}

	root := repoRoot(t)
	tmpDir := t.TempDir()
	staticDir := filepath.Join(tmpDir, "static")
	_ = os.MkdirAll(staticDir, 0755)
	_ = os.WriteFile(filepath.Join(staticDir, "index.html"), []byte("<!doctype html><html><body>Cordova</body></html>"), 0644)

	snapPath := filepath.Join(tmpDir, "load-state.json")
	now := time.Now().UTC()

	masterKeyHex := strings.Repeat("ab", 32)
	masterKey, _ := hex.DecodeString(masterKeyHex)

	// Seed 100 registered nodes across 4 synthetic operator IDs (bypassing enrollment rate cap cleanly)
	const nodeCount = 100
	type nodeCred struct {
		id     string
		secret string
	}
	creds := make([]nodeCred, nodeCount)
	accountsSeed := map[string]any{}
	nodesSeed := map[string]any{}
	for o := 0; o < 4; o++ {
		oid := fmt.Sprintf("load-owner-%d", o)
		accountsSeed[oid] = map[string]any{
			"id": oid, "username": oid, "created_at": now, "balance_updated_at": now,
		}
	}
	rank60 := 60
	lat10 := uint64(10)
	for i := 0; i < nodeCount; i++ {
		nid := fmt.Sprintf("load-node-%03d", i)
		sec := fmt.Sprintf("load-secret-%03d-0123456789abcdef", i)
		creds[i] = nodeCred{id: nid, secret: sec}
		nodesSeed[nid] = map[string]any{
			"id":               nid,
			"owner_account_id": fmt.Sprintf("load-owner-%d", i%4),
			"name":             nid,
			"secret_hash":      encryptLoadNodeSecret(masterKey, sec),
			"secret_version":   1,
			"hwid_hash":        strings.Repeat("b", 64),
			"node_version":     "0.2.0",
			"status":           "offline",
			"rank":             rank60,
			"rank_score":       60.0,
			"latency_ms":       lat10,
			"max_slots":        4,
			"last_benchmark_at": now,
			"created_at":       now,
			"models": []map[string]any{{
				"model_id": "cordova-chat-small-v1", "state": "loaded", "max_slots": 4, "active_slots": 0,
			}},
		}
	}
	redisAddr := strings.TrimSpace(os.Getenv("REDIS_ADDR"))
	port := freePort(t)
	metricsPort := freePort(t)
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	metricsURL := fmt.Sprintf("http://127.0.0.1:%d/metrics", metricsPort)

	srvEnv := []string{
		fmt.Sprintf("ADDR=127.0.0.1:%d", port),
		fmt.Sprintf("METRICS_ADDR=127.0.0.1:%d", metricsPort),
		"DEV_MODE=1",
		"DEV_INSECURE_COOKIES=1",
		"NODE_SECRET_MASTER_KEY=" + masterKeyHex,
		"STATIC_DIR=" + staticDir,
	}
	if redisAddr != "" {
		seedRedisLoadState(t, redisAddr, accountsSeed, nodesSeed)
		srvEnv = append(srvEnv, "REDIS_ADDR="+redisAddr)
	} else {
		writeSnapshotJSON(t, snapPath, accountsSeed, nodesSeed)
		srvEnv = append(srvEnv, "SNAP_PATH="+snapPath)
	}
	srvProc := startBinary(t, filepath.Join(root, "server", "bin", "cordova-server"), srvEnv)
	waitHealthy(t, baseURL, srvProc)

	// Connect 100 concurrent WebSocket mock nodes
	nodeConns := make([]*mockNodeConn, nodeCount)
	var nodeConnsMu sync.Mutex
	handler := func(ctx context.Context, send func(string, *string, any, map[string]any), reqID *string, attemptID, leaseID string) {
		send("inference.accepted", reqID, map[string]any{"attempt_id": attemptID, "lease_id": leaseID}, nil)
		send("inference.delta", reqID, map[string]any{
			"attempt_id": attemptID, "lease_id": leaseID, "chunk_index": 0, "text": "ok",
		}, nil)
		// Hold concurrent stream briefly so 20 streams overlap while staying under A08 60 req/min/key rate limit.
		select {
		case <-ctx.Done():
			return
		case <-time.After(350 * time.Millisecond):
		}
		send("inference.complete", reqID, map[string]any{
			"attempt_id": attemptID, "lease_id": leaseID, "finish_reason": "stop",
			"last_chunk_index":     0,
			"claimed_input_tokens": 5, "claimed_output_tokens": 1,
		}, nil)
	}

	t.Cleanup(func() {
		nodeConnsMu.Lock()
		conns := append([]*mockNodeConn(nil), nodeConns...)
		nodeConnsMu.Unlock()
		for _, c := range conns {
			if c != nil {
				c.Stop()
			}
		}
	})

	// Connect 100 loopback mock nodes in 2 batches of 50 with a 61s pause to stay within
	// SEC-M2 CheckNodeAuthRate (60/min/IP) without weakening server limits; fail fast on any error.
	connectCtx, connectCancel := context.WithCancel(context.Background())
	defer connectCancel()
	var firstErr error
	var errOnce sync.Once
	var connectedCount atomic.Int64

	batches := [][2]int{{0, 50}, {50, nodeCount}}
	for bIdx, br := range batches {
		if bIdx > 0 {
			t.Logf("load-pilot: batch %d connected (%d/%d), waiting 61s for CheckNodeAuthRate window", bIdx, connectedCount.Load(), nodeCount)
			timer := time.NewTimer(61 * time.Second)
			select {
			case <-connectCtx.Done():
				timer.Stop()
			case <-timer.C:
			}
		}
		if connectCtx.Err() != nil {
			break
		}
		var wgConnect sync.WaitGroup
		sem := make(chan struct{}, 20)
		for i := br[0]; i < br[1]; i++ {
			if connectCtx.Err() != nil {
				break
			}
			wgConnect.Add(1)
			go func(idx int) {
				defer wgConnect.Done()
				select {
				case sem <- struct{}{}:
				case <-connectCtx.Done():
					return
				}
				defer func() { <-sem }()
				if connectCtx.Err() != nil {
					return
				}
				mc, err := connectMockNodeErr(connectCtx, baseURL, creds[idx].id, creds[idx].secret, handler)
				if err != nil {
					errOnce.Do(func() {
						firstErr = fmt.Errorf("connect %s: %w", creds[idx].id, err)
						connectCancel()
					})
					return
				}
				nodeConnsMu.Lock()
				nodeConns[idx] = mc
				nodeConnsMu.Unlock()
				connectedCount.Add(1)
			}(i)
		}
		wgConnect.Wait()
		if firstErr != nil {
			break
		}
	}
	if firstErr != nil {
		t.Fatalf("fail-fast during node connect: %v", firstErr)
	}
	t.Logf("load-pilot: connected %d/%d mock nodes", connectedCount.Load(), nodeCount)

	// Create 10 user accounts x 8 high-cap API keys = 80 distinct API keys (respecting A08 60 req/min/key,
	// 10 keys/acct, 2 concurrent/key, 10 concurrent/acct, and RegisterPerMin=20 without weakening limits).
	// Every one of the 20 workers gets exactly 4 disjoint keys (~40 req/min/key < 60).
	const numAccounts = 10
	const highCapKeysPerAcct = 8
	keys := make([]string, 0, numAccounts*highCapKeysPerAcct)
	for u := 0; u < numAccounts; u++ {
		uc, _ := registerUserAndKey(t, baseURL, fmt.Sprintf("loadu%d_%s", u, now.Format("150405")), "500000000000000")
		for k := 0; k < highCapKeysPerAcct; k++ {
			raw := uc.postJSON(t, "/api/keys", map[string]any{
				"name":                     fmt.Sprintf("lk-%d-%d", u, k),
				"permissions":              []string{"chat:write", "models:read", "usage:read"},
				"model_ids":                []string{"cordova-chat-small-v1"},
				"daily_spend_cap_piconero": "100000000000000",
			}, http.StatusCreated)
			var out struct {
				Secret string `json:"secret"`
			}
			_ = json.Unmarshal(raw, &out)
			if out.Secret != "" {
				keys = append(keys, out.Secret)
			}
		}
	}
	if len(keys) != numAccounts*highCapKeysPerAcct {
		t.Fatalf("expected %d load-pilot API keys, got %d", numAccounts*highCapKeysPerAcct, len(keys))
	}

	// Node churn goroutine: 10%/minute (10 churn events per 60s -> every 6s disconnect + reconnect)
	churnCtx, churnCancel := context.WithCancel(context.Background())
	var churnEvents atomic.Int64
	go func() {
		ticker := time.NewTicker(6 * time.Second)
		defer ticker.Stop()
		idx := 0
		for {
			select {
			case <-churnCtx.Done():
				return
			case <-ticker.C:
				nodeConnsMu.Lock()
				old := nodeConns[idx]
				nodeConnsMu.Unlock()
				if old != nil {
					old.Stop()
					nc, err := connectMockNodeErr(churnCtx, baseURL, creds[idx].id, creds[idx].secret, handler)
					if err != nil {
						if churnCtx.Err() == nil {
							t.Logf("load-pilot churn reconnect %s failed: %v", creds[idx].id, err)
						}
						continue
					}
					nodeConnsMu.Lock()
					nodeConns[idx] = nc
					nodeConnsMu.Unlock()
					churnEvents.Add(1)
				}
				idx = (idx + 1) % nodeCount
			}
		}
	}()

	// 20 concurrent streaming workers for dur, rotating across disjoint high-cap API keys.
	var okCount, errCount atomic.Int64
	var errMu sync.Mutex
	errCodes := make(map[int]int64)
	var latMu sync.Mutex
	var firstChunkMS []float64
	deadline := time.Now().Add(dur)

	var wgWorkers sync.WaitGroup
	for w := 0; w < 20; w++ {
		wgWorkers.Add(1)
		go func(workerIdx int) {
			defer wgWorkers.Done()
			var workerKeys []string
			for i := workerIdx; i < len(keys); i += 20 {
				workerKeys = append(workerKeys, keys[i])
			}
			seq := 0
			for time.Now().Before(deadline) {
				key := workerKeys[seq%len(workerKeys)]
				seq++
				code, _, firstDur := doChatCompletion(t, baseURL, key, true, "ping")
				if code == http.StatusOK {
					okCount.Add(1)
					latMu.Lock()
					firstChunkMS = append(firstChunkMS, float64(firstDur.Microseconds())/1000.0)
					latMu.Unlock()
				} else {
					errCount.Add(1)
					errMu.Lock()
					errCodes[code]++
					errMu.Unlock()
					time.Sleep(25 * time.Millisecond)
				}
			}
		}(w)
	}
	wgWorkers.Wait()
	churnCancel()

	// Allow in-flight drains & verify zero leaked active reservations/leases
	time.Sleep(500 * time.Millisecond)
	mResp, err := http.Get(metricsURL)
	if err != nil {
		t.Fatal(err)
	}
	mb, readErr := io.ReadAll(mResp.Body)
	_ = mResp.Body.Close()
	if readErr != nil {
		t.Fatalf("read /metrics body: %v", readErr)
	}
	if mResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /metrics returned status %d", mResp.StatusCode)
	}

	resActive, ok := parseMetric(string(mb), "cordova_reservations_active")
	if !ok {
		t.Fatalf("missing required metric cordova_reservations_active in /metrics response")
	}
	if resActive != 0 {
		t.Fatalf("expected 0 leaked active reservations after drain, got %d", resActive)
	}

	sort.Float64s(firstChunkMS)
	var p50, p95, p99 float64
	if len(firstChunkMS) > 0 {
		pct := func(q float64) float64 {
			idx := int(math.Ceil(q*float64(len(firstChunkMS)))) - 1
			if idx < 0 {
				idx = 0
			}
			if idx >= len(firstChunkMS) {
				idx = len(firstChunkMS) - 1
			}
			return firstChunkMS[idx]
		}
		p50 = pct(0.50)
		p95 = pct(0.95)
		p99 = pct(0.99)
	}

	errMu.Lock()
	errCodesCopy := fmt.Sprintf("%v", errCodes)
	errMu.Unlock()
	t.Logf("load-pilot finished: duration=%v sockets=%d streams=20 completed=%d errors=%d error_codes=%s churn_events=%d first_chunk_p50=%.2fms first_chunk_p95=%.2fms first_chunk_p99=%.2fms cordova_reservations_active=%d",
		dur, connectedCount.Load(), okCount.Load(), errCount.Load(), errCodesCopy, churnEvents.Load(), p50, p95, p99, resActive)
	if dur < time.Hour {
		t.Logf("STATUS: shortened soak (%v) passed; full 3600s pilot soak = unavailable unless LOAD_DURATION=3600s", dur)
	}
	if okCount.Load() < 50 {
		t.Fatalf("too few completed streams: %d", okCount.Load())
	}
	if errCount.Load() > okCount.Load()/10 {
		t.Fatalf("excessive stream failure rate under churn: ok=%d err=%d", okCount.Load(), errCount.Load())
	}
	if p95 > 250.0 {
		t.Fatalf("first-chunk overhead p95 %.2fms exceeded 250ms budget", p95)
	}
	_ = json.Marshal
}

func parseMetric(body, name string) (int64, bool) {
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, name+" ") {
			v, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, name+" ")), 10, 64)
			if err != nil {
				return 0, false
			}
			return v, true
		}
	}
	return 0, false
}
