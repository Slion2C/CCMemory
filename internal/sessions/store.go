package sessions

import (
	"context"
)

// Store contains only persistence operations required by this capability.
type Store interface {
	Annotations(ctx context.Context) (map[string]Annotation, error)
	Annotation(ctx context.Context, key string) (Annotation, error)
	SetAnnotation(ctx context.Context, key string, a Annotation) error
	ReplaceDirectory(ctx context.Context, deviceID string, items []Session, roots []Root) error
	ImportAnnotations(ctx context.Context, path, checksum string, data map[string]Annotation) error
}
