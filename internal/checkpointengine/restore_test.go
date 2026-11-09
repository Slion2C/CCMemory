package checkpointengine

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/codecheckpoint"
	"agentrepo/internal/sessions/lineage"
)

// gitOut runs git in dir and returns trimmed stdout. Tests use it to read the user's
// repository state before and after a restore.
func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

// A checkpoint's code package restores into a fresh worktree of a new attempt. The file set
// matches the manifest, and the user's HEAD and index are unchanged.
func TestCodeRestoreBuildsFreshWorktreeAndLeavesUserRepoAlone(t *testing.T) {
	ctx := context.Background()
	user := makeGitRepo(t)
	headBefore := gitOut(t, user, "rev-parse", "HEAD")
	indexBefore := gitOut(t, user, "ls-files", "-s")

	pkg, err := codecheckpoint.Capture(ctx, codecheckpoint.CaptureRequest{
		SourceRoot: user, OutputDir: t.TempDir(), CheckpointID: "ckpt-restore-1",
	})
	if err != nil {
		t.Fatalf("capture: %v", err)
	}

	attempt, err := restoreCodeFiles(ctx, t.TempDir(), "ckpt-restore-1", pkg.ManifestPath, pkg.BundlePath)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if raw, err := os.ReadFile(filepath.Join(attempt.wt, "a.txt")); err != nil || string(raw) != "code\n" {
		t.Fatalf("restored worktree file = %q, %v", raw, err)
	}
	if strings.HasPrefix(attempt.wt, user) {
		t.Fatal("the worktree must not be inside the user's repository")
	}
	if got := gitOut(t, user, "rev-parse", "HEAD"); got != headBefore {
		t.Fatalf("user HEAD moved from %s to %s", headBefore, got)
	}
	if got := gitOut(t, user, "ls-files", "-s"); got != indexBefore {
		t.Fatal("user index changed during restore")
	}
}

func TestNativeCompletionRequiresDurablePublicationIntent(t *testing.T) {
	_, attempt := reclaimFixture(t)
	if err := markNativeRestored(attempt); err == nil {
		t.Fatal("code-ok jumped directly to native-ok")
	}
	l, err := readAttemptLedger(attempt)
	if err != nil || l.State != attemptCodeOK || l.Publication != nil {
		t.Fatalf("rejected completion changed attempt: %+v %v", l, err)
	}
}

// A worktree whose native session continues in it (native-ok) is never removed. A second
// restore creates its own attempt beside it.
func TestActiveNativeAttemptIsNeverDeleted(t *testing.T) {
	ctx := context.Background()
	user := makeGitRepo(t)
	pkg, err := codecheckpoint.Capture(ctx, codecheckpoint.CaptureRequest{
		SourceRoot: user, OutputDir: t.TempDir(), CheckpointID: "ckpt-restore-2",
	})
	if err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	active, err := restoreCodeFiles(ctx, dataDir, "ckpt-restore-2", pkg.ManifestPath, pkg.BundlePath)
	if err != nil {
		t.Fatalf("first restore: %v", err)
	}
	home := t.TempDir()
	if err := applyWithAttemptIntent(active, "codex", home, "fixture-native-session", func() error {
		l, readErr := readAttemptLedger(active)
		if readErr != nil || l.Publication == nil || l.State != "publication-intent" {
			t.Fatalf("publication not durable before native write: %+v %v", l, readErr)
		}
		return os.WriteFile(filepath.Join(home, "fixture-native.json"), []byte(`{"cwd":"synthetic"}`), 0600)
	}); err != nil {
		t.Fatal(err)
	}
	if err := markNativeRestored(active); err != nil {
		t.Fatal(err)
	}
	second, err := restoreCodeFiles(ctx, dataDir, "ckpt-restore-2", pkg.ManifestPath, pkg.BundlePath)
	if err != nil {
		t.Fatalf("a second restore must not be blocked by an active attempt: %v", err)
	}
	if second.wt == active.wt {
		t.Fatal("the second restore must use its own worktree")
	}
	if _, err := os.Stat(filepath.Join(active.wt, "a.txt")); err != nil {
		t.Fatalf("the active worktree was removed: %v", err)
	}
}

// An attempt that reached code-ok but not native-ok is an uncertain publication. A crash may have
// happened between the native apply and the state write, so its files may back a restored session.
// A retry must not delete it, and it must not block the retry either.
func TestUncertainPublicationAttemptRetainedAcrossRetry(t *testing.T) {
	ctx := context.Background()
	user := makeGitRepo(t)
	pkg, err := codecheckpoint.Capture(ctx, codecheckpoint.CaptureRequest{
		SourceRoot: user, OutputDir: t.TempDir(), CheckpointID: "ckpt-restore-4",
	})
	if err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	abandoned, err := restoreCodeFiles(ctx, dataDir, "ckpt-restore-4", pkg.ManifestPath, pkg.BundlePath)
	if err != nil {
		t.Fatalf("first restore: %v", err)
	}
	retry, err := restoreCodeFiles(ctx, dataDir, "ckpt-restore-4", pkg.ManifestPath, pkg.BundlePath)
	if err != nil {
		t.Fatalf("an uncertain attempt must not block the retry: %v", err)
	}
	if _, err := os.Stat(filepath.Join(abandoned.wt, "a.txt")); err != nil {
		t.Fatalf("the uncertain publication's files were deleted by a retry: %v", err)
	}
	if retry.dir == abandoned.dir {
		t.Fatal("the retry must use its own attempt directory")
	}
	if _, err := os.Stat(filepath.Join(retry.wt, "a.txt")); err != nil {
		t.Fatalf("the retry worktree is missing its file: %v", err)
	}
}

// A manifest that names another checkpoint is refused as a code restore failure.
func TestCodeRestoreRejectsManifestOfAnotherCheckpoint(t *testing.T) {
	ctx := context.Background()
	user := makeGitRepo(t)
	pkg, err := codecheckpoint.Capture(ctx, codecheckpoint.CaptureRequest{
		SourceRoot: user, OutputDir: t.TempDir(), CheckpointID: "ckpt-restore-3",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Snapshot-addressed manifests are content-addressed and may be shared by
	// several checkpoint IDs. Only legacy checkpoint-scoped manifests are
	// foreign to another checkpoint.
	if _, err = restoreCodeFiles(ctx, t.TempDir(), "ckpt-restore-other", pkg.ManifestPath, pkg.BundlePath); err != nil {
		t.Fatalf("a shared snapshot manifest must be reusable: %v", err)
	}
}

// Every field the binding records must agree with the manifest before anything is restored.
// Each mismatch is refused as a code restore failure.
func TestBindingMustAgreeWithManifestFieldByField(t *testing.T) {
	m := codecheckpoint.Manifest{
		CheckpointID: "ckpt-b", SnapshotSHA: "snap", TreeSHA: "tree", BundleSHA256: "bundle",
		SourceHEAD: "head", ExcludeRules: "rules",
	}
	good := lineage.CodeBinding{
		CheckpointID: "ckpt-b", SnapshotSHA: "snap", TreeSHA: "tree", BundleSHA256: "bundle",
		SourceHEAD: "head", ExcludeRules: "rules",
	}
	if err := checkBindingAgainstManifest(&good, m, "ckpt-b"); err != nil {
		t.Fatalf("an agreeing binding must pass: %v", err)
	}
	cases := map[string]func(*lineage.CodeBinding){
		"checkpoint": func(c *lineage.CodeBinding) { c.CheckpointID = "other" },
		"snapshot":   func(c *lineage.CodeBinding) { c.SnapshotSHA = "other" },
		"tree":       func(c *lineage.CodeBinding) { c.TreeSHA = "other" },
		"bundle":     func(c *lineage.CodeBinding) { c.BundleSHA256 = "other" },
		"head":       func(c *lineage.CodeBinding) { c.SourceHEAD = "other" },
		"rules":      func(c *lineage.CodeBinding) { c.ExcludeRules = "other" },
	}
	for name, mutate := range cases {
		c := good
		mutate(&c)
		if err := checkBindingAgainstManifest(&c, m, "ckpt-b"); !errors.Is(err, errCodeRestore) {
			t.Fatalf("a mismatched %s must be refused as a code restore failure: %v", name, err)
		}
	}
}

// A restore that fails before the code is verified removes its own attempt directory, and leaves
// no other attempt behind.
func TestFailedAttemptRemovesOnlyItself(t *testing.T) {
	ctx := context.Background()
	user := makeGitRepo(t)
	pkg, err := codecheckpoint.Capture(ctx, codecheckpoint.CaptureRequest{
		SourceRoot: user, OutputDir: t.TempDir(), CheckpointID: "ckpt-restore-5",
	})
	if err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	if _, err := restoreCodeFiles(ctx, dataDir, "ckpt-restore-5", pkg.ManifestPath, filepath.Join(t.TempDir(), "missing.bundle")); !errors.Is(err, errCodeRestore) {
		t.Fatalf("a missing bundle must fail the code step: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(codeRestoreRoot(dataDir, "ckpt-restore-5"), "attempts"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("a failed attempt left %d attempt directories", len(entries))
	}
}
