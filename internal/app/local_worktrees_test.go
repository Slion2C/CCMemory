package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/storage/gitworktree"
	"agentrepo/internal/transport/httpapi"
)

func TestWorktreeErrorMapsStorageSentinels(t *testing.T) {
	for _, test := range []struct {
		from error
		to   error
	}{
		{gitworktree.ErrNotGitRepo, httpapi.ErrWorktreeNotGit},
		{gitworktree.ErrInvalid, httpapi.ErrWorktreeInvalid},
		{gitworktree.ErrConflict, httpapi.ErrWorktreeConflict},
		{gitworktree.ErrDirty, httpapi.ErrWorktreeDirty},
		{gitworktree.ErrLocked, httpapi.ErrWorktreeLocked},
		{gitworktree.ErrMain, httpapi.ErrWorktreeMain},
	} {
		// The storage message is the user-facing text and must survive verbatim.
		mapped := worktreeError(&wrappedError{kind: test.from, message: "用户可见的说明"})
		if !errors.Is(mapped, test.to) {
			t.Fatalf("%v mapped to %v, want %v", test.from, mapped, test.to)
		}
		if mapped.Error() != "用户可见的说明" {
			t.Fatalf("message = %q", mapped.Error())
		}
	}
	// An unknown failure stays unknown so the HTTP layer answers 500 instead of
	// reflecting an internal path.
	unknown := errors.New("boom: C:\\secret")
	if mapped := worktreeError(unknown); mapped != unknown {
		t.Fatalf("unknown error was wrapped: %v", mapped)
	}
}

type wrappedError struct {
	kind    error
	message string
}

func (e *wrappedError) Error() string { return e.message }

func (e *wrappedError) Unwrap() error { return e.kind }

// appGit runs one Git command for the adapter test. Local mode's adapter is the
// only caller of the storage package outside its own tests, so this proves the
// wire shape end to end without a browser.
func appGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, stderr.String())
	}
}

func TestLocalWorktreeAdapterReadsRealRepository(t *testing.T) {
	repo := t.TempDir()
	appGit(t, repo, "init", "-b", "main")
	appGit(t, repo, "config", "user.email", "agentrepo@example.invalid")
	appGit(t, repo, "config", "user.name", "AgentRepo Test")
	appGit(t, repo, "config", "commit.gpgsign", "false")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	appGit(t, repo, "add", "--", "a.txt")
	appGit(t, repo, "commit", "-m", "chore: first")

	adapter := newLocalWorktrees()
	snapshot, err := adapter.Inspect(context.Background(), repo, 0)
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if snapshot.MainRoot != repo || snapshot.RepoName != filepath.Base(repo) {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	if snapshot.DefaultParent != gitworktree.DefaultParent(repo) {
		t.Fatalf("default parent = %q", snapshot.DefaultParent)
	}
	if len(snapshot.Worktrees) != 1 || !snapshot.Worktrees[0].IsMain {
		t.Fatalf("worktrees = %+v", snapshot.Worktrees)
	}
	if len(snapshot.Commits) != 1 || len(snapshot.Commits[0].Refs) == 0 {
		t.Fatalf("commits = %+v", snapshot.Commits)
	}
	if snapshot.Commits[0].Parents == nil || snapshot.Branches == nil {
		t.Fatalf("nil slices in payload: %+v", snapshot)
	}

	created, err := adapter.Create(context.Background(), httpapi.LocalWorktreeCreate{
		Repository:   repo,
		Branch:       "feat/adapter",
		CreateBranch: true,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if created.Branch != "feat/adapter" || created.IsMain {
		t.Fatalf("created = %+v", created)
	}
	if !strings.HasPrefix(created.Path, snapshot.DefaultParent+string(os.PathSeparator)) {
		t.Fatalf("path = %q, want below %q", created.Path, snapshot.DefaultParent)
	}
	cleaned, err := adapter.Inspect(context.Background(), repo, 0)
	if err != nil {
		t.Fatalf("Inspect after create: %v", err)
	}
	if len(cleaned.Worktrees) != 2 {
		t.Fatalf("worktrees = %+v", cleaned.Worktrees)
	}
	// Removing the main worktree is refused with the transport sentinel.
	if err := adapter.Remove(context.Background(), repo, repo, true); !errors.Is(err, httpapi.ErrWorktreeMain) {
		t.Fatalf("remove main err = %v", err)
	}
	if err := adapter.Remove(context.Background(), repo, created.Path, false); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := os.Stat(created.Path); !os.IsNotExist(err) {
		t.Fatalf("worktree still present: %v", err)
	}
}
