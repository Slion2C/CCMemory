package codecheckpoint

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// buildDirtySource creates a source repository with an unpushed commit and every kind of
// working-tree change the checkpoint must handle. It returns the blob ids of the .env
// contents committed to history, so the test can check they never reach the checkpoint.
func buildDirtySource(t *testing.T, mtime time.Time) (repo, oldEnvBlob, newEnvBlob string) {
	t.Helper()
	repo = newRepo(t)

	writeFile(t, repo, "a.txt", "a v1\n")
	writeFile(t, repo, "b.txt", "b v1\n")
	writeFile(t, repo, "deleted.txt", "gone\n")
	writeFile(t, repo, "rename-old.txt", "rename me\n")
	writeFile(t, repo, ".env", "OLD_SECRET=1\n")
	writeFile(t, repo, ".gitignore", "ignored/\n*.log\n")
	testGit(t, repo, "add", "-A")
	testGit(t, repo, "commit", "-q", "-m", "initial")
	oldEnvBlob = testGit(t, repo, "rev-parse", "HEAD:.env")

	// Unpushed commit that also tracks a newer .env version.
	writeFile(t, repo, "a.txt", "a committed v2\n")
	writeFile(t, repo, ".env", "SECRET_V2=2\n")
	testGit(t, repo, "add", "-A")
	testGit(t, repo, "commit", "-q", "-m", "unpushed")
	newEnvBlob = testGit(t, repo, "rev-parse", "HEAD:.env")

	// Staged and unstaged changes to the same tracked file.
	writeFile(t, repo, "a.txt", "a staged\n")
	testGit(t, repo, "add", "a.txt")
	writeFile(t, repo, "a.txt", "a unstaged\n")

	// Unstaged modification and an unstaged deletion.
	writeFile(t, repo, "b.txt", "b dirty\n")
	if err := os.Remove(filepath.Join(repo, "deleted.txt")); err != nil {
		t.Fatal(err)
	}

	// Staged rename, then an unstaged edit to the renamed file.
	testGit(t, repo, "mv", "rename-old.txt", "renamed.txt")
	writeFile(t, repo, "renamed.txt", "rename me\nmodified\n")

	// Tracked sensitive file with a dirty working copy.
	writeFile(t, repo, ".env", "SECRET_V3=3\n")

	// Untracked content that must be captured.
	writeFile(t, repo, "new.txt", "new\n")
	writeFile(t, repo, "sub/deep/new2.txt", "deep\n")

	// Untracked content that must be excluded.
	writeFile(t, repo, "ignored/cache.bin", "cache\n")
	writeFile(t, repo, "debug.log", "log\n")
	writeFile(t, repo, ".env.local", "LOCAL_SECRET=1\n")
	writeFile(t, repo, "key.pem", "-----BEGIN PRIVATE KEY-----\n")
	writeFile(t, repo, ".agentrepo/state.json", "{}\n")
	writeFile(t, repo, "node_modules/x/index.js", "x\n")

	if err := os.Chtimes(filepath.Join(repo, "a.txt"), mtime, mtime); err != nil {
		t.Fatal(err)
	}
	return repo, oldEnvBlob, newEnvBlob
}

// TestCaptureRestoreRoundTrip captures a dirty source, removes the source, then restores the
// bundle into a dirty target. It checks content, SHA, and that the target's state is kept.
func TestCaptureRestoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	mtime := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	source, oldEnvBlob, newEnvBlob := buildDirtySource(t, mtime)
	sourceBefore := stateOf(t, source)
	sourceStatus := statusOf(t, source)
	sourceHEAD := testGit(t, source, "rev-parse", "HEAD")

	outDir := tmpDir(t)
	pkg, err := Capture(ctx, CaptureRequest{SourceRoot: source, OutputDir: outDir, CheckpointID: "cp1"})
	if err != nil {
		t.Fatalf("capture: %v", err)
	}

	// Capture must not write to the source.
	assertSameState(t, "source state after capture", sourceBefore, stateOf(t, source))
	if got := statusOf(t, source); got != sourceStatus {
		t.Fatalf("source status changed:\nbefore=%q\nafter=%q", sourceStatus, got)
	}

	m := pkg.Manifest
	wantFiles := []string{".gitignore", "a.txt", "b.txt", "new.txt", "renamed.txt", "sub/deep/new2.txt"}
	if got := filePaths(m); strings.Join(got, ",") != strings.Join(wantFiles, ",") {
		t.Fatalf("files = %v, want %v", got, wantFiles)
	}
	if got := fileByPath(t, m, "a.txt").SHA256; got != sha256Of("a unstaged\n") {
		t.Fatalf("a.txt hash = %s; want the unstaged content", got)
	}
	if got := fileByPath(t, m, "renamed.txt").SHA256; got != sha256Of("rename me\nmodified\n") {
		t.Fatalf("renamed.txt content not captured")
	}
	// A staged git mv removes rename-old.txt from the index, so it is not a deletion.
	// Only the unstaged removal of deleted.txt is listed.
	if len(m.Deleted) != 1 || m.Deleted[0] != "deleted.txt" {
		t.Fatalf("deleted = %v, want [deleted.txt]", m.Deleted)
	}
	for _, f := range m.Files {
		if f.Path == "rename-old.txt" {
			t.Fatalf("rename-old.txt must not be in the snapshot")
		}
	}
	wantExcluded := map[string]string{
		".env":                    ReasonSensitiveEnv,
		".env.local":              ReasonSensitiveEnv,
		"key.pem":                 ReasonSensitiveCredential,
		".agentrepo/state.json":   ReasonAgentrepoState,
		"node_modules/x/index.js": ReasonCache,
		"ignored/":                ReasonGitignored,
		"debug.log":               ReasonGitignored,
	}
	for p, reason := range wantExcluded {
		got, ok := exclusionOf(m, p)
		if !ok || got != reason {
			t.Fatalf("exclusion of %q = (%q, %v), want %q", p, got, ok, reason)
		}
	}
	if m.SourceHEAD != sourceHEAD {
		t.Fatalf("source head recorded as %s, want %s", m.SourceHEAD, sourceHEAD)
	}
	if err := Verify(ctx, pkg); err != nil {
		t.Fatalf("verify: %v", err)
	}

	// Remove the source so only the bundle and manifest remain.
	moved := source + ".moved"
	if err := os.Rename(source, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(moved); err != nil {
		t.Fatal(err)
	}

	// Build a dirty target with its own staged, unstaged and untracked content.
	target := newRepo(t)
	writeFile(t, target, "a.txt", "target a\n")
	writeFile(t, target, "b.txt", "target b\n")
	testGit(t, target, "add", "-A")
	testGit(t, target, "commit", "-q", "-m", "target base")
	writeFile(t, target, "a.txt", "target staged\n")
	testGit(t, target, "add", "a.txt")
	writeFile(t, target, "b.txt", "target unstaged\n")
	writeFile(t, target, "target-only.txt", "keep me\n")
	if err := os.Chtimes(filepath.Join(target, "b.txt"), mtime, mtime); err != nil {
		t.Fatal(err)
	}
	targetBefore := stateOf(t, target)
	targetStatus := statusOf(t, target)
	targetHEAD := testGit(t, target, "rev-parse", "HEAD")

	wt := filepath.Join(tmpDir(t), "isolated")
	res, err := Restore(ctx, RestoreRequest{
		TargetRoot:   target,
		BundlePath:   pkg.BundlePath,
		Manifest:     m,
		WorktreePath: wt,
	})
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if res.SnapshotSHA != m.SnapshotSHA || res.WorktreePath != wt || res.FileCount != len(m.Files) {
		t.Fatalf("result = %+v", res)
	}

	// Target HEAD, index, every file hash and mtime, and status must not change.
	assertSameState(t, "target state after restore", targetBefore, stateOf(t, target))
	if got := statusOf(t, target); got != targetStatus {
		t.Fatalf("target status changed:\nbefore=%q\nafter=%q", targetStatus, got)
	}
	if got := testGit(t, target, "rev-parse", "HEAD"); got != targetHEAD {
		t.Fatalf("target HEAD moved from %s to %s", targetHEAD, got)
	}

	// The worktree matches the captured content exactly.
	if got := testGit(t, wt, "rev-parse", "HEAD"); got != m.SnapshotSHA {
		t.Fatalf("worktree HEAD = %s, want snapshot %s", got, m.SnapshotSHA)
	}
	if got := readString(t, filepath.Join(wt, "a.txt")); got != "a unstaged\n" {
		t.Fatalf("worktree a.txt = %q", got)
	}
	if got := readString(t, filepath.Join(wt, "renamed.txt")); got != "rename me\nmodified\n" {
		t.Fatalf("worktree renamed.txt = %q", got)
	}
	if got := readString(t, filepath.Join(wt, "sub/deep/new2.txt")); got != "deep\n" {
		t.Fatalf("worktree sub/deep/new2.txt = %q", got)
	}
	for _, gone := range []string{"deleted.txt", "rename-old.txt", ".env", "key.pem", "debug.log"} {
		if _, err := os.Stat(filepath.Join(wt, gone)); !os.IsNotExist(err) {
			t.Fatalf("%s must not exist in the worktree (err=%v)", gone, err)
		}
	}

	// The hidden ref points at a parentless snapshot. Historical .env blobs are absent.
	if got := testGit(t, target, "rev-parse", "refs/agentrepo/checkpoints/cp1"); got != m.SnapshotSHA {
		t.Fatalf("hidden ref = %s, want %s", got, m.SnapshotSHA)
	}
	if parents := strings.Fields(testGit(t, target, "rev-list", "--parents", "-n", "1", m.SnapshotSHA)); len(parents) != 1 {
		t.Fatalf("snapshot has parents: %v", parents)
	}
	for _, blob := range []string{oldEnvBlob, newEnvBlob} {
		if _, err := testGitRaw(target, nil, "cat-file", "-e", blob); err == nil {
			t.Fatalf("historical .env blob %s reached the target object store", blob)
		}
	}
}
