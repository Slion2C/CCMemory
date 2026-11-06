package gitcheckpoint_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/storage/gitcheckpoint"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s %v", args, out, err)
	}
	return strings.TrimSpace(string(out))
}

func TestIsolatedContentCheckpoint(t *testing.T) {
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	source := filepath.Join(root, "source")
	target := filepath.Join(root, "target")
	git(t, root, "init", "--bare", remote)
	git(t, root, "init", "-b", "main", source)
	write := func(dir, name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git(t, source, "config", "user.name", "fixture")
	git(t, source, "config", "user.email", "test@example.org")
	write(source, "tracked", "base")
	write(source, ".gitignore", "ignored\n")
	git(t, source, "add", ".")
	git(t, source, "commit", "-m", "base")
	git(t, source, "remote", "add", "origin", remote)
	git(t, source, "push", "origin", "main")
	git(t, root, "clone", "-b", "main", remote, target)
	write(target, "tracked", "target edits")
	write(source, "tracked", "staged")
	git(t, source, "add", "tracked")
	write(source, "tracked", "disk")
	write(source, "ignored", "secret")
	write(source, ".env", "git includes this")
	before := git(t, source, "status", "--porcelain")
	idx := filepath.Join(source, ".git", "index")
	old, err := os.ReadFile(idx)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	snap, err := gitcheckpoint.Capture(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	ref := "refs/agentrepo/checkpoints/session/cp1"
	pin := strings.Repeat("a", 64)
	if err := gitcheckpoint.Pin(ctx, source, pin, snap.Commit); err != nil {
		t.Fatal(err)
	}
	git(t, source, "gc", "--prune=now")
	if err := gitcheckpoint.Publish(ctx, source, "origin", ref, snap.Commit); err != nil {
		t.Fatal(err)
	}
	if err := gitcheckpoint.Publish(ctx, source, "origin", ref, snap.Commit); err != nil {
		t.Fatal("failed idempotent publication", err)
	}
	if err := gitcheckpoint.ReleasePin(ctx, source, pin, snap.Commit); err != nil {
		t.Fatal(err)
	}
	if err := gitcheckpoint.ReleasePin(ctx, source, pin, snap.Commit); err != nil {
		t.Fatal("replayed ACK", err)
	}
	index, err := os.ReadFile(idx)
	if err != nil || string(index) != string(old) {
		t.Fatal("source index changed")
	}
	if got := git(t, source, "status", "--porcelain"); got != before {
		t.Fatal(got)
	}
	isolated := filepath.Join(root, "isolated")
	if err := gitcheckpoint.Restore(ctx, target, "origin", ref, snap.Commit, isolated); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"tracked": "disk", ".env": "git includes this"} {
		b, err := os.ReadFile(filepath.Join(isolated, name))
		if err != nil || string(b) != want {
			t.Fatal(name, string(b), err)
		}
	}
	if _, err := os.Stat(filepath.Join(isolated, "ignored")); !os.IsNotExist(err) {
		t.Fatal("ignored file restored")
	}
	if got := git(t, isolated, "status", "--porcelain"); got != "" {
		t.Fatal(got)
	}
	if err := gitcheckpoint.Restore(ctx, target, "origin", ref, snap.Commit, isolated); err != nil {
		t.Fatalf("restore retry: %v", err)
	}
	git(t, isolated, "update-index", "--assume-unchanged", "tracked")
	write(isolated, "tracked", "new work")
	if err := gitcheckpoint.Remove(ctx, target, isolated, snap.Commit, false); err == nil {
		t.Fatal("deleted dirty worktree")
	}
	if err := gitcheckpoint.Restore(ctx, target, "origin", ref, snap.Commit, isolated); err == nil {
		t.Fatal("overwrote dirty worktree")
	}
	git(t, isolated, "update-index", "--no-assume-unchanged", "tracked")
	newSnapshot, err := gitcheckpoint.Capture(ctx, isolated)
	if err != nil {
		t.Fatal(err)
	}
	write(isolated, "ignored", "local only")
	if err := gitcheckpoint.RemoveSaved(ctx, target, isolated, snap.Commit, newSnapshot.Commit); err == nil {
		t.Fatal("deleted ignored edits")
	}
	if err := os.Remove(filepath.Join(isolated, "ignored")); err != nil {
		t.Fatal(err)
	}
	if err := gitcheckpoint.RemoveSaved(ctx, target, isolated, snap.Commit, newSnapshot.Commit); err != nil {
		t.Fatal(err)
	}
	if err := gitcheckpoint.Discard(ctx, source, "origin", ref, strings.Repeat("0", 40)); err == nil {
		t.Fatal("deleted changed ref")
	}
	if err := gitcheckpoint.Discard(ctx, source, "origin", ref, snap.Commit); err != nil {
		t.Fatal(err)
	}
	if err := gitcheckpoint.Verify(ctx, source, "origin", ref, snap.Commit); err == nil {
		t.Fatal("missing ref passed verification")
	}
	b, _ := os.ReadFile(filepath.Join(target, "tracked"))
	if string(b) != "target edits" {
		t.Fatal("target overwritten")
	}
	write(source, ".gitattributes", "*.asset filter=lfs\n")
	write(source, "data.asset", "lfs data")
	if _, err := gitcheckpoint.Capture(ctx, source); err == nil || !strings.Contains(err.Error(), "LFS") {
		t.Fatalf("LFS preflight: %v", err)
	}
	if err := os.Remove(filepath.Join(source, ".gitattributes")); err != nil {
		t.Fatal(err)
	}
	git(t, source, "update-index", "--add", "--cacheinfo", "160000,"+git(t, source, "rev-parse", "HEAD")+",child")
	git(t, source, "init", "child")
	git(t, filepath.Join(source, "child"), "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "nested")
	if _, err := gitcheckpoint.Capture(ctx, source); err == nil || !strings.Contains(err.Error(), "子模块") {
		t.Fatalf("submodule preflight: %v", err)
	}
	if got := git(t, remote, "rev-parse", "refs/heads/main"); got != git(t, source, "rev-parse", "HEAD") {
		t.Fatal("branch moved")
	}
}

func TestRemoteURLForWorkspaceCreation(t *testing.T) {
	dir := t.TempDir()
	git(t, dir, "init")
	for raw, want := range map[string]string{
		"https://user:secret@EXAMPLE.org/Org/Repo.git?access_token=secret#ref": "https://EXAMPLE.org/Org/Repo.git",
		"git@example.org:Org/Repo.git":                                         "git@example.org:Org/Repo.git",
		"ssh://git@example.org:2222/Org/Repo.git":                              "ssh://git@example.org:2222/Org/Repo.git",
		"file:///private/git":                                                  "", "ext::helper": "", "-oProxyCommand=bad:repo": "", "C:/repo": "",
	} {
		git(t, dir, "config", "remote.origin.url", raw)
		if got := gitcheckpoint.RemoteURL(context.Background(), dir, "origin"); got != want {
			t.Errorf("expected %q, got %q", want, got)
		}
	}
}

func TestUpdateBoundWorkspaceReusesDirectoryAndPreservesUnsavedChanges(t *testing.T) {
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	git(t, root, "init", "--bare", remote)
	source := filepath.Join(root, "source")
	git(t, root, "init", source)
	git(t, source, "config", "user.name", "test")
	git(t, source, "config", "user.email", "test@example.invalid")
	git(t, source, "commit", "--allow-empty", "-m", "base")
	git(t, source, "remote", "add", "origin", remote)
	target := filepath.Join(root, "target")
	git(t, root, "clone", source, target)
	git(t, target, "remote", "set-url", "origin", remote)
	ctx := context.Background()
	for i, content := range []string{"first", "second"} {
		if err := os.WriteFile(filepath.Join(source, "work.txt"), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		snap, err := gitcheckpoint.Capture(ctx, source)
		if err != nil {
			t.Fatal(err)
		}
		ref := "refs/agentrepo/checkpoints/session/" + content
		if err := gitcheckpoint.Publish(ctx, source, "origin", ref, snap.Commit); err != nil {
			t.Fatal(err)
		}
		if i == 1 {
			if err := os.WriteFile(filepath.Join(target, "work.txt"), []byte("unsaved"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := gitcheckpoint.Update(ctx, target, "origin", ref, snap.Commit); err == nil {
				t.Fatal("overwrote unsaved changes")
			}
			raw, _ := os.ReadFile(filepath.Join(target, "work.txt"))
			if string(raw) != "unsaved" {
				t.Fatal("changed blocked workspace")
			}
			// WIP already saved in this checkpoint can be adopted in place.
			if err := os.WriteFile(filepath.Join(target, "work.txt"), []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if err := gitcheckpoint.Update(ctx, target, "origin", ref, snap.Commit); err != nil {
			t.Fatal(err)
		}
		if got := git(t, target, "rev-parse", "HEAD"); got != snap.Commit {
			t.Fatal("wrong version")
		}
		if got := git(t, target, "status", "--porcelain"); got != "" {
			t.Fatal(got)
		}
	}
	if got := strings.Count(git(t, target, "worktree", "list", "--porcelain"), "worktree "); got != 1 {
		t.Fatalf("created %d worktrees", got)
	}
}
