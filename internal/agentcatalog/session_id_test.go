package agentcatalog

import (
	"testing"

	"agentrepo/internal/sessions"
)

func TestCatalogAgentsEnforceSessionIDs(t *testing.T) {
	const (
		validUUID     = "11111111-1111-4111-8111-111111111111"
		validOpenCode = "ses_123456"
	)
	for _, ag := range DefaultAgents() {
		name := ag.Name()
		// OpenCode and Pi accept safe non-UUID identifiers; Pi's own IDs are
		// normally UUIDs but --session-id also accepts letters, '.', '_' and '-'.
		acceptsCustom := name == "opencode" || name == "pi"
		wantUUID := name != "opencode"
		wantSes := acceptsCustom

		if got := sessions.ValidSessionIDFor(ag.Transcript(), validUUID); got != wantUUID {
			t.Fatalf("%s transcript adapter ValidSessionID(%q) = %v, want %v", name, validUUID, got, wantUUID)
		}
		if got := sessions.ValidSessionIDFor(ag.Transcript(), validOpenCode); got != wantSes {
			t.Fatalf("%s transcript adapter ValidSessionID(%q) = %v, want %v", name, validOpenCode, got, wantSes)
		}
		if got := sessions.ValidSessionIDFor(ag.State(), validUUID); got != wantUUID {
			t.Fatalf("%s state adapter ValidSessionID(%q) = %v, want %v", name, validUUID, got, wantUUID)
		}
		if got := sessions.ValidSessionIDFor(ag.State(), validOpenCode); got != wantSes {
			t.Fatalf("%s state adapter ValidSessionID(%q) = %v, want %v", name, validOpenCode, got, wantSes)
		}
		if sessions.ValidSessionIDFor(ag.Transcript(), "../escape") || sessions.ValidSessionIDFor(ag.State(), "../escape") {
			t.Fatalf("%s accepted path traversal session ID", name)
		}
	}
}
