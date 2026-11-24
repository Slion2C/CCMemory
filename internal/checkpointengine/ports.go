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

// WorkspaceOptions bounds one workspace capture. The zero value keeps the
// historical behaviour: no Git LFS, no blob ceiling, no exclusions.
type WorkspaceOptions struct {
	// AllowLFS accepts a worktree whose tracked files are Git LFS pointers.
	AllowLFS bool
	// MaxBlobBytes rejects a snapshot with a larger Git blob. Zero disables it.
	MaxBlobBytes int64
	// ExcludePaths are worktree-relative paths stored in the Hub instead of Git.
	ExcludePaths []string
}

// WorkspaceCapture is the frozen Git tree. The engine needs the commit, the
// inclusion/exclusion lists and whether LFS objects travel with it, to prove the
// source did not change and to restore it faithfully.
type WorkspaceCapture struct {
	Commit   string
	Bytes    int64
	Included []string
	Excluded []string
	LFSUsed  bool
}

// WorkspaceSnapshot is the Git capability the engine uses for workspace
// checkpoints. The production adapter wraps gitmeta and gitcheckpoint.
type WorkspaceSnapshot interface {
	Probe(ctx context.Context, deviceID, cwd string) WorkspaceInfo
	HasRepository(ctx context.Context, cwd string) bool
	HasRemote(ctx context.Context, cwd string) bool
	Capture(ctx context.Context, cwd string, opts WorkspaceOptions) (WorkspaceCapture, error)
	PushRemote(ctx context.Context, cwd string) (string, error)
	RemoteURL(ctx context.Context, cwd, name string) string
	Pin(ctx context.Context, cwd, manifest, commit string) error
}

// CodeBundle is the standalone code-snapshot capability used when a checkpoint
// is native-only. The production adapter wraps codecheckpoint.
type CodeBundle interface {
	Capture(ctx context.Context, req codecheckpoint.CaptureRequest) (codecheckpoint.Package, error)
}

// Supplement defaults. They are deliberately generous because the bytes live in
// the Hub, not in a Git commit, but they still bound one checkpoint's upload.
const (
	DefaultSupplementMaxFileBytes  int64 = 512 << 20
	DefaultSupplementMaxTotalBytes int64 = 2 << 30
	DefaultSupplementMaxFiles            = 64
	// MaxSupplementFileBytes is the hard ceiling any policy is clamped to. It
	// stays below the Hub's 8 GiB single-object admission limit.
	MaxSupplementFileBytes  int64 = 4 << 30
	MaxSupplementTotalBytes int64 = 8 << 30
	MaxSupplementFiles            = 512
	// DefaultGitMaxBlobBytes is the largest blob a code host accepts by default.
	// GitHub refuses a blob of 100 MiB and warns well before that.
	DefaultGitMaxBlobBytes int64 = 95 << 20
)

// WorkspacePolicy is the opt-in code-side capture policy. The zero value keeps
// the historical behaviour: no Git LFS, no blob ceiling, no supplements.
type WorkspacePolicy struct {
	AllowLFS                bool
	MaxBlobBytes            int64
	SupplementsEnabled      bool
	SupplementMaxFileBytes  int64
	SupplementMaxTotalBytes int64
	SupplementMaxFiles      int
}

// normalized fills the supplement defaults and clamps every ceiling. An invalid
// combination is corrected rather than rejected: the defaults are a safety
// bound, and a caller cannot widen them past the hard limits.
func (p WorkspacePolicy) normalized() WorkspacePolicy {
	if p.SupplementMaxFileBytes <= 0 || p.SupplementMaxFileBytes > MaxSupplementFileBytes {
		p.SupplementMaxFileBytes = min(DefaultSupplementMaxFileBytes, MaxSupplementFileBytes)
	}
	if p.SupplementMaxTotalBytes <= 0 || p.SupplementMaxTotalBytes > MaxSupplementTotalBytes {
		p.SupplementMaxTotalBytes = min(DefaultSupplementMaxTotalBytes, MaxSupplementTotalBytes)
	}
	if p.SupplementMaxFileBytes > p.SupplementMaxTotalBytes {
		p.SupplementMaxTotalBytes = p.SupplementMaxFileBytes
	}
	if p.SupplementMaxFiles <= 0 || p.SupplementMaxFiles > MaxSupplementFiles {
		p.SupplementMaxFiles = DefaultSupplementMaxFiles
	}
	if p.MaxBlobBytes < 0 {
		p.MaxBlobBytes = 0
	}
	return p
}
