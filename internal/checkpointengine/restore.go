package checkpointengine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"agentrepo/internal/codecheckpoint"
	"agentrepo/internal/live"
	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/platform/safefs"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/gitcheckpoint"
	"agentrepo/internal/transport/hubclient"
)

// errCodeRestore marks a failure in the code restore step. Native restore failures are
// reported separately, and neither kind can produce READY.
var errCodeRestore = errors.New("代码恢复失败")

// Attempt states, written to the attempt's state file.
const (
	attemptInProgress = "in-progress"
	attemptCodeOK     = "code-ok"
	attemptNativeOK   = "native-ok"
)

// attempt is one code restore. Dir owns the worktree and its state file. Wt is the
// worktree that the native session continues in.
type Attempt struct {
	dir string
	wt  string
}

// codeRestoreRoot holds everything for one checkpoint's code restores. It lives under the
// runner's data directory and never inside the user's repository. The scratch repository
// is a regular, non-bare repository because codecheckpoint.Restore requires a non-bare
// worktree top level for TargetRoot. A bare repository would fail that check.
func codeRestoreRoot(dataDir, checkpointID string) string {
	return filepath.Join(dataDir, "runner", "code-restore", checkpointID)
}

// checkBindingAgainstManifest checks the full code binding against the manifest it
// names, before anything is restored. Every field the manifest records must agree. The
// adapter version is not recorded in the manifest, so it cannot be checked here.
func checkBindingAgainstManifest(c *lineage.CodeBinding, m codecheckpoint.Manifest, checkpointID string) error {
	if c.CheckpointID != checkpointID || (m.CheckpointID != "" && c.CheckpointID != m.CheckpointID) {
		return fmt.Errorf("%w: 绑定的检查点与清单不符", errCodeRestore)
	}
	// Empty and "git" are the same legacy kind.
	bindingKind := c.Kind
	if bindingKind == "" {
		bindingKind = codecheckpoint.KindGit
	}
	manifestKind := m.Kind
	if manifestKind == "" {
		manifestKind = codecheckpoint.KindGit
	}
	if bindingKind != manifestKind {
		return fmt.Errorf("%w: 代码类型与清单不符", errCodeRestore)
	}
	switch {
	case c.SnapshotSHA != m.SnapshotSHA:
		return fmt.Errorf("%w: 快照提交与清单不符", errCodeRestore)
	case c.TreeSHA != m.TreeSHA:
		return fmt.Errorf("%w: 树对象与清单不符", errCodeRestore)
	case c.BundleSHA256 != m.BundleSHA256:
		return fmt.Errorf("%w: bundle 摘要与清单不符", errCodeRestore)
	case c.SourceHEAD != m.SourceHEAD:
		return fmt.Errorf("%w: 来源 HEAD 与清单不符", errCodeRestore)
	case c.ExcludeRules != m.ExcludeRules:
		return fmt.Errorf("%w: 排除规则与清单不符", errCodeRestore)
	}
	return nil
}

// isGitWorktree reports whether dir is already inside a Git worktree.
func isGitWorktree(ctx context.Context, dir string) bool {
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--show-toplevel")
	hideRestoreCommand(cmd)
	return cmd.Run() == nil
}

// restoreCodeFiles restores the code snapshot described by manifestPath and bundlePath
// into a fresh worktree of a new attempt. The user's repository is not an input and is
// never written. No other attempt is removed automatically, whatever its state. Earlier
// attempts may still hold a published native cwd, and deleting them without an ownership
// record could break a running session. If this attempt fails before the code is verified,
// it removes its own worktree before returning.
func restoreCodeFiles(ctx context.Context, dataDir, checkpointID string, manifestPath, bundlePath string) (Attempt, error) {
	m, err := codecheckpoint.LoadManifest(manifestPath)
	if err != nil {
		return Attempt{}, fmt.Errorf("%w: 清单无法解析：%v", errCodeRestore, err)
	}
	if m.CheckpointID != "" && m.CheckpointID != checkpointID {
		// Legacy manifests are checkpoint-scoped. Snapshot-addressed manifests
		// have no checkpoint ID and may be shared by several checkpoints.
		return Attempt{}, fmt.Errorf("%w: 清单属于另一个检查点", errCodeRestore)
	}
	if checkpointID == "" || checkpointID == "." || checkpointID == ".." || filepath.Base(checkpointID) != checkpointID || strings.ContainsAny(checkpointID, `/\\:`) {
		return Attempt{}, fmt.Errorf("%w: invalid checkpoint path component", errCodeRestore)
	}
	if _, err := safefs.PlainAbsolutePath(codeRestoreRoot(dataDir, checkpointID), true); err != nil {
		return Attempt{}, fmt.Errorf("%w: %v", errCodeRestore, err)
	}
	root := codeRestoreRoot(dataDir, checkpointID)
	repo := filepath.Join(root, "repo")
	attempts := filepath.Join(root, "attempts")
	if err := os.MkdirAll(attempts, 0o700); err != nil {
		return Attempt{}, fmt.Errorf("%w: %v", errCodeRestore, err)
	}
	directory := m.Kind == codecheckpoint.KindDirectory
	if !directory {
		if _, err := os.Stat(filepath.Join(repo, ".git")); errors.Is(err, os.ErrNotExist) {
			cmd := exec.CommandContext(ctx, "git", "init", "-q", repo)
			hideRestoreCommand(cmd)
			if out, err := cmd.CombinedOutput(); err != nil {
				return Attempt{}, fmt.Errorf("%w: scratch 仓库初始化失败：%v %s", errCodeRestore, err, out)
			}
		}
	}

	dir, err := os.MkdirTemp(attempts, "attempt-")
	if err != nil {
		return Attempt{}, fmt.Errorf("%w: %v", errCodeRestore, err)
	}
	attempt := Attempt{dir: dir, wt: filepath.Join(dir, "wt")}
	if err := newAttemptLedger(dataDir, checkpointID, attempt); err != nil {
		return Attempt{}, fmt.Errorf("%w: %v", errCodeRestore, err)
	}
	unlock, err := lockCodeAttempt(attempt)
	if err != nil {
		return Attempt{}, fmt.Errorf("%w: %v", errCodeRestore, err)
	}
	var unlockOnce sync.Once
	release := func() { unlockOnce.Do(unlock) }
	defer release()
	if err := writeAttemptState(attempt, attemptInProgress); err != nil {
		release()
		_ = os.RemoveAll(dir)
		return Attempt{}, fmt.Errorf("%w: %v", errCodeRestore, err)
	}
	fail := func(err error) (Attempt, error) {
		release()
		removeAttempt(ctx, repo, attempt)
		return Attempt{}, fmt.Errorf("%w: %v", errCodeRestore, err)
	}
	if directory {
		if _, err := codecheckpoint.RestoreDirectory(ctx, codecheckpoint.RestoreDirectoryRequest{
			Target: attempt.wt, BundlePath: bundlePath, Manifest: m,
		}); err != nil {
			return fail(err)
		}
	} else {
		res, err := codecheckpoint.Restore(ctx, codecheckpoint.RestoreRequest{
			TargetRoot: repo, BundlePath: bundlePath, Manifest: m, WorktreePath: attempt.wt,
		})
		if err != nil {
			return fail(err)
		}
		if err := checkWorktreeMatches(res.WorktreePath, m); err != nil {
			return fail(err)
		}
	}
	if err := writeAttemptState(attempt, attemptCodeOK); err != nil {
		return fail(err)
	}
	return attempt, nil
}

// markNativeRestored records that the native session now continues in this attempt's
// worktree. Earlier and uncertain states remain protected as well.
func markNativeRestored(a Attempt) error {
	unlock, err := lockCodeAttempt(a)
	if err != nil {
		return err
	}
	defer unlock()
	return writeAttemptState(a, attemptNativeOK)
}

// writeAttemptState records an attempt's state in its directory.
func writeAttemptState(a Attempt, state string) error {
	l, err := readAttemptLedger(a)
	if err != nil {
		return err
	}
	if l.Retirement != nil || l.State == attemptRetired || l.State == attemptFailedPrepublication {
		return fmt.Errorf("terminal attempt state cannot be reopened")
	}
	if state == attemptNativeOK && l.Publication == nil {
		return fmt.Errorf("native completion requires publication intent")
	}
	if state == attemptCodeOK {
		l.CodeVerified = true
	}
	l.State = state
	if err = saveAttemptLedger(a, l); err != nil {
		return err
	}
	return atomicfile.Write(filepath.Join(a.dir, "state"), []byte(state+"\n"))
}

// removeAttempt removes an attempt's worktree registration and its directory. Failures are
// not fatal. A failed removal leaves the directory for explicit reclamation.
func removeAttempt(ctx context.Context, repo string, a Attempt) {
	cmd := exec.CommandContext(ctx, "git", "-C", repo, "worktree", "remove", "--force", a.wt)
	hideRestoreCommand(cmd)
	_, _ = cmd.CombinedOutput()
	_ = os.RemoveAll(a.dir)
}

// checkWorktreeMatches confirms that every manifest entry exists in the worktree with the
// recorded digest, and that no file is missing or extra. It is a second check after
// codecheckpoint.Restore, which already verifies the same facts.
func checkWorktreeMatches(wt string, m codecheckpoint.Manifest) error {
	want := make(map[string]codecheckpoint.FileEntry, len(m.Files))
	for _, f := range m.Files {
		want[f.Path] = f
	}
	seen := 0
	err := filepath.WalkDir(wt, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		// The worktree's own Git metadata is a file in a linked worktree, and a directory
		// elsewhere. It is not part of the snapshot in either form.
		if path == filepath.Join(wt, ".git") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(wt, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		entry, ok := want[rel]
		if !ok {
			return fmt.Errorf("工作树含清单之外的文件：%s", rel)
		}
		seen++
		digest, err := livesync.FileDigest(path)
		if err != nil {
			return err
		}
		if digest != entry.SHA256 {
			return fmt.Errorf("工作树文件摘要与清单不符：%s", rel)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if seen != len(m.Files) {
		return fmt.Errorf("工作树文件数 %d 与清单 %d 不符", seen, len(m.Files))
	}
	return nil
}

// restoreCodeWorktree downloads a checkpoint's code manifest and bundle, checks their digests
// and the full binding against the manifest, and restores them into a new attempt. It is
// called only when the checkpoint carries a code binding.
func restoreCodeWorktree(ctx context.Context, dataDir string, client *hubclient.BlobClient, scratch string, cp lineage.Checkpoint) (Attempt, error) {
	if cp.Code == nil {
		return Attempt{}, fmt.Errorf("%w: 检查点没有代码绑定", errCodeRestore)
	}
	c := cp.Code
	manifestPath := filepath.Join(scratch, "code-manifest.json")
	bundlePath := filepath.Join(scratch, "code-bundle.bundle")
	if err := client.Download(ctx, c.ManifestSHA256, manifestPath); err != nil {
		return Attempt{}, fmt.Errorf("%w: 清单下载失败：%v", errCodeRestore, err)
	}
	if err := client.Download(ctx, c.BundleSHA256, bundlePath); err != nil {
		return Attempt{}, fmt.Errorf("%w: bundle 下载失败：%v", errCodeRestore, err)
	}
	if digest, err := livesync.FileDigest(manifestPath); err != nil || digest != c.ManifestSHA256 {
		return Attempt{}, fmt.Errorf("%w: 清单摘要与绑定不符", errCodeRestore)
	}
	if digest, err := livesync.FileDigest(bundlePath); err != nil || digest != c.BundleSHA256 {
		return Attempt{}, fmt.Errorf("%w: bundle 摘要与绑定不符", errCodeRestore)
	}
	m, err := codecheckpoint.LoadManifest(manifestPath)
	if err != nil {
		return Attempt{}, fmt.Errorf("%w: 清单无法解析：%v", errCodeRestore, err)
	}
	if err := checkBindingAgainstManifest(c, m, cp.ID); err != nil {
		return Attempt{}, err
	}
	return restoreCodeFiles(ctx, dataDir, cp.ID, manifestPath, bundlePath)
}

// prepare is the code-first step of a restore. It returns the zero attempt and
// does nothing when the checkpoint carries no code binding, so no code is
// guessed. With a binding it restores the code, and any failure is returned
// before the native session is written.
func prepare(ctx context.Context, dataDir string, client *hubclient.BlobClient, scratch string, cp lineage.Checkpoint) (Attempt, error) {
	if cp.Code == nil {
		return Attempt{}, nil
	}
	return restoreCodeWorktree(ctx, dataDir, client, scratch, cp)
}

// RestoreBound supports legacy bundle-only checkpoints without allocating
// another per-run worktree. Native publication happens only after this succeeds.
func RestoreBound(ctx context.Context, download func(context.Context, string, string) error, scratch string, cp lineage.Checkpoint, cwd string) error {
	if cp.Code == nil {
		return nil
	}
	c := cp.Code
	mPath, bPath := filepath.Join(scratch, "code-manifest.json"), filepath.Join(scratch, "code.bundle")
	for path, digest := range map[string]string{mPath: c.ManifestSHA256, bPath: c.BundleSHA256} {
		if err := download(ctx, digest, path); err != nil {
			return fmt.Errorf("%w: %v", errCodeRestore, err)
		}
		if got, err := livesync.FileDigest(path); err != nil || got != digest {
			return fmt.Errorf("%w: 对象摘要不符", errCodeRestore)
		}
	}
	m, err := codecheckpoint.LoadManifest(mPath)
	if err != nil {
		return err
	}
	if err := checkBindingAgainstManifest(c, m, cp.ID); err != nil {
		return err
	}
	verifiedBundle := filepath.Join(scratch, m.BundleFile)
	if err := os.Rename(bPath, verifiedBundle); err != nil {
		return err
	}
	bPath = verifiedBundle
	if err := codecheckpoint.Verify(ctx, codecheckpoint.Package{Manifest: m, ManifestPath: mPath, BundlePath: bPath}); err != nil {
		return err
	}
	if m.Kind == codecheckpoint.KindDirectory || !isGitWorktree(ctx, cwd) {
		// A plain target cannot import a Git bundle ref. Extract the snapshot
		// tree instead, so a Git checkpoint still restores its files across
		// Runners without silently creating a .git directory.
		_, err := codecheckpoint.RestoreDirectory(ctx, codecheckpoint.RestoreDirectoryRequest{
			Target: cwd, BundlePath: bPath, Manifest: m,
		})
		return err
	}
	return gitcheckpoint.UpdateBundle(ctx, cwd, bPath, m.RefName, m.SnapshotSHA)
}
