package main

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/johnlrt/deliciouscow/server/cmd/internal/redisenv"
	"github.com/johnlrt/deliciouscow/server/internal/auth"
	"github.com/johnlrt/deliciouscow/server/internal/observability"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/types"
	"github.com/johnlrt/deliciouscow/server/internal/wallet"
	"github.com/johnlrt/deliciouscow/server/internal/worker"
)

func sanitizeLogVal(s string) string {
	return strings.NewReplacer("\r", "", "\n", "").Replace(s)
}

func main() {
	lockPath := strings.TrimSpace(os.Getenv("PAYMENTS_LOCK_FILE"))
	if lockPath == "" {
		if cacheDir, err := os.UserCacheDir(); err == nil && cacheDir != "" {
			lockPath = filepath.Join(cacheDir, "cordova", "payments.lock")
		} else {
			lockPath = filepath.Join(".local", "cordova-payments.lock")
		}
	}
	writerLock, err := worker.AcquireWriterLock(lockPath)
	if err != nil {
		log.Fatalf("single-writer lock failed (%s): %v", sanitizeLogVal(lockPath), err) // #nosec G706 -- operator startup env config sanitized
	}
	defer func() { _ = writerLock.Release() }()

	devMode := os.Getenv("DEV_MODE") == "1"
	redisAddr := strings.TrimSpace(os.Getenv("REDIS_ADDR"))
	if !devMode && redisAddr == "" {
		log.Fatal("REDIS_ADDR is required when DEV_MODE=0")
	}
	redisPassword, err := auth.ReadSecretEnv("REDIS_PASSWORD")
	if err != nil {
		log.Fatalf("read REDIS_PASSWORD: %v", err)
	}

	var st store.Store
	var lease *worker.PaymentsLease
	if redisAddr != "" {
		rs, err := store.NewRedisStore(redisAddr, redisPassword, 0, redisenv.RequireReplicaFromEnv(), nil)
		if err != nil {
			log.Fatalf("redis init: %v", err)
		}
		defer rs.Close()
		lCtx, lCancel := context.WithTimeout(context.Background(), 5*time.Second)
		lease, err = worker.AcquirePaymentsLease(lCtx, rs, worker.DefaultPaymentsLeaseTTL)
		lCancel()
		if err != nil {
			log.Fatalf("distributed payments lease failed: %v", err)
		}
		defer func() {
			relCtx, relCancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer relCancel()
			_ = lease.Release(relCtx)
		}()
		st = rs
	} else {
		snap := os.Getenv("SNAP_PATH")
		if snap == "" {
			snap = ".local/state.json"
		}
		ms, err := store.NewMemoryStore(snap, nil)
		if err != nil {
			log.Fatalf("store init: %v", err)
		}
		st = ms
	}

	netName := os.Getenv("MONERO_NETWORK")
	if netName == "" {
		netName = "stagenet"
	}
	if devMode && strings.EqualFold(netName, "mainnet") {
		log.Fatal("DEV_MODE=1 cannot be combined with MONERO_NETWORK=mainnet")
	}
	rpcUser := os.Getenv("MONERO_WALLET_RPC_USER")
	rpcPass, err := auth.ReadSecretEnv("MONERO_WALLET_RPC_PASS")
	if err != nil {
		log.Fatalf("read MONERO_WALLET_RPC_PASS: %v", err)
	}

	rpcURL := strings.TrimSpace(os.Getenv("MONERO_WALLET_RPC"))
	if !devMode && rpcURL == "" {
		log.Fatal("MONERO_WALLET_RPC is required when DEV_MODE=0")
	}
	var wal wallet.Wallet = wallet.NewMockWallet(netName)
	if rpcURL != "" {
		wal = wallet.NewMoneroRPCWalletWithAuth(rpcURL, netName, rpcUser, rpcPass)
	}

	var metaKey []byte
	metaKeyHex, err := auth.ReadSecretEnv("PAYMENTS_METADATA_KEY_HEX")
	if err != nil {
		log.Fatalf("read PAYMENTS_METADATA_KEY_HEX: %v", err)
	}
	if metaKeyHex == "" {
		if metaKeyHex, err = auth.ReadSecretEnv("PAYMENTS_METADATA_KEY"); err != nil {
			log.Fatalf("read PAYMENTS_METADATA_KEY_FILE: %v", err)
		}
	}
	if metaKeyHex != "" {
		decoded, decErr := hex.DecodeString(metaKeyHex)
		if decErr != nil || len(decoded) != 32 {
			log.Fatalf("PAYMENTS_METADATA_KEY_HEX must decode to 32 bytes")
		}
		metaKey = decoded
	}
	if !devMode && len(metaKey) != 32 {
		log.Fatal("32-byte PAYMENTS_METADATA_KEY_HEX or PAYMENTS_METADATA_KEY_FILE is required when DEV_MODE=0")
	}

	var reconf worker.ReconcileConfig
	attFile := strings.TrimSpace(os.Getenv("COLD_ATTESTATION_FILE"))
	pkHex := strings.TrimSpace(os.Getenv("COLD_ATTESTATION_PUBKEY_HEX"))
	if !devMode {
		if attFile == "" {
			log.Fatal("COLD_ATTESTATION_FILE is required when DEV_MODE=0")
		}
		if pkHex == "" {
			log.Fatal("COLD_ATTESTATION_PUBKEY_HEX is required when DEV_MODE=0")
		}
		reconf.RequireColdAttestation = true
	}
	if attFile != "" {
		cleanAtt := filepath.Clean(attFile)
		raw, rErr := os.ReadFile(cleanAtt) // #nosec G703 -- operator-configured attestation file path from process env
		if rErr != nil {
			log.Fatalf("read COLD_ATTESTATION_FILE: %v", rErr)
		}
		var att worker.ColdAttestation
		if uErr := json.Unmarshal(raw, &att); uErr != nil {
			log.Fatalf("parse COLD_ATTESTATION_FILE: %v", uErr)
		}
		reconf.ColdAttestation = &att
		reconf.ColdAttestationPath = cleanAtt
		reconf.RequireColdAttestation = true
	}
	if pkHex != "" {
		pk, decErr := hex.DecodeString(pkHex)
		if decErr != nil || len(pk) != ed25519.PublicKeySize {
			log.Fatalf("COLD_ATTESTATION_PUBKEY_HEX must be 32-byte Ed25519 public key")
		}
		reconf.ColdPubKey = ed25519.PublicKey(pk)
	}
	if rawFee := strings.TrimSpace(os.Getenv("PAYMENTS_ESTIMATED_FEE_PICONERO")); rawFee != "" {
		feeVal, fErr := types.ParseMoney(rawFee)
		if fErr != nil || feeVal < 0 || (!devMode && feeVal == 0) {
			log.Fatalf("invalid PAYMENTS_ESTIMATED_FEE_PICONERO: %q", sanitizeLogVal(rawFee)) // #nosec G706 -- sanitized env value
		}
		reconf.EstimatedFeePiconero = feeVal
	} else if !devMode {
		reconf.EstimatedFeePiconero = 50_000_000
	}

	metrics := &observability.Metrics{}
	cfg := worker.Config{
		TxMetadataKey:     metaKey,
		TxMetadataKeyID:   strings.TrimSpace(os.Getenv("PAYMENTS_METADATA_KEY_ID")),
		Reconcile:         reconf,
		StrictC8:          !devMode || (rpcURL != "" && len(metaKey) == 32),
		ReconcileInterval: worker.DefaultReconcileInterval,
		Metrics:           metrics,
		Lease:             lease,
	}

	metricsAddr := strings.TrimSpace(os.Getenv("METRICS_ADDR"))
	if metricsAddr == "" {
		metricsAddr = ":9091"
	}
	mmux := http.NewServeMux()
	mmux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		metrics.RefreshFromStore(r.Context(), st)
		metrics.Handler().ServeHTTP(w, r)
	})
	metricsSrv := &http.Server{
		Addr:              metricsAddr,
		Handler:           mmux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		log.Printf("payments metrics listening on %s", sanitizeLogVal(metricsAddr)) // #nosec G706 -- operator startup env config sanitized
		if err := metricsSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("payments metrics server stopped: %v", err)
		}
	}()

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	if lease != nil {
		lease.StartRenewLoop(ctx, cancel)
		log.Printf("cordova-payments distributed lease acquired (fence_token=%d)", lease.Token()) // #nosec G706 -- numeric monotonic fence token
	}
	log.Printf("cordova-payments single-writer worker started (network=%s lock=%s strict_c8=%v)", sanitizeLogVal(netName), sanitizeLogVal(lockPath), cfg.StrictC8) // #nosec G706 -- operator startup env config sanitized
	worker.RunWithConfig(ctx, st, wal, worker.DefaultWorkerInterval, cfg)
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer shutCancel()
	_ = metricsSrv.Shutdown(shutCtx)
}
