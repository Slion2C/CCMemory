package codecheckpoint

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// RestoreDirectoryRequest restores one verified directory snapshot into a new,
// empty plain directory. The target never gains a .git directory.
type RestoreDirectoryRequest struct {
	Target     string
	BundlePath string
	Manifest   Manifest
	Limits     Limits
}

// RestoreDirectory downloads nothing (the caller already has both objects),
// verifies the bundle against the manifest, and extracts the snapshot tree into
// Target. It refuses a non-empty target instead of overwriting files.
//
// The target is allowed to be created by this call. On failure the partially
// written directory is left for inspection, mirroring the Git worktree restore.
func RestoreDirectory(ctx context.Context, req RestoreDirectoryRequest) (int, error) {
	m := req.Manifest
	if err := validateManifest(m); err != nil {
		return 0, err
	}
	// Extraction is format-agnostic: a Git-kind snapshot may be unpacked into a
	// plain workspace when the target has no repository yet. The tree contains
	// only project files, never Git metadata.
	policy, err := normalizeLimits(req.Limits)
	if err != nil {
		return 0, err
	}
	if m.Limits.MaxFileBytes > policy.MaxFileBytes ||
		m.Limits.MaxTotalBytes > policy.MaxTotalBytes ||
		m.Limits.MaxFiles > policy.MaxFiles {
		return 0, fmt.Errorf("%w: manifest declares limits above the restore policy", ErrTooLarge)
	}
	if req.Target == "" || req.BundlePath == "" {
		return 0, fmt.Errorf("%w: target and bundle are required", ErrInvalidRequest)
	}
	target, err := filepath.Abs(req.Target)
	if err != nil {
		return 0, fmt.Errorf("%w: target: %v", ErrInvalidRequest, err)
	}
	if fi, err := os.Lstat(target); err == nil {
		if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			return 0, fmt.Errorf("%w: target is not a directory", ErrInvalidRequest)
		}
		entries, err := os.ReadDir(target)
		if err != nil {
			return 0, err
		}
		if len(entries) != 0 {
			return 0, fmt.Errorf("%w: target directory is not empty; choose a new workspace", ErrInvalidRequest)
		}
	} else if os.IsNotExist(err) {
		if err := os.MkdirAll(target, 0o755); err != nil {
			return 0, err
		}
	} else {
		return 0, err
	}
	bundleAbs, err := filepath.Abs(req.BundlePath)
	if err != nil {
		return 0, err
	}
	sum, err := fileSHA256(bundleAbs)
	if err != nil {
		return 0, err
	}
	if sum != m.BundleSHA256 {
		return 0, fmt.Errorf("%w: bundle sha256 %s, manifest records %s", ErrVerify, sum, m.BundleSHA256)
	}
	repo, cleanup, err := importBundle(ctx, bundleAbs, m)
	if err != nil {
		return 0, err
	}
	defer cleanup()
	tarFile, err := os.CreateTemp("", "agentrepo-dir-*.tar")
	if err != nil {
		return 0, err
	}
	tarPath := tarFile.Name()
	_ = tarFile.Close()
	defer os.Remove(tarPath)
	if _, err := runGit(ctx, gitOptions{Dir: repo}, "archive", "--format=tar", "-o", tarPath, m.SnapshotSHA); err != nil {
		return 0, fmt.Errorf("%w: cannot read snapshot tree: %v", ErrVerify, err)
	}
	f, err := os.Open(tarPath)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	seen, err := extractDirectory(ctx, f, target, m)
	if err != nil {
		return 0, err
	}
	if seen != len(m.Files) {
		return 0, fmt.Errorf("%w: restored %d files, manifest has %d", ErrVerify, seen, len(m.Files))
	}
	return seen, nil
}

// extractDirectory writes the archive into target and verifies every file
// against the manifest. Only directories and regular files are accepted; links
// are refused even though capture would never have created one.
func extractDirectory(ctx context.Context, src io.Reader, target string, m Manifest) (int, error) {
	want := make(map[string]FileEntry, len(m.Files))
	for _, f := range m.Files {
		want[f.Path] = f
	}
	seen := make(map[string]bool, len(m.Files))
	tr := tar.NewReader(src)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, fmt.Errorf("%w: archive: %v", ErrVerify, err)
		}
		name := filepath.ToSlash(hdr.Name)
		name = strings.TrimSuffix(name, "/")
		if name == "" {
			continue
		}
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if err := validateRelPath(name); err != nil {
			return 0, err
		}
		switch hdr.Typeflag {
		case tar.TypeXGlobalHeader, tar.TypeXHeader:
			// Git writes a pax global/extended header before the files.
			continue
		case tar.TypeDir:
			if err := os.MkdirAll(filepath.Join(target, filepath.FromSlash(name)), 0o755); err != nil {
				return 0, err
			}
			continue
		case tar.TypeReg:
		default:
			return 0, fmt.Errorf("%w: archive entry %s is not a regular file", ErrUnsafePath, name)
		}
		entry, ok := want[name]
		if !ok {
			return 0, fmt.Errorf("%w: archive has unexpected file %s", ErrVerify, name)
		}
		if seen[name] {
			return 0, fmt.Errorf("%w: archive repeats %s", ErrVerify, name)
		}
		if entry.Size != hdr.Size {
			return 0, fmt.Errorf("%w: %s size %d, manifest %d", ErrVerify, name, hdr.Size, entry.Size)
		}
		dest := filepath.Join(target, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return 0, err
		}
		mode := os.FileMode(0o644)
		if entry.Mode == "100755" {
			mode = 0o755
		}
		out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		if err != nil {
			return 0, err
		}
		h := sha256.New()
		n, copyErr := io.Copy(io.MultiWriter(out, h), io.LimitReader(tr, entry.Size))
		closeErr := out.Close()
		if copyErr != nil {
			return 0, copyErr
		}
		if closeErr != nil {
			return 0, closeErr
		}
		if n != entry.Size {
			return 0, fmt.Errorf("%w: %s read %d bytes, manifest %d", ErrVerify, name, n, entry.Size)
		}
		if got := hex.EncodeToString(h.Sum(nil)); got != entry.SHA256 {
			return 0, fmt.Errorf("%w: %s sha256 %s, manifest %s", ErrVerify, name, got, entry.SHA256)
		}
		seen[name] = true
	}
	var missing []string
	for name := range want {
		if !seen[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return 0, fmt.Errorf("%w: archive is missing %s", ErrVerify, strings.Join(missing, ", "))
	}
	return len(seen), nil
}
