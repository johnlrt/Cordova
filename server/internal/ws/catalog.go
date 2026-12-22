package ws

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	contracts "github.com/johnlrt/deliciouscow/contracts/generated/go"
	"github.com/johnlrt/deliciouscow/server/internal/tokenizer"
	"github.com/johnlrt/deliciouscow/server/internal/types"
)

// ModelDefinitionFromModel strips server-only fields (such as availability) to produce
// a strict C3 ModelDefinition matching contracts/ws/v1.schema.json.
func ModelDefinitionFromModel(m types.Model) contracts.ModelDefinition {
	return contracts.ModelDefinition{
		ID:                           m.ID,
		Object:                       m.Object,
		Created:                      m.Created,
		OwnedBy:                      m.OwnedBy,
		ContextTokens:                m.ContextTokens,
		MaxOutputTokens:              m.MaxOutputTokens,
		InputRatePiconeroPerMillion:  m.InputRatePiconeroPerMillion,
		OutputRatePiconeroPerMillion: m.OutputRatePiconeroPerMillion,
		OwnerShareBps:                m.OwnerShareBps,
		PriceVersion:                 m.PriceVersion,
	}
}

// CanonicalManifestSigningMessage returns the canonical UTF-8 JSON bytes signed by Ed25519,
// matching node/crates/model-manager::manifest_signing_message:
// - removes root "signature"
// - recursively sorts object keys lexicographically (UTF-8 byte order)
// - compact JSON with no whitespace, no trailing newline, and no HTML escaping.
func CanonicalManifestSigningMessage(m contracts.CatalogManifest) ([]byte, error) {
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("marshal catalog manifest: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, fmt.Errorf("decode catalog manifest for canonicalization: %w", err)
	}
	delete(obj, "signature")

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(obj); err != nil {
		return nil, fmt.Errorf("encode canonical catalog manifest: %w", err)
	}
	out := buf.Bytes()
	if len(out) > 0 && out[len(out)-1] == '\n' {
		out = out[:len(out)-1]
	}
	return out, nil
}

// SignCatalogManifest computes and populates the standard padded base64 Ed25519 signature
// over CanonicalManifestSigningMessage(m).
func SignCatalogManifest(m *contracts.CatalogManifest, priv ed25519.PrivateKey) error {
	if m == nil {
		return errors.New("catalog manifest is nil")
	}
	if len(priv) != ed25519.PrivateKeySize {
		return fmt.Errorf("invalid Ed25519 private key length %d", len(priv))
	}
	msg, err := CanonicalManifestSigningMessage(*m)
	if err != nil {
		return err
	}
	sig := ed25519.Sign(priv, msg)
	m.Signature = base64.StdEncoding.EncodeToString(sig)
	return nil
}

// VerifyCatalogManifestSignature verifies m.Signature against pub using the canonical
// JSON signing message expected by node/crates/model-manager.
func VerifyCatalogManifestSignature(m contracts.CatalogManifest, pub ed25519.PublicKey) error {
	if len(pub) != ed25519.PublicKeySize {
		return fmt.Errorf("invalid Ed25519 public key length %d", len(pub))
	}
	sigRaw := strings.TrimSpace(m.Signature)
	if sigRaw == "" {
		return errors.New("manifest signature is empty")
	}
	sig, err := base64.StdEncoding.Strict().DecodeString(sigRaw)
	if err != nil {
		return fmt.Errorf("decode manifest base64 signature: %w", err)
	}
	if len(sig) != ed25519.SignatureSize {
		return fmt.Errorf("manifest signature must be %d bytes, got %d", ed25519.SignatureSize, len(sig))
	}
	msg, err := CanonicalManifestSigningMessage(m)
	if err != nil {
		return err
	}
	if !ed25519.Verify(pub, msg, sig) {
		return errors.New("manifest Ed25519 signature verification failed")
	}
	return nil
}

// ParseCatalogPublicKeyHex parses a 64-character hex-encoded 32-byte Ed25519 public key.
func ParseCatalogPublicKeyHex(hexStr string) (ed25519.PublicKey, error) {
	raw, err := hex.DecodeString(strings.TrimSpace(hexStr))
	if err != nil {
		return nil, fmt.Errorf("decode catalog public key hex: %w", err)
	}
	if len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("catalog public key must be %d bytes, got %d", ed25519.PublicKeySize, len(raw))
	}
	return ed25519.PublicKey(raw), nil
}

// ValidateCatalogManifest checks that m satisfies all structural constraints of
// CatalogManifest in contracts/ws/v1.schema.json.
func ValidateCatalogManifest(m contracts.CatalogManifest) error {
	if !contracts.IsValidModelSlug(m.Model.ID) {
		return fmt.Errorf("invalid model id %q", m.Model.ID)
	}
	if m.Model.Object != "model" {
		return fmt.Errorf("model.object must be \"model\", got %q", m.Model.Object)
	}
	if m.Model.Created < 0 {
		return fmt.Errorf("model.created must be >= 0, got %d", m.Model.Created)
	}
	if m.Model.OwnedBy != "cordova" {
		return fmt.Errorf("model.owned_by must be \"cordova\", got %q", m.Model.OwnedBy)
	}
	if m.Model.ContextTokens < 1 {
		return fmt.Errorf("model.context_tokens must be >= 1, got %d", m.Model.ContextTokens)
	}
	if m.Model.MaxOutputTokens < 1 {
		return fmt.Errorf("model.max_output_tokens must be >= 1, got %d", m.Model.MaxOutputTokens)
	}
	if _, err := contracts.ParseMoney(string(m.Model.InputRatePiconeroPerMillion)); err != nil {
		return fmt.Errorf("model.input_rate_piconero_per_million: %w", err)
	}
	if _, err := contracts.ParseMoney(string(m.Model.OutputRatePiconeroPerMillion)); err != nil {
		return fmt.Errorf("model.output_rate_piconero_per_million: %w", err)
	}
	if m.Model.OwnerShareBps < 0 || m.Model.OwnerShareBps > 10000 {
		return fmt.Errorf("model.owner_share_bps must be in [0,10000], got %d", m.Model.OwnerShareBps)
	}
	if _, err := contracts.ParseID(m.Model.PriceVersion); err != nil {
		return fmt.Errorf("model.price_version: %w", err)
	}
	u, err := url.Parse(strings.TrimSpace(m.ArtifactURL))
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("artifact_url must be a valid https:// URI, got %q", m.ArtifactURL)
	}
	if !tokenizer.IsSHA256Hex(string(m.ArtifactSHA256)) {
		return errors.New("artifact_sha256 must be a 64-char lowercase hex SHA-256 digest")
	}
	if m.ArtifactSizeBytes < 1 {
		return fmt.Errorf("artifact_size_bytes must be >= 1, got %d", m.ArtifactSizeBytes)
	}
	if !tokenizer.IsSHA256Hex(string(m.TokenizerSHA256)) {
		return errors.New("tokenizer_sha256 must be a 64-char lowercase hex SHA-256 digest")
	}
	if !tokenizer.IsSHA256Hex(string(m.TemplateSHA256)) {
		return errors.New("template_sha256 must be a 64-char lowercase hex SHA-256 digest")
	}
	if len(m.LlamaCommit) < 7 || len(m.LlamaCommit) > 64 {
		return fmt.Errorf("llama_commit length must be in [7,64], got %d", len(m.LlamaCommit))
	}
	if m.MinMemoryBytes < 1 {
		return fmt.Errorf("min_memory_bytes must be >= 1, got %d", m.MinMemoryBytes)
	}
	if m.MemoryPerSlotBytes < 1 {
		return fmt.Errorf("memory_per_slot_bytes must be >= 1, got %d", m.MemoryPerSlotBytes)
	}
	if strings.TrimSpace(m.LicenseSPDX) == "" {
		return errors.New("license_spdx must not be empty")
	}
	if _, err := contracts.ParseID(m.Version); err != nil {
		return fmt.Errorf("version: %w", err)
	}
	sigRaw := strings.TrimSpace(m.Signature)
	if sigRaw == "" {
		return errors.New("signature must not be empty")
	}
	sigBytes, err := base64.StdEncoding.Strict().DecodeString(sigRaw)
	if err != nil || len(sigBytes) != ed25519.SignatureSize {
		return errors.New("signature must be standard base64-encoded 64-byte Ed25519 signature")
	}
	return nil
}

// LoadCatalogManifestsFile reads and strictly validates signed CatalogManifest JSON from disk.
// It accepts a single CatalogManifest object, a JSON array of CatalogManifest objects,
// or a WsCatalogSnapshotPayload wrapper. If expectedVersion is non-empty, every manifest
// version (and snapshot wrapper version, if present) must match it. If pub is non-nil,
// every manifest Ed25519 signature is verified against pub.
func LoadCatalogManifestsFile(path, expectedVersion string, pub ed25519.PublicKey) ([]contracts.CatalogManifest, error) {
	cleanPath := filepath.Clean(strings.TrimSpace(path))
	data, err := os.ReadFile(cleanPath) // #nosec G703 -- operator-configured catalog manifest file path
	if err != nil {
		return nil, fmt.Errorf("read catalog manifests file: %w", err)
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, errors.New("catalog manifests file is empty")
	}

	var manifests []contracts.CatalogManifest
	switch trimmed[0] {
	case '[':
		if err := contracts.DecodeStrictJSON(trimmed, MaxFrameBytes, &manifests); err != nil {
			return nil, fmt.Errorf("decode catalog manifest array: %w", err)
		}
	case '{':
		var probe map[string]json.RawMessage
		if err := contracts.DecodeStrictJSON(trimmed, MaxFrameBytes, &probe); err != nil {
			return nil, fmt.Errorf("decode catalog manifest object: %w", err)
		}
		if _, isSnapshot := probe["models"]; isSnapshot {
			var snap contracts.WsCatalogSnapshotPayload
			if err := contracts.DecodeStrictJSON(trimmed, MaxFrameBytes, &snap); err != nil {
				return nil, fmt.Errorf("decode catalog snapshot payload: %w", err)
			}
			if _, err := contracts.ParseID(snap.Version); err != nil {
				return nil, fmt.Errorf("snapshot version: %w", err)
			}
			if expectedVersion != "" && snap.Version != expectedVersion {
				return nil, fmt.Errorf("catalog snapshot version %q does not match expected %q", snap.Version, expectedVersion)
			}
			manifests = snap.Models
		} else {
			var single contracts.CatalogManifest
			if err := contracts.DecodeStrictJSON(trimmed, MaxFrameBytes, &single); err != nil {
				return nil, fmt.Errorf("decode catalog manifest: %w", err)
			}
			manifests = []contracts.CatalogManifest{single}
		}
	default:
		return nil, errors.New("catalog manifests file must contain a JSON object or array")
	}

	seen := make(map[string]struct{}, len(manifests))
	for i, m := range manifests {
		if err := ValidateCatalogManifest(m); err != nil {
			return nil, fmt.Errorf("manifest[%d]: %w", i, err)
		}
		if expectedVersion != "" && m.Version != expectedVersion {
			return nil, fmt.Errorf("manifest[%d] (%s) version %q does not match expected %q", i, m.Model.ID, m.Version, expectedVersion)
		}
		if _, dup := seen[m.Model.ID]; dup {
			return nil, fmt.Errorf("duplicate manifest model id %q", m.Model.ID)
		}
		seen[m.Model.ID] = struct{}{}
		if pub != nil {
			if err := VerifyCatalogManifestSignature(m, pub); err != nil {
				return nil, fmt.Errorf("manifest[%d] (%s): %w", i, m.Model.ID, err)
			}
		}
	}
	if manifests == nil {
		manifests = []contracts.CatalogManifest{}
	}
	return manifests, nil
}
