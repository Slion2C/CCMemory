package codecheckpoint

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// agentRuntimeDirs hold local Agent credentials and runtime state. A plain
// directory checkpoint never copies them into the Hub, even when the project
// keeps one next to its source.
var agentRuntimeDirs = map[string]bool{
	".claude": true,
	".codex":  true,
	".gemini": true,
	".grok":   true,
}

// captureDirectory snapshots a plain directory with the same manifest/bundle
// format as a Git capture. It never writes inside the source and never creates
// a .git directory: the snapshot commit lives only in a private staging repo.
func captureDirectory(ctx context.Context, req CaptureRequest, hooks captureHooks) (Package, error) {
	limits, err := normalizeLimits(req.Limits)
	if err != nil {
		return Package{}, err
	}
	if err := validateIdentifier("checkpoint id", req.CheckpointID); err != nil {
		return Package{}, err
	}
	if req.SessionKey != "" {
		if err := validateIdentifier("session key", req.SessionKey); err != nil {
			return Package{}, err
		}
	}
	if err := validateExtraPatterns(req.Exclude.Extra); err != nil {
		return Package{}, err
	}
	root, err := filepath.Abs(req.SourceRoot)
	if err != nil {
		return Package{}, fmt.Errorf("%w: source root: %v", ErrInvalidRequest, err)
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return Package{}, fmt.Errorf("%w: source root is not a directory", ErrInvalidRequest)
	}
	outDir, err := prepareOutputDir(ctx, root, req.OutputDir, false)
	if err != nil {
		return Package{}, err
	}
	id := req.CheckpointID
	manifestPath := filepath.Join(outDir, id+manifestSuffix)
	if _, err := os.Lstat(manifestPath); err == nil {
		return Package{}, fmt.Errorf("%w: %s already exists", ErrInvalidRequest, filepath.Base(manifestPath))
	}
	if err := runGuard(ctx, req.Guard); err != nil {
		return Package{}, err
	}
	before, pl, err := planDirectory(root, limits, req.Exclude)
	if err != nil {
		return Package{}, err
	}

	staging, err := os.MkdirTemp(outDir, ".staging-")
	if err != nil {
		return Package{}, err
	}
	defer removeTree(staging)
	repo := filepath.Join(staging, "w")
	if _, err := runGit(ctx, gitOptions{}, "init", "-q", repo); err != nil {
		return Package{}, err
	}
	objects := filepath.Join(repo, ".git", "objects")

	// Store each selected file's exact bytes. There are no Git clean filters or
	// source attributes for a plain directory, so --no-filters behaviour is what
	// storeBlob implements by hashing the raw stream.
	for i := range pl.files {
		if err := ctx.Err(); err != nil {
			return Package{}, err
		}
		f := &pl.files[i]
		src, err := openPlanned(root, *f)
		if err != nil {
			return Package{}, err
		}
		digest, storeErr := storeBlob(objects, src, f.size, true)
		_ = src.Close()
		if storeErr != nil {
			return Package{}, storeErr
		}
		f.blob, f.sha256, f.blobSize, f.sourceSHA256 = digest.blob, digest.sha256, digest.size, digest.sha256
		if hooks.afterRead != nil {
			hooks.afterRead(f.rel)
		}
	}
	if err := recheckFiles(ctx, root, pl.files); err != nil {
		return Package{}, err
	}
	after, _, err := planDirectory(root, limits, req.Exclude)
	if err != nil {
		return Package{}, err
	}
	if after.fingerprint != before.fingerprint {
		return Package{}, fmt.Errorf("%w: the directory listing changed", ErrSourceChanged)
	}
	if err := runGuard(ctx, req.Guard); err != nil {
		return Package{}, err
	}

	index := filepath.Join(staging, "index")
	if _, err := runGit(ctx, gitOptions{Dir: repo, IndexFile: index}, "read-tree", "--empty"); err != nil {
		return Package{}, err
	}
	if len(pl.files) > 0 {
		var records bytes.Buffer
		for _, f := range pl.files {
			fmt.Fprintf(&records, "%s %s\t%s\x00", f.mode, f.blob, f.rel)
		}
		if _, err := runGit(ctx, gitOptions{Dir: repo, IndexFile: index, Stdin: &records}, "update-index", "-z", "--index-info"); err != nil {
			return Package{}, err
		}
	}
	treeOut, err := runGit(ctx, gitOptions{Dir: repo, IndexFile: index}, "write-tree")
	if err != nil {
		return Package{}, err
	}
	tree := strings.TrimSpace(string(treeOut))
	commitOut, err := runGit(ctx, gitOptions{Dir: repo, IndexFile: index, Env: identityEnv()},
		"commit-tree", tree, "-m", "agentrepo directory checkpoint")
	if err != nil {
		return Package{}, err
	}
	commit := strings.TrimSpace(string(commitOut))
	ref := snapshotRefName(commit)
	bundleFile := snapshotBundleName(commit)
	bundlePath := filepath.Join(outDir, bundleFile)
	if _, err := runGit(ctx, gitOptions{Dir: repo}, "update-ref", ref, commit, zeroSHA1); err != nil {
		return Package{}, err
	}
	bundleTmp := filepath.Join(staging, "snapshot"+bundleSuffix)
	if _, err := runGit(ctx, gitOptions{Dir: repo}, "bundle", "create", bundleTmp, ref); err != nil {
		return Package{}, err
	}
	bundleSum, err := fileSHA256(bundleTmp)
	if err != nil {
		return Package{}, err
	}

	m := Manifest{
		Schema:       SchemaV1,
		Mode:         ModeCodeContent,
		Kind:         KindDirectory,
		RefName:      ref,
		SnapshotSHA:  commit,
		TreeSHA:      tree,
		BundleFile:   bundleFile,
		BundleSHA256: bundleSum,
		Excluded:     pl.excluded,
		Exclude:      req.Exclude,
		ExcludeRules: builtinRules,
		Limits:       limits,
	}
	for _, f := range pl.files {
		m.Files = append(m.Files, FileEntry{Path: f.rel, Mode: f.mode, Size: f.blobSize, SHA256: f.sha256, GitBlob: f.blob})
	}
	sort.Slice(m.Excluded, func(i, j int) bool { return m.Excluded[i].Path < m.Excluded[j].Path })
	if err := validateManifest(m); err != nil {
		return Package{}, fmt.Errorf("self-check: %w", err)
	}
	_, cleanup, err := importBundle(ctx, bundleTmp, m)
	if err != nil {
		return Package{}, fmt.Errorf("self-check: %w", err)
	}
	cleanup()

	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return Package{}, err
	}
	data = append(data, '\n')
	if len(data) > maxManifestBytes {
		return Package{}, fmt.Errorf("%w: manifest is %d bytes, limit %d", ErrTooLarge, len(data), maxManifestBytes)
	}
	manifestTmp := filepath.Join(staging, "manifest.json")
	if err := os.WriteFile(manifestTmp, data, 0o644); err != nil {
		return Package{}, err
	}
	if hooks.beforePublish != nil {
		hooks.beforePublish()
	}

	final, _, err := planDirectory(root, limits, req.Exclude)
	if err != nil {
		return Package{}, err
	}
	if final.fingerprint != before.fingerprint {
		return Package{}, fmt.Errorf("%w: the directory listing changed before publish", ErrSourceChanged)
	}
	if err := recheckFiles(ctx, root, pl.files); err != nil {
		return Package{}, fmt.Errorf("before publish: %w", err)
	}
	if err := runGuard(ctx, req.Guard); err != nil {
		return Package{}, err
	}

	if _, err := os.Lstat(manifestPath); err == nil {
		return Package{}, fmt.Errorf("%w: %s appeared during capture", ErrInvalidRequest, filepath.Base(manifestPath))
	}
	createdBundle := false
	if _, err := os.Lstat(bundlePath); err == nil {
		sum, err := fileSHA256(bundlePath)
		if err != nil {
			return Package{}, err
		}
		if sum != bundleSum {
			return Package{}, fmt.Errorf("%w: %s exists with different content", ErrInvalidRequest, filepath.Base(bundlePath))
		}
		if err := os.Remove(bundleTmp); err != nil {
			return Package{}, err
		}
	} else if os.IsNotExist(err) {
		if err := os.Rename(bundleTmp, bundlePath); err != nil {
			return Package{}, err
		}
		createdBundle = true
	} else {
		return Package{}, err
	}
	if err := os.Rename(manifestTmp, manifestPath); err != nil {
		if createdBundle {
			_ = os.Remove(bundlePath)
		}
		return Package{}, err
	}
	return Package{Manifest: m, BundlePath: bundlePath, ManifestPath: manifestPath}, nil
}

type directoryState struct {
	fingerprint string
	files       int
	total       int64
}

// planDirectory walks a plain directory and applies the same built-in
// exclusions, path safety and limits as the Git capture. Links, special files
// and name collisions fail closed before any byte is read.
func planDirectory(root string, limits Limits, policy ExcludePolicy) (directoryState, plan, error) {
	var pl plan
	var entries []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == root {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if err := validateRelPath(rel); err != nil {
			return err
		}
		reason := directoryExclusion(rel, policy.Extra)
		if reason != "" {
			pl.excluded = append(pl.excluded, Exclusion{Path: rel, Reason: reason})
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("%w: %s is a link or special file", ErrUnsafePath, rel)
		}
		if info.Size() > limits.MaxFileBytes {
			return fmt.Errorf("%w: %s is %d bytes", ErrTooLarge, rel, info.Size())
		}
		pl.total += info.Size()
		if pl.total > limits.MaxTotalBytes {
			return ErrTooLarge
		}
		if len(pl.files) >= limits.MaxFiles {
			return ErrTooLarge
		}
		mode := fsFileMode(info)
		pl.files = append(pl.files, plannedFile{rel: rel, mode: mode, size: info.Size()})
		entries = append(entries, fmt.Sprintf("%s\x00%s\x00%d\x00%d", rel, mode, info.Size(), info.ModTime().UnixNano()))
		return nil
	})
	if err != nil {
		return directoryState{}, plan{}, err
	}
	sort.Slice(pl.files, func(i, j int) bool { return pl.files[i].rel < pl.files[j].rel })
	if err := validateFileSet(relPaths(pl.files)); err != nil {
		return directoryState{}, plan{}, err
	}
	sort.Strings(entries)
	sum := sha256.Sum256([]byte(strings.Join(entries, "\n")))
	return directoryState{fingerprint: hex.EncodeToString(sum[:]), files: len(pl.files), total: pl.total}, pl, nil
}

// directoryExclusion adds Agent runtime directories and the caller's extra
// patterns to the built-in credential/cache rules.
func directoryExclusion(rel string, extra []string) string {
	segs := strings.Split(rel, "/")
	for _, seg := range segs {
		if agentRuntimeDirs[strings.ToLower(seg)] {
			return ReasonAgentRuntime
		}
	}
	return exclusionReason(rel, extra)
}

func relPaths(files []plannedFile) []string {
	out := make([]string, len(files))
	for i, f := range files {
		out[i] = f.rel
	}
	return out
}

// DirectoryExcludedReason reports why a plain-directory workspace path must not
// enter a snapshot or an initial Git commit. It is ExcludedReason plus the
// local Agent runtime directories.
func DirectoryExcludedReason(rel string) (string, error) {
	if err := validateRelPath(rel); err != nil {
		return "", err
	}
	return directoryExclusion(rel, nil), nil
}

// DirectoryExcludePatterns are gitignore-style patterns that express the same
// refusals for .git/info/exclude during a guided repository initialization.
// They only affect the initial `git add`, never a project .gitignore.
func DirectoryExcludePatterns() []string {
	return []string{
		".env*",
		".agentrepo/",
		".claude/",
		".codex/",
		".gemini/",
		".grok/",
		"node_modules/",
		"__pycache__/",
		".pytest_cache/",
		".mypy_cache/",
		".ruff_cache/",
		".venv/",
		".cache/",
		".next/",
		".turbo/",
		".gradle/",
		".tox/",
		".DS_Store",
		"Thumbs.db",
		"*.pem",
		"*.key",
		"*.p8",
		"*.p12",
		"*.pfx",
		"*.jks",
		"*.keystore",
		"*.kdbx",
		"*.ppk",
	}
}
