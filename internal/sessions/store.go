package sessions

import (
	"context"
)

// Store contains only persistence operations required by this capability.
type Store interface {
	Workspaces(context.Context) ([]RepoWorkspace, error)
	DeviceSnapshotProvided(context.Context, string) (bool, error)
	DeviceSnapshotStates(context.Context) (map[string]bool, error)
	Annotations(ctx context.Context) (map[string]Annotation, error)
	Annotation(ctx context.Context, key string) (Annotation, error)
	SetAnnotation(ctx context.Context, key string, a Annotation) error
	ReplaceDirectory(ctx context.Context, deviceID string, items []Session, roots []Root, workspaces ...[]RepoWorkspace) error
	ImportAnnotations(ctx context.Context, path, checksum string, data map[string]Annotation) error
}
