package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"agentrepo/internal/codecheckpoint"
	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions/lineage"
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

// staleInProgress is the age after which an in-progress attempt is treated as abandoned,
// for example after a crash. Before that age another restore may still be using it.
const staleInProgress = 10 * time.Minute

// codeAttempt is one code restore. Dir owns the worktree and its state file. Wt is the
// worktree that the native session continues in.
type codeAttempt struct {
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
func checkBindingAgainstManifest(c *lineage.CodeBinding, m codecheckpoint.Manifest) error {
	switch {
	case c.CheckpointID != m.CheckpointID:
		return fmt.Errorf("%w: 绑定的检查点与清单不符", errCodeRestore)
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

// restoreCodeFiles restores the code snapshot described by manifestPath and bundlePath
// into a fresh worktree of a new attempt. The user's repository is not an input and is
// never written. Abandoned attempts of the same checkpoint are removed first. An attempt
// that is marked native-ok is never removed. If the restore fails, this attempt removes
// its own worktree before returning.
func restoreCodeFiles(ctx context.Context, dataDir, checkpointID string, manifestPath, bundlePath string) (codeAttempt, error) {
	m, err := codecheckpoint.LoadManifest(manifestPath)
	if err != nil {
		return codeAttempt{}, fmt.Errorf("%w: 清单无法解析：%v", errCodeRestore, err)
	}
	if m.CheckpointID != checkpointID {
		return codeAttempt{}, fmt.Errorf("%w: 清单属于另一个检查点", errCodeRestore)
	}
	root := codeRestoreRoot(dataDir, checkpointID)
	repo := filepath.Join(root, "repo")
	attempts := filepath.Join(root, "attempts")
	if err := os.MkdirAll(attempts, 0o700); err != nil {
		return codeAttempt{}, fmt.Errorf("%w: %v", errCodeRestore, err)
	}
	if _, err := os.Stat(filepath.Join(repo, ".git")); errors.Is(err, os.ErrNotExist) {
		if out, err := exec.CommandContext(ctx, "git", "init", "-q", repo).CombinedOutput(); err != nil {
			return codeAttempt{}, fmt.Errorf("%w: scratch 仓库初始化失败：%v %s", errCodeRestore, err, out)
		}
	}
	pruneAbandonedAttempts(ctx, repo, attempts)

	dir, err := os.MkdirTemp(attempts, "attempt-")
	if err != nil {
		return codeAttempt{}, fmt.Errorf("%w: %v", errCodeRestore, err)
	}
	attempt := codeAttempt{dir: dir, wt: filepath.Join(dir, "wt")}
	if err := writeAttemptState(attempt, attemptInProgress); err != nil {
		_ = os.RemoveAll(dir)
		return codeAttempt{}, fmt.Errorf("%w: %v", errCodeRestore, err)
	}
	fail := func(err error) (codeAttempt, error) {
		removeAttempt(ctx, repo, attempt)
		return codeAttempt{}, fmt.Errorf("%w: %v", errCodeRestore, err)
	}
	res, err := codecheckpoint.Restore(ctx, codecheckpoint.RestoreRequest{
		TargetRoot: repo, BundlePath: bundlePath, Manifest: m, WorktreePath: attempt.wt,
	})
	if err != nil {
		return fail(err)
	}
	if err := checkWorktreeMatches(res.WorktreePath, m); err != nil {
		return fail(err)
	}
	if err := writeAttemptState(attempt, attemptCodeOK); err != nil {
		return fail(err)
	}
	return attempt, nil
}

// markNativeRestored records that the native session now continues in this attempt's
// worktree. Only such an attempt is protected from cleanup.
func markNativeRestored(a codeAttempt) error {
	return writeAttemptState(a, attemptNativeOK)
}

// writeAttemptState records an attempt's state in its directory.
func writeAttemptState(a codeAttempt, state string) error {
	return os.WriteFile(filepath.Join(a.dir, "state"), []byte(state+"\n"), 0o600)
}

// readAttemptState returns the state and the modification time of an attempt directory.
func readAttemptState(dir string) (string, time.Time, bool) {
	raw, err := os.ReadFile(filepath.Join(dir, "state"))
	if err != nil {
		return "", time.Time{}, false
	}
	info, err := os.Stat(filepath.Join(dir, "state"))
	if err != nil {
		return "", time.Time{}, false
	}
	return strings.TrimSpace(string(raw)), info.ModTime(), true
}

// pruneAbandonedAttempts removes attempts that no restore still owns. A native-ok attempt
// is kept, because a session continues in its worktree. An in-progress attempt younger than
// staleInProgress is kept, because another restore may be using it. Everything else is
// abandoned and removed, along with its worktree registration. Only the scratch repository
// is touched, never the user's repository.
func pruneAbandonedAttempts(ctx context.Context, repo, attempts string) {
	entries, err := os.ReadDir(attempts)
	if err != nil {
		return
	}
	for _, e := range entries {
		dir := filepath.Join(attempts, e.Name())
		state, modified, ok := readAttemptState(dir)
		if ok && state == attemptNativeOK {
			continue
		}
		if ok && state == attemptInProgress && time.Since(modified) < staleInProgress {
			continue
		}
		removeAttempt(ctx, repo, codeAttempt{dir: dir, wt: filepath.Join(dir, "wt")})
	}
	_, _ = exec.CommandContext(ctx, "git", "-C", repo, "worktree", "prune").CombinedOutput()
}

// removeAttempt removes an attempt's worktree registration and its directory. Failures are
// not fatal, because the next prune retries them.
func removeAttempt(ctx context.Context, repo string, a codeAttempt) {
	_, _ = exec.CommandContext(ctx, "git", "-C", repo, "worktree", "remove", "--force", a.wt).CombinedOutput()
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
func restoreCodeWorktree(ctx context.Context, dataDir string, client *hubclient.BlobClient, scratch string, cp lineage.Checkpoint) (codeAttempt, error) {
	if cp.Code == nil {
		return codeAttempt{}, fmt.Errorf("%w: 检查点没有代码绑定", errCodeRestore)
	}
	c := cp.Code
	manifestPath := filepath.Join(scratch, "code-manifest.json")
	bundlePath := filepath.Join(scratch, "code-bundle.bundle")
	if err := client.Download(ctx, c.ManifestSHA256, manifestPath); err != nil {
		return codeAttempt{}, fmt.Errorf("%w: 清单下载失败：%v", errCodeRestore, err)
	}
	if err := client.Download(ctx, c.BundleSHA256, bundlePath); err != nil {
		return codeAttempt{}, fmt.Errorf("%w: bundle 下载失败：%v", errCodeRestore, err)
	}
	if digest, err := livesync.FileDigest(manifestPath); err != nil || digest != c.ManifestSHA256 {
		return codeAttempt{}, fmt.Errorf("%w: 清单摘要与绑定不符", errCodeRestore)
	}
	if digest, err := livesync.FileDigest(bundlePath); err != nil || digest != c.BundleSHA256 {
		return codeAttempt{}, fmt.Errorf("%w: bundle 摘要与绑定不符", errCodeRestore)
	}
	m, err := codecheckpoint.LoadManifest(manifestPath)
	if err != nil {
		return codeAttempt{}, fmt.Errorf("%w: 清单无法解析：%v", errCodeRestore, err)
	}
	if err := checkBindingAgainstManifest(c, m); err != nil {
		return codeAttempt{}, err
	}
	return restoreCodeFiles(ctx, dataDir, cp.ID, manifestPath, bundlePath)
}

// prepareCodeWorkspace is the code-first step of a restore. It returns the zero attempt and
// does nothing when the checkpoint carries no code binding, so no code is guessed. With a
// binding it restores the code, and any failure is returned before the native session is
// written.
func prepareCodeWorkspace(ctx context.Context, cfg Config, client *hubclient.BlobClient, scratch string, cp lineage.Checkpoint) (codeAttempt, error) {
	if cp.Code == nil {
		return codeAttempt{}, nil
	}
	return restoreCodeWorktree(ctx, cfg.DataDir, client, scratch, cp)
}
