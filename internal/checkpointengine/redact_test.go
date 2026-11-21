package checkpointengine_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"agentrepo/internal/checkpointengine"
)

func TestRedactRecordKeepsShortSecretWithinByteBoundary(t *testing.T) {
	raw := []byte(`{"type":"user","message":{"password":"x"}}`)
	out, count, err := checkpointengine.RedactRecord(raw)
	if err != nil {
		t.Fatalf("short secret rejected: %v", err)
	}
	if len(out) != len(raw) {
		t.Fatalf("record width changed: %d -> %d", len(raw), len(out))
	}
	if count != 1 {
		t.Fatalf("count = %d, want 1", count)
	}
	if bytes.Contains(out, []byte(`"x"`)) || !bytes.Contains(out, []byte(`"*"`)) {
		t.Fatalf("secret not masked: %s", out)
	}
	if !json.Valid(bytes.TrimSpace(out)) {
		t.Fatalf("masked record is not valid JSON: %s", out)
	}
}

func TestRedactRecordKeepsLongReplacementWithinByteBoundary(t *testing.T) {
	secret := "sk-abcdefghijklmnopqrstuvwxyz123456789"
	raw := []byte(`{"note":"Authorization: Bearer ` + secret + `"}`)
	out, count, err := checkpointengine.RedactRecord(raw)
	if err != nil {
		t.Fatalf("long token rejected: %v", err)
	}
	if len(out) != len(raw) {
		t.Fatalf("record width changed: %d -> %d", len(raw), len(out))
	}
	if count != 1 || bytes.Contains(out, []byte(secret)) {
		t.Fatalf("secret not masked: %s", out)
	}
	if !json.Valid(bytes.TrimSpace(out)) {
		t.Fatalf("masked record is not valid JSON: %s", out)
	}
}

func TestRedactJSONMayGrowSidecarMarker(t *testing.T) {
	raw := []byte(`{"password":"x"}`)
	out, count, err := checkpointengine.RedactJSON(raw)
	if err != nil {
		t.Fatalf("sidecar rejected: %v", err)
	}
	if count != 1 || !bytes.Contains(out, []byte("[REDACTED:SECRET]")) {
		t.Fatalf("sidecar marker missing: %s", out)
	}
	if !json.Valid(out) {
		t.Fatalf("sidecar is not valid JSON: %s", out)
	}
}

func TestRedactRecordRejectsStructuredCredential(t *testing.T) {
	for _, raw := range []string{`{"api_key":2345}`, `{"password":{"cleartext":"abc"}}`} {
		_, _, err := checkpointengine.RedactRecord([]byte(raw))
		if err == nil || !strings.Contains(err.Error(), "结构化凭据") {
			t.Fatalf("unsafe credential %s accepted: %v", raw, err)
		}
	}
}
