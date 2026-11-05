package codecheckpoint

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Verify checks a checkpoint without restoring it. It confirms that the manifest on disk
// equals pkg.Manifest, that the bundle's SHA-256 matches, and that the bundle holds exactly
// one parentless snapshot whose files match the manifest by blob id, mode, size and
// SHA-256. Verify never writes to the source repository.
func Verify(ctx context.Context, pkg Package) error {
	m := pkg.Manifest
	if err := validateManifest(m); err != nil {
		return err
	}
	if pkg.ManifestPath == "" || pkg.BundlePath == "" {
		return fmt.Errorf("%w: manifest and bundle paths are required", ErrInvalidRequest)
	}
	manifestAbs, err := filepath.Abs(pkg.ManifestPath)
	if err != nil {
		return err
	}
	onDisk, err := LoadManifest(manifestAbs)
	if err != nil {
		return err
	}
	want, err := canonicalJSON(m)
	if err != nil {
		return err
	}
	got, err := canonicalJSON(onDisk)
	if err != nil {
		return err
	}
	if !bytes.Equal(want, got) {
		return fmt.Errorf("%w: manifest does not match the file on disk", ErrVerify)
	}
	bundleAbs, err := filepath.Abs(pkg.BundlePath)
	if err != nil {
		return err
	}
	if !sameDirPath(filepath.Dir(bundleAbs), filepath.Dir(manifestAbs)) || filepath.Base(bundleAbs) != m.BundleFile {
		return fmt.Errorf("%w: bundle path does not match the manifest", ErrVerify)
	}
	sum, err := fileSHA256(bundleAbs)
	if err != nil {
		return err
	}
	if sum != m.BundleSHA256 {
		return fmt.Errorf("%w: bundle sha256 %s, manifest records %s", ErrVerify, sum, m.BundleSHA256)
	}
	_, cleanup, err := importBundle(ctx, bundleAbs, m)
	if err != nil {
		return err
	}
	cleanup()
	return nil
}

// importBundle checks a bundle against the manifest in a throwaway repository and returns
// that repository. The caller must call cleanup, which removes the temporary directory.
func importBundle(ctx context.Context, bundlePath string, m Manifest) (string, func(), error) {
	tmp, err := os.MkdirTemp("", "agentrepo-cp-verify-")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { removeTree(tmp) }
	repo := filepath.Join(tmp, "r")
	fail := func(err error) (string, func(), error) {
		cleanup()
		return "", nil, err
	}
	if _, err := runGit(ctx, gitOptions{}, "init", "-q", repo); err != nil {
		return fail(err)
	}
	if _, err := runGit(ctx, gitOptions{Dir: repo}, "bundle", "verify", bundlePath); err != nil {
		return fail(fmt.Errorf("%w: bundle is not valid: %v", ErrVerify, err))
	}
	heads, err := runGit(ctx, gitOptions{Dir: repo}, "bundle", "list-heads", bundlePath)
	if err != nil {
		return fail(err)
	}
	lines := strings.Split(strings.TrimSpace(string(heads)), "\n")
	if len(lines) != 1 {
		return fail(fmt.Errorf("%w: bundle has %d refs, want exactly one", ErrVerify, len(lines)))
	}
	fields := strings.Fields(lines[0])
	if len(fields) != 2 || fields[0] != m.SnapshotSHA || fields[1] != m.RefName {
		return fail(fmt.Errorf("%w: bundle ref does not match the manifest", ErrVerify))
	}
	if _, err := runGit(ctx, gitOptions{Dir: repo}, "fetch", "--no-tags", "--no-write-fetch-head",
		"--no-recurse-submodules", bundlePath, m.RefName+":"+m.RefName); err != nil {
		return fail(err)
	}
	if err := verifyImported(ctx, repo, m); err != nil {
		return fail(err)
	}
	return repo, cleanup, nil
}

// verifyImported compares the snapshot in repo with the manifest.
func verifyImported(ctx context.Context, repo string, m Manifest) error {
	commit, err := revParse(ctx, repo, m.SnapshotSHA+"^{commit}")
	if err != nil {
		return err
	}
	if commit != m.SnapshotSHA {
		return fmt.Errorf("%w: snapshot %s is not in the bundle", ErrVerify, m.SnapshotSHA)
	}
	tree, err := revParse(ctx, repo, m.SnapshotSHA+"^{tree}")
	if err != nil {
		return err
	}
	if tree != m.TreeSHA {
		return fmt.Errorf("%w: tree %s, manifest records %s", ErrVerify, tree, m.TreeSHA)
	}
	parents, err := runGit(ctx, gitOptions{Dir: repo}, "rev-list", "--parents", "-n", "1", m.SnapshotSHA)
	if err != nil {
		return err
	}
	if len(strings.Fields(string(parents))) != 1 {
		return fmt.Errorf("%w: snapshot has parents, want a parentless commit", ErrVerify)
	}

	ls, err := runGit(ctx, gitOptions{Dir: repo}, "ls-tree", "-r", "-z", "--full-tree", m.SnapshotSHA)
	if err != nil {
		return err
	}
	type treeEntry struct{ mode, typ, sha string }
	entries := map[string]treeEntry{}
	for _, rec := range splitNUL(ls) {
		meta, p, ok := strings.Cut(rec, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 {
			return fmt.Errorf("%w: malformed tree record", ErrVerify)
		}
		entries[p] = treeEntry{mode: fields[0], typ: fields[1], sha: fields[2]}
	}
	if len(entries) != len(m.Files) {
		return fmt.Errorf("%w: snapshot has %d files, manifest lists %d", ErrVerify, len(entries), len(m.Files))
	}
	for _, f := range m.Files {
		e, ok := entries[f.Path]
		if !ok || e.typ != "blob" || e.mode != f.Mode || e.sha != f.GitBlob {
			return fmt.Errorf("%w: snapshot entry for %q differs from the manifest", ErrVerify, f.Path)
		}
	}
	for _, d := range m.Deleted {
		if _, ok := entries[d]; ok {
			return fmt.Errorf("%w: deleted path %q is in the snapshot", ErrVerify, d)
		}
	}
	for _, x := range m.Excluded {
		if _, ok := entries[strings.TrimSuffix(x.Path, "/")]; ok {
			return fmt.Errorf("%w: excluded path %q is in the snapshot", ErrVerify, x.Path)
		}
	}

	ids := make([]string, len(m.Files))
	for i, f := range m.Files {
		ids[i] = f.GitBlob
	}
	return catFileBatch(ctx, repo, ids, func(i int, r io.Reader, size int64) error {
		f := m.Files[i]
		if size != f.Size {
			return fmt.Errorf("%w: %s has size %d, manifest records %d", ErrVerify, f.Path, size, f.Size)
		}
		sum, err := sumFile(r, size)
		if err != nil {
			return err
		}
		if sum != f.SHA256 {
			return fmt.Errorf("%w: %s content hash differs from the manifest", ErrVerify, f.Path)
		}
		return nil
	})
}

// removeTree deletes a directory this package created. It first clears read-only bits,
// which Windows applies to some git files.
func removeTree(p string) {
	_ = filepath.WalkDir(p, func(path string, d fs.DirEntry, err error) error {
		if err == nil {
			_ = os.Chmod(path, 0o700)
		}
		return nil
	})
	_ = os.RemoveAll(p)
}
