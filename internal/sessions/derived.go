package sessions

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"runtime"
	"strings"
)

// DerivedBase is the directory under an AgentRepo data directory that holds
// every derived transcript. It is rebuildable and never a second authority.
func DerivedBase(dataDir string) string { return filepath.Join(dataDir, "derived") }

// DerivedRoot returns the per-Agent, per-native-home directory under base
// where materializing adapters store derived JSONL transcripts.
func DerivedRoot(base, agent, home string) string {
	if base == "" {
		return ""
	}
	abs, err := filepath.Abs(home)
	if err != nil {
		abs = filepath.Clean(home)
	} else {
		abs = filepath.Clean(abs)
	}
	if runtime.GOOS == "windows" {
		abs = strings.ToLower(abs)
	}
	sum := sha256.Sum256([]byte(abs))
	return filepath.Join(base, agent, hex.EncodeToString(sum[:])[:16])
}

// DerivedPath returns the derived transcript file for one native session.
func DerivedPath(dataDir, agent, home, id string) string {
	return filepath.Join(DerivedRoot(DerivedBase(dataDir), agent, home), id+".jsonl")
}
