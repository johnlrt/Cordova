package main

import (
	"context"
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

const serverBeginnerGuide = `=== МИНИ-ГАЙД ДЛЯ ЧАЙНИКОВ: cordova-server.exe (ПК-1: Сервер) ===

ЧТО ЭТО ТАКОЕ:
  Это главный сервер (Control Plane) на ПК-1. Он принимает запросы от юзера (ПК-3),
  держит связь с нодой (ПК-2) и ведёт тестовый баланс в памяти (без Docker, Redis, Kafka и крипты).

ШАГ 1. Откройте порт 8443 в брандмауэре Windows (один раз, PowerShell от Администратора):
  New-NetFirewallRule -DisplayName "Cordova Server 8443" -Direction Inbound -Protocol TCP -LocalPort 8443 -Action Allow

ШАГ 2. Запустите сервер на ПК-1 (укажите реальный LAN IP этого ПК, например 192.168.1.10):
  Вариант А (простой — готовый скрипт из dist-win-test):
    .\start-server.ps1 -ServerIP 192.168.1.10

  Вариант Б (вручную через PowerShell, прямо с этим .exe):
    $env:DEV_MODE="1"
    $env:DEV_INSECURE_COOKIES="1"
    $env:DEV_PASSTHROUGH_MESSAGES="1"
    $env:MONERO_NETWORK="stagenet"
    $env:ADDR="0.0.0.0:8443"
    $env:PUBLIC_ORIGIN="http://192.168.1.10:8443"
    $env:CATALOG_VERSION="00000000-0000-4000-8000-000000000001"
    $env:STATIC_DIR=""
    .\cordova-server.exe

ШАГ 3. Проверьте, что сервер ожил (с ПК-1 или ПК-3 в PowerShell):
  Invoke-RestMethod http://192.168.1.10:8443/healthz
  Invoke-RestMethod http://192.168.1.10:8443/readyz

КАКИЕ ЛОГИ ЗНАЧАТ, ЧТО ВСЁ ХОРОШО:
  - loaded catalog (...): [cordova-chat-small-v1 deepseek-r1:1.5b]
  - cordova-server listening on 0.0.0.0:8443 (dev=true, net=stagenet)
  - node connected: node_id=...        (когда подключится ПК-2)
  - node models ready: node_id=...     (когда ПК-2 сообщит, что модель готова)
  - inference dispatched -> settled    (когда промпт с ПК-3 прошёл через ПК-2 и вернулся ответ)
`

type startupConfig struct {
	DevMode                bool
	DevPassthroughMessages bool
	InsecureCookies        bool
	MoneroNetwork          string
	PublicOrigin           string
	RedisAddr              string
	TokenizerURL           string
	TokenizerSecret        string
	CatalogVersion         string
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
	initConsoleUTF8()
	showGuide := flag.Bool("guide", false, "Показать мини-гайд для чайников (ПК-1) и выйти")
	interactiveFlag := flag.Bool("interactive", false, "Запустить пошаговый мастер настройки для ПК-1")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "cordova-server - Cordova Control Plane & OpenAI-compatible inference router\n\n")
		fmt.Fprintf(os.Stderr, "Флаги:\n")
		flag.PrintDefaults()
		fmt.Fprintf(os.Stderr, "\nПеременные окружения:\n")
		fmt.Fprintf(os.Stderr, "  ADDR                     Listen address (default :8443)\n")
		fmt.Fprintf(os.Stderr, "  DEV_MODE                 1 to enable MemoryStore/MockWallet/dev endpoints (default 0)\n")
		fmt.Fprintf(os.Stderr, "  DEV_INSECURE_COOKIES     1 to allow HTTP session cookies in DEV_MODE=1 (default 0)\n")
		fmt.Fprintf(os.Stderr, "  DEV_PASSTHROUGH_MESSAGES 1 to forward raw messages to dev nodes when tokenizer is unverified (DEV_MODE=1 only)\n")
		fmt.Fprintf(os.Stderr, "  DEV_EXTRA_MODELS         Comma-separated extra model IDs for dev catalog\n")
		fmt.Fprintf(os.Stderr, "  MONERO_NETWORK           stagenet | testnet | mainnet (default stagenet)\n")
		fmt.Fprintf(os.Stderr, "  PUBLIC_ORIGIN            Public base URL (e.g. http://192.168.1.10:8443)\n")
		fmt.Fprintf(os.Stderr, "  CATALOG_VERSION          UUIDv4 catalog version (default %s)\n", defaultCatalogVersion)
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

	interactive := *interactiveFlag ||
		(len(os.Args) == 1 &&
			os.Getenv("DEV_MODE") == "" &&
			os.Getenv("REDIS_ADDR") == "" &&
			os.Getenv("TOKENIZER_URL") == "" &&
			os.Getenv("PUBLIC_ORIGIN") == "")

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
		fmt.Fprintf(os.Stderr, "\n[ОШИБКА] %s\n", msg)
		waitEnterOnExit(interactive)
		os.Exit(1)
	}

	var wizardPepper, wizardMaster, wizardJWT string
	if interactive {
		ov, err := runInteractiveServerWizard()
		if err != nil {
			fatal("мастер настройки: %v", err)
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
	if err := validateStartupConfig(startupConfig{
		DevMode:                devMode,
		DevPassthroughMessages: devPassthrough,
		InsecureCookies:        insecureCookies,
		MoneroNetwork:          netName,
		PublicOrigin:           publicOrigin,
		RedisAddr:              redisAddr,
		TokenizerURL:           tokURL,
		TokenizerSecret:        tokSecret,
		CatalogVersion:         catalogVersion,
	}); err != nil {
		fmt.Fprintln(os.Stderr, "Подсказка: для тестового стенда на 3 ПК запустите start-server.ps1 или выполните: cordova-server.exe --guide")
		fatal("invalid startup configuration: %v", err)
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

	tok, pinnedModels, err := configureTokenizer(
		tokURL,
		tokSecret,
		catalogVersion,
		os.Getenv("TOKENIZER_MODEL_PINS_FILE"),
	)
	if err != nil {
		fatal("tokenizer init: %v", err)
	}
	if tokURL != "" {
		log.Printf("using trusted tokenizer helper (%s, pinned_models=%d)", strings.NewReplacer("\r", "", "\n", "").Replace(tokURL), pinnedModels) // #nosec G706 -- operator startup env config sanitized
	} else {
		log.Printf("using SimpleEstimator tokenizer (unverified, non-billable)")
	}

	authCfg, err := auth.NewConfigStrict(pepper, masterKey, jwtPrivKey, insecureCookies, devMode)
	if err != nil {
		fatal("auth init: %v", err)
	}
	catalog := tokenizer.DefaultCatalog()
	if devMode {
		var extraModels []string
		if rawExtra := strings.TrimSpace(os.Getenv("DEV_EXTRA_MODELS")); rawExtra != "" {
			extraModels = strings.Split(rawExtra, ",")
		}
		catalog = tokenizer.DevCatalog(extraModels...)
	}
	modelIDs := make([]string, len(catalog))
	for i, m := range catalog {
		modelIDs[i] = m.ID
	}
	log.Printf("loaded catalog (%s): %v", catalogVersion, modelIDs)

	hub := ws.NewHub(st, authCfg, catalog, bus)
	hub.SetCatalogVersion(catalogVersion)
	srv := httpapi.NewServer(st, authCfg, tok, wal, hub, catalog, devMode, staticDir)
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
			errMsg := "none"
			if bErr != nil {
				errMsg = strings.NewReplacer("\r", " ", "\n", " ").Replace(bErr.Error())
			}
			log.Printf("warning: A19 verification budget unavailable or exhausted (rem=%d err=%q)", rem, errMsg) // #nosec G706 -- sanitized error string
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
				AttemptID:            "canary-1",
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
							outTok = ev.ClaimedOutputTokens
						}
						return outTxt, outTok, nil
					case "error":
						return "", 0, errors.New(ev.ErrCode)
					}
				}
			}
		}
		canarySched := antifraud.NewCanaryScheduler(st, srv.Router, hub, bus, srv.Metrics, catalog, canaryRunner)
		go canarySched.Start(reaperCtx)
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
