package main

import (
	"context"
	"errors"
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
	"github.com/johnlrt/deliciouscow/server/internal/auth"
	"github.com/johnlrt/deliciouscow/server/internal/events"
	"github.com/johnlrt/deliciouscow/server/internal/httpapi"
	"github.com/johnlrt/deliciouscow/server/internal/limits"
	"github.com/johnlrt/deliciouscow/server/internal/recovery"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/tokenizer"
	"github.com/johnlrt/deliciouscow/server/internal/wallet"
	"github.com/johnlrt/deliciouscow/server/internal/ws"
)

const defaultCatalogVersion = "00000000-0000-4000-8000-000000000001"

type startupConfig struct {
	DevMode         bool
	InsecureCookies bool
	MoneroNetwork   string
	PublicOrigin    string
	RedisAddr       string
	TokenizerURL    string
	TokenizerSecret string
	CatalogVersion  string
}

func validateStartupConfig(cfg startupConfig) error {
	if cfg.DevMode && strings.EqualFold(strings.TrimSpace(cfg.MoneroNetwork), "mainnet") {
		return errors.New("DEV_MODE=1 cannot be combined with MONERO_NETWORK=mainnet")
	}
	if !cfg.DevMode && cfg.InsecureCookies {
		return errors.New("DEV_INSECURE_COOKIES=1 is forbidden when DEV_MODE=0")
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
		pub := strings.TrimSpace(cfg.PublicOrigin)
		pu, err := url.Parse(pub)
		if err != nil || pu.Host == "" || (pu.Scheme != "http" && pu.Scheme != "https") {
			return fmt.Errorf("PUBLIC_ORIGIN must be a valid http/https URL when DEV_MODE=0, got %q", cfg.PublicOrigin)
		}
	}
	return nil
}

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func main() {
	addr := getenv("ADDR", ":8443")
	snapPath := getenv("SNAP_PATH", ".local/state.json")
	staticDir := getenv("STATIC_DIR", "../frontend/build")
	devMode := getenv("DEV_MODE", "0") == "1"
	insecureCookies := getenv("DEV_INSECURE_COOKIES", "0") == "1"
	netName := getenv("MONERO_NETWORK", "stagenet")
	publicOrigin := strings.TrimRight(os.Getenv("PUBLIC_ORIGIN"), "/")
	limits.SetTrustedProxies(limits.ParseTrustedProxies(os.Getenv("TRUSTED_PROXY_CIDRS")))

	pepper, err := auth.ReadSecretEnv("API_KEY_PEPPER")
	if err != nil {
		log.Fatalf("read API_KEY_PEPPER: %v", err)
	}
	if pepper == "" {
		pepper, err = auth.ReadSecretEnv("SESSION_PEPPER")
		if err != nil {
			log.Fatalf("read SESSION_PEPPER: %v", err)
		}
	}
	masterKey, err := auth.ReadSecretEnv("NODE_SECRET_MASTER_KEY")
	if err != nil {
		log.Fatalf("read NODE_SECRET_MASTER_KEY: %v", err)
	}
	jwtPrivKey, err := auth.ReadSecretEnv("NODE_JWT_PRIVATE_KEY")
	if err != nil {
		log.Fatalf("read NODE_JWT_PRIVATE_KEY: %v", err)
	}
	tokSecret, err := auth.ReadSecretEnv("TOKENIZER_SECRET")
	if err != nil {
		log.Fatalf("read TOKENIZER_SECRET: %v", err)
	}
	redisPassword, err := auth.ReadSecretEnv("REDIS_PASSWORD")
	if err != nil {
		log.Fatalf("read REDIS_PASSWORD: %v", err)
	}
	redisAddr := strings.TrimSpace(os.Getenv("REDIS_ADDR"))
	tokURL := strings.TrimSpace(os.Getenv("TOKENIZER_URL"))
	catalogVersion := getenv("CATALOG_VERSION", defaultCatalogVersion)
	if err := validateStartupConfig(startupConfig{
		DevMode:         devMode,
		InsecureCookies: insecureCookies,
		MoneroNetwork:   netName,
		PublicOrigin:    publicOrigin,
		RedisAddr:       redisAddr,
		TokenizerURL:    tokURL,
		TokenizerSecret: tokSecret,
		CatalogVersion:  catalogVersion,
	}); err != nil {
		log.Fatalf("invalid startup configuration: %v", err)
	}

	var st store.Store
	if redisAddr != "" {
		rs, err := store.NewRedisStore(redisAddr, redisPassword, 0, os.Getenv("REDIS_REQUIRE_REPLICA") == "1", nil)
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
			log.Fatalf("memory store init: %v", err)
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

	tok, pinnedModels, err := configureTokenizer(
		tokURL,
		tokSecret,
		catalogVersion,
		os.Getenv("TOKENIZER_MODEL_PINS_FILE"),
	)
	if err != nil {
		log.Fatalf("tokenizer init: %v", err)
	}
	if tokURL != "" {
		log.Printf("using trusted tokenizer helper (%s, pinned_models=%d)", strings.NewReplacer("\r", "", "\n", "").Replace(tokURL), pinnedModels) // #nosec G706 -- operator startup env config sanitized
	} else {
		log.Printf("using SimpleEstimator tokenizer (unverified, non-billable)")
	}

	authCfg, err := auth.NewConfigStrict(pepper, masterKey, jwtPrivKey, insecureCookies, devMode)
	if err != nil {
		log.Fatalf("auth init: %v", err)
	}
	catalog := tokenizer.DefaultCatalog()
	hub := ws.NewHub(st, authCfg, catalog, bus)
	srv := httpapi.NewServer(st, authCfg, tok, wal, hub, catalog, devMode, staticDir)
	srv.SetReady(false)
	srv.Network = netName
	srv.PublicOrigin = publicOrigin

	recCtx, recCancel := context.WithTimeout(context.Background(), 30*time.Second)
	recRep, err := recovery.RunStartupRecovery(recCtx, st, srv.Router)
	recCancel()
	if err != nil {
		log.Fatalf("startup recovery failed (readiness remains false): %v", err)
	}
	log.Printf("startup recovery complete: nodes_fenced=%d leases_reaped=%d orphans_refunded=%d already_settled=%d unreserved_cleared=%d",
		recRep.NodesFenced, recRep.LeasesReaped, recRep.OrphansRefunded, recRep.AlreadySettled, recRep.UnreservedCleared) // #nosec G706 -- integer recovery counts only

	reaperCtx, reaperCancel := context.WithCancel(context.Background())
	defer reaperCancel()
	if srv.Router != nil {
		srv.Router.StartReaper(reaperCtx, 5*time.Second)
	}
	srv.SetReady(true)

	if metricsAddr := os.Getenv("METRICS_ADDR"); metricsAddr != "" {
		mmux := http.NewServeMux()
		mmux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
			srv.Metrics.RefreshFromStore(r.Context(), st)
			srv.Metrics.ActiveNodes.Store(int64(hub.ConnectedCount()))
			srv.Metrics.Handler().ServeHTTP(w, r)
		})
		metricsSrv := &http.Server{
			Addr:              metricsAddr,
			Handler:           mmux,
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() {
			log.Printf("metrics listening on %s", strings.NewReplacer("\r", "", "\n", "").Replace(metricsAddr)) // #nosec G706 -- operator startup env config sanitized
			_ = metricsSrv.ListenAndServe()
		}()
	}

	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           srv,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		log.Printf("cordova-server listening on %s (dev=%v, net=%s)", addr, devMode, netName)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("listen: %v", err)
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	reaperCancel()
	srv.SetReady(false)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(ctx)
}

func configureTokenizer(tokURL, tokSecret, catalogVersion, pinsPath string) (tokenizer.Tokenizer, int, error) {
	if pinsPath != "" && tokURL == "" {
		return nil, 0, fmt.Errorf("TOKENIZER_MODEL_PINS_FILE requires TOKENIZER_URL (SimpleEstimator cannot verify model pins)")
	}
	if tokURL == "" {
		return tokenizer.SimpleEstimator{}, 0, nil
	}
	hc := tokenizer.NewHelperClient(tokURL, tokSecret, catalogVersion)
	if pinsPath == "" {
		return hc, 0, nil
	}
	pins, err := tokenizer.LoadModelPinsFile(pinsPath)
	if err != nil {
		return nil, 0, err
	}
	if _, err := hc.WithModelPins(pins); err != nil {
		return nil, 0, err
	}
	return hc, len(pins), nil
}
