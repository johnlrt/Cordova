package tokenizer

import (
	"strings"
	"unicode/utf8"

	"github.com/johnlrt/deliciouscow/server/internal/types"
)

type ChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Tokenizer defines the trusted server-side tokenization boundary (C9).
// In M1, SimpleEstimator provides deterministic token counts; production swaps in llama.cpp helper.
type Tokenizer interface {
	CountInput(modelID string, messages []ChatMessage) (int, []int, error)
	CountOutput(modelID string, text string) (int, error)
}

// ModelPin binds a catalog model ID to its expected tokenizer and chat-template SHA-256 digests.
type ModelPin struct {
	TokenizerSHA256 string
	TemplateSHA256  string
}

// PrepareResult carries tokenized input along with whether model tokenization is cryptographically verified.
type PrepareResult struct {
	InputTokens     int
	InputTokenIDs   []int
	Verified        bool
	TokenizerSHA256 string
	TemplateSHA256  string
}

// VerifiedTokenizer is optionally implemented by tokenizers that can report verification status.
type VerifiedTokenizer interface {
	PrepareInput(modelID string, messages []ChatMessage) (PrepareResult, error)
}

// PrepareInput tokenizes messages and reports whether tokenization for modelID is verified.
// Tokenizers that do not implement VerifiedTokenizer are treated as unverified (non-billable).
func PrepareInput(tok Tokenizer, modelID string, messages []ChatMessage) (PrepareResult, error) {
	if vt, ok := tok.(VerifiedTokenizer); ok {
		return vt.PrepareInput(modelID, messages)
	}
	n, ids, err := tok.CountInput(modelID, messages)
	if err != nil {
		return PrepareResult{}, err
	}
	return PrepareResult{
		InputTokens:   n,
		InputTokenIDs: ids,
		Verified:      false,
	}, nil
}

// IsSHA256Hex reports whether s is a valid 64-character lowercase hex SHA-256 digest.
func IsSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

type SimpleEstimator struct{}

func (s SimpleEstimator) PrepareInput(modelID string, messages []ChatMessage) (PrepareResult, error) {
	n, ids, err := s.CountInput(modelID, messages)
	if err != nil {
		return PrepareResult{}, err
	}
	return PrepareResult{
		InputTokens:   n,
		InputTokenIDs: ids,
		Verified:      false,
	}, nil
}

func (SimpleEstimator) CountInput(_ string, messages []ChatMessage) (int, []int, error) {
	var b strings.Builder
	for _, m := range messages {
		b.WriteString(m.Role)
		b.WriteString(": ")
		b.WriteString(m.Content)
		b.WriteByte('\n')
	}
	runes := utf8.RuneCountInString(b.String())
	n := (runes + 3) / 4
	if n < 1 {
		n = 1
	}
	// Synthetic deterministic token IDs for M1 wire contract
	ids := make([]int, n)
	for i := range ids {
		ids[i] = 100 + (i % 30000)
	}
	return n, ids, nil
}

func (SimpleEstimator) CountOutput(_ string, text string) (int, error) {
	if text == "" {
		return 0, nil
	}
	runes := utf8.RuneCountInString(text)
	n := (runes + 3) / 4
	if n < 1 {
		n = 1
	}
	return n, nil
}

func DefaultCatalog() []types.Model {
	return []types.Model{
		{
			ID:                           "cordova-chat-small-v1",
			Object:                       "model",
			Created:                      0,
			OwnedBy:                      "cordova",
			ContextTokens:                8192,
			MaxOutputTokens:              2048,
			Availability:                 "unavailable",
			InputRatePiconeroPerMillion:  types.ContractMoney(10_000_000_000),
			OutputRatePiconeroPerMillion: types.ContractMoney(20_000_000_000),
			OwnerShareBps:                8000,
			PriceVersion:                 "00000000-0000-4000-8000-000000000001",
		},
	}
}

func makeDevCatalogModel(id string) types.Model {
	return types.Model{
		ID:                           id,
		Object:                       "model",
		Created:                      0,
		OwnedBy:                      "cordova",
		ContextTokens:                8192,
		MaxOutputTokens:              2048,
		Availability:                 "unavailable",
		InputRatePiconeroPerMillion:  types.ContractMoney(10_000_000_000),
		OutputRatePiconeroPerMillion: types.ContractMoney(20_000_000_000),
		OwnerShareBps:                8000,
		PriceVersion:                 "00000000-0000-4000-8000-000000000001",
	}
}

// DevCatalog returns DefaultCatalog plus development-only test models (starting with deepseek-r1:1.5b).
func DevCatalog(extraModels ...string) []types.Model {
	out := DefaultCatalog()
	seen := make(map[string]bool, len(out)+len(extraModels)+1)
	for _, m := range out {
		seen[m.ID] = true
	}
	candidates := append([]string{"deepseek-r1:1.5b"}, extraModels...)
	for _, raw := range candidates {
		id := strings.TrimSpace(raw)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, makeDevCatalogModel(id))
	}
	return out
}
