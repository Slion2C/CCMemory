package agentcatalog

import (
	"testing"

	"agentrepo/internal/sessions"
)

func TestCatalogAgentsEnforceUUIDSessionIDs(t *testing.T) {
	const validUUID = "11111111-1111-4111-8111-111111111111"
	for _, ag := range DefaultAgents() {
		name := ag.Name()
		if !sessions.ValidSessionIDFor(ag.Transcript(), validUUID) {
			t.Fatalf("%s transcript adapter rejected valid UUID", name)
		}
		if sessions.ValidSessionIDFor(ag.Transcript(), "ses_123456") {
			t.Fatalf("%s transcript adapter unexpectedly accepted ses_ ID", name)
		}
		if !sessions.ValidSessionIDFor(ag.State(), validUUID) {
			t.Fatalf("%s state adapter rejected valid UUID", name)
		}
		if sessions.ValidSessionIDFor(ag.State(), "ses_123456") {
			t.Fatalf("%s state adapter unexpectedly accepted ses_ ID", name)
		}
	}
}
