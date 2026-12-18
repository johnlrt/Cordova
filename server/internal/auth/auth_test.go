package auth_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/johnlrt/deliciouscow/server/internal/auth"
	"golang.org/x/crypto/scrypt"
)

func TestPasswordAndRecoveryAndTOTPAndJWT(t *testing.T) {
	cfg, err := auth.NewConfig("pepper-secret-0123456789abcdef0123456789", true)
	if err != nil {
		t.Fatal(err)
	}

	// Argon2id Password hashing
	h, err := auth.HashPassword("correcthorsebatterystaple")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(h, "$argon2id$") {
		t.Fatalf("expected argon2id hash prefix, got %q", h)
	}
	if auth.NeedsRehash(h) {
		t.Fatal("fresh argon2id hash should not need rehash")
	}
	if !auth.VerifyPassword("correcthorsebatterystaple", h) {
		t.Fatal("password verify failed")
	}
	if auth.VerifyPassword("wrong", h) {
		t.Fatal("wrong password should fail")
	}
	auth.DummyVerifyPassword("wrong")

	// Peppered recovery codes (crv_<32hex>)
	plain, hashes, err := cfg.GenerateRecoveryCodes(4)
	if err != nil {
		t.Fatal(err)
	}
	for i, c := range plain {
		if !strings.HasPrefix(c, "crv_") || len(c) != 36 {
			t.Fatalf("unexpected recovery code format: %q", c)
		}
		if cfg.HashRecoveryCode(strings.ToUpper(c)) != hashes[i] {
			t.Fatalf("recovery code hash mismatch at %d", i)
		}
	}

	// TOTP with step return
	sec, _ := auth.RandomBase32(20)
	now := time.Unix(1700000000, 0).UTC()
	code, err := auth.TOTPCode(sec, now)
	if err != nil || len(code) != 6 {
		t.Fatalf("totp code failed: %q err=%v", code, err)
	}
	ok, step := auth.VerifyTOTP(sec, code, now)
	if !ok || step != now.Unix()/30 {
		t.Fatalf("totp verify failed: ok=%v step=%d", ok, step)
	}
	if badOK, _ := auth.VerifyTOTP(sec, "000000", now); badOK && code != "000000" {
		t.Fatal("wrong totp should fail")
	}

	// Ed25519 JWT
	jwt, _, err := cfg.MintNodeJWT("node-1", 1, "jti-1", now)
	if err != nil {
		t.Fatal(err)
	}
	claims, err := cfg.VerifyNodeJWT(jwt, now.Add(1*time.Minute))
	if err != nil || claims.Sub != "node-1" || claims.JTI != "jti-1" {
		t.Fatalf("jwt verify failed: claims=%+v err=%v", claims, err)
	}
	if _, err := cfg.VerifyNodeJWT(jwt, now.Add(10*time.Minute)); err == nil {
		t.Fatal("expired jwt should fail")
	}

	// Node HMAC proof
	proof := auth.ComputeNodeProof("node-sec", "node-1", "nonce-1")
	if !auth.VerifyNodeProof("node-sec", "node-1", "nonce-1", proof) {
		t.Fatal("node proof failed")
	}
}

func TestStrictProdSecretsAndPersistentEd25519Key(t *testing.T) {
	if _, err := auth.NewConfigStrict("", "", "", false, false); err == nil {
		t.Fatal("expected strict prod config with missing secrets to fail closed")
	}
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		t.Fatal(err)
	}
	pepper := strings.Repeat("a", 32)
	master := strings.Repeat("b", 64)
	cfg1, err := auth.NewConfigStrict(pepper, master, hex.EncodeToString(seed), false, false)
	if err != nil {
		t.Fatal(err)
	}
	cfg2, err := auth.NewConfigStrict(pepper, master, hex.EncodeToString(seed), false, false)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	tok, _, err := cfg1.MintNodeJWT("node-x", 1, "jti-x", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cfg2.VerifyNodeJWT(tok, now); err != nil {
		t.Fatalf("expected persistent ed25519 key verification across instances: %v", err)
	}
}

func TestEncryptDecryptNodeSecret(t *testing.T) {
	t.Setenv("NODE_SECRET_MASTER_KEY", "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	cfg1, err := auth.NewConfig("pepper-1", true)
	if err != nil {
		t.Fatal(err)
	}
	enc1, err := cfg1.EncryptNodeSecret("super-secret-node-key")
	if err != nil {
		t.Fatal(err)
	}
	enc2, err := cfg1.EncryptNodeSecret("super-secret-node-key")
	if err != nil {
		t.Fatal(err)
	}
	if enc1 == enc2 {
		t.Fatal("expected random nonces to produce distinct ciphertexts")
	}
	if enc1 == "super-secret-node-key" {
		t.Fatal("secret must not be stored in plaintext")
	}
	dec, err := cfg1.DecryptNodeSecret(enc1)
	if err != nil || dec != "super-secret-node-key" {
		t.Fatalf("decrypt failed: got=%q err=%v", dec, err)
	}

	t.Setenv("NODE_SECRET_MASTER_KEY", "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210")
	cfg2, err := auth.NewConfig("pepper-1", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cfg2.DecryptNodeSecret(enc1); err == nil {
		t.Fatal("expected decryption with wrong master key to fail")
	}
}

func TestArgonConcurrencySemaphoreSaturation(t *testing.T) {
	releases := make([]func(), 0, auth.DefaultArgonMaxConcurrent)
	for i := 0; i < auth.DefaultArgonMaxConcurrent; i++ {
		rel, err := auth.AcquireArgonSlot(context.Background())
		if err != nil {
			t.Fatalf("acquire slot %d: %v", i, err)
		}
		releases = append(releases, rel)
	}
	t.Cleanup(func() {
		for _, rel := range releases {
			rel()
		}
	})

	shortCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if _, err := auth.HashPasswordCtx(shortCtx, "correcthorsebatterystaple"); !errors.Is(err, auth.ErrPasswordHashBusy) {
		t.Fatalf("expected ErrPasswordHashBusy when saturated, got %v", err)
	}
	if err := auth.DummyVerifyPasswordCtx(shortCtx, "wrong"); !errors.Is(err, auth.ErrPasswordHashBusy) {
		t.Fatalf("expected ErrPasswordHashBusy for DummyVerifyPasswordCtx when saturated, got %v", err)
	}

	releases[0]()
	h, err := auth.HashPasswordCtx(context.Background(), "correcthorsebatterystaple")
	if err != nil {
		t.Fatalf("expected hashing to succeed after slot release: %v", err)
	}
	ok, err := auth.VerifyPasswordCtx(context.Background(), "correcthorsebatterystaple", h)
	if err != nil || !ok {
		t.Fatalf("expected verify after slot release, ok=%v err=%v", ok, err)
	}
}

func TestScryptSlotLimitAndRejectEmptyNodeJWTClaims(t *testing.T) {
	// 1. Legacy scrypt hashes must respect the Argon concurrency slot guard.
	salt := []byte("0123456789abcdef")
	dk, err := scrypt.Key([]byte("correcthorsebatterystaple"), salt, 32768, 8, 1, 32)
	if err != nil {
		t.Fatal(err)
	}
	legacyHash := hex.EncodeToString(salt) + ":" + hex.EncodeToString(dk)

	releases := make([]func(), 0, auth.DefaultArgonMaxConcurrent)
	for i := 0; i < auth.DefaultArgonMaxConcurrent; i++ {
		rel, err := auth.AcquireArgonSlot(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, rel)
	}
	shortCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	_, err = auth.VerifyPasswordCtx(shortCtx, "correcthorsebatterystaple", legacyHash)
	for _, rel := range releases {
		rel()
	}
	if !errors.Is(err, auth.ErrPasswordHashBusy) {
		t.Fatalf("expected ErrPasswordHashBusy on saturated scrypt check, got %v", err)
	}
	ok, err := auth.VerifyPasswordCtx(context.Background(), "correcthorsebatterystaple", legacyHash)
	if err != nil || !ok {
		t.Fatalf("expected scrypt verify after slot release, ok=%v err=%v", ok, err)
	}

	// 2. VerifyNodeJWT must reject empty Sub or empty JTI.
	cfg, err := auth.NewConfig("pepper-secret-0123456789abcdef0123456789", true)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if tokEmptySub, _, err := cfg.MintNodeJWT("", 1, "jti-1", now); err == nil {
		if _, vErr := cfg.VerifyNodeJWT(tokEmptySub, now); vErr == nil {
			t.Fatal("expected VerifyNodeJWT to reject empty sub")
		}
	}
	if tokEmptyJTI, _, err := cfg.MintNodeJWT("node-1", 1, "", now); err == nil {
		if _, vErr := cfg.VerifyNodeJWT(tokEmptyJTI, now); vErr == nil {
			t.Fatal("expected VerifyNodeJWT to reject empty jti")
		}
	}
}
