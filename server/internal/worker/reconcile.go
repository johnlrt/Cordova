package worker

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/johnlrt/deliciouscow/server/internal/ledger"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/types"
	"github.com/johnlrt/deliciouscow/server/internal/wallet"
)

var (
	ErrReconciliationMismatch    = errors.New("reconciliation mismatch")
	ErrStaleColdAttestation      = errors.New("stale or missing cold treasury attestation")
	ErrInsufficientHotLiquidity  = errors.New("insufficient unlocked hot wallet balance")
	ErrPayoutsCircuitClosed      = errors.New("control:payouts circuit is closed")
	ErrMissingMetadataEncryption = errors.New("payout metadata encryption key required")
)

const (
	DefaultMaxColdAttestationAge = 24 * time.Hour
	DefaultMaxInFlightBlocks     = uint64(120)
)

// ColdAttestation records an operator-signed offline treasury attestation (C8).
type ColdAttestation struct {
	Version               int    `json:"version"`
	Network               string `json:"network"`
	Timestamp             string `json:"timestamp"`
	CashColdPiconero      string `json:"cash_cold_piconero"`
	CashInTransitPiconero string `json:"cash_in_transit_piconero"`
	OperatorID            string `json:"operator_id"`
	SignatureHex          string `json:"signature_hex"`
}

func (a *ColdAttestation) canonicalPayload() string {
	return fmt.Sprintf("cordova-cold-attestation:v%d|%s|%s|%s|%s|%s",
		a.Version, a.Network, a.Timestamp, a.CashColdPiconero, a.CashInTransitPiconero, a.OperatorID)
}

func SignColdAttestation(att *ColdAttestation, priv ed25519.PrivateKey) error {
	if att == nil {
		return errors.New("nil cold attestation")
	}
	if att.Version == 0 {
		att.Version = 1
	}
	if len(priv) != ed25519.PrivateKeySize {
		return errors.New("invalid ed25519 private key length")
	}
	sig := ed25519.Sign(priv, []byte(att.canonicalPayload()))
	att.SignatureHex = hex.EncodeToString(sig)
	return nil
}

func VerifyColdAttestation(att *ColdAttestation, pub ed25519.PublicKey, network string, now time.Time, maxAge time.Duration) error {
	if att == nil {
		return ErrStaleColdAttestation
	}
	if maxAge <= 0 {
		maxAge = DefaultMaxColdAttestationAge
	}
	if att.Version != 1 {
		return fmt.Errorf("%w: unsupported attestation version %d", ErrStaleColdAttestation, att.Version)
	}
	if network != "" && att.Network != network {
		return fmt.Errorf("%w: network mismatch (%q != %q)", ErrStaleColdAttestation, att.Network, network)
	}
	if _, err := types.ParseMoney(att.CashColdPiconero); err != nil {
		return fmt.Errorf("%w: invalid cash_cold_piconero: %v", ErrStaleColdAttestation, err)
	}
	if _, err := types.ParseMoney(att.CashInTransitPiconero); err != nil {
		return fmt.Errorf("%w: invalid cash_in_transit_piconero: %v", ErrStaleColdAttestation, err)
	}
	ts, err := time.Parse(time.RFC3339Nano, att.Timestamp)
	if err != nil {
		if ts2, err2 := time.Parse(time.RFC3339, att.Timestamp); err2 == nil {
			ts = ts2
		} else {
			return fmt.Errorf("%w: invalid timestamp: %v", ErrStaleColdAttestation, err)
		}
	}
	if ts.After(now.Add(5*time.Minute)) || now.Sub(ts) > maxAge {
		return fmt.Errorf("%w: attestation age %v exceeds %v", ErrStaleColdAttestation, now.Sub(ts), maxAge)
	}
	if len(pub) != ed25519.PublicKeySize {
		return fmt.Errorf("%w: missing or invalid cold attestation public key", ErrStaleColdAttestation)
	}
	sig, err := hex.DecodeString(strings.TrimSpace(att.SignatureHex))
	if err != nil || len(sig) != ed25519.SignatureSize {
		return fmt.Errorf("%w: invalid signature hex", ErrStaleColdAttestation)
	}
	if !ed25519.Verify(pub, []byte(att.canonicalPayload()), sig) {
		return fmt.Errorf("%w: signature verification failed", ErrStaleColdAttestation)
	}
	return nil
}

func EncryptTxMetadata(key []byte, keyID, plainHex string) (string, error) {
	if len(key) != 32 {
		return "", ErrMissingMetadataEncryption
	}
	if keyID == "" {
		keyID = "k1"
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, []byte(plainHex), []byte("cordova-payout-meta:"+keyID))
	return "gcm1:" + keyID + ":" + base64.RawURLEncoding.EncodeToString(sealed), nil
}

func DecryptTxMetadata(key []byte, stored string) (keyID, plainHex string, err error) {
	if strings.HasPrefix(stored, "plain:") {
		if len(key) == 32 {
			return "", "", errors.New("unexpected plaintext tx metadata when encryption key is active")
		}
		return "plain", strings.TrimPrefix(stored, "plain:"), nil
	}
	if len(key) != 32 {
		return "", "", ErrMissingMetadataEncryption
	}
	parts := strings.SplitN(stored, ":", 3)
	if len(parts) != 3 || parts[0] != "gcm1" {
		return "", "", errors.New("invalid encrypted tx_metadata format")
	}
	keyID = parts[1]
	raw, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return "", "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", "", err
	}
	ns := gcm.NonceSize()
	if len(raw) < ns {
		return "", "", errors.New("tx_metadata ciphertext too short")
	}
	pt, err := gcm.Open(nil, raw[:ns], raw[ns:], []byte("cordova-payout-meta:"+keyID))
	if err != nil {
		return "", "", err
	}
	return keyID, string(pt), nil
}

type ReconcileConfig struct {
	ColdAttestation            *ColdAttestation
	ColdAttestationPath        string
	ColdPubKey                 ed25519.PublicKey
	UncreditedInFlightPiconero types.Money
	NextBatchPiconero          types.Money
	EstimatedFeePiconero       types.Money
	MaxAttestationAge          time.Duration
	MaxInFlightBlocks          uint64
	RequireColdAttestation     bool
}

type ReconcileReport struct {
	Balanced               bool        `json:"balanced"`
	WalletTotalPiconero    types.Money `json:"wallet_total_piconero"`
	WalletUnlockedPiconero types.Money `json:"wallet_unlocked_piconero"`
	LedgerCashHotPiconero  types.Money `json:"ledger_cash_hot_piconero"`
	LedgerCashColdPiconero types.Money `json:"ledger_cash_cold_piconero"`
	UnattributedPiconero   types.Money `json:"unattributed_piconero,omitempty"`
	DiffPiconero           int64       `json:"diff_piconero"`
	FailureReason          string      `json:"failure_reason,omitempty"`
	CheckedAt              time.Time   `json:"checked_at"`
}

func addMoneyChecked(a, b types.Money) (types.Money, error) {
	if a < 0 || b < 0 || a > ledger.MaxMoney || b > ledger.MaxMoney {
		return 0, ledger.ErrInvalidAmount
	}
	if a > ledger.MaxMoney-b {
		return 0, ledger.ErrOverflow
	}
	return a + b, nil
}

// ReconcileWalletAndLedger verifies C5/C8 conservation, cold treasury attestation freshness,
// exact 1-piconero hot wallet/ledger parity, and unlocked liquidity. Any ledger/wallet discrepancy
// immediately closes control:payouts.
func ReconcileWalletAndLedger(ctx context.Context, st store.Store, rpc wallet.RPCClient, cfg ReconcileConfig) (*ReconcileReport, error) {
	now := st.Now().UTC()
	rep := &ReconcileReport{CheckedAt: now}

	if err := ledger.VerifyLedgerIntegrity(ctx, st); err != nil {
		_ = store.SetControl(ctx, st, "payouts", "closed:ledger_integrity_failure")
		rep.FailureReason = "ledger_integrity_failure"
		return rep, fmt.Errorf("%w: %v", ErrReconciliationMismatch, err)
	}

	pb, err := ledger.GetPlatformBalances(ctx, st)
	if err != nil {
		rep.FailureReason = "platform_balance_read_error"
		return rep, err
	}
	rep.LedgerCashHotPiconero = pb.CashHot
	rep.LedgerCashColdPiconero = pb.CashCold

	att := cfg.ColdAttestation
	if p := strings.TrimSpace(cfg.ColdAttestationPath); p != "" {
		raw, rErr := os.ReadFile(filepath.Clean(p)) // #nosec G304 G703 -- operator-configured COLD_ATTESTATION_FILE path
		if rErr != nil {
			_ = store.SetControl(ctx, st, "payouts", "closed:stale_cold_attestation")
			rep.FailureReason = "stale_cold_attestation"
			return rep, fmt.Errorf("%w: read %s: %v", ErrStaleColdAttestation, p, rErr)
		}
		var parsed ColdAttestation
		if uErr := json.Unmarshal(raw, &parsed); uErr != nil {
			_ = store.SetControl(ctx, st, "payouts", "closed:stale_cold_attestation")
			rep.FailureReason = "stale_cold_attestation"
			return rep, fmt.Errorf("%w: parse %s: %v", ErrStaleColdAttestation, p, uErr)
		}
		att = &parsed
	}

	if cfg.RequireColdAttestation || pb.CashCold > 0 || pb.CashInTransit > 0 || att != nil {
		maxAge := cfg.MaxAttestationAge
		if maxAge <= 0 {
			maxAge = DefaultMaxColdAttestationAge
		}
		if err := VerifyColdAttestation(att, cfg.ColdPubKey, rpc.Network(), now, maxAge); err != nil {
			_ = store.SetControl(ctx, st, "payouts", "closed:stale_cold_attestation")
			rep.FailureReason = "stale_cold_attestation"
			return rep, err
		}
		attCold, _ := types.ParseMoney(att.CashColdPiconero)
		attTransit, _ := types.ParseMoney(att.CashInTransitPiconero)
		if attCold != pb.CashCold || attTransit != pb.CashInTransit {
			_ = store.SetControl(ctx, st, "payouts", "closed:cold_attestation_mismatch")
			rep.FailureReason = "cold_attestation_mismatch"
			return rep, fmt.Errorf("%w: cold attestation cold=%d transit=%d != ledger cold=%d transit=%d",
				ErrReconciliationMismatch, attCold, attTransit, pb.CashCold, pb.CashInTransit)
		}
	}

	balTotal, balUnlocked, err := rpc.GetBalance(ctx)
	if err != nil {
		rep.FailureReason = "wallet_get_balance_error"
		return rep, err
	}
	if balTotal > math.MaxInt64 || balUnlocked > math.MaxInt64 {
		rep.FailureReason = "wallet_balance_overflow"
		return rep, fmt.Errorf("wallet balance exceeds int64: total=%d unlocked=%d", balTotal, balUnlocked)
	}
	rep.WalletTotalPiconero = types.Money(balTotal)
	rep.WalletUnlockedPiconero = types.Money(balUnlocked)

	inFlight := cfg.UncreditedInFlightPiconero
	if inFlight == 0 && rpc != nil {
		tr, trErr := rpc.GetTransfers(ctx, 0)
		if trErr != nil {
			rep.FailureReason = "wallet_get_transfers_error"
			return rep, fmt.Errorf("reconcile get_transfers: %w", trErr)
		}
		if tr == nil {
			rep.FailureReason = "wallet_get_transfers_error"
			return rep, errors.New("reconcile get_transfers: nil response")
		}
		cur, cErr := store.GetWalletCursor(ctx, st)
		if cErr != nil {
			rep.FailureReason = "wallet_cursor_read_error"
			return rep, fmt.Errorf("reconcile get_wallet_cursor: %w", cErr)
		}
		knownAddrs := make(map[string]bool)
		if rErr := st.WithReadLock(func(tx *store.Tx) error {
			for _, acc := range tx.Accounts {
				if acc != nil && acc.DepositAddress != "" {
					knownAddrs[acc.DepositAddress] = true
				}
			}
			return nil
		}); rErr != nil {
			rep.FailureReason = "accounts_read_error"
			return rep, fmt.Errorf("reconcile load accounts: %w", rErr)
		}
		maxInFlightBlocks := cfg.MaxInFlightBlocks
		if maxInFlightBlocks == 0 {
			maxInFlightBlocks = DefaultMaxInFlightBlocks
		}
		var unattributed types.Money
		obsByKey := make(map[string]types.Money)
		for _, in := range tr.In {
			if in.DoubleSpend || in.Amount == 0 {
				continue
			}
			if in.Amount > uint64(ledger.MaxMoney) {
				rep.FailureReason = "uncredited_inflight_overflow"
				return rep, ledger.ErrOverflow
			}
			if !knownAddrs[in.Address] {
				uSum, uErr := addMoneyChecked(unattributed, types.Money(in.Amount))
				if uErr != nil {
					rep.FailureReason = "unattributed_overflow"
					return rep, uErr
				}
				unattributed = uSum
				continue
			}
			// Bound the age of uncredited inFlight entries (PAY-H3).
			if in.Confirmations > maxInFlightBlocks ||
				(cur.LastHeight > 0 && in.Height > 0 && cur.LastHeight > in.Height && cur.LastHeight-in.Height > maxInFlightBlocks) {
				log.Printf("reconcile: skipping stale uncredited transfer txid=%s height=%d confs=%d (max_age_blocks=%d)", in.TxID, in.Height, in.Confirmations, maxInFlightBlocks)
				continue
			}
			key := in.TxID + ":" + in.Address
			sum, sErr := addMoneyChecked(obsByKey[key], types.Money(in.Amount))
			if sErr != nil {
				rep.FailureReason = "uncredited_inflight_overflow"
				return rep, sErr
			}
			obsByKey[key] = sum
		}
		if unattributed > 0 {
			rep.UnattributedPiconero = unattributed
			log.Printf("reconcile: unattributed_piconero=%d (incoming transfers to unknown addresses excluded from inFlight)", unattributed)
		}
		for key, obs := range obsByKey {
			credited := cur.CumulativeCredits[key]
			if obs > credited {
				inFlight, err = addMoneyChecked(inFlight, obs-credited)
				if err != nil {
					rep.FailureReason = "uncredited_inflight_overflow"
					return rep, err
				}
			}
		}
	}

	expectedHot, err := addMoneyChecked(pb.CashHot, inFlight)
	if err != nil {
		rep.FailureReason = "expected_hot_overflow"
		return rep, err
	}
	diff := int64(rep.WalletTotalPiconero) - int64(expectedHot)
	rep.DiffPiconero = diff
	if diff != 0 {
		_ = store.SetControl(ctx, st, "payouts", "closed:reconciliation_mismatch")
		rep.FailureReason = "reconciliation_mismatch"
		return rep, fmt.Errorf("%w: wallet_total=%d expected_hot=%d (diff=%d piconero)",
			ErrReconciliationMismatch, rep.WalletTotalPiconero, expectedHot, diff)
	}

	estFee := cfg.EstimatedFeePiconero
	if cfg.NextBatchPiconero > 0 && estFee == 0 && cfg.RequireColdAttestation {
		estFee = 1
	}
	needed, err := addMoneyChecked(cfg.NextBatchPiconero, estFee)
	if err != nil {
		rep.FailureReason = "needed_liquidity_overflow"
		return rep, err
	}
	if rep.WalletUnlockedPiconero < needed {
		rep.FailureReason = "insufficient_unlocked_liquidity"
		return rep, fmt.Errorf("%w: unlocked=%d needed=%d",
			ErrInsufficientHotLiquidity, rep.WalletUnlockedPiconero, needed)
	}

	rep.Balanced = true
	return rep, nil
}
