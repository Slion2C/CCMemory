package proxysplit

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
)

// shortHash is the stable prefix used in fingerprints. It is not a security
// boundary, only a cheap way to notice that bytes changed.
func shortHash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

// randomBytes is a seam so tests can make operation IDs deterministic.
var randomBytes = func(size int) ([]byte, error) {
	buffer := make([]byte, size)
	if _, err := rand.Read(buffer); err != nil {
		return nil, err
	}
	return buffer, nil
}

// newOperationID returns a random, Windows-safe file-name component.
func newOperationID() (string, error) {
	buffer, err := randomBytes(9)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(buffer), nil
}
