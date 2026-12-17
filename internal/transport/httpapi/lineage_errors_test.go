package httpapi

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"agentrepo/internal/sessions/lineage"
)

func TestProtocolErrorKeepsSnapshotConsentReadable(t *testing.T) {
	rec := httptest.NewRecorder()
	protocolError(rec, lineage.ErrSnapshotConsent)
	if rec.Code != 409 {
		t.Fatalf("status = %d, want 409", rec.Code)
	}
	var body struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Error != "snapshot_consent_required" {
		t.Fatalf("code = %q, want snapshot_consent_required", body.Error)
	}
}
