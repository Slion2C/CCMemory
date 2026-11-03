package lineage

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"strings"
	"unicode/utf8"
)

func EmptyHead() Head {
	sum := sha256.Sum256([]byte("agentrepo-history-v1"))
	return Head{Hash: hex.EncodeToString(sum[:])}
}

func ValidHash(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == sha256.Size && strings.ToLower(s) == s
}

func (h Head) Valid() bool {
	return h.Offset >= 0 && h.Records >= 0 && ValidHash(h.Hash) &&
		(h.Records != 0 || h == EmptyHead())
}

// Advance uses domain-separated, length-framed hash chaining over whole JSONL
// records. It deliberately does not use the legacy 512-byte file head hash.
func Advance(base Head, lines []string) (Head, error) {
	if !base.Valid() || len(lines) > 4096 {
		return Head{}, ErrConflict
	}
	h := base
	total := 0
	for _, line := range lines {
		total += len(line)
		if total > 4<<20 || !utf8.ValidString(line) || !strings.HasSuffix(line, "\n") ||
			strings.ContainsAny(strings.TrimSuffix(line, "\n"), "\r\n") || !json.Valid([]byte(line)) {
			return Head{}, ErrConflict
		}
		previous, _ := hex.DecodeString(h.Hash)
		digest := sha256.New()
		digest.Write([]byte("agentrepo-record-v1\x00"))
		digest.Write(previous)
		var size [8]byte
		binary.BigEndian.PutUint64(size[:], uint64(len(line)))
		digest.Write(size[:])
		digest.Write([]byte(line))
		h.Hash = hex.EncodeToString(digest.Sum(nil))
		h.Offset += int64(len(line))
		h.Records++
		if h.Offset < 0 || h.Records < 0 {
			return Head{}, ErrConflict
		}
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
