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

// newWorktree creates a committed worktree with a user identity and returns it.
func newWorktree(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	git(t, dir, "init", "-b", "main")
	git(t, dir, "config", "user.name", "fixture")
	git(t, dir, "config", "user.email", "test@example.org")
	writeFile(t, dir, "tracked.txt", "base\n")
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-m", "base")
	return dir
}

func writeFile(t *testing.T, dir, name, value string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(value), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestCaptureRejectsOversizedBlob proves the Git-host ceiling is enforced before
// anything is published, and that the message names the file.
func TestCaptureRejectsOversizedBlob(t *testing.T) {
	dir := newWorktree(t)
	writeFile(t, dir, "models/weights.bin", strings.Repeat("x", 2<<20))
	_, err := gitcheckpoint.CaptureWithOptions(context.Background(), dir, gitcheckpoint.CaptureOptions{MaxBlobBytes: 1 << 20})
	if err == nil {
		t.Fatal("oversized blob was accepted")
	}
	message := err.Error()
	for _, want := range []string{"代码工作区单文件超过 Git 远端上限", "models/weights.bin", "supplements.json"} {
		if !strings.Contains(message, want) {
			t.Fatalf("message %q is missing %q", message, want)
		}
	}
}

// TestCaptureExcludedPathStaysOutOfTheCommit proves a declared supplement never
// enters the snapshot: it is not in the tree, not in the inclusion report, and
// the worktree still holds its bytes.
func TestCaptureExcludedPathStaysOutOfTheCommit(t *testing.T) {
	dir := newWorktree(t)
	writeFile(t, dir, "data/sample.bin", strings.Repeat("y", 1<<20))
	writeFile(t, dir, "notes.txt", "keep me\n")
	ctx := context.Background()

	snap, err := gitcheckpoint.CaptureWithOptions(ctx, dir, gitcheckpoint.CaptureOptions{
		ExcludePaths: []string{"data/sample.bin"},
		MaxBlobBytes: 1 << 20,
	})
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	tree := git(t, dir, "ls-tree", "-r", "--name-only", snap.Commit)
	if strings.Contains(tree, "sample.bin") {
		t.Fatalf("supplement entered the commit: %s", tree)
	}
	if !strings.Contains(tree, "notes.txt") {
		t.Fatalf("ordinary untracked file is missing: %s", tree)
	}
	for _, included := range snap.Included {
		if strings.Contains(included, "sample.bin") {
			t.Fatalf("supplement reported as included: %v", snap.Included)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "data", "sample.bin")); err != nil {
		t.Fatalf("supplement bytes were removed from the worktree: %v", err)
	}
	// The real index must not have gained the path either.
	if staged := git(t, dir, "ls-files", "--cached"); strings.Contains(staged, "sample.bin") {
		t.Fatalf("supplement entered the real index: %s", staged)
	}
}

// TestCaptureRejectsInvalidExcludedPath proves a path that escapes the worktree
// is refused before Git is invoked.
func TestCaptureRejectsInvalidExcludedPath(t *testing.T) {
	dir := newWorktree(t)
	for _, path := range []string{"../outside.bin", "/abs.bin", `..\outside.bin`} {
		if _, err := gitcheckpoint.CaptureWithOptions(context.Background(), dir, gitcheckpoint.CaptureOptions{ExcludePaths: []string{path}}); err == nil {
			t.Fatalf("path %q was accepted", path)
		}
	}
}

// TestCaptureLFSOptIn proves the historical default still refuses LFS and that
// the opt-in records the pointers instead of failing.
func TestCaptureLFSOptIn(t *testing.T) {
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("git-lfs is not installed")
	}
	dir := newWorktree(t)
	git(t, dir, "lfs", "install", "--local")
	writeFile(t, dir, ".gitattributes", "*.bin filter=lfs diff=lfs merge=lfs -text\n")
	writeFile(t, dir, "blob.bin", strings.Repeat("z", 4096))
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-m", "lfs asset")
	ctx := context.Background()

	if _, err := gitcheckpoint.Capture(ctx, dir); err == nil || !strings.Contains(err.Error(), "LFS") {
		t.Fatalf("default capture accepted LFS: %v", err)
	}
	snap, err := gitcheckpoint.CaptureWithOptions(ctx, dir, gitcheckpoint.CaptureOptions{AllowLFS: true})
	if err != nil {
		t.Fatalf("opt-in capture: %v", err)
	}
	if !snap.LFSUsed {
		t.Fatal("LFSUsed was not recorded")
	}
	// The commit must hold a pointer, not the 4 KiB payload.
	pointer := git(t, dir, "cat-file", "blob", snap.Commit+":blob.bin")
	if !strings.HasPrefix(pointer, "version https://git-lfs.github.com/spec/v1") {
		t.Fatalf("committed blob is not a pointer: %q", pointer)
	}
}

// TestPushAndFetchLFSRoundTrip proves the object ids are published and can be
// fetched back, which is what makes a restored checkpoint usable.
func TestPushAndFetchLFSRoundTrip(t *testing.T) {
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("git-lfs is not installed")
	}
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	git(t, root, "init", "--bare", remote)
	source := newWorktree(t)
	git(t, source, "lfs", "install", "--local")
	git(t, source, "remote", "add", "origin", remote)
	writeFile(t, source, ".gitattributes", "*.bin filter=lfs diff=lfs merge=lfs -text\n")
	payload := strings.Repeat("q", 8192)
	writeFile(t, source, "asset.bin", payload)
	git(t, source, "add", ".")
	git(t, source, "commit", "-m", "lfs asset")
	git(t, source, "push", "origin", "main")

	ctx := context.Background()
	snap, err := gitcheckpoint.CaptureWithOptions(ctx, source, gitcheckpoint.CaptureOptions{AllowLFS: true})
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	if err := gitcheckpoint.PushLFS(ctx, source, "origin", snap.Commit); err != nil {
		t.Fatalf("push lfs: %v", err)
	}
	if err := gitcheckpoint.Publish(ctx, source, "origin", "refs/agentrepo/checkpoints/session/cp-lfs", snap.Commit); err != nil {
		t.Fatalf("publish: %v", err)
	}

	// A fresh repository stands in for another device: it must fetch both the
	// ref and the LFS objects before a checkout can produce real bytes.
	target := filepath.Join(root, "target")
	git(t, root, "init", "-b", "main", target)
	git(t, target, "remote", "add", "origin", remote)
	if err := gitcheckpoint.Verify(ctx, target, "origin", "refs/agentrepo/checkpoints/session/cp-lfs", snap.Commit); err != nil {
		t.Fatalf("verify: %v", err)
	}
	if err := gitcheckpoint.FetchLFS(ctx, target, "origin", snap.Commit); err != nil {
		t.Fatalf("fetch lfs: %v", err)
	}
	git(t, target, "checkout", "--detach", snap.Commit)
	restored, err := os.ReadFile(filepath.Join(target, "asset.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if string(restored) != payload {
		t.Fatalf("restored %d bytes, want the %d-byte payload (a pointer file means the objects were not fetched)", len(restored), len(payload))
	}
}
