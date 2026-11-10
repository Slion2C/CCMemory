package lineage

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	history "agentrepo/internal/kernel/history"
)

// Head is the immutable protocol history chain value. The implementation lives
// in kernel/history; lineage keeps the domain error mapping.
type Head = history.Head

var EmptyHead = history.EmptyHead

func ValidHash(s string) bool { return history.ValidHash(s) }

func Advance(base Head, lines []string) (Head, error) {
	h, err := history.Advance(base, lines)
	if err != nil {
		return Head{}, ErrConflict
	}
	return h, nil
}

// HashRequest hashes the typed protocol envelope with requestHash omitted.
// Transport decoders reject unknown fields so they cannot escape this hash.
func HashRequest(q Request) string {
	q.RequestHash = ""
	raw, _ := json.Marshal(q)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
