package redact

import (
	"strings"
	"testing"
)

func TestPartialPrivateKeysFailClosed(t *testing.T) {
	for _, text := range []string{
		"ordinary prefix\n-----BEGIN PRIVATE KEY-----\nSENSITIVEPARTIAL",
		"--- a/key\n+-----BEGIN RSA PRIVATE KEY-----\n+SENSITIVEPARTIAL\n",
		"SENSITIVEPARTIAL\n-----END OPENSSH PRIVATE KEY-----\nordinary suffix",
	} {
		got := Text(text)
		if strings.Contains(got, "SENSITIVEPARTIAL") || strings.Contains(got, "PRIVATE KEY-----") {
			t.Fatalf("partial PEM leaked: %q", got)
		}
		if !strings.Contains(got, "[REDACTED:PRIVATE_KEY]") {
			t.Fatalf("missing marker: %q", got)
		}
		if Text(got) != got {
			t.Fatalf("redaction is not idempotent: %q", got)
		}
	}
}
