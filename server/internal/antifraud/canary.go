package antifraud

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

type Canary struct {
	ID             string
	Version        string
	A              int64
	B              int64
	C              int64
	ExpectedSum    int64
	ExpectedParity string
	Nonce          string
	Prompt         string
}

// GenerateCanary creates a randomized property-tested arithmetic + JSON canary (never fixed byte-identical prose).
func GenerateCanary(rngBytes []byte) Canary {
	if len(rngBytes) < 16 {
		rngBytes = make([]byte, 16)
		_, _ = rand.Read(rngBytes)
	}
	a := int64(binary.BigEndian.Uint16(rngBytes[0:2])%900) + 100
	b := int64(binary.BigEndian.Uint16(rngBytes[2:4])%90) + 10
	c := int64(binary.BigEndian.Uint16(rngBytes[4:6])%500) + 1
	nonce := hex.EncodeToString(rngBytes[6:12])
	sum := (a * b) + c
	parity := "odd"
	if sum%2 == 0 {
		parity = "even"
	}
	prompt := fmt.Sprintf(
		"Compute (%d * %d) + %d. Reply with strictly valid JSON matching {\"sum\": <integer>, \"parity\": \"even\"|\"odd\", \"nonce\": %q}.",
		a, b, c, nonce,
	)
	return Canary{
		ID:             hex.EncodeToString(rngBytes[12:16]),
		Version:        "canary-v1",
		A:              a,
		B:              b,
		C:              c,
		ExpectedSum:    sum,
		ExpectedParity: parity,
		Nonce:          nonce,
		Prompt:         prompt,
	}
}

// VerifyCanary checks semantic & syntactic JSON invariants rather than brittle string matching.
func VerifyCanary(c Canary, output string) (bool, string) {
	trimmed := strings.TrimSpace(output)
	start := strings.IndexByte(trimmed, '{')
	end := strings.LastIndexByte(trimmed, '}')
	if start < 0 || end <= start {
		return false, "no_json_object"
	}
	var parsed struct {
		Sum    *int64 `json:"sum"`
		Parity string `json:"parity"`
		Nonce  string `json:"nonce"`
	}
	if err := json.Unmarshal([]byte(trimmed[start:end+1]), &parsed); err != nil {
		return false, "invalid_json"
	}
	if parsed.Sum == nil || *parsed.Sum != c.ExpectedSum {
		return false, "wrong_sum"
	}
	if strings.ToLower(strings.TrimSpace(parsed.Parity)) != c.ExpectedParity {
		return false, "wrong_parity"
	}
	if strings.TrimSpace(parsed.Nonce) != c.Nonce {
		return false, "wrong_nonce"
	}
	return true, ""
}
