package store_test

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/johnlrt/deliciouscow/server/internal/store"
)

func TestBuildRedisOptionsACLAndTLS(t *testing.T) {
	t.Setenv("REDIS_USERNAME", "cordova-server")
	t.Setenv("REDIS_TLS_ENABLED", "0")

	opts, err := store.BuildRedisOptions("redis:6379", "secret-pw", 0)
	if err != nil {
		t.Fatalf("unexpected err without TLS: %v", err)
	}
	if opts.Username != "cordova-server" || opts.Password != "secret-pw" || opts.TLSConfig != nil {
		t.Fatalf("unexpected non-TLS options: %+v", opts)
	}

	// Missing CA file fails closed.
	t.Setenv("REDIS_TLS_ENABLED", "1")
	t.Setenv("REDIS_TLS_CA", filepath.Join(t.TempDir(), "missing.crt"))
	if _, err := store.BuildRedisOptions("redis:6379", "secret-pw", 0); err == nil {
		t.Fatal("expected missing REDIS_TLS_CA to fail closed")
	}

	// Mismatched cert without key fails closed.
	dir := t.TempDir()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "redis-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IsCA:         true,
		KeyUsage:     x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	caPath := filepath.Join(dir, "ca.crt")
	keyPath := filepath.Join(dir, "client.key")
	_ = os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	_ = os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600)

	t.Setenv("REDIS_TLS_CA", caPath)
	t.Setenv("REDIS_TLS_CERT", caPath)
	t.Setenv("REDIS_TLS_KEY", "")
	if _, err := store.BuildRedisOptions("redis:6379", "secret-pw", 0); err == nil {
		t.Fatal("expected cert without key to fail closed")
	}

	t.Setenv("REDIS_TLS_KEY", keyPath)
	tlsOpts, err := store.BuildRedisOptions("redis:6379", "secret-pw", 0)
	if err != nil {
		t.Fatalf("expected valid TLS options: %v", err)
	}
	if tlsOpts.TLSConfig == nil || tlsOpts.TLSConfig.MinVersion != tls.VersionTLS12 || tlsOpts.TLSConfig.RootCAs == nil || len(tlsOpts.TLSConfig.Certificates) != 1 {
		t.Fatalf("expected populated mTLS config, got %+v", tlsOpts.TLSConfig)
	}
}
