package handoff

import (
	"context"
	"errors"
)

var (
	// ErrSummaryNotFound means no summary body exists for the requested digest.
	ErrSummaryNotFound = errors.New("摘要正文不存在")
	// ErrSummaryInvalidDigest means the digest is not a valid SHA-256 key.
	ErrSummaryInvalidDigest = errors.New("摘要哈希格式无效")
	// ErrSummaryCorrupt means bytes no longer match the digest that names them.
	ErrSummaryCorrupt = errors.New("摘要正文与内容哈希不符")
)

// SummaryDigest identifies a stored summary body. Bytes is the actual stored
// size, recorded on the handoff so the UI never needs to download the body.
type SummaryDigest struct {
	SHA256 string
	Bytes  int64
}

// SummaryCAS is the consumer-side port for content-addressed summary bodies.
// The handoff core only reads and writes through this interface; storage
// implementations own file layout and atomicity.
type SummaryCAS interface {
	PutSummary(ctx context.Context, body []byte) (SummaryDigest, error)
	GetSummary(ctx context.Context, sha256 string) ([]byte, error)
}

// SummaryDeleter removes a summary body after every handoff that references it
// has been cascaded away. Deleting an absent body is not an error, so cleanup
// is idempotent across restarts.
type SummaryDeleter interface {
	DeleteSummary(ctx context.Context, sha256 string) error
}
