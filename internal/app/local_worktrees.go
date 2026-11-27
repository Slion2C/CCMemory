package app

import (
	"context"
	"errors"

	"agentrepo/internal/storage/gitworktree"
	"agentrepo/internal/transport/httpapi"
)

// localWorktreeAdapter presents the Local-mode Git worktree storage as the
// narrow interface the HTTP layer owns. Mapping lives here because app is the
// only package that may assemble storage services for transport.
type localWorktreeAdapter struct{}

// newLocalWorktrees binds the Local-mode worktree capability.
func newLocalWorktrees() httpapi.LocalWorktreeService {
	return localWorktreeAdapter{}
}

// worktreeFailure carries one transport sentinel plus the ready-to-display
// message, so no layer has to re-derive the Chinese text.
type worktreeFailure struct {
	kind    error
	message string
}

func (e *worktreeFailure) Error() string { return e.message }

func (e *worktreeFailure) Unwrap() error { return e.kind }

// worktreeError maps storage sentinels onto the transport sentinels.
func worktreeError(err error) error {
	var kinds = []struct {
		from error
		to   error
	}{
		{gitworktree.ErrNotGitRepo, httpapi.ErrWorktreeNotGit},
		{gitworktree.ErrInvalid, httpapi.ErrWorktreeInvalid},
		{gitworktree.ErrConflict, httpapi.ErrWorktreeConflict},
		{gitworktree.ErrDirty, httpapi.ErrWorktreeDirty},
		{gitworktree.ErrLocked, httpapi.ErrWorktreeLocked},
		{gitworktree.ErrMain, httpapi.ErrWorktreeMain},
	}
	for _, pair := range kinds {
		if errors.Is(err, pair.from) {
			return &worktreeFailure{kind: pair.to, message: err.Error()}
		}
	}
	return err
}

func (localWorktreeAdapter) Inspect(ctx context.Context, repositoryPath string, limit int) (httpapi.LocalWorktreeSnapshot, error) {
	snapshot, err := gitworktree.Inspect(ctx, repositoryPath, limit)
	if err != nil {
		return httpapi.LocalWorktreeSnapshot{}, worktreeError(err)
	}
	out := httpapi.LocalWorktreeSnapshot{
		RepositoryRoot: snapshot.RepositoryRoot,
		MainRoot:       snapshot.MainRoot,
		RepoName:       snapshot.RepoName,
		DefaultParent:  snapshot.DefaultParent,
		CurrentBranch:  snapshot.CurrentBranch,
		Worktrees:      make([]httpapi.LocalWorktree, 0, len(snapshot.Worktrees)),
		Branches:       append([]string{}, snapshot.Branches...),
		Commits:        make([]httpapi.LocalGitCommit, 0, len(snapshot.Commits)),
	}
	for _, entry := range snapshot.Worktrees {
		out.Worktrees = append(out.Worktrees, toLocalWorktree(entry))
	}
	for _, commit := range snapshot.Commits {
		mapped := httpapi.LocalGitCommit{
			SHA:       commit.SHA,
			Short:     commit.Short,
			Parents:   append([]string{}, commit.Parents...),
			Summary:   commit.Summary,
			Date:      commit.Date,
			Refs:      make([]httpapi.LocalGitRef, 0, len(commit.Refs)),
			Worktrees: append([]string{}, commit.Worktrees...),
		}
		for _, ref := range commit.Refs {
			mapped.Refs = append(mapped.Refs, httpapi.LocalGitRef{Kind: string(ref.Kind), Name: ref.Name})
		}
		out.Commits = append(out.Commits, mapped)
	}
	return out, nil
}

func (localWorktreeAdapter) Create(ctx context.Context, req httpapi.LocalWorktreeCreate) (httpapi.LocalWorktree, error) {
	created, err := gitworktree.Create(ctx, gitworktree.CreateRequest{
		RepoPath:     req.Repository,
		Path:         req.Path,
		Branch:       req.Branch,
		CreateBranch: req.CreateBranch,
		StartPoint:   req.StartPoint,
	})
	if err != nil {
		return httpapi.LocalWorktree{}, worktreeError(err)
	}
	return toLocalWorktree(created), nil
}

func (localWorktreeAdapter) Remove(ctx context.Context, repositoryPath, worktreePath string, force bool) error {
	err := gitworktree.Remove(ctx, gitworktree.RemoveRequest{
		RepoPath: repositoryPath,
		Path:     worktreePath,
		Force:    force,
	})
	if err != nil {
		return worktreeError(err)
	}
	return nil
}

// toLocalWorktree maps one storage entry onto the wire shape.
func toLocalWorktree(entry gitworktree.Worktree) httpapi.LocalWorktree {
	return httpapi.LocalWorktree{
		Path:        entry.Path,
		Head:        entry.Head,
		Branch:      entry.Branch,
		Detached:    entry.Detached,
		Bare:        entry.Bare,
		IsMain:      entry.IsMain,
		Dirty:       entry.Dirty,
		StatusKnown: entry.StatusKnown,
		Locked:      entry.Locked,
		LockReason:  entry.LockReason,
		Prunable:    entry.Prunable,
		PruneReason: entry.PruneReason,
	}
}
