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
)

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
	writeSnapshotJSON(t, snapPath, accountsSeed, nodesSeed)

	port := freePort(t)
	metricsPort := freePort(t)
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	metricsURL := fmt.Sprintf("http://127.0.0.1:%d/metrics", metricsPort)

	srvProc := startBinary(t, filepath.Join(root, "server", "bin", "cordova-server"), []string{
		fmt.Sprintf("ADDR=127.0.0.1:%d", port),
		fmt.Sprintf("METRICS_ADDR=127.0.0.1:%d", metricsPort),
		"SNAP_PATH=" + snapPath,
		"DEV_MODE=1",
		"DEV_INSECURE_COOKIES=1",
		"NODE_SECRET_MASTER_KEY=" + masterKeyHex,
		"STATIC_DIR=" + staticDir,
	})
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
			"claimed_input_tokens": 5, "claimed_output_tokens": 1,
		}, nil)
	}

	var wgConnect sync.WaitGroup
	sem := make(chan struct{}, 20)
	for i := 0; i < nodeCount; i++ {
		wgConnect.Add(1)
		go func(idx int) {
			defer wgConnect.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			mc := connectMockNode(t, baseURL, creds[idx].id, creds[idx].secret, handler)
			nodeConnsMu.Lock()
			nodeConns[idx] = mc
			nodeConnsMu.Unlock()
		}(i)
	}
	wgConnect.Wait()

	// Create 2 user accounts x 10 API keys = 20 distinct API keys (respecting A08 10/acct & 2/key caps)
	keys := make([]string, 0, 20)
	for u := 0; u < 2; u++ {
		uc, k0 := registerUserAndKey(t, baseURL, fmt.Sprintf("loadu%d_%s", u, now.Format("150405")), "5000000000000")
		keys = append(keys, k0)
		for k := 1; k < 10; k++ {
			_, ks := uc.createKey(t, fmt.Sprintf("lk-%d-%d", u, k))
			keys = append(keys, ks)
		}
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
					nc := connectMockNode(t, baseURL, creds[idx].id, creds[idx].secret, handler)
					nodeConnsMu.Lock()
					nodeConns[idx] = nc
					nodeConnsMu.Unlock()
					churnEvents.Add(1)
				}
				idx = (idx + 1) % nodeCount
			}
		}
	}()

	// 20 concurrent streaming workers for dur
	var okCount, errCount atomic.Int64
	var latMu sync.Mutex
	var firstChunkMS []float64
	deadline := time.Now().Add(dur)

	var wgWorkers sync.WaitGroup
	for w := 0; w < 20; w++ {
		wgWorkers.Add(1)
		go func(workerIdx int) {
			defer wgWorkers.Done()
			key := keys[workerIdx]
			for time.Now().Before(deadline) {
				code, _, firstDur := doChatCompletion(t, baseURL, key, true, "ping")
				if code == http.StatusOK {
					okCount.Add(1)
					latMu.Lock()
					firstChunkMS = append(firstChunkMS, float64(firstDur.Microseconds())/1000.0)
					latMu.Unlock()
				} else {
					errCount.Add(1)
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
	mb, _ := io.ReadAll(mResp.Body)
	_ = mResp.Body.Close()

	resActive := parseMetric(string(mb), "cordova_reservations_active")
	if resActive != 0 {
		t.Fatalf("expected 0 leaked active reservations after drain, got %d", resActive)
	}

	sort.Float64s(firstChunkMS)
	var p95 float64
	if len(firstChunkMS) > 0 {
		idx := int(math.Ceil(0.95*float64(len(firstChunkMS)))) - 1
		if idx < 0 {
			idx = 0
		}
		p95 = firstChunkMS[idx]
	}

	t.Logf("load-pilot finished: duration=%v sockets=100 streams=20 completed=%d errors=%d churn_events=%d first_chunk_p95=%.2fms",
		dur, okCount.Load(), errCount.Load(), churnEvents.Load(), p95)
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

func parseMetric(body, name string) int64 {
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, name+" ") {
			v, _ := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, name+" ")), 10, 64)
			return v
		}
	}
	return 0
}
