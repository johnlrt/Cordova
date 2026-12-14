package main

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/johnlrt/deliciouscow/server/internal/auth"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/wallet"
	"github.com/johnlrt/deliciouscow/server/internal/worker"
)

func sanitizeLogVal(s string) string {
	return strings.NewReplacer("\r", "", "\n", "").Replace(s)
}

func main() {
	lockPath := strings.TrimSpace(os.Getenv("PAYMENTS_LOCK_FILE"))
	if lockPath == "" {
		lockPath = "/tmp/cordova-payments.lock"
	}
	writerLock, err := worker.AcquireWriterLock(lockPath)
	if err != nil {
		log.Fatalf("single-writer lock failed (%s): %v", sanitizeLogVal(lockPath), err) // #nosec G706 -- operator startup env config sanitized
	}
	defer func() { _ = writerLock.Release() }()

	var st store.Store
	if redisAddr := os.Getenv("REDIS_ADDR"); redisAddr != "" {
		rs, err := store.NewRedisStore(redisAddr, os.Getenv("REDIS_PASSWORD"), 0, os.Getenv("REDIS_REQUIRE_REPLICA") == "1", nil)
		if err != nil {
			log.Fatalf("redis init: %v", err)
		}
		defer rs.Close()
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
	rpcUser := os.Getenv("MONERO_WALLET_RPC_USER")
	rpcPass := strings.TrimSpace(os.Getenv("MONERO_WALLET_RPC_PASS"))
	if rpcPass == "" {
		if rpcPass, err = auth.ReadSecretEnv("MONERO_WALLET_RPC_PASS"); err != nil {
			log.Fatalf("read MONERO_WALLET_RPC_PASS_FILE: %v", err)
		}
	}

	var wal wallet.Wallet = wallet.NewMockWallet(netName)
	if rpcURL := os.Getenv("MONERO_WALLET_RPC"); rpcURL != "" {
		wal = wallet.NewMoneroRPCWalletWithAuth(rpcURL, netName, rpcUser, rpcPass)
	}

	var metaKey []byte
	metaKeyHex := strings.TrimSpace(os.Getenv("PAYMENTS_METADATA_KEY_HEX"))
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

	var reconf worker.ReconcileConfig
	if attFile := strings.TrimSpace(os.Getenv("COLD_ATTESTATION_FILE")); attFile != "" {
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
		reconf.RequireColdAttestation = true
	}
	if pkHex := strings.TrimSpace(os.Getenv("COLD_ATTESTATION_PUBKEY_HEX")); pkHex != "" {
		pk, decErr := hex.DecodeString(pkHex)
		if decErr != nil || len(pk) != ed25519.PublicKeySize {
			log.Fatalf("COLD_ATTESTATION_PUBKEY_HEX must be 32-byte Ed25519 public key")
		}
		reconf.ColdPubKey = ed25519.PublicKey(pk)
	}

	cfg := worker.Config{
		TxMetadataKey:     metaKey,
		TxMetadataKeyID:   strings.TrimSpace(os.Getenv("PAYMENTS_METADATA_KEY_ID")),
		Reconcile:         reconf,
		StrictC8:          os.Getenv("MONERO_WALLET_RPC") != "" && len(metaKey) == 32,
		ReconcileInterval: worker.DefaultReconcileInterval,
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	log.Printf("cordova-payments single-writer worker started (network=%s lock=%s strict_c8=%v)", sanitizeLogVal(netName), sanitizeLogVal(lockPath), cfg.StrictC8) // #nosec G706 -- operator startup env config sanitized
	worker.RunWithConfig(ctx, st, wal, worker.DefaultWorkerInterval, cfg)
}
