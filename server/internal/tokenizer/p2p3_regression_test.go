package tokenizer

import (
	"strings"
	"testing"
)

func TestMinimalChildEnvExcludesSecrets(t *testing.T) {
	t.Setenv("TOKENIZER_SECRET", "super-secret-value")
	t.Setenv("API_KEY_PEPPER", "pepper-secret-value")
	env := minimalChildEnv("test-api-key")
	foundKey := false
	for _, entry := range env {
		if strings.HasPrefix(entry, "TOKENIZER_SECRET=") || strings.HasPrefix(entry, "API_KEY_PEPPER=") {
			t.Fatalf("secret leaked into child env: %s", entry)
		}
		if entry == "LLAMA_API_KEY=test-api-key" {
			foundKey = true
		}
	}
	if !foundKey {
		t.Fatal("expected LLAMA_API_KEY in child env")
	}
}
