package auth

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" // #nosec G505 -- RFC 6238 TOTP requires HMAC-SHA1
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/scrypt"
)

const (
	argonMemoryKiB uint32 = 64 * 1024
	argonTime      uint32 = 3
	argonThreads   uint8  = 2
	argonKeyLen    uint32 = 32

	// DefaultArgonMaxConcurrent bounds concurrent 64 MiB Argon2id evaluations (~256 MiB max).
	DefaultArgonMaxConcurrent = 4
	argonWaitTimeout          = 2 * time.Second
)

var (
	ErrPasswordHashBusy = errors.New("password hashing capacity saturated")
	dummyArgonSalt      = []byte("cordova-dummy-salt-01")
	argonSem            = make(chan struct{}, DefaultArgonMaxConcurrent)
)

// AcquireArgonSlot bounds concurrent Argon2id memory allocations across requests.
func AcquireArgonSlot(ctx context.Context) (func(), error) {
	waitCtx := ctx
	if waitCtx == nil {
		waitCtx = context.Background()
	}
	tctx, cancel := context.WithTimeout(waitCtx, argonWaitTimeout)
	defer cancel()
	select {
	case argonSem <- struct{}{}:
		var released bool
		return func() {
			if !released {
				released = true
				<-argonSem
			}
		}, nil
	case <-tctx.Done():
		return nil, ErrPasswordHashBusy
	}
}

type Config struct {
	Pepper          []byte
	NodeMasterKey   []byte
	Ed25519Priv     ed25519.PrivateKey
	Ed25519Pub      ed25519.PublicKey
	InsecureCookies bool
}

// CursorHMACKey derives a domain-separated 32-byte key for signing pagination cursors (SEC-M2).
func (c *Config) CursorHMACKey() []byte {
	if c == nil {
		return nil
	}
	seed := c.Pepper
	if len(seed) == 0 {
		seed = c.NodeMasterKey
	}
	if len(seed) == 0 {
		return nil
	}
	mac := hmac.New(sha256.New, seed)
	mac.Write([]byte("cordova-cursor-v1"))
	return mac.Sum(nil)
}

// ReadSecretEnv reads an environment secret from ENV_NAME or ENV_NAME_FILE.
func ReadSecretEnv(key string) (string, error) {
	if p := strings.TrimSpace(os.Getenv(key + "_FILE")); p != "" {
		b, err := os.ReadFile(filepath.Clean(p)) // #nosec G703 -- operator-configured secret file path from *_FILE env
		if err != nil {
			return "", fmt.Errorf("read %s_FILE (%s): %w", key, p, err)
		}
		return strings.TrimSpace(string(b)), nil
	}
	return strings.TrimSpace(os.Getenv(key)), nil
}

func parseEd25519PrivateKey(raw string) (ed25519.PrivateKey, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("empty ed25519 key")
	}
	if strings.Contains(s, "BEGIN") {
		block, _ := pem.Decode([]byte(s))
		if block == nil {
			return nil, errors.New("invalid PEM block for ed25519 private key")
		}
		k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, err
		}
		priv, ok := k.(ed25519.PrivateKey)
		if !ok {
			return nil, errors.New("PEM key is not ed25519")
		}
		return priv, nil
	}
	if b, err := hex.DecodeString(s); err == nil {
		if len(b) == ed25519.SeedSize {
			return ed25519.NewKeyFromSeed(b), nil
		}
		if len(b) == ed25519.PrivateKeySize {
			return ed25519.PrivateKey(b), nil
		}
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(s); err == nil {
			if len(b) == ed25519.SeedSize {
				return ed25519.NewKeyFromSeed(b), nil
			}
			if len(b) == ed25519.PrivateKeySize {
				return ed25519.PrivateKey(b), nil
			}
		}
	}
	return nil, errors.New("unrecognized ed25519 private key encoding (expected PEM PKCS8, hex, or base64 seed/key)")
}

func decodeMasterKey(envKey string, pepper []byte, strict bool) ([]byte, error) {
	masterKey := make([]byte, 32)
	if envKey != "" {
		if strict && len(envKey) < 32 {
			return nil, errors.New("NODE_SECRET_MASTER_KEY must be at least 32 characters/hex bytes in production")
		}
		if decoded, err := hex.DecodeString(envKey); err == nil && len(decoded) == 32 {
			copy(masterKey, decoded)
			return masterKey, nil
		}
		sum := sha256.Sum256([]byte(envKey))
		copy(masterKey, sum[:])
		return masterKey, nil
	}
	if strict {
		return nil, errors.New("NODE_SECRET_MASTER_KEY is required when DEV_MODE=0")
	}
	mac := hmac.New(sha256.New, pepper)
	mac.Write([]byte("cordova-node-master-key-v1"))
	copy(masterKey, mac.Sum(nil))
	return masterKey, nil
}

// NewConfig initializes auth config allowing ephemeral dev fallbacks (used by unit tests and DEV_MODE=1).
func NewConfig(pepperHex string, insecureCookies bool) (*Config, error) {
	masterKeyEnv, err := ReadSecretEnv("NODE_SECRET_MASTER_KEY")
	if err != nil {
		return nil, err
	}
	jwtKeyEnv, err := ReadSecretEnv("NODE_JWT_PRIVATE_KEY")
	if err != nil {
		return nil, err
	}
	return NewConfigStrict(pepperHex, masterKeyEnv, jwtKeyEnv, insecureCookies, true)
}

// NewConfigStrict initializes auth config, failing closed when devMode is false and any required secret is missing.
func NewConfigStrict(pepperHex, masterKeyEnv, jwtPrivKeyEnv string, insecureCookies, devMode bool) (*Config, error) {
	pepperHex = strings.TrimSpace(pepperHex)
	if !devMode && len(pepperHex) < 32 {
		return nil, errors.New("API_KEY_PEPPER / SESSION_PEPPER must be at least 32 characters when DEV_MODE=0")
	}
	pepper := []byte(pepperHex)
	if len(pepper) == 0 {
		pepper = make([]byte, 32)
		if _, err := rand.Read(pepper); err != nil {
			return nil, err
		}
	}
	masterKey, err := decodeMasterKey(strings.TrimSpace(masterKeyEnv), pepper, !devMode)
	if err != nil {
		return nil, err
	}

	var priv ed25519.PrivateKey
	var pub ed25519.PublicKey
	if strings.TrimSpace(jwtPrivKeyEnv) != "" {
		priv, err = parseEd25519PrivateKey(jwtPrivKeyEnv)
		if err != nil {
			return nil, err
		}
		pub = priv.Public().(ed25519.PublicKey)
	} else {
		if !devMode {
			return nil, errors.New("NODE_JWT_PRIVATE_KEY is required when DEV_MODE=0")
		}
		pub, priv, err = ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
	}
	return &Config{
		Pepper:          pepper,
		NodeMasterKey:   masterKey,
		Ed25519Priv:     priv,
		Ed25519Pub:      pub,
		InsecureCookies: insecureCookies,
	}, nil
}

func RandomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func RandomBase32(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b), nil
}

// HashPassword hashes a password using Argon2id (C5/Security).
func HashPassword(pw string) (string, error) {
	return HashPasswordCtx(context.Background(), pw)
}

// HashPasswordCtx hashes a password using Argon2id under the global concurrency semaphore.
func HashPasswordCtx(ctx context.Context, pw string) (string, error) {
	release, err := AcquireArgonSlot(ctx)
	if err != nil {
		return "", err
	}
	defer release()

	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	dk := argon2.IDKey([]byte(pw), salt, argonTime, argonMemoryKiB, argonThreads, argonKeyLen)
	return fmt.Sprintf(
		"$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version,
		argonMemoryKiB,
		argonTime,
		argonThreads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(dk),
	), nil
}

// NeedsRehash reports whether a stored hash uses legacy scrypt or outdated Argon2id parameters.
func NeedsRehash(stored string) bool {
	if !strings.HasPrefix(stored, "$argon2id$") {
		return true
	}
	parts := strings.Split(stored, "$")
	if len(parts) != 6 {
		return true
	}
	wantParams := fmt.Sprintf("m=%d,t=%d,p=%d", argonMemoryKiB, argonTime, argonThreads)
	return parts[2] != fmt.Sprintf("v=%d", argon2.Version) || parts[3] != wantParams
}

// DummyVerifyPassword performs constant-effort Argon2id work to prevent username-enumeration timing leaks.
func DummyVerifyPassword(pw string) {
	_ = DummyVerifyPasswordCtx(context.Background(), pw)
}

// DummyVerifyPasswordCtx performs bounded constant-effort Argon2id work.
func DummyVerifyPasswordCtx(ctx context.Context, pw string) error {
	release, err := AcquireArgonSlot(ctx)
	if err != nil {
		return err
	}
	defer release()
	_ = argon2.IDKey([]byte(pw), dummyArgonSalt, argonTime, argonMemoryKiB, argonThreads, argonKeyLen)
	return nil
}

func VerifyPassword(pw, stored string) bool {
	ok, _ := VerifyPasswordCtx(context.Background(), pw, stored)
	return ok
}

func VerifyPasswordCtx(ctx context.Context, pw, stored string) (bool, error) {
	if strings.HasPrefix(stored, "$argon2id$") {
		parts := strings.Split(stored, "$")
		if len(parts) != 6 || parts[2] != fmt.Sprintf("v=%d", argon2.Version) {
			return false, nil
		}
		var mem, tm uint32
		var thr uint64
		for _, kv := range strings.Split(parts[3], ",") {
			p := strings.SplitN(kv, "=", 2)
			if len(p) != 2 {
				return false, nil
			}
			v, err := strconv.ParseUint(p[1], 10, 32)
			if err != nil {
				return false, nil
			}
			switch p[0] {
			case "m":
				mem = uint32(v)
			case "t":
				tm = uint32(v)
			case "p":
				thr = v
			}
		}
		if mem == 0 || mem > 256*1024 || tm == 0 || tm > 16 || thr == 0 || thr > 255 {
			return false, nil
		}
		salt, err1 := base64.RawStdEncoding.DecodeString(parts[4])
		want, err2 := base64.RawStdEncoding.DecodeString(parts[5])
		keyLen := len(want)
		if err1 != nil || err2 != nil || len(salt) == 0 || keyLen <= 0 || keyLen > 1024 {
			return false, nil
		}
		release, err := AcquireArgonSlot(ctx)
		if err != nil {
			return false, err
		}
		defer release()
		dk := argon2.IDKey([]byte(pw), salt, tm, mem, uint8(thr), uint32(keyLen)) // #nosec G115 -- keyLen explicitly bounded to [1, 1024] above
		return subtle.ConstantTimeCompare(dk, want) == 1, nil
	}

	// Legacy scrypt format (<salt_hex>:<hash_hex>) for smooth migration.
	parts := strings.SplitN(stored, ":", 2)
	if len(parts) != 2 {
		return false, nil
	}
	salt, err1 := hex.DecodeString(parts[0])
	want, err2 := hex.DecodeString(parts[1])
	if err1 != nil || err2 != nil {
		return false, nil
	}
	release, err := AcquireArgonSlot(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	dk, err := scrypt.Key([]byte(pw), salt, 32768, 8, 1, len(want))
	if err != nil {
		return false, nil
	}
	return subtle.ConstantTimeCompare(dk, want) == 1, nil
}

func (c *Config) HashWithPepper(secret string) string {
	mac := hmac.New(sha256.New, c.Pepper)
	mac.Write([]byte(secret))
	return hex.EncodeToString(mac.Sum(nil))
}

func SHA256Hex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func (c *Config) HashRecoveryCode(code string) string {
	normalized := strings.ToLower(strings.TrimSpace(code))
	return c.HashWithPepper("recovery:" + normalized)
}

func (c *Config) GenerateRecoveryCodes(n int) (plain []string, hashes []string, err error) {
	plain = make([]string, n)
	hashes = make([]string, n)
	for i := 0; i < n; i++ {
		raw, err := RandomHex(16)
		if err != nil {
			return nil, nil, err
		}
		code := "crv_" + raw
		plain[i] = code
		hashes[i] = c.HashRecoveryCode(code)
	}
	return plain, hashes, nil
}

func VerifyNodeProof(nodeSecret, nodeID, nonce, proofHex string) bool {
	msg := "cordova-node-auth-v1\n" + nodeID + "\n" + nonce
	mac := hmac.New(sha256.New, []byte(nodeSecret))
	mac.Write([]byte(msg))
	expected := hex.EncodeToString(mac.Sum(nil))
	return subtle.ConstantTimeCompare([]byte(expected), []byte(strings.ToLower(proofHex))) == 1
}

func ComputeNodeProof(nodeSecret, nodeID, nonce string) string {
	msg := "cordova-node-auth-v1\n" + nodeID + "\n" + nonce
	mac := hmac.New(sha256.New, []byte(nodeSecret))
	mac.Write([]byte(msg))
	return hex.EncodeToString(mac.Sum(nil))
}

type NodeJWTClaims struct {
	Iss           string `json:"iss"`
	Aud           string `json:"aud"`
	Sub           string `json:"sub"`
	SecretVersion int    `json:"secret_version"`
	JTI           string `json:"jti"`
	Iat           int64  `json:"iat"`
	Exp           int64  `json:"exp"`
}

func (c *Config) MintNodeJWT(nodeID string, secretVersion int, jti string, now time.Time) (string, time.Time, error) {
	exp := now.Add(5 * time.Minute)
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"EdDSA","typ":"JWT"}`))
	claims := NodeJWTClaims{
		Iss:           "cordova",
		Aud:           "cordova-node-ws",
		Sub:           nodeID,
		SecretVersion: secretVersion,
		JTI:           jti,
		Iat:           now.Unix(),
		Exp:           exp.Unix(),
	}
	cb, err := json.Marshal(claims)
	if err != nil {
		return "", time.Time{}, err
	}
	payload := base64.RawURLEncoding.EncodeToString(cb)
	signingInput := hdr + "." + payload
	sig := ed25519.Sign(c.Ed25519Priv, []byte(signingInput))
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), exp, nil
}

func (c *Config) VerifyNodeJWT(token string, now time.Time) (*NodeJWTClaims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("malformed jwt")
	}
	hb, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, err
	}
	var hdr struct {
		Alg string `json:"alg"`
	}
	if err := json.Unmarshal(hb, &hdr); err != nil || hdr.Alg != "EdDSA" {
		return nil, errors.New("unsupported jwt alg")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, err
	}
	if !ed25519.Verify(c.Ed25519Pub, []byte(parts[0]+"."+parts[1]), sig) {
		return nil, errors.New("invalid jwt signature")
	}
	cb, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, err
	}
	var claims NodeJWTClaims
	if err := json.Unmarshal(cb, &claims); err != nil {
		return nil, err
	}
	if claims.Iss != "cordova" || claims.Aud != "cordova-node-ws" || strings.TrimSpace(claims.Sub) == "" || strings.TrimSpace(claims.JTI) == "" {
		return nil, errors.New("invalid iss/aud/sub/jti")
	}
	const skew = 30
	if now.Unix() > claims.Exp+skew || now.Unix() < claims.Iat-skew {
		return nil, errors.New("jwt expired or not yet valid")
	}
	return &claims, nil
}

// TOTP (RFC 6238, SHA1, 6 digits, 30s period)
func TOTPCode(secretBase32 string, at time.Time) (string, error) {
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(strings.TrimSpace(secretBase32)))
	if err != nil {
		return "", err
	}
	unixSec := at.Unix()
	if unixSec < 0 {
		unixSec = 0
	}
	counter := uint64(unixSec / 30)
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], counter)
	mac := hmac.New(sha1.New, key)
	mac.Write(buf[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	code := (uint32(sum[offset]&0x7f) << 24) |
		(uint32(sum[offset+1]) << 16) |
		(uint32(sum[offset+2]) << 8) |
		uint32(sum[offset+3])
	return fmt.Sprintf("%06d", code%1000000), nil
}

// VerifyTOTP validates a 6-digit TOTP code across [-1, 0, +1] 30-second steps and returns the matched step counter for replay tracking.
func VerifyTOTP(secretBase32, code string, now time.Time) (bool, int64) {
	code = strings.TrimSpace(code)
	if len(code) != 6 {
		return false, 0
	}
	for _, delta := range []int64{-1, 0, 1} {
		step := now.Unix()/30 + delta
		if step < 0 {
			continue
		}
		want, err := TOTPCode(secretBase32, time.Unix(step*30, 0).UTC())
		if err == nil && subtle.ConstantTimeCompare([]byte(want), []byte(code)) == 1 {
			return true, step
		}
	}
	return false, 0
}

func BuildOTPAuthURI(username, secret string) string {
	return fmt.Sprintf("otpauth://totp/Cordova:%s?secret=%s&issuer=Cordova", url.PathEscape(username), url.QueryEscape(secret))
}

// EncryptNodeSecret encrypts a node secret with AES-256-GCM using NodeMasterKey.
func (c *Config) EncryptNodeSecret(plain string) (string, error) {
	block, err := aes.NewCipher(c.NodeMasterKey)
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
	sealed := gcm.Seal(nonce, nonce, []byte(plain), nil)
	return "gcm1:" + base64.RawURLEncoding.EncodeToString(sealed), nil
}

// DecryptNodeSecret decrypts a node secret encrypted by EncryptNodeSecret.
func (c *Config) DecryptNodeSecret(stored string) (string, error) {
	if !strings.HasPrefix(stored, "gcm1:") {
		return "", errors.New("invalid encrypted node secret format")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(stored, "gcm1:"))
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(c.NodeMasterKey)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	ns := gcm.NonceSize()
	if len(raw) < ns {
		return "", errors.New("ciphertext too short")
	}
	plain, err := gcm.Open(nil, raw[:ns], raw[ns:], nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}
