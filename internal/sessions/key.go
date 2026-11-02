package sessions

import (
	"crypto/sha256"
	"encoding/hex"
)

func Key(agent, id string) string {
	sum := sha256.Sum256([]byte(agent + ":" + id))
	return hex.EncodeToString(sum[:16])
}
