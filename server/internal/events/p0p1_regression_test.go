package events

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
)

func generateTestCertPair(t *testing.T, dir string) (certPath, keyPath string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "cordova-test-client"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	certPath = filepath.Join(dir, "client.crt")
	keyPath = filepath.Join(dir, "client.key")

	cf, err := os.Create(certPath)
	if err != nil {
		t.Fatalf("create cert file: %v", err)
	}
	if err := pem.Encode(cf, &pem.Block{Type: "CERTIFICATE", Bytes: der}); err != nil {
		t.Fatalf("encode cert: %v", err)
	}
	_ = cf.Close()

	kb, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	kf, err := os.Create(keyPath)
	if err != nil {
		t.Fatalf("create key file: %v", err)
	}
	if err := pem.Encode(kf, &pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}); err != nil {
		t.Fatalf("encode key: %v", err)
	}
	_ = kf.Close()
	return certPath, keyPath
}

// Regression test for C-1 (Go side): Kafka client mTLS cert/key pair validation and loading.
func TestFranzConfigMTLSValidation(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath := generateTestCertPair(t, dir)

	// Valid pair succeeds and builds client options.
	opts, err := franzOptsFromConfig(FranzConfig{
		Brokers:     []string{"127.0.0.1:9092"},
		TLSCAFile:   certPath,
		TLSCertFile: certPath,
		TLSKeyFile:  keyPath,
	})
	if err != nil {
		t.Fatalf("expected valid mTLS config to succeed, got %v", err)
	}
	if len(opts) == 0 {
		t.Fatal("expected non-empty franz-go opts")
	}

	// Partial pair (cert only) fails.
	if _, err := franzOptsFromConfig(FranzConfig{
		Brokers:     []string{"127.0.0.1:9092"},
		TLSCertFile: certPath,
	}); err == nil {
		t.Fatal("expected error when only KAFKA_TLS_CERT is set")
	}

	// Partial pair (key only) fails.
	if _, err := franzOptsFromConfig(FranzConfig{
		Brokers:    []string{"127.0.0.1:9092"},
		TLSKeyFile: keyPath,
	}); err == nil {
		t.Fatal("expected error when only KAFKA_TLS_KEY is set")
	}

	// Invalid PEM fails.
	badCert := filepath.Join(dir, "bad.crt")
	badKey := filepath.Join(dir, "bad.key")
	_ = os.WriteFile(badCert, []byte("not-a-cert"), 0o600)
	_ = os.WriteFile(badKey, []byte("not-a-key"), 0o600)
	if _, err := franzOptsFromConfig(FranzConfig{
		Brokers:     []string{"127.0.0.1:9092"},
		TLSCertFile: badCert,
		TLSKeyFile:  badKey,
	}); err == nil {
		t.Fatal("expected error on invalid PEM cert/key")
	}

	// Env var wiring in FranzConfigFromEnv.
	t.Setenv("KAFKA_TLS_CERT", certPath)
	t.Setenv("KAFKA_TLS_KEY", keyPath)
	t.Setenv("KAFKA_TLS_CA", certPath)
	cfg, err := FranzConfigFromEnv([]string{"127.0.0.1:9092"})
	if err != nil {
		t.Fatalf("FranzConfigFromEnv: %v", err)
	}
	if cfg.TLSCertFile != certPath || cfg.TLSKeyFile != keyPath {
		t.Fatalf("unexpected mTLS env paths: %+v", cfg)
	}

	// Verify loaded key pair works with tls.Config.MinVersion TLS 1.2.
	pair, err := tls.LoadX509KeyPair(cfg.TLSCertFile, cfg.TLSKeyFile)
	if err != nil || len(pair.Certificate) == 0 {
		t.Fatalf("expected valid client certificate pair, err=%v", err)
	}
}

// Regression test for GOL-H8: failure on partition 0 must not drop partition 1 records.
func TestProcessPartitionBatchesIsolatesFailures(t *testing.T) {
	p0r0 := &kgo.Record{Topic: TopicNodeEvents, Partition: 0, Offset: 0}
	p0r1 := &kgo.Record{Topic: TopicNodeEvents, Partition: 0, Offset: 1}
	p0r2 := &kgo.Record{Topic: TopicNodeEvents, Partition: 0, Offset: 2}
	p1r0 := &kgo.Record{Topic: TopicNodeEvents, Partition: 1, Offset: 0}
	p1r1 := &kgo.Record{Topic: TopicNodeEvents, Partition: 1, Offset: 1}

	batches := []PartitionRecords{
		{Topic: TopicNodeEvents, Partition: 0, Records: []*kgo.Record{p0r0, p0r1, p0r2}},
		{Topic: TopicNodeEvents, Partition: 1, Records: []*kgo.Record{p1r0, p1r1}},
	}

	var committed []string
	var seeked []string
	sentinel := errors.New("poison on p0@1")

	err := ProcessPartitionBatches(context.Background(), batches,
		func(_ context.Context, rec *kgo.Record) error {
			if rec.Partition == 0 && rec.Offset == 1 {
				return sentinel
			}
			return nil
		},
		func(rec *kgo.Record) {
			seeked = append(seeked, string(rune('0'+rec.Partition))+"@"+string(rune('0'+rec.Offset)))
		},
		func(_ context.Context, recs ...*kgo.Record) error {
			for _, rec := range recs {
				committed = append(committed, string(rune('0'+rec.Partition))+"@"+string(rune('0'+rec.Offset)))
			}
			return nil
		},
	)
	if !errors.Is(err, sentinel) {
		t.Fatalf("expected sentinel error, got %v", err)
	}
	if len(seeked) != 1 || seeked[0] != "0@1" {
		t.Fatalf("expected only 0@1 seeked, got %v", seeked)
	}
	wantCommitted := []string{"0@0", "1@0", "1@1"}
	if len(committed) != len(wantCommitted) {
		t.Fatalf("expected committed=%v, got %v", wantCommitted, committed)
	}
	for i := range wantCommitted {
		if committed[i] != wantCommitted[i] {
			t.Fatalf("committed[%d]=%q want %q (all=%v)", i, committed[i], wantCommitted[i], committed)
		}
	}
}

// Regression test for GOL-H8: exponential backoff caps properly.
func TestNextBackoffCapsExponentially(t *testing.T) {
	d := NextBackoff(0)
	if d != 200*time.Millisecond {
		t.Fatalf("expected initial 200ms, got %v", d)
	}
	if got := NextBackoff(d); got != 400*time.Millisecond {
		t.Fatalf("expected 400ms, got %v", got)
	}
	for i := 0; i < 20; i++ {
		d = NextBackoff(d)
	}
	if d != 30*time.Second {
		t.Fatalf("expected cap at 30s, got %v", d)
	}
}
