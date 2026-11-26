package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"agentrepo/internal/storage/contentfs"
)

// Backup/restore asset trees. The database and the blob CAS were the original
// backup format: "<out>" plus "<out>.objects". Cross-Agent handoff summaries and
// prompt attachments live outside both, so they join the format as sibling
// directories "<out>.summaries" and "<out>.prompt-attachments". Each sibling
// carries a SHA-256 manifest with an explicit format version. A backup without
// the siblings is the legacy format and restores exactly as before.
const (
	backupAssetManifestName  = ".manifest.json"
	backupAssetFormatVersion = 1

	backupAssetSummaries   = "summaries"
	backupAssetAttachments = "prompt-attachments"
)

// backupAssetManifest lists every file a backup asset tree carries, with the
// content hash restore verifies. Paths are slash-separated and validated by
// normalizeAssetPath before any filesystem access.
type backupAssetManifest struct {
	Version int                `json:"version"`
	Kind    string             `json:"kind"`
	Files   []backupAssetEntry `json:"files"`
}

type backupAssetEntry struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

func backupAssetKinds() []string {
	return []string{backupAssetSummaries, backupAssetAttachments}
}

func backupAssetSuffix(kind string) string {
	switch kind {
	case backupAssetSummaries:
		return ".summaries"
	case backupAssetAttachments:
		return ".prompt-attachments"
	default:
		panic("未知备份资产类型：" + kind)
	}
}

// assetSourceDir is the live Hub tree a backup reads. Mode.go constructs the
// prompt attachment store at the same path.
func assetSourceDir(kind, dataDir string) string {
	switch kind {
	case backupAssetSummaries:
		return contentfs.SummaryDir(dataDir)
	case backupAssetAttachments:
		return filepath.Join(dataDir, "hub", "prompt-attachments")
	default:
		panic("未知备份资产类型：" + kind)
	}
}

// assetTargetDir is where restore atomically installs a backup asset tree.
func assetTargetDir(kind, dataDir string) string {
	return assetSourceDir(kind, dataDir)
}

// isBackupTempPath names the unique staging files createBackupTemp writes at a
// backup root. A concurrent backup to the same output can still have one in
// flight while the manifest is built, and a crash can leave one behind; neither
// belongs to the manifest, and restore never copies it.
func isBackupTempPath(path string) bool {
	return strings.HasPrefix(filepath.Base(path), ".agentrepo-backup-")
}

func isLowerHex(value string, n int) bool {
	if len(value) != n {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// normalizeAssetPath validates one manifest-relative path against the layout the
// owning store actually writes. It also rejects absolute paths, Windows
// separators and drive prefixes, "."/".." segments, empty segments and control
// characters, so a manifest can never address a file outside the staged root.
func normalizeAssetPath(kind, value string) (string, bool) {
	if value == "" || len(value) > 512 || strings.ContainsAny(value, "\\:") ||
		strings.HasPrefix(value, "/") || strings.HasSuffix(value, "/") ||
		strings.Contains(value, "//") {
		return "", false
	}
	if strings.IndexFunc(value, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		return "", false
	}
	parts := strings.Split(value, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "", false
		}
	}
	switch kind {
	case backupAssetSummaries:
		if len(parts) != 2 || !isLowerHex(parts[0], 2) || !isLowerHex(parts[1], 64) ||
			parts[1][:2] != parts[0] {
			return "", false
		}
	case backupAssetAttachments:
		switch {
		case len(parts) == 2 && parts[0] == "objects" && isLowerHex(parts[1], 64):
		case len(parts) == 3 && parts[0] == "meta" && isLowerHex(parts[1], 64):
			name := parts[2]
			if !strings.HasSuffix(name, ".json") || !isLowerHex(strings.TrimSuffix(name, ".json"), 64) {
				return "", false
			}
		default:
			return "", false
		}
	default:
		return "", false
	}
	return value, true
}

// assetContentDigest is the digest a content-addressed asset file name promises,
// or "" when the file is metadata validated by the manifest alone.
func assetContentDigest(kind, value string) string {
	switch kind {
	case backupAssetSummaries:
		return strings.Split(value, "/")[1]
	case backupAssetAttachments:
		if strings.HasPrefix(value, "objects/") {
			return strings.TrimPrefix(value, "objects/")
		}
	}
	return ""
}

// copyAssetTree copies the valid, content-addressed part of one live Hub tree
// into its pinned backup sibling. Unknown files (upload temporaries, stray
// metadata) are skipped; a path that looks like a valid asset but is not a
// regular file is an error, never followed.
func copyAssetTree(ctx context.Context, kind, source string, target *os.Root) error {
	info, err := os.Lstat(source)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return fmt.Errorf("资产目录不是普通目录，拒绝：%s", source)
	}
	return filepath.WalkDir(source, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if entry.IsDir() {
			if !assetDirAllowed(kind, relSlash) {
				return filepath.SkipDir
			}
			return nil
		}
		if _, ok := normalizeAssetPath(kind, relSlash); !ok {
			return nil
		}
		if entry.Type()&fs.ModeSymlink != 0 || !entry.Type().IsRegular() {
			return fmt.Errorf("备份资产不是普通文件，拒绝：%s", relSlash)
		}
		return copyAssetFile(ctx, kind, path, relSlash, target)
	})
}

// assetDirAllowed reports whether the walker should descend into a directory.
// The two stores only write these shapes; anything else is not part of the
// backup.
func assetDirAllowed(kind, rel string) bool {
	parts := strings.Split(rel, "/")
	switch kind {
	case backupAssetSummaries:
		return len(parts) == 1 && isLowerHex(parts[0], 2)
	case backupAssetAttachments:
		if len(parts) == 1 {
			return parts[0] == "objects" || parts[0] == "meta"
		}
		return len(parts) == 2 && parts[0] == "meta" && isLowerHex(parts[1], 64)
	default:
		return false
	}
}

// validAssetRootFile reports whether a pinned backup asset path is a regular
// file whose content still hashes to digest with the expected size.
func validAssetRootFile(root *os.Root, rel, digest string, size int64) bool {
	info, err := root.Lstat(rel)
	if err != nil || !info.Mode().IsRegular() || info.Size() != size {
		return false
	}
	in, err := root.Open(rel)
	if err != nil {
		return false
	}
	defer in.Close()
	actual, err := in.Stat()
	if err != nil || !os.SameFile(info, actual) {
		return false
	}
	h := sha256.New()
	n, err := io.Copy(h, in)
	return err == nil && n == size && hex.EncodeToString(h.Sum(nil)) == digest
}

func copyAssetFile(ctx context.Context, kind, sourcePath, rel string, target *os.Root) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := target.MkdirAll(filepath.FromSlash(filepath.Dir(rel)), 0700); err != nil {
		return err
	}
	in, err := os.Open(sourcePath)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp, name, err := createBackupTemp(target)
	if err != nil {
		return err
	}
	replaced := false
	defer func() {
		_ = tmp.Close()
		if !replaced {
			_ = target.Remove(name)
		}
	}()
	h := sha256.New()
	size, err := io.Copy(io.MultiWriter(tmp, h), in)
	if err = errors.Join(err, tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	digest := hex.EncodeToString(h.Sum(nil))
	if want := assetContentDigest(kind, rel); want != "" && digest != want {
		return fmt.Errorf("备份资产内容与内容寻址名称不符：%s", rel)
	}
	if info, err := target.Lstat(rel); err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("备份资产目标不是普通文件，拒绝：%s", rel)
		}
		if validAssetRootFile(target, rel, digest, size) {
			return nil
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := replaceBackupFile(target, name, rel); err != nil {
		return err
	}
	replaced = true
	return nil
}

// writeAssetManifest hashes the pinned backup tree, including valid files left
// by earlier backups to the same output, then atomically replaces the manifest.
// The manifest is written before the database is published, so a crash keeps the
// previous database paired with a superset of its assets.
func writeAssetManifest(ctx context.Context, kind string, target *os.Root) error {
	manifest := backupAssetManifest{Version: backupAssetFormatVersion, Kind: kind, Files: []backupAssetEntry{}}
	err := fs.WalkDir(target.FS(), ".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() || path == backupAssetManifestName {
			return nil
		}
		if isBackupTempPath(path) {
			return nil
		}
		if entry.Type()&fs.ModeSymlink != 0 || !entry.Type().IsRegular() {
			return fmt.Errorf("备份资产目录含非普通文件：%s", path)
		}
		if _, ok := normalizeAssetPath(kind, path); !ok {
			return fmt.Errorf("备份资产目录含未知文件：%s", path)
		}
		digest, size, err := hashAssetRootFile(target, path)
		if err != nil {
			return err
		}
		manifest.Files = append(manifest.Files, backupAssetEntry{Path: path, SHA256: digest, Size: size})
		return nil
	})
	if err != nil {
		return err
	}
	sort.Slice(manifest.Files, func(i, j int) bool { return manifest.Files[i].Path < manifest.Files[j].Path })
	return writeAssetManifestJSON(target, manifest)
}

// writeAssetManifestJSON atomically replaces the manifest file.
func writeAssetManifestJSON(target *os.Root, manifest backupAssetManifest) error {
	body, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	body = append(body, '\n')
	tmp, name, err := createBackupTemp(target)
	if err != nil {
		return err
	}
	defer func() {
		_ = tmp.Close()
		_ = target.Remove(name)
	}()
	if _, err := tmp.Write(body); err != nil {
		return err
	}
	if err := errors.Join(tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	if err := replaceBackupFile(target, name, backupAssetManifestName); err != nil {
		return err
	}
	return syncBackupRoot(target)
}

// ensureAssetManifest gives a newly created sibling tree a valid empty manifest
// before any file is copied. A crash mid-copy then leaves the previous
// generation's manifest (or an empty one) paired with the still-published
// database instead of an unreadable tree.
func ensureAssetManifest(kind string, target *os.Root) error {
	if _, err := target.Lstat(backupAssetManifestName); err == nil {
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return writeAssetManifestJSON(target, backupAssetManifest{
		Version: backupAssetFormatVersion,
		Kind:    kind,
		Files:   []backupAssetEntry{},
	})
}

func hashAssetRootFile(root *os.Root, path string) (string, int64, error) {
	f, err := root.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	size, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), size, nil
}

// backupAssetTrees packages both live Hub asset trees beside the database backup
// and returns the identity of each published sibling directory so the final
// publish step can prove they still name the directories it populated.
func backupAssetTrees(ctx context.Context, cfg Config, parent *os.Root) (map[string]os.FileInfo, error) {
	base := filepath.Base(filepath.Clean(cfg.BackupPath))
	identities := make(map[string]os.FileInfo, len(backupAssetKinds()))
	for _, kind := range backupAssetKinds() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		target, err := openBackupChild(parent, base+backupAssetSuffix(kind))
		if err != nil {
			return nil, err
		}
		err = ensureAssetManifest(kind, target)
		if err == nil {
			err = copyAssetTree(ctx, kind, assetSourceDir(kind, cfg.DataDir), target)
		}
		if err == nil {
			err = writeAssetManifest(ctx, kind, target)
		}
		if err == nil {
			identities[kind], err = target.Stat(".")
		}
		closeErr := target.Close()
		if err = errors.Join(err, closeErr); err != nil {
			return nil, fmt.Errorf("备份资产 %s：%w", kind, err)
		}
	}
	return identities, nil
}

// readBackupAssetManifest loads and validates the manifest of one backup tree.
func readBackupAssetManifest(root *os.Root, kind string) (backupAssetManifest, error) {
	body, err := root.ReadFile(backupAssetManifestName)
	if err != nil {
		return backupAssetManifest{}, fmt.Errorf("备份资产 %s 缺少清单：%w", kind, err)
	}
	var manifest backupAssetManifest
	if err := json.Unmarshal(body, &manifest); err != nil {
		return backupAssetManifest{}, fmt.Errorf("备份资产 %s 清单无效：%w", kind, err)
	}
	if manifest.Version != backupAssetFormatVersion {
		return backupAssetManifest{}, fmt.Errorf("备份资产 %s 清单版本不支持：%d", kind, manifest.Version)
	}
	if manifest.Kind != kind {
		return backupAssetManifest{}, fmt.Errorf("备份资产 %s 清单类型不符：%q", kind, manifest.Kind)
	}
	seen := map[string]bool{}
	for _, entry := range manifest.Files {
		if _, ok := normalizeAssetPath(kind, entry.Path); !ok {
			return backupAssetManifest{}, fmt.Errorf("备份资产 %s 清单路径不安全：%q", kind, entry.Path)
		}
		if seen[entry.Path] {
			return backupAssetManifest{}, fmt.Errorf("备份资产 %s 清单路径重复：%q", kind, entry.Path)
		}
		seen[entry.Path] = true
		if !isLowerHex(entry.SHA256, 64) || entry.Size < 0 {
			return backupAssetManifest{}, fmt.Errorf("备份资产 %s 清单条目无效：%q", kind, entry.Path)
		}
	}
	return manifest, nil
}

// stageAssetTree verifies one backup asset tree against its manifest and copies
// it into a private staging directory. Nothing outside the staging root is
// written, and every copied byte is re-hashed while copying.
func stageAssetTree(ctx context.Context, kind string, backupRoot *os.Root, stageDir string) error {
	manifest, err := readBackupAssetManifest(backupRoot, kind)
	if err != nil {
		return err
	}
	stagedPath := filepath.Join(stageDir, "assets", kind)
	if err := os.MkdirAll(stagedPath, 0700); err != nil {
		return err
	}
	staged, err := openCheckedRoot(stagedPath)
	if err != nil {
		return err
	}
	defer staged.Close()
	expected := make(map[string]backupAssetEntry, len(manifest.Files))
	for _, entry := range manifest.Files {
		expected[entry.Path] = entry
	}
	// Copy exactly the manifest's files. Files the manifest does not name are
	// never installed; every listed byte is re-hashed while copying.
	seen := map[string]bool{}
	err = fs.WalkDir(backupRoot.FS(), ".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || path == backupAssetManifestName {
			return nil
		}
		if isBackupTempPath(path) {
			return nil
		}
		if entry.Type()&fs.ModeSymlink != 0 || !entry.Type().IsRegular() {
			return fmt.Errorf("备份资产不是普通文件，拒绝：%s", path)
		}
		want, ok := expected[path]
		if !ok {
			// A concurrent backup to the same output may have merged a valid file
			// the last-written manifest does not list. It is never restored; the
			// listed files below are what restore installs.
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := stageAssetFile(ctx, kind, backupRoot, staged, path, want); err != nil {
			return err
		}
		seen[path] = true
		return nil
	})
	if err != nil {
		return err
	}
	if len(seen) != len(expected) {
		return fmt.Errorf("备份资产 %s 清单文件缺失", kind)
	}
	return nil
}

func stageAssetFile(ctx context.Context, kind string, backupRoot, staged *os.Root, path string, want backupAssetEntry) error {
	in, err := backupRoot.Open(path)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := staged.MkdirAll(filepath.FromSlash(filepath.Dir(path)), 0700); err != nil {
		return err
	}
	out, err := staged.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	h := sha256.New()
	size, err := io.Copy(io.MultiWriter(out, h), in)
	if err = errors.Join(err, out.Sync(), out.Close()); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	digest := hex.EncodeToString(h.Sum(nil))
	if size != want.Size || digest != want.SHA256 {
		return fmt.Errorf("备份资产 %s 校验失败：%s", kind, path)
	}
	if content := assetContentDigest(kind, path); content != "" && digest != content {
		return fmt.Errorf("备份资产 %s 内容与内容寻址名称不符：%s", kind, path)
	}
	return nil
}

type installedAsset struct {
	kind   string
	target string
	staged string
	old    string
	hadOld bool
}

// assetInstallFailure distinguishes "the staged tree could not be installed"
// from "the install failed and could not be rolled back", so the crash marker is
// only cleared when the live trees are known to be back in their old state.
type assetInstallFailure struct {
	cause       error
	rollbackErr error
}

func (e *assetInstallFailure) Error() string {
	if e.rollbackErr == nil {
		return e.cause.Error()
	}
	return fmt.Sprintf("%v；回滚失败：%v", e.cause, e.rollbackErr)
}

func (e *assetInstallFailure) Unwrap() []error {
	if e.rollbackErr == nil {
		return []error{e.cause}
	}
	return []error{e.cause, e.rollbackErr}
}

// installBackupAssets swaps each verified staged tree into place. beforeSwap,
// when non-nil, runs after every stale rollback directory has been removed and
// after the previous trees have been identified, but before the first rename: it
// is where Restore writes the crash marker. The previous trees stay parked as
// ".restore.old" siblings, so rollback can copy them back; commit removes them.
func installBackupAssets(cfg Config, stageDir string, beforeSwap func([]installedAsset) error) (rollback func() error, commit func() error, err error) {
	hubDir := filepath.Join(cfg.DataDir, "hub")
	if err := os.MkdirAll(hubDir, 0700); err != nil {
		return nil, nil, err
	}
	planned, err := planBackupAssetInstalls(cfg, stageDir)
	if err != nil {
		return nil, nil, err
	}
	var installed []installedAsset
	rollback = func() error {
		var errs []error
		for i := len(installed) - 1; i >= 0; i-- {
			item := installed[i]
			if rmErr := os.RemoveAll(item.target); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
				errs = append(errs, rmErr)
				continue
			}
			if item.hadOld {
				// Copy instead of rename so the parked tree survives an interrupted
				// rollback; the marker still names it and recovery can retry.
				if copyErr := copyRestoreTree(item.old, item.target); copyErr != nil {
					errs = append(errs, copyErr)
				}
			}
		}
		return errors.Join(errs...)
	}
	commit = func() error {
		var errs []error
		for _, item := range installed {
			if item.hadOld {
				if rmErr := os.RemoveAll(item.old); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
					errs = append(errs, rmErr)
				}
			}
		}
		return errors.Join(errs...)
	}
	if beforeSwap != nil {
		if markerErr := beforeSwap(planned); markerErr != nil {
			return nil, nil, markerErr
		}
	}
	for _, item := range planned {
		if applyErr := applyBackupAssetInstall(item); applyErr != nil {
			if rollbackErr := rollback(); rollbackErr != nil {
				return nil, nil, &assetInstallFailure{cause: applyErr, rollbackErr: rollbackErr}
			}
			return nil, nil, &assetInstallFailure{cause: applyErr}
		}
		installed = append(installed, item)
	}
	return rollback, commit, nil
}

// planBackupAssetInstalls identifies the live trees that will be replaced and
// clears stale ".restore.old" siblings. It runs before the crash marker is
// written, so a marker can never point at an unrelated leftover directory.
func planBackupAssetInstalls(cfg Config, stageDir string) ([]installedAsset, error) {
	var planned []installedAsset
	for _, kind := range backupAssetKinds() {
		staged := filepath.Join(stageDir, "assets", kind)
		if _, err := os.Lstat(staged); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, err
		}
		target := assetTargetDir(kind, cfg.DataDir)
		item := installedAsset{kind: kind, target: target, staged: staged, old: target + ".restore.old"}
		if err := os.RemoveAll(item.old); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if _, err := os.Lstat(target); err == nil {
			item.hadOld = true
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		planned = append(planned, item)
	}
	return planned, nil
}

func applyBackupAssetInstall(item installedAsset) error {
	if item.hadOld {
		if err := os.Rename(item.target, item.old); err != nil {
			return err
		}
	}
	if err := os.Rename(item.staged, item.target); err != nil {
		if item.hadOld {
			_ = os.Rename(item.old, item.target)
		}
		return err
	}
	return nil
}

// restoreBackupAssets verifies both backup asset trees, stages them, and swaps
// them in. A legacy backup without the siblings leaves the destination trees
// untouched. beforeSwap is forwarded to installBackupAssets so Restore can write
// its crash marker after the previous trees have been identified but before any
// rename. Callers must call rollback on any later restore failure and commit
// after the database is installed.
func restoreBackupAssets(ctx context.Context, cfg Config, stageDir string, beforeSwap func([]installedAsset) error) (rollback func() error, commit func() error, err error) {
	noop := func() error { return nil }
	for _, kind := range backupAssetKinds() {
		backupPath := cfg.RestorePath + backupAssetSuffix(kind)
		info, statErr := os.Lstat(backupPath)
		if errors.Is(statErr, fs.ErrNotExist) {
			continue
		}
		if statErr != nil {
			return nil, nil, statErr
		}
		if !info.IsDir() || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return nil, nil, fmt.Errorf("备份资产目录不是普通目录，拒绝：%s", backupPath)
		}
		if err := refuseBackupInsideTarget(kind, backupPath, cfg.DataDir); err != nil {
			return nil, nil, err
		}
		backupRoot, err := openCheckedRoot(backupPath)
		if err != nil {
			return nil, nil, err
		}
		err = stageAssetTree(ctx, kind, backupRoot, stageDir)
		closeErr := backupRoot.Close()
		if err = errors.Join(err, closeErr); err != nil {
			return nil, nil, fmt.Errorf("恢复资产 %s：%w", kind, err)
		}
	}
	rollback, commit, err = installBackupAssets(cfg, stageDir, beforeSwap)
	if err != nil {
		return nil, nil, err
	}
	if rollback == nil {
		rollback = noop
	}
	if commit == nil {
		commit = noop
	}
	return rollback, commit, nil
}

// refuseBackupInsideTarget rejects a backup tree that lies inside the
// destination tree restore would replace. Renaming the destination would then
// move or delete the backup that is still being read.
func refuseBackupInsideTarget(kind, backupPath, dataDir string) error {
	backup, err := resolveExisting(backupPath)
	if err != nil {
		return err
	}
	target, err := resolveExisting(assetTargetDir(kind, dataDir))
	if err != nil {
		return err
	}
	if sameOrWithin(backup, target) || sameOrWithin(target, backup) {
		return errors.New("恢复备份资产不能与目标资产目录重叠")
	}
	return nil
}
