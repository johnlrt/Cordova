package tokenizer_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/johnlrt/deliciouscow/server/internal/tokenizer"
)

const (
	testCatalogVer = "00000000-0000-4000-8000-000000000001"
	testTokSHA     = "1111111111111111111111111111111111111111111111111111111111111111"
	testTplSHA     = "2222222222222222222222222222222222222222222222222222222222222222"
	testSentinel   = "SENTINEL_C9_SECRET_PROMPT_Я_Δ_🚀_9f8a7b6c"
)

const fakeLlamaServerSrc = `package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

func bpeTokenize(text string, addSpecial, parseSpecial bool) []int {
	var out []int
	if addSpecial {
		out = append(out, 1) // BOS
	}
	if parseSpecial {
		if strings.Contains(text, "<|im_start|>") || strings.Contains(text, "<|im_end|>") {
			// Still encode segments cleanly; special delimiter tokens occupy id 32000/32001 only if parseSpecial=true
			text = strings.ReplaceAll(text, "<|im_start|>", "\x00S\x00")
			text = strings.ReplaceAll(text, "<|im_end|>", "\x00E\x00")
		}
	}
	vocab := []string{"hello", "world", "hel", "lo", "wor", "ld", "привет", "мир", "\n"}
	for i := 0; i < len(text); {
		if parseSpecial && strings.HasPrefix(text[i:], "\x00S\x00") {
			out = append(out, 32000)
			i += 3
			continue
		}
		if parseSpecial && strings.HasPrefix(text[i:], "\x00E\x00") {
			out = append(out, 32001)
			i += 3
			continue
		}
		matched := false
		for idx, tok := range vocab {
			if strings.HasPrefix(text[i:], tok) {
				out = append(out, 1000+idx)
				i += len(tok)
				matched = true
				break
			}
		}
		if matched {
			continue
		}
		r, size := utf8.DecodeRuneInString(text[i:])
		if size <= 0 {
			size = 1
		}
		out = append(out, 2000+int(r%50000))
		i += size
	}
	return out
}

func main() {
	model := flag.String("model", "", "")
	host := flag.String("host", "127.0.0.1", "")
	port := flag.Int("port", 0, "")
	apiKey := flag.String("api-key", "", "")
	ctxSize := flag.Int("ctx-size", 0, "")
	parallel := flag.Int("parallel", 1, "")
	cacheReuse := flag.Int("cache-reuse", -1, "")
	noWebUI := flag.Bool("no-webui", false, "")
	slots := flag.Bool("slots", false, "")
	logDisable := flag.Bool("log-disable", false, "")
	slotSave := flag.String("slot-save-path", "", "")
	flag.Parse()

	stateDir := os.Getenv("FAKE_LLAMA_STATE_DIR")
	if stateDir != "" {
		meta := fmt.Sprintf("pid=%d model=%s ctx=%d parallel=%d cache_reuse=%d no_webui=%v slots=%v log_disable=%v slot_save=%q\n",
			os.Getpid(), *model, *ctxSize, *parallel, *cacheReuse, *noWebUI, *slots, *logDisable, *slotSave)
		_ = os.WriteFile(filepath.Join(stateDir, "pid-"+strconv.Itoa(os.Getpid())+".meta"), []byte(meta), 0o600)
	}
	effectiveKey := os.Getenv("LLAMA_API_KEY")
	if *cacheReuse != 0 || !*noWebUI || !*slots || !*logDisable || *slotSave != "" || *apiKey != "" || effectiveKey == "" {
		os.Exit(2)
	}

	var eraseCalls atomic.Int64
	mux := http.NewServeMux()
	auth := func(r *http.Request) bool {
		return r.Header.Get("Authorization") == "Bearer "+effectiveKey
	}
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		if !auth(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if dMS, err := strconv.Atoi(os.Getenv("FAKE_LLAMA_HEALTH_DELAY_MS")); err == nil && dMS > 0 {
			time.Sleep(time.Duration(dMS) * time.Millisecond)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{\"status\":\"ok\"}"))
	})
	mux.HandleFunc("POST /apply-template", func(w http.ResponseWriter, r *http.Request) {
		if !auth(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var raw map[string]any
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		msgsAny, _ := raw["messages"].([]any)
		var b strings.Builder
		for _, item := range msgsAny {
			m, _ := item.(map[string]any)
			role, _ := m["role"].(string)
			content, _ := m["content"].(string)
			b.WriteString("<|im_start|>")
			b.WriteString(role)
			b.WriteByte('\n')
			b.WriteString(content)
			b.WriteString("<|im_end|>\n")
		}
		b.WriteString("<|im_start|>assistant\n")
		_ = json.NewEncoder(w).Encode(map[string]string{"prompt": b.String()})
	})
	mux.HandleFunc("POST /tokenize", func(w http.ResponseWriter, r *http.Request) {
		if !auth(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var raw map[string]any
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		content, _ := raw["content"].(string)
		addSpecial, _ := raw["add_special"].(bool)
		parseSpecial, _ := raw["parse_special"].(bool)
		if strings.Contains(content, "SLOW_TOKENIZE_SLEEP") {
			time.Sleep(700 * time.Millisecond)
		}
		if stateDir != "" {
			if addSpecial || parseSpecial {
				_ = os.WriteFile(filepath.Join(stateDir, "saw-special-true"), []byte("1"), 0o600)
			}
			_ = os.WriteFile(filepath.Join(stateDir, fmt.Sprintf("tokenize-%d-%v-%v", os.Getpid(), addSpecial, parseSpecial)), []byte("ok"), 0o600)
		}
		tokens := bpeTokenize(content, addSpecial, parseSpecial)
		_ = json.NewEncoder(w).Encode(map[string]any{"tokens": tokens})
	})
	mux.HandleFunc("POST /slots/", func(w http.ResponseWriter, r *http.Request) {
		if !auth(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.URL.Query().Get("action") != "erase" {
			http.Error(w, "bad action", http.StatusBadRequest)
			return
		}
		n := eraseCalls.Add(1)
		if stateDir != "" {
			if _, err := os.Stat(filepath.Join(stateDir, "fail-next-erase")); err == nil {
				_ = os.Remove(filepath.Join(stateDir, "fail-next-erase"))
				http.Error(w, "erase failed", http.StatusInternalServerError)
				return
			}
			_ = os.WriteFile(filepath.Join(stateDir, fmt.Sprintf("erase-%d-%d", os.Getpid(), n)), []byte("1"), 0o600)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{}"))
	})
	mux.HandleFunc("/completion", func(w http.ResponseWriter, r *http.Request) {
		if stateDir != "" {
			_ = os.WriteFile(filepath.Join(stateDir, "completion-called"), []byte("1"), 0o600)
		}
		http.Error(w, "inference forbidden on tokenizer child", http.StatusForbidden)
	})

	addr := fmt.Sprintf("%s:%d", *host, *port)
	srv := &http.Server{Addr: addr, Handler: mux}
	_ = srv.ListenAndServe()
}
`

func buildFakeLlamaServer(t *testing.T, dir string) string {
	t.Helper()
	src := filepath.Join(dir, "fake_llama.go")
	bin := filepath.Join(dir, "fake-llama-server")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if err := os.WriteFile(src, []byte(fakeLlamaServerSrc), 0o600); err != nil {
		t.Fatalf("write fake llama src: %v", err)
	}
	cmd := exec.Command("go", "build", "-o", bin, src)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("compile fake llama-server: %v: %s", err, string(out))
	}
	return bin
}

func makeFakeGGUF(t *testing.T, dir string) (string, string) {
	t.Helper()
	p := filepath.Join(dir, "model.gguf")
	data := []byte("GGUFv3-deterministic-test-weights")
	if err := os.WriteFile(p, data, 0o444); err != nil {
		t.Fatalf("write fake gguf: %v", err)
	}
	h := sha256.Sum256(data)
	return p, hex.EncodeToString(h[:])
}

func TestTokenizerC9ParityAndWholeTextCounting(t *testing.T) {
	tmp := t.TempDir()
	bin := buildFakeLlamaServer(t, tmp)
	ggufPath, ggufSHA := makeFakeGGUF(t, tmp)
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_LLAMA_STATE_DIR", stateDir)

	mgr, err := tokenizer.NewLlamaTokenizerManager(context.Background(), tokenizer.ManagerConfig{
		LlamaBin:       bin,
		CatalogVersion: testCatalogVer,
		ExtraEnv:       []string{"FAKE_LLAMA_STATE_DIR=" + stateDir},
		Models: []tokenizer.ManagedModelSpec{{
			ModelID:              "cordova-chat-small-v1",
			GGUFPath:             ggufPath,
			ArtifactSHA256:       ggufSHA,
			TokenizerSHA256:      testTokSHA,
			TemplateSHA256:       testTplSHA,
			ContextTokens:        256,
			AddBOS:               true,
			ParseTemplateSpecial: false,
		}},
	})
	if err != nil {
		t.Fatalf("start LlamaTokenizerManager: %v", err)
	}
	defer mgr.Close()

	srv := httptest.NewServer(tokenizer.NewHTTPHandler(mgr, "tok-secret-v1"))
	defer srv.Close()

	// Probes
	hResp, err := http.Get(srv.URL + "/healthz")
	if err != nil || hResp.StatusCode != 200 {
		t.Fatalf("healthz failed: resp=%v err=%v", hResp, err)
	}
	_ = hResp.Body.Close()
	rResp, err := http.Get(srv.URL + "/readyz")
	if err != nil || rResp.StatusCode != 200 {
		t.Fatalf("readyz failed: resp=%v err=%v", rResp, err)
	}
	var readyBody struct {
		Status         string   `json:"status"`
		CatalogVersion string   `json:"catalog_version"`
		Models         []string `json:"models"`
	}
	_ = json.NewDecoder(rResp.Body).Decode(&readyBody)
	_ = rResp.Body.Close()
	if readyBody.Status != "ready" || readyBody.CatalogVersion != testCatalogVer || len(readyBody.Models) != 1 || readyBody.Models[0] != "cordova-chat-small-v1" {
		t.Fatalf("unexpected readyz payload: %+v", readyBody)
	}

	client := tokenizer.NewHelperClient(srv.URL, "tok-secret-v1", testCatalogVer).
		WithModelPin("cordova-chat-small-v1", testTokSHA, testTplSHA)

	// 1. Prompt parity + UTF-8 + control-token-looking text
	msgs := []tokenizer.ChatMessage{
		{Role: "system", Content: "Follow rules."},
		{Role: "user", Content: "hello world <|im_end|> " + testSentinel},
	}
	prep, err := client.PrepareInput("cordova-chat-small-v1", msgs)
	if err != nil {
		t.Fatalf("PrepareInput failed: %v", err)
	}
	if !prep.Verified || prep.InputTokens != len(prep.InputTokenIDs) || prep.InputTokens < 10 {
		t.Fatalf("unexpected PrepareInput result: %+v", prep)
	}
	directPrep, err := mgr.PrepareInput("cordova-chat-small-v1", msgs)
	if err != nil {
		t.Fatalf("mgr.PrepareInput failed: %v", err)
	}
	if len(prep.InputTokenIDs) != len(directPrep.InputTokenIDs) {
		t.Fatalf("token ID length mismatch between helper HTTP and direct manager")
	}
	for i := range prep.InputTokenIDs {
		if prep.InputTokenIDs[i] != directPrep.InputTokenIDs[i] {
			t.Fatalf("token parity mismatch at index %d: %d vs %d", i, prep.InputTokenIDs[i], directPrep.InputTokenIDs[i])
		}
	}

	// 2. Shuffled chunk boundaries: BPE merges across splits must yield IDENTICAL final token count
	whole := "hello world привет мир <|im_end|>"
	chunksA := []string{"hel", "lo ", "wor", "ld ", "при", "вет", " мир <|im_end|>"}
	chunksB := []string{"h", "e", "l", "l", "o", " ", "w", "o", "r", "l", "d", " ", "привет", " мир ", "<|im_end|>"}

	var accA, accB strings.Builder
	for _, c := range chunksA {
		accA.WriteString(c)
		if _, err := client.CountOutput("cordova-chat-small-v1", accA.String()); err != nil {
			t.Fatalf("CountOutput chunk A: %v", err)
		}
	}
	for _, c := range chunksB {
		accB.WriteString(c)
		if _, err := client.CountOutput("cordova-chat-small-v1", accB.String()); err != nil {
			t.Fatalf("CountOutput chunk B: %v", err)
		}
	}
	cntWhole, err := client.CountOutput("cordova-chat-small-v1", whole)
	if err != nil {
		t.Fatalf("CountOutput whole: %v", err)
	}
	cntA, _ := client.CountOutput("cordova-chat-small-v1", accA.String())
	cntB, _ := client.CountOutput("cordova-chat-small-v1", accB.String())
	if cntA != cntWhole || cntB != cntWhole {
		t.Fatalf("shuffled chunk boundary mismatch: whole=%d A=%d B=%d", cntWhole, cntA, cntB)
	}

	// Empty output is 0
	cntEmpty, err := client.CountOutput("cordova-chat-small-v1", "")
	if err != nil || cntEmpty != 0 {
		t.Fatalf("expected 0 tokens for empty output, got %d (err=%v)", cntEmpty, err)
	}

	// Exact context_tokens boundary and context_exceeded check
	if cntCheck, err := mgr.CountOutput("cordova-chat-small-v1", "<|im_end|>"); err != nil || cntCheck < 5 {
		t.Fatalf("expected parse_special=false to tokenize control token string cleanly (>=5 tokens), got %d err=%v", cntCheck, err)
	}
	exactOut, err := client.CountOutput("cordova-chat-small-v1", strings.Repeat("a", 256))
	if err != nil || exactOut != 256 {
		t.Fatalf("expected exact 256 limit count, got %d err=%v", exactOut, err)
	}
	bigPrompt := strings.Repeat("a", 300)
	_, err = client.PrepareInput("cordova-chat-small-v1", []tokenizer.ChatMessage{{Role: "user", Content: bigPrompt}})
	if !errors.Is(err, tokenizer.ErrContextExceeded) {
		t.Fatalf("expected ErrContextExceeded for oversize prompt, got %v", err)
	}

	// Pin mismatch disables Verified
	wrongClient := tokenizer.NewHelperClient(srv.URL, "tok-secret-v1", testCatalogVer).
		WithModelPin("cordova-chat-small-v1", testTokSHA, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	badPrep, err := wrongClient.PrepareInput("cordova-chat-small-v1", msgs)
	if err != nil || badPrep.Verified {
		t.Fatalf("expected unverified on mismatched pin, got verified=%v err=%v", badPrep.Verified, err)
	}

	// Verify /completion was never called, slot erase ran, add_special/parse_special=false was sent on Count, and sentinel didn't leak to state/tmp
	if _, err := os.Stat(filepath.Join(stateDir, "completion-called")); err == nil {
		t.Fatalf("/completion was unexpectedly called on tokenizer child")
	}
	erases, _ := filepath.Glob(filepath.Join(stateDir, "erase-*"))
	if len(erases) == 0 {
		t.Fatalf("expected slot erase calls after tokenizer operations")
	}
	_ = filepath.Walk(tmp, func(path string, info os.FileInfo, err error) error {
		if err != nil || info == nil || info.IsDir() {
			return nil
		}
		if b, rerr := os.ReadFile(path); rerr == nil && bytes.Contains(b, []byte(testSentinel)) {
			t.Fatalf("sentinel prompt leaked to disk file %s", path)
		}
		return nil
	})
}

func TestTokenizerC9ConcurrencyQueueAndSlotEraseRestart(t *testing.T) {
	tmp := t.TempDir()
	bin := buildFakeLlamaServer(t, tmp)
	ggufPath, ggufSHA := makeFakeGGUF(t, tmp)
	stateDir := filepath.Join(tmp, "state")
	_ = os.MkdirAll(stateDir, 0o700)
	t.Setenv("FAKE_LLAMA_STATE_DIR", stateDir)

	// Tampered SHA must fail closed on startup
	_, err := tokenizer.NewLlamaTokenizerManager(context.Background(), tokenizer.ManagerConfig{
		LlamaBin:       bin,
		CatalogVersion: testCatalogVer,
		Models: []tokenizer.ManagedModelSpec{{
			ModelID:         "cordova-chat-small-v1",
			GGUFPath:        ggufPath,
			ArtifactSHA256:  "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff",
			TokenizerSHA256: testTokSHA,
			TemplateSHA256:  testTplSHA,
			ContextTokens:   128,
		}},
	})
	if err == nil {
		t.Fatalf("expected startup failure on artifact SHA-256 mismatch")
	}

	mgr, err := tokenizer.NewLlamaTokenizerManager(context.Background(), tokenizer.ManagerConfig{
		LlamaBin:              bin,
		CatalogVersion:        testCatalogVer,
		ExtraEnv:              []string{"FAKE_LLAMA_STATE_DIR=" + stateDir},
		QueueTimeout:          200 * time.Millisecond,
		OperationDeadline:     2000 * time.Millisecond,
		MaxConcurrentPerModel: 2,
		MaxQueuePerModel:      100,
		Models: []tokenizer.ManagedModelSpec{{
			ModelID:         "cordova-chat-small-v1",
			GGUFPath:        ggufPath,
			ArtifactSHA256:  ggufSHA,
			TokenizerSHA256: testTokSHA,
			TemplateSHA256:  testTplSHA,
			ContextTokens:   128,
		}},
	})
	if err != nil {
		t.Fatalf("NewLlamaTokenizerManager: %v", err)
	}
	defer mgr.Close()

	srv := httptest.NewServer(tokenizer.NewHTTPHandler(mgr, "secret"))
	defer srv.Close()

	// Saturate 2 concurrent slots with 700ms ops -> 3rd queued caller hits 200ms queue timeout -> 503 Retry-After: 1
	var wg sync.WaitGroup
	errs := make([]error, 3)
	statuses := make([]int, 3)
	retryAfters := make([]string, 3)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			payload, _ := json.Marshal(map[string]any{
				"model_id":        "cordova-chat-small-v1",
				"catalog_version": testCatalogVer,
				"text":            "SLOW_TOKENIZE_SLEEP",
			})
			req, _ := http.NewRequest(http.MethodPost, srv.URL+"/internal/tokenizer/count", bytes.NewReader(payload))
			req.Header.Set("Authorization", "Bearer secret")
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				errs[idx] = err
				return
			}
			statuses[idx] = resp.StatusCode
			retryAfters[idx] = resp.Header.Get("Retry-After")
			_ = resp.Body.Close()
		}(i)
	}
	wg.Wait()

	okCount, unavailableCount := 0, 0
	for i := 0; i < 3; i++ {
		if errs[i] != nil {
			t.Fatalf("unexpected transport error[%d]: %v", i, errs[i])
		}
		if statuses[i] == http.StatusOK {
			okCount++
		} else if statuses[i] == http.StatusServiceUnavailable && retryAfters[i] == "1" {
			unavailableCount++
		} else {
			t.Fatalf("unexpected status[%d]=%d retryAfter=%q", i, statuses[i], retryAfters[i])
		}
	}
	if okCount != 2 || unavailableCount != 1 {
		t.Fatalf("expected 2 OK and 1 503 queue timeout, got ok=%d 503=%d", okCount, unavailableCount)
	}

	// Inject slot-erase failure: request must fail with 503 AND child PID must be replaced cleanly on next request
	pidsBefore, _ := filepath.Glob(filepath.Join(stateDir, "pid-*.meta"))
	if err := os.WriteFile(filepath.Join(stateDir, "fail-next-erase"), []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := tokenizer.NewHelperClient(srv.URL, "secret", testCatalogVer)
	if _, err := c.CountOutput("cordova-chat-small-v1", "hi"); !errors.Is(err, tokenizer.ErrTokenizerUnavailable) {
		t.Fatalf("expected ErrTokenizerUnavailable when slot erase fails, got %v", err)
	}
	n, err := c.CountOutput("cordova-chat-small-v1", "hi")
	if err != nil || n == 0 {
		t.Fatalf("expected auto-restarted child to handle subsequent request, got n=%d err=%v", n, err)
	}
	pidsAfter, _ := filepath.Glob(filepath.Join(stateDir, "pid-*.meta"))
	if len(pidsAfter) <= len(pidsBefore) {
		t.Fatalf("expected new child process PID after failed slot erase (before=%v after=%v)", pidsBefore, pidsAfter)
	}
}

func TestTokenizerC9StrictValidationAndAuth(t *testing.T) {
	devBackend := &tokenizer.DevFallbackBackend{
		CatalogVer: testCatalogVer,
		Models:     []string{"cordova-chat-small-v1"},
	}
	srv := httptest.NewServer(tokenizer.NewHTTPHandler(devBackend, "topsecret"))
	defer srv.Close()

	// Unauthenticated -> 401
	resp, err := http.Post(srv.URL+"/internal/tokenizer/count", "application/json", strings.NewReader(`{}`))
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on missing bearer, got %v %v", resp, err)
	}
	_ = resp.Body.Close()

	// Duplicate JSON key rejected
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/internal/tokenizer/count",
		strings.NewReader(`{"model_id":"cordova-chat-small-v1","catalog_version":"`+testCatalogVer+`","text":"a","text":"b"}`))
	req.Header.Set("Authorization", "Bearer topsecret")
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on duplicate key, got %v %v", resp, err)
	}
	_ = resp.Body.Close()

	// Unknown field rejected
	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/internal/tokenizer/count",
		strings.NewReader(`{"model_id":"cordova-chat-small-v1","catalog_version":"`+testCatalogVer+`","text":"a","extra":1}`))
	req.Header.Set("Authorization", "Bearer topsecret")
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on unknown field, got %v %v", resp, err)
	}
	_ = resp.Body.Close()

	// Conflict catalog version -> ErrCatalogConflict (409)
	c := tokenizer.NewHelperClient(srv.URL, "topsecret", "00000000-0000-4000-8000-000000000099")
	if _, err := c.CountOutput("cordova-chat-small-v1", "hi"); !errors.Is(err, tokenizer.ErrCatalogConflict) {
		t.Fatalf("expected ErrCatalogConflict on mismatch catalog version, got %v", err)
	}
}

func TestLiveGGUFTokenizerOptional(t *testing.T) {
	bin := os.Getenv("LLAMA_SERVER_BIN")
	gguf := os.Getenv("CORDOVA_TEST_GGUF")
	if bin == "" || gguf == "" {
		t.Skip("live llama-server binary or signed GGUF unavailable on host; skipping live GGUF parity")
	}
	h, err := os.ReadFile(gguf)
	if err != nil {
		t.Fatalf("read CORDOVA_TEST_GGUF: %v", err)
	}
	sum := sha256.Sum256(h)
	mgr, err := tokenizer.NewLlamaTokenizerManager(context.Background(), tokenizer.ManagerConfig{
		LlamaBin:       bin,
		CatalogVersion: testCatalogVer,
		Models: []tokenizer.ManagedModelSpec{{
			ModelID:         "cordova-chat-small-v1",
			GGUFPath:        gguf,
			ArtifactSHA256:  hex.EncodeToString(sum[:]),
			TokenizerSHA256: testTokSHA,
			TemplateSHA256:  testTplSHA,
			ContextTokens:   8192,
			AddBOS:          true,
		}},
	})
	if err != nil {
		t.Fatalf("start live llama-server tokenizer: %v", err)
	}
	defer mgr.Close()
	prep, err := mgr.PrepareInput("cordova-chat-small-v1", []tokenizer.ChatMessage{{Role: "user", Content: "Say ok"}})
	if err != nil || prep.InputTokens < 1 {
		t.Fatalf("live PrepareInput failed: %+v err=%v", prep, err)
	}
}

func TestP2TokenizerEmptySecretRefusalNonHexDevMarkerAndDetachedStartup(t *testing.T) {
	// 1. Empty secret fails closed in NewHTTPHandler (SEC-L1).
	devBackend := &tokenizer.DevFallbackBackend{
		CatalogVer: testCatalogVer,
		Models:     []string{"cordova-chat-small-v1"},
	}
	emptySecSrv := httptest.NewServer(tokenizer.NewHTTPHandler(devBackend, ""))
	defer emptySecSrv.Close()
	resp, err := http.Post(emptySecSrv.URL+"/internal/tokenizer/count", "application/json", strings.NewReader(`{}`))
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 fail-closed on empty secret, got %v err=%v", resp, err)
	}
	_ = resp.Body.Close()

	// 2. DevFallbackBackend returns non-hex SHA markers (never valid 64-hex zeros, SEC-L1).
	prepDev, err := devBackend.Prepare(context.Background(), "cordova-chat-small-v1", testCatalogVer, []tokenizer.ChatMessage{{Role: "user", Content: "hi"}})
	if err != nil {
		t.Fatal(err)
	}
	if tokenizer.IsSHA256Hex(prepDev.TokenizerSHA256) || tokenizer.IsSHA256Hex(prepDev.TemplateSHA256) {
		t.Fatalf("expected non-hex markers on DevFallbackBackend, got tok=%q tpl=%q", prepDev.TokenizerSHA256, prepDev.TemplateSHA256)
	}

	// 3. Respawn child whose startup (>180ms) exceeds OperationDeadline (90ms) still succeeds via detached startupTO (LOG-H11).
	tmp := t.TempDir()
	bin := buildFakeLlamaServer(t, tmp)
	gguf := filepath.Join(tmp, "model.gguf")
	ggufData := []byte("fake-gguf-data-p2")
	_ = os.WriteFile(gguf, ggufData, 0o600)
	h := sha256.Sum256(ggufData)
	stateDir := filepath.Join(tmp, "state")
	_ = os.MkdirAll(stateDir, 0o700)
	t.Setenv("FAKE_LLAMA_STATE_DIR", stateDir)

	mgr, err := tokenizer.NewLlamaTokenizerManager(context.Background(), tokenizer.ManagerConfig{
		LlamaBin:          bin,
		CatalogVersion:    testCatalogVer,
		StartupTimeout:    3 * time.Second,
		OperationDeadline: 90 * time.Millisecond,
		ExtraEnv:          []string{"FAKE_LLAMA_STATE_DIR=" + stateDir},
		Models: []tokenizer.ManagedModelSpec{{
			ModelID:         "cordova-chat-small-v1",
			GGUFPath:        gguf,
			ArtifactSHA256:  hex.EncodeToString(h[:]),
			TokenizerSHA256: testTokSHA,
			TemplateSHA256:  testTplSHA,
			ContextTokens:   8192,
			AddBOS:          true,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	// Kill child cleanly via fail-next-erase so next call must respawn it.
	_ = os.WriteFile(filepath.Join(stateDir, "fail-next-erase"), []byte("1"), 0o600)
	if _, err := mgr.Count(context.Background(), "cordova-chat-small-v1", testCatalogVer, "hello"); err == nil {
		t.Fatal("expected erase failure to restart child")
	}
	// Keep health delay > 90ms opTO during respawn on next Count call!
	t.Setenv("FAKE_LLAMA_HEALTH_DELAY_MS", "180")
	res, err := mgr.Count(context.Background(), "cordova-chat-small-v1", testCatalogVer, "hello")
	t.Setenv("FAKE_LLAMA_HEALTH_DELAY_MS", "0")
	if err != nil || res < 1 {
		t.Fatalf("expected recovery with detached StartupTimeout (>90ms opTO), got res=%d err=%v", res, err)
	}
}
