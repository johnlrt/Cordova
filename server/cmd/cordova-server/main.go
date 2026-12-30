package main

import (
	"context"
	"crypto/ed25519"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	contracts "github.com/johnlrt/deliciouscow/contracts/generated/go"
	"github.com/johnlrt/deliciouscow/server/cmd/internal/redisenv"
	"github.com/johnlrt/deliciouscow/server/internal/antifraud"
	"github.com/johnlrt/deliciouscow/server/internal/auth"
	"github.com/johnlrt/deliciouscow/server/internal/events"
	"github.com/johnlrt/deliciouscow/server/internal/httpapi"
	"github.com/johnlrt/deliciouscow/server/internal/limits"
	"github.com/johnlrt/deliciouscow/server/internal/recovery"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/tokenizer"
	"github.com/johnlrt/deliciouscow/server/internal/types"
	"github.com/johnlrt/deliciouscow/server/internal/wallet"
	"github.com/johnlrt/deliciouscow/server/internal/ws"
)

const defaultCatalogVersion = "00000000-0000-4000-8000-000000000001"

const serverBeginnerGuide = `=== CORDOVA CONTROL PLANE (cordova-server) ===

Quick dev setup (stagenet / MemoryStore):
  export DEV_MODE=1
  export DEV_INSECURE_COOKIES=1
  export MONERO_NETWORK=stagenet
  export ADDR=127.0.0.1:8443
  export PUBLIC_ORIGIN=http://127.0.0.1:8443
  export CATALOG_VERSION=00000000-0000-4000-8000-000000000001
  ./cordova-server

Probes:
  GET /healthz
  GET /readyz
`

func isStdinTerminal() bool {
	fi, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return (fi.Mode() & os.ModeCharDevice) != 0
}

func shouldRunInteractiveWizard(explicitFlag bool, stdinTTY bool) bool {
	return explicitFlag && stdinTTY
}

type startupConfig struct {
	DevMode                bool
	DevPassthroughMessages bool
	InsecureCookies        bool
	MoneroNetwork          string
	PublicOrigin           string
	RedisAddr              string
	TokenizerURL           string
	TokenizerSecret        string
	TokenizerModelPinsFile string
	CatalogVersion         string
	CatalogManifestsFile   string
	CatalogPubKeyHex       string
}

func validateStartupConfig(cfg startupConfig) error {
	if cfg.DevMode && strings.EqualFold(strings.TrimSpace(cfg.MoneroNetwork), "mainnet") {
		return errors.New("DEV_MODE=1 cannot be combined with MONERO_NETWORK=mainnet")
	}
	if !cfg.DevMode && cfg.InsecureCookies {
		return errors.New("DEV_INSECURE_COOKIES=1 is forbidden when DEV_MODE=0")
	}
	if !cfg.DevMode && cfg.DevPassthroughMessages {
		return errors.New("DEV_PASSTHROUGH_MESSAGES=1 is forbidden when DEV_MODE=0")
	}
	u, err := uuid.Parse(strings.TrimSpace(cfg.CatalogVersion))
	if err != nil || u.Version() != 4 {
		return fmt.Errorf("CATALOG_VERSION must be a valid UUIDv4, got %q", cfg.CatalogVersion)
	}
	if !cfg.DevMode {
		if strings.TrimSpace(cfg.RedisAddr) == "" {
			return errors.New("REDIS_ADDR is required when DEV_MODE=0")
		}
		if strings.TrimSpace(cfg.TokenizerURL) == "" {
			return errors.New("TOKENIZER_URL is required when DEV_MODE=0")
		}
		if strings.TrimSpace(cfg.TokenizerSecret) == "" {
			return errors.New("TOKENIZER_SECRET is required when DEV_MODE=0")
		}
		if strings.TrimSpace(cfg.TokenizerModelPinsFile) == "" {
			return errors.New("TOKENIZER_MODEL_PINS_FILE is required when DEV_MODE=0")
		}
		if strings.TrimSpace(cfg.CatalogManifestsFile) == "" {
			return errors.New("CATALOG_MANIFESTS_FILE is required when DEV_MODE=0")
		}
		if strings.TrimSpace(cfg.CatalogPubKeyHex) == "" {
			return errors.New("CATALOG_PUBKEY_HEX is required when DEV_MODE=0")
		}
		if _, err := ws.ParseCatalogPublicKeyHex(cfg.CatalogPubKeyHex); err != nil {
			return fmt.Errorf("CATALOG_PUBKEY_HEX invalid when DEV_MODE=0: %w", err)
		}
		pub := strings.TrimSpace(cfg.PublicOrigin)
		pu, err := url.Parse(pub)
		if err != nil || pu.Host == "" || !strings.EqualFold(pu.Scheme, "https") {
			return fmt.Errorf("PUBLIC_ORIGIN must be a valid https:// URL when DEV_MODE=0, got %q", cfg.PublicOrigin)
		}
	}
	return nil
}

func buildCatalog(devMode bool, rawExtra string) []types.Model {
	if !devMode || strings.TrimSpace(rawExtra) == "" {
		return tokenizer.DefaultCatalog()
	}
	extraModels := strings.Split(rawExtra, ",")
	devCat := tokenizer.DevCatalog(extraModels...)
	out := make([]types.Model, 0, len(devCat))
	for _, m := range devCat {
		if !contracts.IsValidModelSlug(m.ID) {
			log.Printf("skipping non-slug dev model id: %q", strings.NewReplacer("\r", "", "\n", "").Replace(m.ID)) // #nosec G706 -- operator startup env config sanitized
			continue
		}
		out = append(out, m)
	}
	return out
}

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func main() {
	initConsoleUTF8()
	showGuide := flag.Bool("guide", false, "Print operator guide and exit")
	interactiveFlag := flag.Bool("interactive", false, "Run explicit interactive dev setup wizard (requires TTY)")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "cordova-server - Cordova Control Plane & OpenAI-compatible inference router\n\n")
		fmt.Fprintf(os.Stderr, "Flags:\n")
		flag.PrintDefaults()
		fmt.Fprintf(os.Stderr, "\nEnvironment variables:\n")
		fmt.Fprintf(os.Stderr, "  ADDR                     Listen address (default :8443)\n")
		fmt.Fprintf(os.Stderr, "  DEV_MODE                 1 to enable MemoryStore/MockWallet/dev endpoints (default 0)\n")
		fmt.Fprintf(os.Stderr, "  DEV_INSECURE_COOKIES     1 to allow HTTP session cookies in DEV_MODE=1 (default 0)\n")
		fmt.Fprintf(os.Stderr, "  DEV_PASSTHROUGH_MESSAGES 1 to forward raw messages to dev nodes when tokenizer is unverified (DEV_MODE=1 only)\n")
		fmt.Fprintf(os.Stderr, "  DEV_EXTRA_MODELS         Comma-separated extra model IDs for dev catalog\n")
		fmt.Fprintf(os.Stderr, "  MONERO_NETWORK           stagenet | testnet | mainnet (default stagenet)\n")
		fmt.Fprintf(os.Stderr, "  PUBLIC_ORIGIN            Public base URL (e.g. https://cordova.example.invalid)\n")
		fmt.Fprintf(os.Stderr, "  CATALOG_VERSION          UUIDv4 catalog version (default %s)\n", defaultCatalogVersion)
		fmt.Fprintf(os.Stderr, "  CATALOG_MANIFESTS_FILE   Optional path to signed CatalogManifest JSON file\n")
		fmt.Fprintf(os.Stderr, "  CATALOG_PUBKEY_HEX       Optional 64-hex Ed25519 key to verify CATALOG_MANIFESTS_FILE at startup\n")
		fmt.Fprintf(os.Stderr, "  API_KEY_PEPPER           Secret pepper (>=32 chars in prod)\n")
		fmt.Fprintf(os.Stderr, "  NODE_SECRET_MASTER_KEY   32-byte/64-hex master key for node secrets\n")
		fmt.Fprintf(os.Stderr, "  NODE_JWT_PRIVATE_KEY     Ed25519 private key (PEM/hex/base64)\n")
		fmt.Fprintf(os.Stderr, "  SNAP_PATH                Path to MemoryStore snapshot (default .local/state.json)\n")
		fmt.Fprintf(os.Stderr, "  STATIC_DIR               Path to static frontend build (default ../frontend/build)\n\n")
		fmt.Fprint(os.Stderr, serverBeginnerGuide)
	}
	flag.Parse()
	if *showGuide {
		fmt.Print(serverBeginnerGuide)
		return
	}

	if *interactiveFlag && !isStdinTerminal() {
		fmt.Fprintln(os.Stderr, "[ERROR] --interactive requires an interactive terminal (TTY)")
		os.Exit(1)
	}
	interactive := shouldRunInteractiveWizard(*interactiveFlag, isStdinTerminal())

	addr := getenv("ADDR", ":8443")
	snapPath := getenv("SNAP_PATH", ".local/state.json")
	staticDir := getenv("STATIC_DIR", "../frontend/build")
	devMode := getenv("DEV_MODE", "0") == "1"
	devPassthrough := getenv("DEV_PASSTHROUGH_MESSAGES", "0") == "1"
	insecureCookies := getenv("DEV_INSECURE_COOKIES", "0") == "1"
	netName := getenv("MONERO_NETWORK", "stagenet")
	publicOrigin := strings.TrimRight(os.Getenv("PUBLIC_ORIGIN"), "/")
	limits.SetTrustedProxies(limits.ParseTrustedProxies(os.Getenv("TRUSTED_PROXY_CIDRS")))

	fatal := func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		fmt.Fprintf(os.Stderr, "\n[ERROR] %s\n", msg)
		waitEnterOnExit(interactive)
		os.Exit(1)
	}

	var wizardPepper, wizardMaster, wizardJWT string
	if interactive {
		ov, err := runInteractiveServerWizard()
		if err != nil {
			fatal("setup wizard: %v", err)
		}
		addr = ov.Addr
		publicOrigin = ov.PublicOrigin
		snapPath = ov.SnapPath
		staticDir = ov.StaticDir
		devMode = true
		devPassthrough = true
		insecureCookies = true
		netName = "stagenet"
		wizardPepper = ov.Pepper
		wizardMaster = ov.MasterKey
		wizardJWT = ov.JWTPrivKey
	}

	pepper := wizardPepper
	var err error
	if pepper == "" {
		pepper, err = auth.ReadSecretEnv("API_KEY_PEPPER")
		if err != nil {
			fatal("read API_KEY_PEPPER: %v", err)
		}
		if pepper == "" {
			pepper, err = auth.ReadSecretEnv("SESSION_PEPPER")
			if err != nil {
				fatal("read SESSION_PEPPER: %v", err)
			}
		}
	}
	masterKey := wizardMaster
	if masterKey == "" {
		masterKey, err = auth.ReadSecretEnv("NODE_SECRET_MASTER_KEY")
		if err != nil {
			fatal("read NODE_SECRET_MASTER_KEY: %v", err)
		}
	}
	jwtPrivKey := wizardJWT
	if jwtPrivKey == "" {
		jwtPrivKey, err = auth.ReadSecretEnv("NODE_JWT_PRIVATE_KEY")
		if err != nil {
			fatal("read NODE_JWT_PRIVATE_KEY: %v", err)
		}
	}
	tokSecret, err := auth.ReadSecretEnv("TOKENIZER_SECRET")
	if err != nil {
		fatal("read TOKENIZER_SECRET: %v", err)
	}
	redisPassword, err := auth.ReadSecretEnv("REDIS_PASSWORD")
	if err != nil {
		fatal("read REDIS_PASSWORD: %v", err)
	}
	redisAddr := strings.TrimSpace(os.Getenv("REDIS_ADDR"))
	tokURL := strings.TrimSpace(os.Getenv("TOKENIZER_URL"))
	catalogVersion := getenv("CATALOG_VERSION", defaultCatalogVersion)
	tokPinsFile := strings.TrimSpace(os.Getenv("TOKENIZER_MODEL_PINS_FILE"))
	catalogManifestsFile := strings.TrimSpace(os.Getenv("CATALOG_MANIFESTS_FILE"))
	catalogPubKeyHex := strings.TrimSpace(os.Getenv("CATALOG_PUBKEY_HEX"))
	if err := validateStartupConfig(startupConfig{
		DevMode:                devMode,
		DevPassthroughMessages: devPassthrough,
		InsecureCookies:        insecureCookies,
		MoneroNetwork:          netName,
		PublicOrigin:           publicOrigin,
		RedisAddr:              redisAddr,
		TokenizerURL:           tokURL,
		TokenizerSecret:        tokSecret,
		TokenizerModelPinsFile: tokPinsFile,
		CatalogVersion:         catalogVersion,
		CatalogManifestsFile:   catalogManifestsFile,
		CatalogPubKeyHex:       catalogPubKeyHex,
	}); err != nil {
		fatal("invalid startup configuration: %v", err)
	}

	var st store.Store
	if redisAddr != "" {
		rs, err := store.NewRedisStore(redisAddr, redisPassword, 0, redisenv.RequireReplicaFromEnv(), nil)
		if err != nil {
			log.Fatalf("redis store init: %v", err)
		}
		defer rs.Close()
		schemaCtx, schemaCancel := context.WithTimeout(context.Background(), 15*time.Second)
		if devMode || os.Getenv("AUTO_MIGRATE") == "1" {
			if _, merr := rs.MigrateFromLegacy(schemaCtx, store.LegacyStateKey); merr != nil {
				schemaCancel()
				log.Fatalf("redis schema migration: %v", merr)
			}
		}
		if serr := rs.EnsureSchemaVersion(schemaCtx, store.SchemaVersion); serr != nil {
			schemaCancel()
			log.Fatalf("redis schema check: %v", serr)
		}
		schemaCancel()
		st = rs
		log.Printf("using RedisStore (%s)", strings.NewReplacer("\r", "", "\n", "").Replace(redisAddr)) // #nosec G706 -- operator startup env config sanitized
	} else {
		ms, err := store.NewMemoryStore(snapPath, nil)
		if err != nil {
			fatal("memory store init: %v", err)
		}
		st = ms
	}

	var bus events.Bus = events.NoopBus{}
	if brokers := os.Getenv("KAFKA_BROKERS"); brokers != "" {
		kb, err := events.NewKafkaBus(strings.Split(brokers, ","))
		if err != nil {
			log.Fatalf("kafka init: %v", err)
		}
		defer kb.Close()
		bus = kb
		log.Printf("using KafkaBus (%s)", strings.NewReplacer("\r", "", "\n", "").Replace(brokers)) // #nosec G706 -- operator startup env config sanitized
	}

	// Gateway never accesses monero-wallet-rpc directly (B9 / Security).
	// In dev mode, MockWallet provides deterministic local test deposit subaddresses.
	var wal wallet.Wallet
	if devMode {
		wal = wallet.NewMockWallet(netName)
	}

	tok, tokPins, err := configureTokenizer(
		tokURL,
		tokSecret,
		catalogVersion,
		tokPinsFile,
	)
	if err != nil {
		fatal("tokenizer init: %v", err)
	}
	if tokURL != "" {
		log.Printf("using trusted tokenizer helper (%s, pinned_models=%d)", strings.NewReplacer("\r", "", "\n", "").Replace(tokURL), len(tokPins)) // #nosec G706 -- operator startup env config sanitized
	} else {
		log.Printf("using SimpleEstimator tokenizer (unverified, non-billable)")
	}

	authCfg, err := auth.NewConfigStrict(pepper, masterKey, jwtPrivKey, insecureCookies, devMode)
	if err != nil {
		fatal("auth init: %v", err)
	}
	catalog := buildCatalog(devMode, os.Getenv("DEV_EXTRA_MODELS"))
	modelIDs := make([]string, len(catalog))
	for i, m := range catalog {
		modelIDs[i] = m.ID
	}
	log.Printf("loaded catalog (%s): %v", catalogVersion, modelIDs)

	hub := ws.NewHub(st, authCfg, catalog, bus)
	hub.SetCatalogVersion(catalogVersion)
	if devMode && devPassthrough {
		hub.SetDevAllowUnverifiedHeartbeatLoaded(true)
	}
	catalogManifests, err := configureCatalogManifests(
		catalogManifestsFile,
		catalogPubKeyHex,
		catalogVersion,
	)
	if err != nil {
		fatal("catalog manifests init: %v", err)
	}
	if !devMode && len(catalogManifests) == 0 {
		fatal("CATALOG_MANIFESTS_FILE must contain at least one signed manifest when DEV_MODE=0")
	}
	if len(catalogManifests) > 0 {
		if err := hub.SetCatalogManifests(catalogManifests); err != nil {
			fatal("catalog manifests apply: %v", err)
		}
		log.Printf("loaded signed catalog manifests (%s): %d", strings.NewReplacer("\r", "", "\n", "").Replace(catalogVersion), len(catalogManifests)) // #nosec G706 -- operator startup env config sanitized
	}
	mergedPins := mergeModelPins(tokPins, catalogManifests)
	if !devMode && len(mergedPins) == 0 {
		fatal("at least one pinned model hash is required when DEV_MODE=0")
	}
	if len(mergedPins) > 0 {
		hub.SetModelPins(mergedPins)
	}
	srv := httpapi.NewServer(st, authCfg, tok, wal, hub, catalog, devMode, staticDir)
	benchTracker := antifraud.NewBenchmarkTracker(st, bus)
	benchTracker.Metrics = srv.Metrics
	hub.SetBenchmarkEvaluator(benchTracker)
	srv.SetReady(false)
	srv.ShadowSampler = antifraud.NewShadowSampler(antifraud.DefaultShadowSampleRate)
	srv.ShadowSampler.Metrics = srv.Metrics
	srv.Network = netName
	srv.PublicOrigin = publicOrigin
	srv.DevPassthroughMessages = devPassthrough

	recCtx, recCancel := context.WithTimeout(context.Background(), 30*time.Second)
	recRep, err := recovery.RunStartupRecovery(recCtx, st, srv.Router)
	recCancel()
	if err != nil {
		fatal("startup recovery failed (readiness remains false): %v", err)
	}
	log.Printf("startup recovery complete: nodes_fenced=%d leases_reaped=%d orphans_refunded=%d already_settled=%d unreserved_cleared=%d",
		recRep.NodesFenced, recRep.LeasesReaped, recRep.OrphansRefunded, recRep.AlreadySettled, recRep.UnreservedCleared) // #nosec G706 -- integer recovery counts only

	reaperCtx, reaperCancel := context.WithCancel(context.Background())
	defer reaperCancel()
	if srv.Router != nil {
		srv.Router.StartReaper(reaperCtx, 5*time.Second)
	}
	if !devMode {
		bCtx, bCancel := context.WithTimeout(context.Background(), 5*time.Second)
		rem, bErr := antifraud.RemainingVerificationBudget(bCtx, st, antifraud.DefaultSeedBudget)
		bCancel()
		if bErr != nil || rem <= 0 {
			fatal("A19 verification budget unavailable or exhausted in production (rem=%d, err=%v)", rem, bErr)
		}
	}
	if hub != nil && tokURL != "" {
		canaryRunner := func(rCtx context.Context, targetNodeID, leaseID string, model types.Model, prompt string) (string, int, error) {
			prep, pErr := tokenizer.PrepareInput(tok, model.ID, []tokenizer.ChatMessage{{Role: "user", Content: prompt}})
			if pErr != nil {
				return "", 0, pErr
			}
			evCh, cancelNode, sErr := hub.StartAttempt(rCtx, targetNodeID, ws.InferenceStartReq{
				RequestID:            uuid.NewString(),
				AttemptID:            uuid.NewString(),
				LeaseID:              leaseID,
				ModelID:              model.ID,
				InputTokenIDs:        prep.InputTokenIDs,
				InputTokens:          prep.InputTokens,
				TokenizationVerified: prep.Verified,
				MaxTokens:            128,
				Temperature:          0.0,
				TopP:                 1.0,
				DeadlineAt:           st.Now().Add(40 * time.Second),
			})
			if sErr != nil {
				return "", 0, sErr
			}
			var sb strings.Builder
			defer sb.Reset()
			for {
				select {
				case <-rCtx.Done():
					cancelNode("canary_timeout")
					return "", 0, rCtx.Err()
				case ev, ok := <-evCh:
					if !ok {
						return "", 0, errors.New("canary stream closed")
					}
					switch ev.Kind {
					case "delta":
						if sb.Len()+len(ev.Text) <= contracts.MaxBodyBytes {
							sb.WriteString(ev.Text)
						}
					case "complete":
						outTxt := sb.String()
						outTok, tErr := tok.CountOutput(model.ID, outTxt)
						if tErr != nil {
							return "", 0, tErr
						}
						return outTxt, outTok, nil
					case "error":
						return "", 0, errors.New(ev.ErrCode)
					}
				}
			}
		}
		canarySched := antifraud.NewCanaryScheduler(st, srv.Router, hub, bus, srv.Metrics, catalog, canaryRunner)
		canarySched.Tokenizer = tok
		go canarySched.Start(reaperCtx)
	}
	srv.SetReady(true)

	var metricsSrv *http.Server
	if metricsAddr := os.Getenv("METRICS_ADDR"); metricsAddr != "" {
		mmux := http.NewServeMux()
		mmux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
			srv.Metrics.RefreshFromStore(r.Context(), st)
			srv.Metrics.ActiveNodes.Store(int64(hub.ConnectedCount()))
			srv.Metrics.Handler().ServeHTTP(w, r)
		})
		metricsSrv = &http.Server{
			Addr:              metricsAddr,
			Handler:           mmux,
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() {
			log.Printf("metrics listening on %s", strings.NewReplacer("\r", "", "\n", "").Replace(metricsAddr)) // #nosec G706 -- operator startup env config sanitized
			if err := metricsSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("metrics server error: %v", err)
			}
		}()
	}

	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           srv,
		ReadHeaderTimeout: 10 * time.Second,
	}

	listenErr := make(chan error, 1)
	go func() {
		log.Printf("cordova-server listening on %s (dev=%v, net=%s)", addr, devMode, netName)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			listenErr <- err
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	select {
	case err := <-listenErr:
		fatal("не удалось запустить сервер на %s: %v (возможно, порт уже занят)", addr, err)
	case <-sig:
	}
	reaperCancel()
	srv.SetReady(false)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if metricsSrv != nil {
		_ = metricsSrv.Shutdown(ctx)
	}
	_ = httpSrv.Shutdown(ctx)
}

func mergeModelPins(tokPins map[string]tokenizer.ModelPin, manifests []contracts.CatalogManifest) map[string]tokenizer.ModelPin {
	out := make(map[string]tokenizer.ModelPin, len(tokPins)+len(manifests))
	for k, v := range tokPins {
		out[k] = v
	}
	for _, m := range manifests {
		if m.Model.ID == "" {
			continue
		}
		if _, exists := out[m.Model.ID]; !exists {
			out[m.Model.ID] = tokenizer.ModelPin{
				TokenizerSHA256: string(m.TokenizerSHA256),
				TemplateSHA256:  string(m.TemplateSHA256),
			}
		}
	}
	return out
}

func configureTokenizer(tokURL, tokSecret, catalogVersion, pinsPath string) (tokenizer.Tokenizer, map[string]tokenizer.ModelPin, error) {
	if pinsPath != "" && tokURL == "" {
		return nil, nil, fmt.Errorf("TOKENIZER_MODEL_PINS_FILE requires TOKENIZER_URL (SimpleEstimator cannot verify model pins)")
	}
	if tokURL == "" {
		return tokenizer.SimpleEstimator{}, nil, nil
	}
	hc := tokenizer.NewHelperClient(tokURL, tokSecret, catalogVersion)
	if pinsPath == "" {
		return hc, nil, nil
	}
	pins, err := tokenizer.LoadModelPinsFile(pinsPath)
	if err != nil {
		return nil, nil, err
	}
	if _, err := hc.WithModelPins(pins); err != nil {
		return nil, nil, err
	}
	return hc, pins, nil
}

func configureCatalogManifests(manifestsPath, pubKeyHex, catalogVersion string) ([]contracts.CatalogManifest, error) {
	var pub ed25519.PublicKey
	if strings.TrimSpace(pubKeyHex) != "" {
		parsed, err := ws.ParseCatalogPublicKeyHex(pubKeyHex)
		if err != nil {
			return nil, err
		}
		pub = parsed
	}
	if strings.TrimSpace(manifestsPath) == "" {
		return nil, nil
	}
	return ws.LoadCatalogManifestsFile(manifestsPath, strings.TrimSpace(catalogVersion), pub)
}
