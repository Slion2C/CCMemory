// Package history owns the immutable protocol history chain primitives.
// Domain packages keep their own error mapping and request envelopes.
package history

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"
)

// ErrInvalid rejects a malformed or over-limit history chain input.
var ErrInvalid = errors.New("invalid history record")

// Head hashes complete UTF-8 JSON records, including their newline. Offset is
// the protocol stream byte offset, not an Agent's native file offset.
type Head struct {
	Offset  int64  `json:"historyOffset"`
	Records int64  `json:"recordCount"`
	Hash    string `json:"chainHash"`
}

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
		return Head{}, ErrInvalid
	}
	h := base
	total := 0
	for _, line := range lines {
		total += len(line)
		if total > 4<<20 || !utf8.ValidString(line) || !strings.HasSuffix(line, "\n") ||
			strings.ContainsAny(strings.TrimSuffix(line, "\n"), "\r\n") || !json.Valid([]byte(line)) {
			return Head{}, ErrInvalid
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
			return Head{}, ErrInvalid
		}
	}
	return h, nil
}
