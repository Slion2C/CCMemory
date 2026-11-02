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

func TestTextRedactsPrefixedSensitiveEnvironmentKeys(t *testing.T) {
	input := "OPENAI_API_KEY=abcdefgh DATABASE_PASSWORD=hunter2! AWS_SECRET_ACCESS_KEY=aws-secret-value GITHUB_TOKEN=github-token-value"
	got := Text(input)
	for _, secret := range []string{"abcdefgh", "hunter2!", "aws-secret-value", "github-token-value"} {
		if contains(got, secret) {
			t.Fatalf("secret remained (%s): %q", secret, got)
		}
	}
	if count := stringsCount(got, "[REDACTED:SECRET]"); count != 4 {
		t.Fatalf("redacted assignment count = %d, got %q", count, got)
	}
}

func TestTextRedactsCamelCaseSensitiveKeyNames(t *testing.T) {
	input := "apiKey=api-secret accessToken=access-token clientSecret=client-secret refreshToken=refresh-token privateKey=private-key dbPassword=db-password"
	got := Text(input)
	for _, secret := range []string{"api-secret", "access-token", "client-secret", "refresh-token", "private-key", "db-password"} {
		if contains(got, secret) {
			t.Fatalf("secret remained (%s): %q", secret, got)
		}
	}
	if count := stringsCount(got, "[REDACTED:SECRET]"); count != 6 {
		t.Fatalf("redacted assignment count = %d, got %q", count, got)
	}
}

func TestTextRedactsJSONCamelCaseSensitiveKeyNames(t *testing.T) {
	input := `{"apiKey": "json-api-secret", "accessToken": "json-access-token", "clientSecret": "json-client-secret", "ordinaryKey": "public-value"}`
	got := Text(input)
	for _, secret := range []string{"json-api-secret", "json-access-token", "json-client-secret"} {
		if contains(got, secret) {
			t.Fatalf("secret remained (%s): %q", secret, got)
		}
	}
	if !contains(got, `"ordinaryKey": "public-value"`) {
		t.Fatalf("ordinary JSON key changed: %q", got)
	}
}

func TestTextRedactsYAMLCamelCaseSensitiveKeyNames(t *testing.T) {
	input := "apiKey: yaml-api-secret\naccessToken: yaml-access-token\nclientSecret: yaml-client-secret\nordinaryKey: public-value\n"
	got := Text(input)
	for _, secret := range []string{"yaml-api-secret", "yaml-access-token", "yaml-client-secret"} {
		if contains(got, secret) {
			t.Fatalf("secret remained (%s): %q", secret, got)
		}
	}
	if !contains(got, "ordinaryKey: public-value") {
		t.Fatalf("ordinary YAML key changed: %q", got)
	}
}

func TestTextDoesNotOverRedactSimilarKeyNames(t *testing.T) {
	input := "TOKEN_COUNT=12345678 SECRETARY=abcdefgh API_KEY_NAME=public-value MONKEY=abcdefgh tokenCount=12345678 secretary=abcdefgh apiKeyName=public-value monkey=abcdefgh"
	got := Text(input)
	for _, want := range []string{"TOKEN_COUNT=12345678", "SECRETARY=abcdefgh", "API_KEY_NAME=public-value", "MONKEY=abcdefgh", "tokenCount=12345678", "secretary=abcdefgh", "apiKeyName=public-value", "monkey=abcdefgh"} {
		if !contains(got, want) {
			t.Fatalf("similar key changed (%s): %q", want, got)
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

func stringsCount(s, sub string) int {
	count := 0
	for start := 0; ; {
		i := index(s[start:], sub)
		if i < 0 {
			return count
		}
		count++
		start += i + len(sub)
	}
}
