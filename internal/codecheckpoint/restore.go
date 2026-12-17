package codecheckpoint

import (
	"agentrepo/internal/platform/safefs"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Restore imports a verified checkpoint into the target repository under its hidden ref,
// then checks out the exact snapshot SHA into a new, isolated, detached worktree.
//
// Restore never changes the target's HEAD, its real index or any file in its working tree.
// The only writes are the hidden ref, a linked-worktree entry under the target's git
// directory, and the new worktree directory. On failure before the worktree exists, Restore
// removes the hidden ref it created and the empty directory it made. After the worktree
// exists, it keeps the directory for inspection and returns the error with that path.
// The caller decides whether to retry.
func Restore(ctx context.Context, req RestoreRequest) (RestoreResult, error) {
	m := req.Manifest
	if err := validateManifest(m); err != nil {
		return RestoreResult{}, err
	}
	if m.Kind == KindDirectory {
		return RestoreResult{}, fmt.Errorf("%w: directory snapshot needs its own restore entry", ErrUnsupported)
	}
	policy, err := normalizeLimits(req.Limits)
	if err != nil {
		return RestoreResult{}, err
	}
	if m.Limits.MaxFileBytes > policy.MaxFileBytes || m.Limits.MaxTotalBytes > policy.MaxTotalBytes || m.Limits.MaxFiles > policy.MaxFiles {
		return RestoreResult{}, fmt.Errorf("%w: manifest declares limits above the restore policy", ErrTooLarge)
	}
	if req.TargetRoot == "" || req.BundlePath == "" || req.WorktreePath == "" {
		return RestoreResult{}, fmt.Errorf("%w: target, bundle and worktree paths are required", ErrInvalidRequest)
	}
	target, err := sourceTopLevel(ctx, req.TargetRoot)
	if err != nil {
		return RestoreResult{}, fmt.Errorf("target: %w", err)
	}
	wt, err := freshWorktreePath(ctx, target, req.WorktreePath)
	if err != nil {
		return RestoreResult{}, err
	}
	bundleAbs, err := filepath.Abs(req.BundlePath)
	if err != nil {
		return RestoreResult{}, err
	}
	sum, err := fileSHA256(bundleAbs)
	if err != nil {
		return RestoreResult{}, err
	}
	if sum != m.BundleSHA256 {
		return RestoreResult{}, fmt.Errorf("%w: bundle sha256 %s, manifest records %s", ErrVerify, sum, m.BundleSHA256)
	}
	// Verify the bundle in a throwaway repository first. Only then does anything enter the target.
	_, cleanup, err := importBundle(ctx, bundleAbs, m)
	if err != nil {
		return RestoreResult{}, err
	}
	cleanup()

	createdRef := false
	existing, err := revParse(ctx, target, m.RefName)
	if err != nil {
		return RestoreResult{}, err
	}
	switch {
	case existing == "":
		if _, err := runGit(ctx, gitOptions{Dir: target}, "fetch", "--no-tags", "--no-write-fetch-head",
			"--no-recurse-submodules", bundleAbs, m.RefName+":"+m.RefName); err != nil {
			return RestoreResult{}, err
		}
		createdRef = true
	case existing != m.SnapshotSHA:
		return RestoreResult{}, fmt.Errorf("%w: %s", ErrRefConflict, m.RefName)
	}
	got, err := revParse(ctx, target, m.RefName)
	if err != nil {
		return RestoreResult{}, err
	}
	if got != m.SnapshotSHA {
		if createdRef {
			_, _ = runGit(ctx, gitOptions{Dir: target}, "update-ref", "-d", m.RefName, got)
		}
		return RestoreResult{}, fmt.Errorf("%w: imported ref points at %s", ErrVerify, got)
	}

	// Create the directory ourselves so that a later cleanup only removes what we made.
	// git accepts an existing empty directory for worktree add.
	if err := os.Mkdir(wt, 0o755); err != nil {
		removeRefIfCreated(ctx, target, m, createdRef)
		return RestoreResult{}, err
	}
	if _, err := runGit(ctx, gitOptions{Dir: target}, "worktree", "add", "--no-checkout", "--detach", wt, m.SnapshotSHA); err != nil {
		removeOwnWorktree(ctx, target, wt)
		removeRefIfCreated(ctx, target, m, createdRef)
		return RestoreResult{}, err
	}

	res := RestoreResult{SnapshotSHA: m.SnapshotSHA, WorktreePath: wt}
	if err := populateWorktree(ctx, wt, m); err != nil {
		return res, err
	}
	if err := verifyRestoredClean(ctx, wt, m); err != nil {
		return res, err
	}
	res.FileCount = len(m.Files)
	return res, nil
}

func removeRefIfCreated(ctx context.Context, target string, m Manifest, created bool) {
	if created {
		_, _ = runGit(ctx, gitOptions{Dir: target}, "update-ref", "-d", m.RefName, m.SnapshotSHA)
	}
}

// removeOwnWorktree removes a directory this call created, plus the linked-worktree entry
// that points at it. Other worktree entries are left alone.
func removeOwnWorktree(ctx context.Context, target, wt string) {
	commonOut, err := runGit(ctx, gitOptions{Dir: target}, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err == nil {
		common := strings.TrimSpace(string(commonOut))
		entries, _ := os.ReadDir(filepath.Join(common, "worktrees"))
		for _, e := range entries {
			entry := filepath.Join(common, "worktrees", e.Name())
			data, err := os.ReadFile(filepath.Join(entry, "gitdir"))
			if err != nil {
				continue
			}
			if sameDirPath(strings.TrimSpace(string(data)), filepath.Join(wt, ".git")) {
				removeTree(entry)
			}
		}
	}
	removeTree(wt)
}

// freshWorktreePath checks that wt is absolute, does not exist, and sits in a real directory
// outside the target's working tree and git directories.
func freshWorktreePath(ctx context.Context, target, p string) (string, error) {
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("%w: worktree path must be absolute", ErrInvalidRequest)
	}
	wt := filepath.Clean(p)
	if _, err := os.Lstat(wt); err == nil {
		return "", fmt.Errorf("%w: worktree path already exists", ErrInvalidRequest)
	} else if !os.IsNotExist(err) {
		return "", err
	}
	parent := filepath.Dir(wt)
	for cur := parent; ; cur = filepath.Dir(cur) {
		fi, err := os.Lstat(cur)
		if err != nil {
			return "", fmt.Errorf("%w: parent %s: %v", ErrInvalidRequest, cur, err)
		}
		if fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return "", fmt.Errorf("%w: %s on the worktree path is a link", ErrUnsafePath, cur)
		}
		if cur == filepath.Dir(cur) {
			break
		}
	}
	if fi, err := os.Lstat(parent); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("%w: worktree parent must be an existing directory", ErrInvalidRequest)
	}
	real, err := resolveExistingParent(wt)
	if err != nil {
		return "", err
	}
	if safefs.WithinOrEqual(target, real) {
		return "", fmt.Errorf("%w: worktree path lies inside the target repository", ErrInvalidRequest)
	}
	gitDirOut, err := runGit(ctx, gitOptions{Dir: target}, "rev-parse", "--path-format=absolute", "--git-dir")
	if err != nil {
		return "", err
	}
	commonOut, err := runGit(ctx, gitOptions{Dir: target}, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", err
	}
	for _, g := range []string{strings.TrimSpace(string(gitDirOut)), strings.TrimSpace(string(commonOut))} {
		canonical, err := filepath.EvalSymlinks(g)
		if err != nil {
			return "", err
		}
		if safefs.WithinOrEqual(canonical, real) {
			return "", fmt.Errorf("%w: worktree path lies inside the target git directory", ErrInvalidRequest)
		}
	}
	return wt, nil
}

// populateWorktree writes the snapshot's files into wt from the verified objects. It writes
// the raw bytes itself, so smudge filters and line-ending conversion cannot change content.
// It then checks that the worktree holds exactly the manifest's files.
func populateWorktree(ctx context.Context, wt string, m Manifest) error {
	if _, err := runGit(ctx, gitOptions{Dir: wt}, "read-tree", m.SnapshotSHA); err != nil {
		return err
	}
	ids := make([]string, len(m.Files))
	for i, f := range m.Files {
		ids[i] = f.GitBlob
	}
	err := catFileBatch(ctx, wt, ids, func(i int, r io.Reader, size int64) error {
		f := m.Files[i]
		dst := filepath.Join(wt, filepath.FromSlash(f.Path))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		perm := os.FileMode(0o644)
		if f.Mode == "100755" && runtime.GOOS != "windows" {
			perm = 0o755
		}
		out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
		if err != nil {
			return err
		}
		h := sha256.New()
		n, err := io.Copy(io.MultiWriter(out, h), io.LimitReader(r, size+1))
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
		if n != size || hex.EncodeToString(h.Sum(nil)) != f.SHA256 {
			return fmt.Errorf("%w: restored %s differs from the manifest", ErrVerify, f.Path)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return verifyWorktreeTree(wt, m)
}

// verifyWorktreeTree confirms that the worktree holds exactly the manifest's file set.
func verifyWorktreeTree(wt string, m Manifest) error {
	want := make(map[string]bool, len(m.Files))
	for _, f := range m.Files {
		want[f.Path] = true
	}
	seen := map[string]bool{}
	err := filepath.WalkDir(wt, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == wt {
			return nil
		}
		rel, err := filepath.Rel(wt, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == ".git" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%w: %s is not a regular file", ErrVerify, rel)
		}
		seen[rel] = true
		return nil
	})
	if err != nil {
		return err
	}
	if len(seen) != len(want) {
		return fmt.Errorf("%w: worktree has %d files, manifest lists %d", ErrVerify, len(seen), len(want))
	}
	for p := range want {
		if !seen[p] {
			return fmt.Errorf("%w: %s is missing from the worktree", ErrVerify, p)
		}
	}
	return nil
}
