package checkpointengine

import (
	"context"

	"agentrepo/internal/codecheckpoint"
)

// WorkspaceInfo is the read-only Git identity the engine needs before capture.
type WorkspaceInfo struct {
	IsGit        bool
	WorktreeRoot string
	RepoKey      string
	RemoteURL    string
}

// WorkspaceCapture is the frozen Git tree. The engine only needs the commit
// and the inclusion/exclusion lists to prove the source did not change.
type WorkspaceCapture struct {
	Commit   string
	Bytes    int64
	Included []string
	Excluded []string
}

// WorkspaceSnapshot is the Git capability the engine uses for workspace
// checkpoints. The production adapter wraps gitmeta and gitcheckpoint.
type WorkspaceSnapshot interface {
	Probe(ctx context.Context, deviceID, cwd string) WorkspaceInfo
	HasRepository(ctx context.Context, cwd string) bool
	HasRemote(ctx context.Context, cwd string) bool
	Capture(ctx context.Context, cwd string) (WorkspaceCapture, error)
	PushRemote(ctx context.Context, cwd string) (string, error)
	RemoteURL(ctx context.Context, cwd, name string) string
	Pin(ctx context.Context, cwd, manifest, commit string) error
}

// CodeBundle is the standalone code-snapshot capability used when a checkpoint
// is native-only. The production adapter wraps codecheckpoint.
type CodeBundle interface {
	Capture(ctx context.Context, req codecheckpoint.CaptureRequest) (codecheckpoint.Package, error)
}
