package codecheckpoint

import (
	"agentrepo/internal/platform/safefs"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

// captureHooks lets tests run a change at a known point in the capture. It is nil in
// production.
type captureHooks struct {
	// afterRead runs after each file's first-pass read.
	afterRead func(rel string)
	// beforePublish runs after the bundle is self-verified and before the final source check.
	beforePublish func()
}

// lfsPointerPrefix is the first line of a Git LFS pointer file.
const lfsPointerPrefix = "version https://git-lfs.github.com/spec/v1"

// Capture writes a checkpoint for req.SourceRoot into req.OutputDir and returns the result.
//
// The capture reads the source but does not write to it. It records the source state
// (HEAD, index bytes, and the tracked, untracked, deleted and ignored listings, with the
// user's global excludes file applied). It reads every planned file into a private object
// store, then re-hashes every file and records the state again. It calls Guard a second
// time, builds and self-verifies the bundle, and then checks the state and every file hash
// and mode once more before it calls Guard a third time. Any difference returns
// ErrSourceChanged, and nothing is published. The bundle is written before the manifest,
// and the manifest is the commit point.
//
// Between the final check and the rename there is still a window. Atomicity against
// unmanaged writers needs external coordination through Guard. See the package docs.
func Capture(ctx context.Context, req CaptureRequest) (Package, error) {
	return capture(ctx, req, captureHooks{})
}

func capture(ctx context.Context, req CaptureRequest, hooks captureHooks) (Package, error) {
	if err := ctx.Err(); err != nil {
		return Package{}, err
	}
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
	root, err := sourceTopLevel(ctx, req.SourceRoot)
	if err != nil {
		if errors.Is(err, errNotGitWorktree) {
			return captureDirectory(ctx, req, hooks)
		}
		return Package{}, err
	}
	outDir, err := prepareOutputDir(ctx, root, req.OutputDir, true)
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
	excludes, excludesSHA, err := probeGlobalExcludes(ctx, root)
	if err != nil {
		return Package{}, err
	}
	before, err := readSourceState(ctx, root, excludes)
	if err != nil {
		return Package{}, err
	}
	pl, err := buildPlan(ctx, root, before, limits, req.Exclude)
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

	// Pass 1: record raw file digests before Git reads them through its clean rules.
	for i := range pl.files {
		if err := ctx.Err(); err != nil {
			return Package{}, err
		}
		f := &pl.files[i]
		raw, err := captureFile(objects, root, f)
		if err != nil {
			return Package{}, err
		}
		f.sourceSHA256 = raw.sha256
		if hooks.afterRead != nil {
			hooks.afterRead(f.rel)
		}
	}
	if err := normalizeFiles(ctx, root, objects, filepath.Join(staging, "source-index"), pl.files); err != nil {
		if changed := recheckFiles(ctx, root, pl.files); changed != nil {
			return Package{}, changed
		}
		return Package{}, err
	}
	// Manifest hashes describe the canonical Git blobs, not the source's checkout
	// bytes. Keep the latter separately so normalization cannot hide concurrent edits.
	ids := make([]string, len(pl.files))
	for i, f := range pl.files {
		ids[i] = f.blob
	}
	sourceObjects, err := gitPathOf(ctx, root, "objects")
	if err != nil {
		return Package{}, err
	}
	opt := gitOptions{Dir: repo, Env: []string{"GIT_ALTERNATE_OBJECT_DIRECTORIES=" + strconv.Quote(filepath.ToSlash(sourceObjects))}}
	err = catFileBatchWithOptions(ctx, opt, ids, func(i int, r io.Reader, size int64) error {
		if size > limits.MaxFileBytes {
			return ErrTooLarge
		}
		// Git may reuse an object from the source instead of writing it again.
		// Materialize just the selected blobs so the bundle is self-contained.
		digest, err := storeBlob(objects, r, size, true)
		pl.files[i].blobSize, pl.files[i].sha256 = size, digest.sha256
		return err
	})
	if err != nil {
		return Package{}, err
	}

	// Pass 2: re-check every file, then the source state.
	if err := recheckFiles(ctx, root, pl.files); err != nil {
		return Package{}, err
	}
	after, err := readSourceState(ctx, root, excludes)
	if err != nil {
		return Package{}, err
	}
	if after.fingerprint != before.fingerprint {
		return Package{}, fmt.Errorf("%w: HEAD, index, or the file listing changed", ErrSourceChanged)
	}
	if err := runGuard(ctx, req.Guard); err != nil {
		return Package{}, err
	}

	// Build a parentless snapshot from a private index. The index starts empty, so no
	// source history or excluded content can enter the tree.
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
	// Checkpoint identity belongs in the manifest/ref, not the content commit.
	// Equal trees must produce the same snapshot even across different saves.
	commitOut, err := runGit(ctx, gitOptions{Dir: repo, IndexFile: index, Env: identityEnv()},
		"commit-tree", tree, "-m", "agentrepo code checkpoint")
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
		Schema:               SchemaV1,
		Mode:                 ModeCodeContent,
		Kind:                 KindGit,
		RefName:              ref,
		SourceHEAD:           before.head,
		SnapshotSHA:          commit,
		TreeSHA:              tree,
		BundleFile:           bundleFile,
		BundleSHA256:         bundleSum,
		Deleted:              pl.deleted,
		Excluded:             pl.excluded,
		Exclude:              req.Exclude,
		ExcludeRules:         builtinRules,
		GlobalExcludesSHA256: excludesSHA,
		Limits:               limits,
	}
	for _, f := range pl.files {
		m.Files = append(m.Files, FileEntry{Path: f.rel, Mode: f.mode, Size: f.blobSize, SHA256: f.sha256, GitBlob: f.blob})
	}
	sort.Slice(m.Excluded, func(i, j int) bool { return m.Excluded[i].Path < m.Excluded[j].Path })
	if err := validateManifest(m); err != nil {
		return Package{}, fmt.Errorf("self-check: %w", err)
	}
	// Self-verify the bundle against the manifest before anything is published.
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

	// Final source check, right before publish. It repeats the state comparison and
	// re-hashes every file and mode, so a change after the second Guard is still caught.
	final, err := readSourceState(ctx, root, excludes)
	if err != nil {
		return Package{}, err
	}
	if final.fingerprint != before.fingerprint {
		return Package{}, fmt.Errorf("%w: HEAD, index, or the file listing changed before publish", ErrSourceChanged)
	}
	if err := recheckExcludes(excludes, excludesSHA); err != nil {
		return Package{}, err
	}
	if err := recheckFiles(ctx, root, pl.files); err != nil {
		return Package{}, fmt.Errorf("before publish: %w", err)
	}
	if err := runGuard(ctx, req.Guard); err != nil {
		return Package{}, err
	}

	// Publish. The bundle goes first and the manifest last, so a visible manifest always has
	// its bundle beside it. A snapshot-addressed bundle already on disk must be the same
	// bytes; equal trees reuse it instead of writing a second copy.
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

// prepareOutputDir checks the output path before anything is created, then creates it. The
// path is rejected if any existing component is a link or reparse point, if it is not a
// directory, or if its resolved location lies inside the source worktree or a git directory.
func prepareOutputDir(ctx context.Context, root, dir string, checkGitDirs bool) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("%w: output dir: %v", ErrInvalidRequest, err)
	}
	if safefs.WithinOrEqual(root, abs) {
		return "", fmt.Errorf("%w: output dir lies inside the source tree", ErrInvalidRequest)
	}
	if err := rejectLinkChain(abs); err != nil {
		return "", err
	}
	resolved, err := resolveExistingParent(abs)
	if err != nil {
		return "", err
	}
	if safefs.WithinOrEqual(root, resolved) {
		return "", fmt.Errorf("%w: output dir lies inside the source tree", ErrInvalidRequest)
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return "", err
	}
	// Check again after creation. Every component now exists and has been checked.
	if err := rejectLinkChain(abs); err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	protected := []string{root}
	if checkGitDirs {
		for _, flag := range []string{"--git-dir", "--git-common-dir"} {
			out, err := runGit(ctx, gitOptions{Dir: root}, "rev-parse", "--path-format=absolute", flag)
			if err != nil {
				return "", err
			}
			protected = append(protected, strings.TrimSpace(string(out)))
		}
	}
	for _, p := range protected {
		resolved, err := filepath.EvalSymlinks(p)
		if err != nil {
			return "", err
		}
		if safefs.WithinOrEqual(resolved, real) {
			return "", fmt.Errorf("%w: output dir resolves inside the source or its git directory", ErrUnsafePath)
		}
	}
	return abs, nil
}

// Resolve aliases before containment checks, even if the final directories do
// not exist yet. Callers reject links before using this for write destinations.
func resolveExistingParent(path string) (string, error) {
	real, err := filepath.EvalSymlinks(path)
	if err == nil {
		return real, nil
	}
	parent := filepath.Dir(path)
	if !os.IsNotExist(err) || parent == path {
		return "", err
	}
	real, err = resolveExistingParent(parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(real, filepath.Base(path)), nil
}

// rejectLinkChain checks every existing component of p from the volume root down. A
// component that is a symlink, junction or other reparse point is an error. The walk stops
// at the first missing component, because nothing below it can be a link yet.
func rejectLinkChain(p string) error {
	vol := filepath.VolumeName(p)
	rest := p[len(vol):]
	cur := vol + string(filepath.Separator)
	for _, seg := range strings.Split(rest, string(filepath.Separator)) {
		if seg == "" {
			continue
		}
		cur = filepath.Join(cur, seg)
		fi, err := os.Lstat(cur)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return fmt.Errorf("%w: %s is a symlink, junction or reparse point", ErrUnsafePath, cur)
		}
		if !fi.IsDir() {
			return fmt.Errorf("%w: %s is not a directory", ErrInvalidRequest, cur)
		}
	}
	return nil
}

// sourceState is one read of everything a capture depends on. Only plumbing reads are
// used, and GIT_OPTIONAL_LOCKS=0 keeps them from refreshing the index.
type sourceState struct {
	head        string
	indexSum    string
	fingerprint string
	tracked     []trackedEntry
	untracked   []string
	deleted     []string
	ignored     []string
}

type trackedEntry struct {
	path string
	mode string
}

// sourceOpts reads the source with its usual Git configuration and attributes.
// Hooks and fsmonitor stay disabled; custom filter attributes are rejected before add.
func sourceOpts(root, excludes string) gitOptions {
	opt := gitOptions{Dir: root, UserConfig: true, InheritTextConfig: true}
	if excludes != "" {
		opt.Config = []string{"core.excludesFile=" + excludes}
	}
	return opt
}

func readSourceState(ctx context.Context, root, excludes string) (sourceState, error) {
	var st sourceState
	head, err := revParse(ctx, root, "HEAD")
	if err != nil {
		return st, err
	}
	st.head = head

	indexPath, err := gitPathOf(ctx, root, "index")
	if err != nil {
		return st, err
	}
	if data, err := os.ReadFile(indexPath); err == nil {
		sum := sha256.Sum256(data)
		st.indexSum = hex.EncodeToString(sum[:])
	} else if !os.IsNotExist(err) {
		return st, err
	}

	opt := sourceOpts(root, excludes)
	stage, err := runGit(ctx, opt, "ls-files", "-z", "-s")
	if err != nil {
		return st, err
	}
	for _, rec := range splitNUL(stage) {
		meta, p, ok := strings.Cut(rec, "\t")
		if !ok {
			return st, fmt.Errorf("%w: malformed ls-files record", ErrUnsupported)
		}
		fields := strings.Fields(meta)
		if len(fields) != 3 {
			return st, fmt.Errorf("%w: malformed ls-files record", ErrUnsupported)
		}
		mode, stageNo := fields[0], fields[2]
		switch {
		case stageNo != "0":
			return st, fmt.Errorf("%w: %s has unmerged index entries", ErrUnsupported, p)
		case mode == "160000":
			return st, fmt.Errorf("%w: %s is a submodule (gitlink)", ErrUnsupported, p)
		case mode != "100644" && mode != "100755" && mode != "120000":
			return st, fmt.Errorf("%w: %s has index mode %s", ErrUnsupported, p, mode)
		}
		st.tracked = append(st.tracked, trackedEntry{path: p, mode: mode})
	}

	if st.deleted, err = lsFiles(ctx, opt, "--deleted"); err != nil {
		return st, err
	}
	if st.untracked, err = lsFiles(ctx, opt, "--others", "--exclude-standard"); err != nil {
		return st, err
	}
	if st.ignored, err = lsFiles(ctx, opt, "--others", "--ignored", "--exclude-standard", "--directory"); err != nil {
		return st, err
	}

	h := sha256.New()
	fmt.Fprintf(h, "H %s\nI %s\n", st.head, st.indexSum)
	h.Write(stage)
	for _, group := range [][]string{st.deleted, st.untracked, st.ignored} {
		for _, p := range group {
			fmt.Fprintf(h, "%s\x00", p)
		}
		h.Write([]byte("|"))
	}
	st.fingerprint = hex.EncodeToString(h.Sum(nil))
	return st, nil
}

// probeGlobalExcludes reads the user's core.excludesFile with a read-only config query. It
// returns the path to pass explicitly to the listing commands, and the SHA-256 of that
// file's content. When no file is configured, git's default ignore file is used, and it is
// read only if it exists.
func probeGlobalExcludes(ctx context.Context, root string) (string, string, error) {
	out, err := runGit(ctx, gitOptions{Dir: root, UserConfig: true}, "config", "--null", "--type=path", "--get", "core.excludesFile")
	path := ""
	switch {
	case err == nil:
		path = strings.TrimRight(string(out), "\x00\n")
	case exitCode(err) == 1:
		path = defaultExcludesPath()
		if path != "" {
			if _, statErr := os.Stat(path); statErr != nil {
				path = ""
			}
		}
	default:
		return "", "", err
	}
	if path == "" {
		return "", "", nil
	}
	sum, err := optionalFileSHA256(path)
	if err != nil {
		return "", "", err
	}
	return path, sum, nil
}

// defaultExcludesPath mirrors git's fallback location for the global ignore file.
func defaultExcludesPath() string {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "git", "ignore")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".config", "git", "ignore")
}

// optionalFileSHA256 returns the SHA-256 of a regular file, or "" when it does not exist.
func optionalFileSHA256(path string) (string, error) {
	fi, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%w: global excludes %s is not a regular file", ErrUnsupported, filepath.Base(path))
	}
	return fileSHA256(path)
}

// recheckExcludes confirms that the global excludes file still has the hash recorded at the
// start of the capture.
func recheckExcludes(path, want string) error {
	if path == "" {
		return nil
	}
	got, err := optionalFileSHA256(path)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("%w: global excludes file changed during capture", ErrSourceChanged)
	}
	return nil
}

func lsFiles(ctx context.Context, opt gitOptions, flags ...string) ([]string, error) {
	args := append([]string{"ls-files", "-z"}, flags...)
	out, err := runGit(ctx, opt, args...)
	if err != nil {
		return nil, err
	}
	return splitNUL(out), nil
}

func splitNUL(b []byte) []string {
	if len(b) == 0 {
		return nil
	}
	parts := strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00")
	out := parts[:0]
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func gitPathOf(ctx context.Context, root, name string) (string, error) {
	out, err := runGit(ctx, gitOptions{Dir: root}, "rev-parse", "--git-path", name)
	if err != nil {
		return "", err
	}
	p := strings.TrimSpace(string(out))
	if !filepath.IsAbs(p) {
		p = filepath.Join(root, p)
	}
	return p, nil
}

type plannedFile struct {
	rel          string
	mode         string
	size         int64
	tracked      bool
	blob         string
	sha256       string
	blobSize     int64
	sourceSHA256 string
}

type plan struct {
	files    []plannedFile
	deleted  []string
	excluded []Exclusion
	total    int64
}

// buildPlan decides what enters the snapshot. It rejects unsupported states and every
// unsafe path before any file is read.
//
// On Unix the snapshot mode is the working file's current executable bit, not the index
// mode, so an unstaged chmod is captured and verified. On Windows there are no execute
// bits, so the index mode is kept for tracked files.
func buildPlan(ctx context.Context, root string, st sourceState, limits Limits, policy ExcludePolicy) (plan, error) {
	var pl plan
	deletedSet := map[string]bool{}
	for _, d := range st.deleted {
		if err := validateRelPath(d); err != nil {
			return pl, err
		}
		deletedSet[d] = true
	}
	pl.deleted = append(pl.deleted, st.deleted...)

	type cand struct {
		rel, mode string
		tracked   bool
	}
	var cands []cand
	for _, t := range st.tracked {
		if deletedSet[t.path] {
			continue
		}
		if t.mode == "120000" {
			return pl, fmt.Errorf("%w: tracked symlink %s", ErrUnsafePath, t.path)
		}
		cands = append(cands, cand{rel: t.path, mode: t.mode, tracked: true})
	}
	for _, u := range st.untracked {
		if strings.HasSuffix(u, "/") {
			return pl, fmt.Errorf("%w: %s is a nested repository or directory", ErrUnsupported, u)
		}
		cands = append(cands, cand{rel: u})
	}
	for _, ig := range st.ignored {
		if err := validateRelPath(strings.TrimSuffix(ig, "/")); err != nil {
			return pl, err
		}
		pl.excluded = append(pl.excluded, Exclusion{Path: ig, Reason: ReasonGitignored})
	}

	for _, c := range cands {
		if err := validateRelPath(c.rel); err != nil {
			return pl, err
		}
		if reason := exclusionReason(c.rel, policy.Extra); reason != "" {
			pl.excluded = append(pl.excluded, Exclusion{Path: c.rel, Reason: reason})
			continue
		}
		pl.files = append(pl.files, plannedFile{rel: c.rel, mode: c.mode, tracked: c.tracked})
	}
	sort.Slice(pl.files, func(i, j int) bool { return pl.files[i].rel < pl.files[j].rel })
	paths := make([]string, 0, len(pl.files))
	for _, f := range pl.files {
		paths = append(paths, f.rel)
	}
	if err := validateFileSet(paths); err != nil {
		return pl, err
	}
	if len(pl.files) > limits.MaxFiles {
		return pl, fmt.Errorf("%w: %d files, limit %d", ErrTooLarge, len(pl.files), limits.MaxFiles)
	}

	for i := range pl.files {
		if err := ctx.Err(); err != nil {
			return pl, err
		}
		f := &pl.files[i]
		if err := checkNoLinkParents(root, f.rel); err != nil {
			return pl, err
		}
		fi, err := os.Lstat(filepath.Join(root, filepath.FromSlash(f.rel)))
		if err != nil {
			if os.IsNotExist(err) {
				return pl, fmt.Errorf("%w: %s disappeared during planning", ErrSourceChanged, f.rel)
			}
			return pl, err
		}
		switch {
		case fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0:
			return pl, fmt.Errorf("%w: %s is a link or reparse point", ErrUnsafePath, f.rel)
		case !fi.Mode().IsRegular():
			return pl, fmt.Errorf("%w: %s is not a regular file", ErrUnsupported, f.rel)
		}
		if fi.Size() > limits.MaxFileBytes {
			return pl, fmt.Errorf("%w: %s is %d bytes, limit %d", ErrTooLarge, f.rel, fi.Size(), limits.MaxFileBytes)
		}
		pl.total += fi.Size()
		if pl.total > limits.MaxTotalBytes {
			return pl, fmt.Errorf("%w: total content exceeds %d bytes", ErrTooLarge, limits.MaxTotalBytes)
		}
		f.size = fi.Size()
		if runtime.GOOS != "windows" || !f.tracked {
			f.mode = fsFileMode(fi)
		}
		if f.size < 1024 {
			if err := rejectLFSPointer(filepath.Join(root, filepath.FromSlash(f.rel)), f.rel); err != nil {
				return pl, err
			}
		}
	}
	if err := classifyAttrs(ctx, root, pl.files); err != nil {
		return pl, err
	}
	sort.Slice(pl.excluded, func(i, j int) bool { return pl.excluded[i].Path < pl.excluded[j].Path })
	return pl, nil
}

// rejectLFSPointer blocks files whose content is an LFS pointer, whether or not LFS is
// installed here.
func rejectLFSPointer(abs, rel string) error {
	f, err := os.Open(abs)
	if err != nil {
		return err
	}
	defer f.Close()
	head := make([]byte, 1024)
	n, _ := io.ReadFull(f, head)
	if bytes.HasPrefix(head[:n], []byte(lfsPointerPrefix)) {
		return fmt.Errorf("%w: %s is a Git LFS pointer; LFS content is not supported", ErrUnsupported, rel)
	}
	return nil
}

func splitNULKeepEmpty(b []byte) []string {
	s := strings.Split(string(b), "\x00")
	if len(s) > 0 && s[len(s)-1] == "" {
		s = s[:len(s)-1]
	}
	return s
}

// checkNoLinkParents rejects a path whose parent directories include a symlink, junction or
// other reparse point. Such a parent could redirect reads outside the source tree.
func checkNoLinkParents(root, rel string) error {
	segs := strings.Split(rel, "/")
	cur := root
	for _, s := range segs[:len(segs)-1] {
		cur = filepath.Join(cur, s)
		fi, err := os.Lstat(cur)
		if err != nil {
			if os.IsNotExist(err) {
				return fmt.Errorf("%w: %s disappeared during capture", ErrSourceChanged, rel)
			}
			return err
		}
		if fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return fmt.Errorf("%w: parent of %s is a link or reparse point", ErrUnsafePath, rel)
		}
		if !fi.IsDir() {
			return fmt.Errorf("%w: parent of %s is no longer a directory", ErrSourceChanged, rel)
		}
	}
	return nil
}

// openRegularFile opens a file and checks that the handle is the same regular file that
// Lstat checked, with the expected size. It returns the Lstat info for the mode check.
func openRegularFile(root, rel string, size int64) (*os.File, os.FileInfo, error) {
	if err := checkNoLinkParents(root, rel); err != nil {
		return nil, nil, err
	}
	abs := filepath.Join(root, filepath.FromSlash(rel))
	fi, err := os.Lstat(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, fmt.Errorf("%w: %s disappeared", ErrSourceChanged, rel)
		}
		return nil, nil, err
	}
	if fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return nil, nil, fmt.Errorf("%w: %s became a link", ErrUnsafePath, rel)
	}
	if !fi.Mode().IsRegular() || fi.Size() != size {
		return nil, nil, fmt.Errorf("%w: %s changed size or type", ErrSourceChanged, rel)
	}
	f, err := os.Open(abs)
	if err != nil {
		return nil, nil, err
	}
	opened, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !os.SameFile(fi, opened) || !opened.Mode().IsRegular() || opened.Size() != size {
		_ = f.Close()
		return nil, nil, fmt.Errorf("%w: %s was replaced while opening", ErrSourceChanged, rel)
	}
	return f, fi, nil
}

// openPlanned opens a planned file and checks its executable bit against the plan on Unix.
func openPlanned(root string, f plannedFile) (*os.File, error) {
	file, fi, err := openRegularFile(root, f.rel, f.size)
	if err != nil {
		return nil, err
	}
	if runtime.GOOS != "windows" && fsFileMode(fi) != f.mode {
		_ = file.Close()
		return nil, fmt.Errorf("%w: %s executable bit changed during capture", ErrSourceChanged, f.rel)
	}
	return file, nil
}

// recheckFiles hashes every planned file again and compares it with the first pass.
func recheckFiles(ctx context.Context, root string, files []plannedFile) error {
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		src, err := openPlanned(root, f)
		if err != nil {
			return err
		}
		sum, err := sumFile(src, f.size)
		_ = src.Close()
		if err != nil {
			return fmt.Errorf("re-hash %s: %w", f.rel, err)
		}
		if sum != f.sourceSHA256 {
			return fmt.Errorf("%w: %s content changed during capture", ErrSourceChanged, f.rel)
		}
	}
	return nil
}

func sourceTopLevel(ctx context.Context, dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("%w: source root: %v", ErrInvalidRequest, err)
	}
	out, err := runGit(ctx, gitOptions{Dir: abs}, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidRequest, errNotGitWorktree)
	}
	top := strings.TrimSpace(string(out))
	fmtOut, err := runGit(ctx, gitOptions{Dir: top}, "rev-parse", "--show-object-format")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(string(fmtOut)) != "sha1" {
		return "", fmt.Errorf("%w: object format %s", ErrUnsupported, strings.TrimSpace(string(fmtOut)))
	}
	realAbs, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	realTop, err := filepath.EvalSymlinks(top)
	if err != nil {
		return "", err
	}
	if !sameDirPath(realAbs, realTop) {
		return "", fmt.Errorf("%w: source root must be the top level of its worktree", ErrInvalidRequest)
	}
	return realTop, nil
}

func sameDirPath(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// normalizeLimits fills zero fields with defaults and rejects negative values and values
// above the absolute ceilings.
func normalizeLimits(l Limits) (Limits, error) {
	d := DefaultLimits()
	if l.MaxFileBytes == 0 {
		l.MaxFileBytes = d.MaxFileBytes
	}
	if l.MaxTotalBytes == 0 {
		l.MaxTotalBytes = d.MaxTotalBytes
	}
	if l.MaxFiles == 0 {
		l.MaxFiles = d.MaxFiles
	}
	if l.MaxFileBytes < 0 || l.MaxTotalBytes < 0 || l.MaxFiles < 0 {
		return l, fmt.Errorf("%w: limits must not be negative", ErrInvalidRequest)
	}
	if l.MaxFileBytes > MaxAllowedFileBytes || l.MaxTotalBytes > MaxAllowedTotalBytes || l.MaxFiles > MaxAllowedFiles {
		return l, fmt.Errorf("%w: limits exceed the absolute ceilings", ErrInvalidRequest)
	}
	return l, nil
}

func runGuard(ctx context.Context, guard func(context.Context) error) error {
	if guard == nil {
		return nil
	}
	if err := guard(ctx); err != nil {
		return fmt.Errorf("%w: guard rejected the capture: %v", ErrSourceChanged, err)
	}
	return nil
}

func identityEnv() []string {
	return []string{
		"GIT_AUTHOR_NAME=agentrepo",
		"GIT_AUTHOR_EMAIL=checkpoint@agentrepo.invalid",
		"GIT_AUTHOR_DATE=" + fixedAuthorTS,
		"GIT_COMMITTER_NAME=agentrepo",
		"GIT_COMMITTER_EMAIL=checkpoint@agentrepo.invalid",
		"GIT_COMMITTER_DATE=" + fixedAuthorTS,
	}
}

// fsFileMode returns the snapshot mode for a working file. On Windows there are no execute
// bits, so every file is 100644 here and tracked modes come from the index instead.
func fsFileMode(fi os.FileInfo) string {
	if runtime.GOOS != "windows" && fi.Mode().Perm()&0o111 != 0 {
		return "100755"
	}
	return "100644"
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, bufio.NewReader(f)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
