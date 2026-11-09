package runnerengine

import "agentrepo/internal/platform/safefs"

// maxCheckpointMetadataBytes is the shared bound for metadata objects.
const maxCheckpointMetadataBytes = safefs.MaxMetadataBytes

// The engine keeps the historical names so errors.Is call sites and tests do
// not depend on where the primitive lives.
var (
	errSourceChanged            = safefs.ErrSourceChanged
	errCheckpointObjectTooLarge = safefs.ErrObjectTooLarge
)

// sha256Hex keeps the engine-local name used by baseline metadata checks and
// tests; the implementation lives in safefs.
func sha256Hex(raw []byte) string { return safefs.SHA256Hex(raw) }
