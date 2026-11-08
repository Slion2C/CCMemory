package handoff

import (
	"context"
	"errors"
)

var (
	// ErrNotFound means no handoff record has the requested ID.
	ErrNotFound = errors.New("交接记录不存在")
	// ErrActiveConflict means the source lineage already has an active handoff.
	ErrActiveConflict = errors.New("源会话已有进行中的交接")
)

// Repository is the consumer-side port for handoff records. Implementations
// enforce that at most one active handoff exists per source lineage.
type Repository interface {
	CreateHandoff(ctx context.Context, record Record) error
	Handoff(ctx context.Context, id string) (Record, error)
	HandoffsBySource(ctx context.Context, sourceLineageID string) ([]Record, error)
	ActiveHandoff(ctx context.Context, sourceLineageID string) (Record, bool, error)
	HandoffByRequest(ctx context.Context, requestID string) (Record, bool, error)
	UpdateHandoff(ctx context.Context, record Record) error
}

// AdminRepository is the Hub administrator port. The WithEvent methods write
// the record change and its audit event in one transaction. UpdateHandoffWith
// Event only succeeds while the stored status still equals expected; otherwise
// it returns ErrConflict (or ErrNotFound when the record is gone).
type AdminRepository interface {
	Repository
	CreateHandoffWithEvent(ctx context.Context, record Record, event Event) error
	UpdateHandoffWithEvent(ctx context.Context, record Record, expected Status, event Event) error
}
