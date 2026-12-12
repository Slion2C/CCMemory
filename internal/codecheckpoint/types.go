// Package codecheckpoint captures and restores the code content of a Git worktree as an
// isolated, verifiable checkpoint: a manifest plus a Git bundle that holds one parentless
// snapshot commit. It depends only on the standard library and the system git binary.
//
// The package never changes the source HEAD, the real index, working files or their
// modification times. It does not replay source history. See docs/design/code-checkpoint.md.
package codecheckpoint

import (
	"context"
	"errors"
)

// ModeCodeContent is the only content mode implemented. It restores the captured file
// contents as one clean, parentless commit; it does not keep the source HEAD, branches or
// the staged/unstaged split.
const ModeCodeContent = "code-content"

// KindGit (the default when Kind is empty) captures a Git worktree and restores into a
// Git repository. KindDirectory captures a plain directory without touching the source and
// restores into a new, empty directory without creating a .git there.
const (
	KindGit       = "git"
	KindDirectory = "directory"
)

// SchemaV1 identifies the manifest layout written by this package.
const SchemaV1 = "agentrepo.code-checkpoint/v1"

// RefPrefix is the only namespace that snapshots are stored in, locally and on a remote.
const RefPrefix = "refs/agentrepo/checkpoints/"

const (
	bundleSuffix   = ".bundle"
	manifestSuffix = ".manifest.json"
)

// Absolute ceilings. Every manifest is checked against them, whatever limits it declares.
// Capture rejects request limits above them.
const (
	MaxAllowedFileBytes  int64 = 1 << 30
	MaxAllowedTotalBytes int64 = 4 << 30
	MaxAllowedFiles            = 200000
)

// maxManifestBytes bounds a manifest file. Capture fails with ErrTooLarge rather than
// write a larger one, and LoadManifest refuses to read past it. At typical path lengths,
// 16 MiB holds roughly 60,000 file records.
const maxManifestBytes = 16 << 20

// Sentinel errors. Callers match them with errors.Is.
var (
	// ErrSourceChanged means the source repository changed while a capture was running.
	ErrSourceChanged = errors.New("source changed during capture")
	// ErrUnsupported means the source contains state this package does not handle, such as
	// LFS-managed files, submodules, nested repositories or case-colliding paths.
	ErrUnsupported = errors.New("unsupported source state")
	// ErrUnsafePath means a path or manifest entry would escape its root, or is a link.
	ErrUnsafePath = errors.New("unsafe path")
	// ErrTooLarge means a file, the total content, or the file count exceeds a limit.
	ErrTooLarge = errors.New("exceeds configured limit")
	// ErrVerify means a bundle, manifest or restored worktree does not match its record.
	ErrVerify = errors.New("checkpoint verification failed")
	// ErrInvalidRequest means a request is malformed or names an unsafe target.
	ErrInvalidRequest = errors.New("invalid request")
	// ErrRefConflict means a hidden ref already exists with a different snapshot.
	ErrRefConflict = errors.New("hidden ref already exists with a different snapshot")
	// ErrRemoteMutated means a push changed the remote's heads or tags.
	ErrRemoteMutated = errors.New("remote heads or tags changed during push")
	// errNotGitWorktree routes Capture to the plain-directory path. It is internal
	// so callers cannot mistake it for a user-facing error class.
	errNotGitWorktree = errors.New("source root is not a git worktree")
)

// Limits bounds what a capture may read. Zero fields take the defaults from DefaultLimits.
type Limits struct {
	// MaxFileBytes caps a single captured file. Default 32 MiB.
	MaxFileBytes int64 `json:"max_file_bytes"`
	// MaxTotalBytes caps the sum of captured file sizes. Default 256 MiB.
	MaxTotalBytes int64 `json:"max_total_bytes"`
	// MaxFiles caps the number of captured files. Default 20000.
	MaxFiles int `json:"max_files"`
}

// DefaultLimits returns the limits used when a request leaves them unset.
func DefaultLimits() Limits {
	return Limits{MaxFileBytes: 32 << 20, MaxTotalBytes: 256 << 20, MaxFiles: 20000}
}

// ExcludePolicy adds user exclusion rules on top of the built-in ones. The built-in rules
// are always applied and cannot be turned off.
type ExcludePolicy struct {
	// Extra holds glob patterns (path.Match syntax). A pattern is matched against the full
	// relative path and against the base name. A pattern ending in "/" excludes every path
	// under that directory prefix.
	Extra []string `json:"extra,omitempty"`
}

// CaptureRequest describes one capture.
type CaptureRequest struct {
	// SourceRoot must be the top level of a Git worktree.
	SourceRoot string
	// OutputDir receives the bundle and manifest. It must not lie inside SourceRoot.
	OutputDir string
	// CheckpointID names the output files and the hidden ref.
	CheckpointID string
	// SessionKey is optional. When set, the ref is refs/agentrepo/checkpoints/<SessionKey>/<CheckpointID>.
	SessionKey string
	// Limits bounds the capture. Zero fields take the defaults.
	Limits Limits
	// Exclude adds user exclusion rules.
	Exclude ExcludePolicy
	// Guard, when set, runs before the first and after the last source check. Return an
	// error to abort. Use it to call the external writer coordination described in the docs.
	Guard func(ctx context.Context) error
}

// Package is the result of a successful capture. Both files exist on disk.
type Package struct {
	Manifest     Manifest
	BundlePath   string
	ManifestPath string
}

// RestoreRequest describes one restore into a fresh isolated worktree.
type RestoreRequest struct {
	// TargetRoot is the top level of the target repository. It is only read, not modified,
	// apart from gaining a hidden ref and a linked-worktree entry.
	TargetRoot string
	// BundlePath is the checkpoint bundle. It is verified before anything is imported.
	BundlePath string
	// Manifest is the manifest that belongs to the bundle.
	Manifest Manifest
	// WorktreePath must not exist yet and must lie outside TargetRoot and its git directory.
	WorktreePath string
	// Limits is the local policy for what this restore accepts. Zero fields take
	// DefaultLimits. The manifest's declared limits must not exceed it.
	Limits Limits
}

// RestoreResult reports where the restored snapshot lives.
type RestoreResult struct {
	SnapshotSHA  string
	WorktreePath string
	FileCount    int
}

// PushRequest describes an explicit push of one checkpoint ref.
type PushRequest struct {
	BundlePath string
	Manifest   Manifest
	// Remote is an explicit path or URL. Named remotes are not resolved, and the remote is
	// never inferred, so origin is never used by default. Credentials in the URL are rejected.
	Remote string
	// RemoteRef must equal Manifest.RefName and must start with RefPrefix.
	RemoteRef string
}
