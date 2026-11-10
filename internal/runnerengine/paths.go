package runnerengine

import (
	"crypto/sha256"
	"encoding/hex"
)

// ManagedDirectoryKey returns a filesystem-safe key for one Runner-managed id.
// Ids that are already safe stay readable; everything else becomes a SHA-256.
func ManagedDirectoryKey(id string) string {
	safe := len(id) > 0 && len(id) <= 128
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			safe = false
			break
		}
	}
	if safe {
		return id
	}
	hash := sha256.Sum256([]byte(id))
	return hex.EncodeToString(hash[:])
}
