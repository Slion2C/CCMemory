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

// TestRedactRecordKeepsCodeWithoutHTMLEscaping pins P0-7: an HTML/generic-code
// record that also carries a token must redact only the token. The replacement
// is encoded without SetEscapeHTML, so < and & never inflate the token and never
// trip a whole-token mask.
func TestRedactRecordKeepsCodeWithoutHTMLEscaping(t *testing.T) {
	secret := "sk-abcdefghijklmnopqrstuvwxyz123456789"
	raw := []byte(`{"html":"<div class=\"panel\">a && b</div>","generic":"if a && b { return <T> }","note":"Authorization: Bearer ` + secret + `"}`)
	out, count, err := checkpointengine.RedactRecord(raw)
	if err != nil {
		t.Fatalf("code record rejected: %v", err)
	}
	if len(out) != len(raw) {
		t.Fatalf("record width changed: %d -> %d", len(raw), len(out))
	}
	if count != 1 || bytes.Contains(out, []byte(secret)) {
		t.Fatalf("token not masked exactly once: count=%d %s", count, out)
	}
	if !bytes.Contains(out, []byte(`<div class=\"panel\">a && b</div>`)) {
		t.Fatalf("HTML was escaped or masked: %s", out)
	}
	if !bytes.Contains(out, []byte(`return <T>`)) || bytes.Contains(out, []byte(`\u003c`)) || bytes.Contains(out, []byte(`\u0026`)) {
		t.Fatalf("generic code was escaped or masked: %s", out)
	}
	if !json.Valid(bytes.TrimSpace(out)) {
		t.Fatalf("masked record is not valid JSON: %s", out)
	}
}

// TestRedactRecordAllowsScalarSecretFields pins the fail-open scalar rule: a
// secret-like key holding null/bool/number is ordinary configuration, not a
// credential value, and must not reject the whole checkpoint.
func TestRedactRecordAllowsScalarSecretFields(t *testing.T) {
	raw := []byte(`{"private":false,"token":null,"max_token":4096,"min_token":1.5,"note":"<div>ok</div>"}`)
	out, count, err := checkpointengine.RedactRecord(raw)
	if err != nil {
		t.Fatalf("scalar secret-like field rejected: %v", err)
	}
	if count != 0 || !bytes.Equal(out, raw) {
		t.Fatalf("scalar config was altered: count=%d %s", count, out)
	}
}

// TestRedactRecordRejectsStructuredCredential keeps the fail-closed rule for
// object and array values: a shape cannot be reduced to one marker safely.
func TestRedactRecordRejectsStructuredCredential(t *testing.T) {
	for _, raw := range []string{
		`{"password":{"cleartext":"abc"}}`,
		`{"max_token":[1,2]}`,
		`{"private":false,"client_secret":["a"]}`,
	} {
		_, _, err := checkpointengine.RedactRecord([]byte(raw))
		if err == nil || !strings.Contains(err.Error(), "结构化凭据") {
			t.Fatalf("unsafe credential %s accepted: %v", raw, err)
		}
	}
}
