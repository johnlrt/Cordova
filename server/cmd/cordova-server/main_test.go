package main

import (
	"bufio"
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	contracts "github.com/johnlrt/deliciouscow/contracts/generated/go"
	"github.com/johnlrt/deliciouscow/server/internal/tokenizer"
	"github.com/johnlrt/deliciouscow/server/internal/ws"
)

func TestConfigureTokenizerModes(t *testing.T) {
	// 1. Default dev/mock mode (no TOKENIZER_URL, no pins): SimpleEstimator, non-billable
	tok, pins, err := configureTokenizer("", "", defaultCatalogVersion, "")
	if err != nil {
		t.Fatalf("default mode failed: %v", err)
	}
	if len(pins) != 0 {
		t.Fatalf("expected 0 pins, got %d", len(pins))
	}
	prep, err := tokenizer.PrepareInput(tok, "cordova-chat-small-v1", []tokenizer.ChatMessage{{Role: "user", Content: "hi"}})
	if err != nil || prep.Verified {
		t.Fatalf("expected SimpleEstimator Verified=false, got %+v err=%v", prep, err)
	}

	// 2. Pins file without TOKENIZER_URL must fail fast
	dir := t.TempDir()
	tokHash := strings.Repeat("c", 64)
	tplHash := strings.Repeat("d", 64)
	pinsPath := filepath.Join(dir, "pins.json")
	if err := os.WriteFile(pinsPath, []byte(`{"models":[{"model_id":"llama-3-8b-instruct","tokenizer_sha256":"`+tokHash+`","template_sha256":"`+tplHash+`"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := configureTokenizer("", "", defaultCatalogVersion, pinsPath); err == nil {
		t.Fatal("expected error when TOKENIZER_MODEL_PINS_FILE is set without TOKENIZER_URL")
	}

	// 3. Malformed pins file must fail fast
	badPath := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badPath, []byte(`{"models":[{"model_id":"m","tokenizer_sha256":"bad","template_sha256":"bad"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := configureTokenizer("http://127.0.0.1:8090", "sec", defaultCatalogVersion, badPath); err == nil {
		t.Fatal("expected error for malformed pins file")
	}

	// 4. HelperClient with valid pins file verifies matching model and rejects unpinned/mismatched
	var respTok, respTpl string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"input_token_ids":  []int{1, 2, 3},
			"input_tokens":     3,
			"tokenizer_sha256": respTok,
			"template_sha256":  respTpl,
		})
	}))
	defer ts.Close()

	tok, pins, err = configureTokenizer(ts.URL, "sec", defaultCatalogVersion, pinsPath)
	if err != nil {
		t.Fatalf("valid pins config failed: %v", err)
	}
	if len(pins) != 1 {
		t.Fatalf("expected 1 pin, got %d", len(pins))
	}

	respTok, respTpl = tokHash, tplHash
	prep, err = tokenizer.PrepareInput(tok, "llama-3-8b-instruct", []tokenizer.ChatMessage{{Role: "user", Content: "hi"}})
	if err != nil || !prep.Verified {
		t.Fatalf("expected Verified=true for matching pin, got %+v err=%v", prep, err)
	}

	respTok, respTpl = strings.Repeat("e", 64), tplHash
	prep, err = tokenizer.PrepareInput(tok, "llama-3-8b-instruct", []tokenizer.ChatMessage{{Role: "user", Content: "hi"}})
	if err != nil || prep.Verified {
		t.Fatalf("expected Verified=false for tokenizer mismatch, got %+v err=%v", prep, err)
	}
}

func TestValidateStartupConfigFailClosed(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	validPubHex := hex.EncodeToString(pub)
	validProd := startupConfig{
		DevMode:                false,
		InsecureCookies:        false,
		MoneroNetwork:          "mainnet",
		PublicOrigin:           "https://cordova.example.invalid",
		RedisAddr:              "redis:6379",
		TokenizerURL:           "http://tokenizer:8090",
		TokenizerSecret:        "tokenizer-secret",
		TokenizerModelPinsFile: "/etc/cordova/model-pins.json",
		CatalogVersion:         defaultCatalogVersion,
		CatalogManifestsFile:   "/etc/cordova/catalog-manifests.json",
		CatalogPubKeyHex:       validPubHex,
	}
	if err := validateStartupConfig(validProd); err != nil {
		t.Fatalf("expected valid prod config to pass, got %v", err)
	}

	cases := []struct {
		name string
		mod  func(*startupConfig)
	}{
		{"dev_mode_mainnet", func(c *startupConfig) { c.DevMode = true; c.MoneroNetwork = "mainnet" }},
		{"prod_insecure_cookies", func(c *startupConfig) { c.InsecureCookies = true }},
		{"prod_dev_passthrough", func(c *startupConfig) { c.DevPassthroughMessages = true }},
		{"invalid_catalog_version", func(c *startupConfig) { c.CatalogVersion = "v1-m1" }},
		{"missing_redis", func(c *startupConfig) { c.RedisAddr = "" }},
		{"missing_tokenizer_url", func(c *startupConfig) { c.TokenizerURL = "" }},
		{"missing_tokenizer_secret", func(c *startupConfig) { c.TokenizerSecret = "" }},
		{"missing_tokenizer_pins_file", func(c *startupConfig) { c.TokenizerModelPinsFile = "" }},
		{"missing_catalog_manifests_file", func(c *startupConfig) { c.CatalogManifestsFile = "" }},
		{"missing_catalog_pubkey_hex", func(c *startupConfig) { c.CatalogPubKeyHex = "" }},
		{"invalid_catalog_pubkey_hex", func(c *startupConfig) { c.CatalogPubKeyHex = "not-valid-hex" }},
		{"missing_public_origin", func(c *startupConfig) { c.PublicOrigin = "" }},
		{"http_public_origin_forbidden", func(c *startupConfig) { c.PublicOrigin = "http://cordova.example.invalid" }},
	}
	for _, tc := range cases {
		cfg := validProd
		tc.mod(&cfg)
		if err := validateStartupConfig(cfg); err == nil {
			t.Fatalf("%s: expected fail-closed validation error", tc.name)
		}
	}

	// Dev stagenet permits empty Redis/Tokenizer/Origin when CatalogVersion is UUIDv4.
	devStagenet := startupConfig{
		DevMode:        true,
		MoneroNetwork:  "stagenet",
		CatalogVersion: defaultCatalogVersion,
	}
	if err := validateStartupConfig(devStagenet); err != nil {
		t.Fatalf("expected valid dev stagenet config, got %v", err)
	}
}

func TestMergeModelPinsFromTokenizerAndManifests(t *testing.T) {
	tokHashA := strings.Repeat("a", 64)
	tplHashA := strings.Repeat("b", 64)
	tokHashB := strings.Repeat("c", 64)
	tplHashB := strings.Repeat("d", 64)
	tokPins := map[string]tokenizer.ModelPin{
		"model-a": {TokenizerSHA256: tokHashA, TemplateSHA256: tplHashA},
	}
	manifests := []contracts.CatalogManifest{
		{
			Model:           contracts.ModelDefinition{ID: "model-b"},
			TokenizerSHA256: contracts.Hash(tokHashB),
			TemplateSHA256:  contracts.Hash(tplHashB),
		},
	}
	merged := mergeModelPins(tokPins, manifests)
	if len(merged) != 2 {
		t.Fatalf("expected 2 merged pins, got %d", len(merged))
	}
	if merged["model-a"].TokenizerSHA256 != tokHashA || merged["model-b"].TokenizerSHA256 != tokHashB {
		t.Fatalf("unexpected merged pins: %+v", merged)
	}
}

func TestDevCatalogContainsDeepSeek(t *testing.T) {
	cat := tokenizer.DevCatalog("custom-dev-model", "deepseek-r1:1.5b")
	seen := make(map[string]bool, len(cat))
	for _, m := range cat {
		if seen[m.ID] {
			t.Fatalf("duplicate model in DevCatalog: %s", m.ID)
		}
		seen[m.ID] = true
	}
	for _, want := range []string{"cordova-chat-small-v1", "deepseek-r1:1.5b", "custom-dev-model"} {
		if !seen[want] {
			t.Fatalf("DevCatalog missing %q", want)
		}
	}
}

func TestBuildCatalogFiltersNonSlugDevModels(t *testing.T) {
	// Prod and DEV_MODE with empty DEV_EXTRA_MODELS must return only DefaultCatalog slugs.
	for _, tc := range []struct {
		name  string
		dev   bool
		extra string
	}{
		{"prod", false, "custom-dev-model,deepseek-r1:1.5b"},
		{"dev_empty", true, ""},
		{"dev_whitespace", true, "   "},
	} {
		cat := buildCatalog(tc.dev, tc.extra)
		if len(cat) == 0 {
			t.Fatalf("%s: expected non-empty catalog", tc.name)
		}
		for _, m := range cat {
			if !contracts.IsValidModelSlug(m.ID) {
				t.Fatalf("%s: returned invalid model slug %q", tc.name, m.ID)
			}
			if m.ID == "deepseek-r1:1.5b" || m.ID == "custom-dev-model" {
				t.Fatalf("%s: unexpected dev model %q", tc.name, m.ID)
			}
		}
	}

	// DEV_MODE with DEV_EXTRA_MODELS keeps valid slugs and skips invalid ones.
	cat := buildCatalog(true, "custom-dev-model,deepseek-r1:1.5b")
	seen := make(map[string]bool, len(cat))
	for _, m := range cat {
		if !contracts.IsValidModelSlug(m.ID) {
			t.Fatalf("buildCatalog returned invalid model slug %q", m.ID)
		}
		seen[m.ID] = true
	}
	if !seen["cordova-chat-small-v1"] || !seen["custom-dev-model"] {
		t.Fatalf("expected cordova-chat-small-v1 and custom-dev-model in catalog, got %v", seen)
	}
	if seen["deepseek-r1:1.5b"] {
		t.Fatalf("expected non-slug deepseek-r1:1.5b to be filtered out")
	}
}

func TestNoAutoInteractiveWizardAndEOFFailsClosed(t *testing.T) {
	if shouldRunInteractiveWizard(false, true) {
		t.Fatal("interactive wizard must never auto-trigger without explicit --interactive")
	}
	if shouldRunInteractiveWizard(true, false) {
		t.Fatal("interactive wizard must require a TTY")
	}
	if !shouldRunInteractiveWizard(true, true) {
		t.Fatal("expected explicit --interactive with TTY to enable wizard")
	}
	if err := validateStartupConfig(startupConfig{CatalogVersion: defaultCatalogVersion}); err == nil {
		t.Fatal("empty startup config without DEV_MODE=1 must fail closed")
	}

	tmpDir := t.TempDir()
	if _, err := runInteractiveServerWizardWithReader(bufio.NewReader(strings.NewReader("")), tmpDir); err == nil {
		t.Fatal("expected interactive wizard to fail closed on EOF")
	}
	if _, statErr := os.Stat(filepath.Join(tmpDir, ".dev-keys.json")); !os.IsNotExist(statErr) {
		t.Fatalf("EOF wizard failure must not create .dev-keys.json, statErr=%v", statErr)
	}
}

func TestConfigureCatalogManifests(t *testing.T) {
	// Empty config is allowed and yields no manifests (server emits empty valid snapshot).
	manifests, err := configureCatalogManifests("", "", defaultCatalogVersion)
	if err != nil || len(manifests) != 0 {
		t.Fatalf("expected empty manifests without error, got len=%d err=%v", len(manifests), err)
	}
	// Malformed pubkey fails closed even without manifests file.
	if _, err := configureCatalogManifests("", "not-hex", defaultCatalogVersion); err == nil {
		t.Fatal("expected invalid CATALOG_PUBKEY_HEX to fail")
	}

	priv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, ed25519.SeedSize))
	pub := priv.Public().(ed25519.PublicKey)
	pubHex := hex.EncodeToString(pub)
	wrongPubHex := hex.EncodeToString(ed25519.NewKeyFromSeed(bytes.Repeat([]byte{8}, ed25519.SeedSize)).Public().(ed25519.PublicKey))

	cat := tokenizer.DefaultCatalog()
	def := ws.ModelDefinitionFromModel(cat[0])
	def.PriceVersion = defaultCatalogVersion
	m := contracts.CatalogManifest{
		Model:              def,
		ArtifactURL:        "https://models.cordova.invalid/cordova-chat-small-v1.gguf",
		ArtifactSHA256:     contracts.Hash(strings.Repeat("a", 64)),
		ArtifactSizeBytes:  1024000000,
		TokenizerSHA256:    contracts.Hash(strings.Repeat("b", 64)),
		TemplateSHA256:     contracts.Hash(strings.Repeat("c", 64)),
		LlamaCommit:        "5dbb191752a217f1269217fbaa3cb71b811da5d8",
		AddBOS:             true,
		MinMemoryBytes:     2147483648,
		MemoryPerSlotBytes: 536870912,
		LicenseSPDX:        "Apache-2.0",
		Version:            defaultCatalogVersion,
	}
	if err := ws.SignCatalogManifest(&m, priv); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "catalog-manifest.json")
	b, _ := json.Marshal(m)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}

	loaded, err := configureCatalogManifests(p, pubHex, defaultCatalogVersion)
	if err != nil || len(loaded) != 1 || loaded[0].Model.ID != cat[0].ID {
		t.Fatalf("expected valid signed manifest loaded, got len=%d err=%v", len(loaded), err)
	}
	if _, err := configureCatalogManifests(p, wrongPubHex, defaultCatalogVersion); err == nil {
		t.Fatal("expected wrong pubkey to fail closed")
	}
	if _, err := configureCatalogManifests(p, pubHex, "22222222-2222-4222-8222-222222222222"); err == nil {
		t.Fatal("expected catalog version mismatch to fail closed")
	}
}
