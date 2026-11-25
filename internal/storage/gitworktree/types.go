package gitworktree

import (
	"errors"
	"fmt"
	"time"
)

// Sentinel kinds. Callers compare with errors.Is; the message stays the
// user-facing Chinese text so no layer has to re-derive it.
var (
	// ErrNotGitRepo reports a directory that is missing or not a Git worktree.
	ErrNotGitRepo = errors.New("not a git worktree")
	// ErrInvalid reports a malformed request the caller can correct.
	ErrInvalid = errors.New("invalid worktree request")
	// ErrConflict reports a request that is well formed but refused (path
	// already exists, branch already checked out elsewhere, ...).
	ErrConflict = errors.New("worktree conflict")
	// ErrDirty reports a worktree with uncommitted content that a plain removal
	// must not discard.
	ErrDirty = errors.New("worktree has uncommitted changes")
	// ErrLocked reports a worktree Git has locked against removal.
	ErrLocked = errors.New("worktree is locked")
	// ErrMain reports the repository's main worktree, which is never removable.
	ErrMain = errors.New("main worktree cannot be removed")
)

// codedError carries one sentinel plus a ready-to-display message.
type codedError struct {
	kind    error
	message string
}

func (e *codedError) Error() string { return e.message }

func (e *codedError) Unwrap() error { return e.kind }

func invalidf(format string, args ...any) error {
	return &codedError{kind: ErrInvalid, message: fmt.Sprintf(format, args...)}
}

func conflictf(kind error, format string, args ...any) error {
	return &codedError{kind: kind, message: fmt.Sprintf(format, args...)}
}

// CommitRefKind names one decoration on a commit. Only HEAD and local branches
// are reported; remote-tracking refs are deliberately omitted.
type CommitRefKind string

const (
	RefHead   CommitRefKind = "head"
	RefBranch CommitRefKind = "branch"
	RefTag    CommitRefKind = "tag"
)

// CommitRef is one decoration attached to a commit.
type CommitRef struct {
	Kind CommitRefKind `json:"kind"`
	Name string        `json:"name"`
}

// Commit is one entry of the read-only graph.
type Commit struct {
	SHA     string      `json:"sha"`
	Short   string      `json:"short"`
	Parents []string    `json:"parents"`
	Summary string      `json:"summary"`
	Date    time.Time   `json:"date"`
	Refs    []CommitRef `json:"refs"`
	// Worktrees lists the absolute paths of worktrees whose HEAD is this commit.
	Worktrees []string `json:"worktrees"`
}

// Worktree is one entry of `git worktree list`.
type Worktree struct {
	Path   string `json:"path"`
	Head   string `json:"head"`
	Branch string `json:"branch,omitempty"`
	// Detached is true when HEAD is not on a branch.
	Detached bool `json:"detached"`
	Bare     bool `json:"bare"`
	// IsMain marks the repository's primary worktree, which cannot be removed.
	IsMain bool `json:"isMain"`
	// Dirty is meaningful only when StatusKnown is true.
	Dirty       bool   `json:"dirty"`
	StatusKnown bool   `json:"statusKnown"`
	Locked      bool   `json:"locked"`
	LockReason  string `json:"lockReason,omitempty"`
	// Prunable means the directory is gone and only Git's registration remains.
	Prunable    bool   `json:"prunable"`
	PruneReason string `json:"pruneReason,omitempty"`
}

// Snapshot is one repository read: its worktrees, local branches and the recent
// commit graph. RepositoryRoot is the top level of the requested path, which may
// itself be a linked worktree; MainRoot is always the primary worktree.
type Snapshot struct {
	RepositoryRoot string     `json:"repositoryRoot"`
	MainRoot       string     `json:"mainRoot"`
	RepoName       string     `json:"repoName"`
	DefaultParent  string     `json:"defaultParent"`
	CurrentBranch  string     `json:"currentBranch,omitempty"`
	Worktrees      []Worktree `json:"worktrees"`
	Branches       []string   `json:"branches"`
	Commits        []Commit   `json:"commits"`
}

// CreateRequest asks for one new linked worktree.
type CreateRequest struct {
	// RepoPath is any existing directory inside the target repository.
	RepoPath string
	// Path is the new worktree directory. Empty selects DefaultPath.
	Path string
	// Branch is the branch to create (CreateBranch) or check out.
	Branch string
	// CreateBranch creates Branch at StartPoint instead of reusing it.
	CreateBranch bool
	// StartPoint is any commit-ish; empty means HEAD.
	StartPoint string
}

// RemoveRequest asks to remove one registered worktree.
type RemoveRequest struct {
	RepoPath string
	// Path is the absolute worktree directory already registered with Git.
	Path string
	// Force also removes uncommitted content and a locked registration.
	Force bool
}

type repoInfo struct {
	// root is the top level of the requested path.
	root string
	// commonDir is the shared .git directory, the identity of the repository.
	commonDir string
}
