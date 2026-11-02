package sessions

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

func Key(agent, id string) string {
	sum := sha256.Sum256([]byte(agent + ":" + id))
	return hex.EncodeToString(sum[:16])
}

// NativeKey is used only for validating runner-supplied keys, which must not
// already carry another device's namespace.
func NativeKey(key string) bool { return key != "" && !strings.HasPrefix(key, "device:") }
