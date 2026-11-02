package redact

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"
)

func TestTextRedactsConfiguredSecretClasses(t *testing.T) {
	input := "-----BEGIN RSA PRIVATE KEY-----abc-----END RSA PRIVATE KEY----- sk-ant-12345678901234567890 ghp_12345678901234567890 Authorization: Bearer abcdefgh API_KEY=abcdefghijk"
	got := Text(input)
	for _, want := range []string{"[REDACTED:PRIVATE_KEY]", "[REDACTED:TOKEN]", "[REDACTED:AUTH]", "[REDACTED:SECRET]"} {
		if !contains(got, want) {
			t.Fatalf("missing %s in %q", want, got)
		}
	}
	for _, secret := range []string{"BEGIN RSA", "sk-ant-", "ghp_123", "Bearer abcdefgh", "API_KEY=abcdefghijk"} {
		if contains(got, secret) {
			t.Fatalf("secret remained (%s): %q", secret, got)
		}
	}
}

func TestRedactSecretsPreservesSourceFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "native.jsonl")
	source := []byte(`{"text":"sk-12345678901234567890"}`)
	if err := os.WriteFile(path, source, 0o600); err != nil {
		t.Fatal(err)
	}
	before := sha256.Sum256(source)
	redacted := Text(string(source))
	if redacted == string(source) || !contains(redacted, "[REDACTED:TOKEN]") {
		t.Fatalf("redacted = %q", redacted)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := sha256.Sum256(after); got != before {
		t.Fatal("source file changed")
	}
}

func contains(s, sub string) bool { return len(sub) > 0 && len(s) >= len(sub) && index(s, sub) >= 0 }
func index(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
