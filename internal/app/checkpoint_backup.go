package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/contentfs"
	"agentrepo/internal/storage/sqlite"
)

// Enumerate objects from the frozen database, since the live Hub can continue
// accepting uploads after VACUUM INTO finishes.
var errInvalidBackupObject = errors.New("对象长度或 SHA-256 不符")

// openCheckedRoot pins an already checked directory. Operations use its
// handle even when a parent is renamed or replaced with a link. Initial
// acquisition still assumes ancestors are not maliciously moved before the
// handle is acquired; os.Root also does not protect against bind mounts.
func openCheckedRoot(path string) (*os.Root, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return nil, fmt.Errorf("对象目录不是普通目录，拒绝：%s", path)
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	actual, err := root.Stat(".")
	if err != nil || !os.SameFile(info, actual) {
		root.Close()
		return nil, fmt.Errorf("备份目录在打开时发生变化：%s", path)
	}
	return root, nil
}

// openBackupChild rejects aliases and pins a single child directory. Checking
// its identity after OpenRoot closes the Lstat/OpenRoot replacement window:
// a link inserted after Lstat either escapes Root or opens a different inode.
func openBackupChild(parent *os.Root, name string) (*os.Root, error) {
	if err := parent.Mkdir(name, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return nil, fmt.Errorf("对象目录不是普通目录，拒绝：%s", name)
	}
	root, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	actual, err := root.Stat(".")
	if err != nil || !os.SameFile(info, actual) {
		root.Close()
		return nil, fmt.Errorf("备份目录在打开时发生变化：%s", name)
	}
	return root, nil
}

func copySnapshotObjects(ctx context.Context, dbPath, source, target string, missing map[string]bool) error {
	if err := os.MkdirAll(target, 0700); err != nil {
		return err
	}
	root, err := openCheckedRoot(target)
	if err != nil {
		return err
	}
	defer root.Close()
	return copySnapshotObjectsRoot(ctx, dbPath, source, root, missing, nil)
}

func copySnapshotObjectsRoot(ctx context.Context, dbPath, source string, target *os.Root, missing map[string]bool, copied map[string]os.FileInfo) error {
	st, err := sqlite.OpenReadOnly(dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	objects, err := st.ListBlobObjects(ctx)
	if err != nil {
		return err
	}
	for _, o := range objects {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !lineage.ValidHash(o.SHA256) {
			return errors.New("备份包含无效对象摘要")
		}
		shard, err := openBackupChild(target, o.SHA256[:2])
		if err != nil {
			return err
		}
		err = copyVerifiedObject(filepath.Join(source, o.SHA256[:2], o.SHA256), shard, o.SHA256, o.Size)
		if err != nil && missing != nil && (errors.Is(err, os.ErrNotExist) || errors.Is(err, errInvalidBackupObject)) {
			if !validBackupObject(shard, o.SHA256, o.Size) {
				missing[o.SHA256] = true
			}
			err = nil
		}
		// Save inode identities, not object bytes. Publication can recheck
		// every referenced entry after the potentially long database copy.
		if err == nil && copied != nil {
			for _, entry := range []string{".", o.SHA256} {
				info, statErr := shard.Lstat(entry)
				if statErr != nil {
					err = statErr
					break
				}
				name := o.SHA256[:2]
				if entry != "." {
					name = filepath.Join(name, entry)
				}
				copied[name] = info
			}
		}
		closeErr := shard.Close()
		if err = errors.Join(err, closeErr); err != nil {
			return fmt.Errorf("备份对象 %s: %w", o.SHA256, err)
		}
	}
	return syncBackupRoot(target)
}

// validBackupObject hashes through a pinned shard; file bodies are streamed.
func validBackupObject(root *os.Root, digest string, size int64) bool {
	info, err := root.Lstat(digest)
	if err != nil || !info.Mode().IsRegular() || info.Size() != size {
		return false
	}
	in, err := root.Open(digest)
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

// copyVerifiedObject merges immutable objects before publishing the database.
// Concurrent backups may publish either database generation: both generations'
// objects remain present. Existing valid objects are never replaced. Rename
// swaps the entry, so an existing hard link cannot modify its other name.
func copyVerifiedObject(src string, target *os.Root, digest string, size int64) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if info, err := target.Lstat(digest); err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("对象目标不是普通文件，拒绝：%s", digest)
		}
		if srcInfo, err := in.Stat(); err == nil && os.SameFile(info, srcInfo) {
			return fmt.Errorf("对象目标是源对象的硬链接，拒绝：%s", digest)
		}
		if validBackupObject(target, digest, size) {
			return nil
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	out, name, err := createBackupTemp(target)
	if err != nil {
		return err
	}
	defer target.Remove(name)
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), in)
	if err = errors.Join(err, out.Sync(), out.Close()); err != nil {
		return err
	}
	if n != size || hex.EncodeToString(h.Sum(nil)) != digest {
		return errInvalidBackupObject
	}
	// Install new CAS entries without replacing a peer's freshly installed
	// immutable inode. Two sources copying the same hash converge on one file.
	// Filesystems without hard-link support fall back to anchored rename; an
	// overlapping replacement can then conservatively fail the publish-time
	// identity check, while leaving the previous database intact.
	if linkErr := target.Link(name, digest); linkErr != nil {
		if !validBackupObject(target, digest, size) {
			info, statErr := target.Lstat(digest)
			if statErr == nil && !info.Mode().IsRegular() {
				return fmt.Errorf("对象目标不是普通文件，拒绝：%s", digest)
			}
			if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
				return statErr
			}
			if err := replaceBackupFile(target, name, digest); err != nil {
				return errors.Join(linkErr, err)
			}
		}
	}
	return syncBackupRoot(target)
}

func createBackupTemp(root *os.Root) (*os.File, string, error) {
	for i := 0; i < 10; i++ {
		name := ".agentrepo-backup-" + rand.Text()
		f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		return f, name, err
	}
	return nil, "", errors.New("无法创建唯一备份临时文件")
}

// Like atomicfile.Replace, retain the Windows sharing-violation retry policy,
// but keep both sides of every rename anchored to the directory handle.
func replaceBackupFile(root *os.Root, temp, dest string) error {
	attempts := 3
	if runtime.GOOS == "windows" {
		attempts = 20
	}
	var err error
	for attempt := 0; attempt < attempts; attempt++ {
		if err = root.Rename(temp, dest); err == nil {
			return nil
		}
		if attempt+1 < attempts {
			time.Sleep(time.Duration(10*(attempt+1)) * time.Millisecond)
		}
	}
	return err
}

func syncBackupRoot(root *os.Root) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := root.Open(".")
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// checkBackupOutput refuses an output location that could overwrite, or be
// overwritten through, the source database or content store. It checks the
// final database path and the sibling objects directory, not the staging path.
func checkBackupOutput(cfg Config) error {
	out, err := filepath.Abs(cfg.BackupPath)
	if err != nil {
		return err
	}
	source := databasePath(cfg.DataDir)
	srcInfo, err := os.Stat(source)
	if err != nil {
		return err
	}
	if info, err := os.Lstat(out); err == nil {
		if !info.Mode().IsRegular() {
			return errors.New("备份路径必须是普通文件，拒绝符号链接、连接点或特殊文件")
		}
		if os.SameFile(info, srcInfo) {
			return errors.New("备份不能覆盖当前数据库（含硬链接别名）")
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("无法检查备份路径：%w", err)
	}
	layout, err := sourceLayoutOf(cfg.DataDir)
	if err != nil {
		return err
	}
	if err := refuseSourceFileOverlap(out, layout); err != nil {
		return err
	}
	objects := out + ".objects"
	if info, err := os.Lstat(objects); err == nil {
		if !info.IsDir() || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return errors.New("备份对象目录必须是普通目录，拒绝符号链接或连接点")
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("无法检查备份对象目录：%w", err)
	}
	if err := refuseSourceDirOverlap(objects, layout); err != nil {
		return err
	}
	return checkBackupAssetOutput(out, cfg)
}

// checkBackupAssetOutput refuses an output whose summary or prompt-attachment
// siblings would overlap the live source trees. Overlap in either direction is
// unsafe: the backup walker would recurse into its own output, or a restore
// would replace a tree that still holds the backup it is reading.
func checkBackupAssetOutput(out string, cfg Config) error {
	for _, kind := range backupAssetKinds() {
		target, err := resolveExisting(out + backupAssetSuffix(kind))
		if err != nil {
			return fmt.Errorf("无法解析备份资产目录：%w", err)
		}
		source, err := resolveExisting(assetSourceDir(kind, cfg.DataDir))
		if err != nil {
			return fmt.Errorf("无法解析源资产目录：%w", err)
		}
		if sameOrWithin(target, source) || sameOrWithin(source, target) {
			return fmt.Errorf("备份资产目录与源资产目录重叠，拒绝：%s", kind)
		}
	}
	return nil
}

// sourceLayout holds the live source paths a backup must not overwrite or
// write into. Real paths resolve links, and raw paths feed identity checks.
type sourceLayout struct {
	dataRaw, casRaw   string
	dataReal, casReal string
	dbFilesRaw        []string // database and SQLite sidecars
	dbFilesReal       []string
}

func sourceLayoutOf(dataDir string) (sourceLayout, error) {
	l := sourceLayout{dataRaw: dataDir, casRaw: contentfs.ObjectsDir(dataDir)}
	var err error
	if l.dataReal, err = resolveExisting(dataDir); err != nil {
		return l, err
	}
	if l.casReal, err = resolveExisting(l.casRaw); err != nil {
		return l, err
	}
	db := databasePath(dataDir)
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		raw := db + suffix
		real, err := resolveExisting(raw)
		if err != nil {
			return l, err
		}
		l.dbFilesRaw = append(l.dbFilesRaw, raw)
		l.dbFilesReal = append(l.dbFilesReal, real)
	}
	return l, nil
}

// refuseSourceFileOverlap rejects an output database file that is the source
// database or a SQLite sidecar, by real path or by file identity (hard link),
// or that lies inside the source content store. Other paths in the data
// directory, such as data/backups, are allowed.
func refuseSourceFileOverlap(p string, l sourceLayout) error {
	real, err := resolveExisting(p)
	if err != nil {
		return fmt.Errorf("无法解析备份路径 %s：%w", p, err)
	}
	for _, f := range l.dbFilesReal {
		if sameOrWithin(real, f) {
			return errors.New("备份路径不能覆盖源数据库或其 SQLite 辅助文件")
		}
	}
	if sameOrWithin(real, l.casReal) || sameFileAncestor(p, l.casRaw) {
		return errors.New("备份路径位于源内容存储中，拒绝")
	}
	if pi, err := os.Stat(p); err == nil {
		for _, f := range l.dbFilesRaw {
			if fi, err := os.Stat(f); err == nil && os.SameFile(pi, fi) {
				return errors.New("备份路径与源数据库或其辅助文件为同一文件（含硬链接），拒绝")
			}
		}
	}
	return nil
}

// refuseSourceDirOverlap rejects an objects directory that is inside the source
// content store, or that would cover the data directory (equal to it or an
// ancestor of it). Everything else under the data directory is allowed.
func refuseSourceDirOverlap(p string, l sourceLayout) error {
	real, err := resolveExisting(p)
	if err != nil {
		return fmt.Errorf("无法解析备份对象目录 %s：%w", p, err)
	}
	if sameOrWithin(real, l.casReal) || sameFileAncestor(p, l.casRaw) {
		return errors.New("备份对象目录位于源内容存储中，拒绝")
	}
	if sameOrWithin(l.dataReal, real) {
		return errors.New("备份对象目录会覆盖或包含源数据目录，拒绝")
	}
	if pi, err := os.Stat(p); err == nil {
		if di, err := os.Stat(l.dataRaw); err == nil && os.SameFile(pi, di) {
			return errors.New("备份对象目录指向源数据目录（含连接点别名），拒绝")
		}
	}
	return nil
}

// sameFileAncestor reports whether p, or one of its existing ancestors, is the
// same file as tree. Stat follows links, so a junction into tree is detected.
func sameFileAncestor(p, tree string) bool {
	ti, err := os.Stat(tree)
	if err != nil {
		return false
	}
	for q := filepath.Clean(p); ; {
		if qi, err := os.Stat(q); err == nil && os.SameFile(qi, ti) {
			return true
		}
		next := filepath.Dir(q)
		if next == q {
			return false
		}
		q = next
	}
}

// resolveExisting returns the real path of p. Links are resolved in the
// nearest existing ancestor and the missing components are appended. A
// dangling link is an error.
func resolveExisting(p string) (string, error) {
	p = filepath.Clean(p)
	var missing []string
	for {
		_, err := os.Lstat(p)
		if err == nil {
			real, err := filepath.EvalSymlinks(p)
			if err != nil {
				return "", err
			}
			for i := len(missing) - 1; i >= 0; i-- {
				real = filepath.Join(real, missing[i])
			}
			return real, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		next := filepath.Dir(p)
		if next == p {
			return "", errors.New("无法解析备份路径根目录")
		}
		missing = append(missing, filepath.Base(p))
		p = next
	}
}

// sameOrWithin reports whether child equals parent or lies inside it. Windows
// compares case-insensitively.
func sameOrWithin(child, parent string) bool {
	if runtime.GOOS == "windows" {
		child, parent = strings.ToLower(child), strings.ToLower(parent)
	}
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

// backupCheckpointBundle merges immutable CAS objects, then atomically publishes
// the database. Concurrent backups to one output may finish in either order;
// neither removes objects referenced by the other or by the previous backup.
// Every destination write after opening parent/objects/shard uses pinned Root
// handles, so a later link/junction replacement cannot redirect those writes.
// A party able to delete/move the pinned directories or mutate valid objects
// can still make the public pathname unavailable; this is not a filesystem
// transaction against an adversarial directory owner.
func backupCheckpointBundle(ctx context.Context, st *sqlite.Store, cfg Config) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := checkBackupOutput(cfg); err != nil {
		return err
	}
	out, err := filepath.Abs(cfg.BackupPath)
	if err != nil {
		return err
	}
	dir := filepath.Dir(out)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	parent, err := openCheckedRoot(dir)
	if err != nil {
		return err
	}
	defer parent.Close()
	if err := checkBackupOutput(cfg); err != nil {
		return err
	}
	objects, err := openBackupChild(parent, filepath.Base(out)+".objects")
	if err != nil {
		return err
	}
	defer objects.Close()
	// SQLite needs a pathname. Stage in the process's private temporary area,
	// then stream into an exclusive file in the pinned output directory. This
	// also works when that directory is on a different volume.
	stage, err := os.MkdirTemp("", "agentrepo-backup-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	db := filepath.Join(stage, "snapshot.db")
	if err = st.BackupTo(ctx, db); err != nil {
		return err
	}
	copied := make(map[string]os.FileInfo)
	if err = copySnapshotObjectsRoot(ctx, db, contentfs.ObjectsDir(cfg.DataDir), objects, nil, copied); err != nil {
		return err
	}
	assets, err := backupAssetTrees(ctx, cfg, parent)
	if err != nil {
		return err
	}
	snapshot, err := os.Open(db)
	if err != nil {
		return err
	}
	defer snapshot.Close()
	staged, name, err := createBackupTemp(parent)
	if err != nil {
		return err
	}
	defer parent.Remove(name)
	_, err = io.Copy(staged, snapshot)
	if err = errors.Join(err, staged.Sync(), staged.Close()); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return publishCheckpointBackup(parent, objects, name, cfg, copied, assets)
}

// Validate that the public objects entry still names the directory populated
// above before installing its database, and that the asset siblings have not
// been detached or replaced. A pinned handle alone prevents escaped writes but
// cannot make a renamed/detached bundle available at the public path.
func publishCheckpointBackup(parent, objects *os.Root, name string, cfg Config, copied map[string]os.FileInfo, assets map[string]os.FileInfo) error {
	if err := checkBackupOutput(cfg); err != nil {
		return err
	}
	parentInfo, err := parent.Stat(".")
	if err != nil {
		return err
	}
	publicParentInfo, err := os.Stat(filepath.Dir(cfg.BackupPath))
	if err != nil {
		return err
	}
	if !os.SameFile(parentInfo, publicParentInfo) {
		return errors.New("备份父目录在发布前发生变化，拒绝发布")
	}
	objectsInfo, err := objects.Stat(".")
	if err != nil {
		return err
	}
	publicObjectsInfo, err := parent.Lstat(filepath.Base(cfg.BackupPath) + ".objects")
	if err != nil {
		return err
	}
	if !publicObjectsInfo.IsDir() || publicObjectsInfo.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || !os.SameFile(objectsInfo, publicObjectsInfo) {
		return errors.New("备份对象目录在发布前发生变化，拒绝发布")
	}
	for entry, expected := range copied {
		actual, err := objects.Lstat(entry)
		if err != nil {
			return fmt.Errorf("备份对象在发布前发生变化：%s: %w", entry, err)
		}
		if !os.SameFile(actual, expected) || actual.Mode() != expected.Mode() || (expected.Mode().IsRegular() && actual.Size() != expected.Size()) {
			return fmt.Errorf("备份对象在发布前发生变化，拒绝发布：%s", entry)
		}
	}
	base := filepath.Base(cfg.BackupPath)
	for kind, expected := range assets {
		actual, err := parent.Lstat(base + backupAssetSuffix(kind))
		if err != nil {
			return fmt.Errorf("备份资产目录在发布前发生变化：%s: %w", kind, err)
		}
		if !actual.IsDir() || actual.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || !os.SameFile(actual, expected) {
			return fmt.Errorf("备份资产目录在发布前发生变化，拒绝发布：%s", kind)
		}
	}
	// This check and rename are not one filesystem transaction. An adversarial
	// directory owner may still remove/replace entries immediately after checking.
	if err := replaceBackupFile(parent, name, filepath.Base(cfg.BackupPath)); err != nil {
		return fmt.Errorf("无法发布备份数据库（旧备份保持不变）：%w", err)
	}
	if err := syncPublished(parent); err != nil {
		return fmt.Errorf("新备份已发布到 %s，旧备份已被替换，但目录持久性未确认：%w", cfg.BackupPath, err)
	}
	return nil
}

// syncPublished is a variable so tests can inject a directory sync failure.
var syncPublished = syncBackupRoot

// restoreDatabase installs the staged snapshot as the live database. It is a
// variable so tests can inject a failure between the asset swap and the database
// swap, which is the crash window the pending-restore marker covers.
var restoreDatabase = sqlite.RestoreAndVerify

func restoreCheckpointBundle(ctx context.Context, cfg Config) (sqlite.BackupReport, error) {
	stage, err := os.MkdirTemp(cfg.DataDir, ".restore-")
	if err != nil {
		return sqlite.BackupReport{}, err
	}
	defer os.RemoveAll(stage)
	db := filepath.Join(stage, "snapshot.db")
	in, err := os.Open(cfg.RestorePath)
	if err != nil {
		return sqlite.BackupReport{}, err
	}
	out, err := os.Create(db)
	if err != nil {
		in.Close()
		return sqlite.BackupReport{}, err
	}
	_, err = io.Copy(out, in)
	if err = errors.Join(err, in.Close(), out.Close()); err != nil {
		return sqlite.BackupReport{}, err
	}
	if _, err = sqlite.VerifyBackup(ctx, db); err != nil {
		return sqlite.BackupReport{}, err
	}
	missing := map[string]bool{}
	if err = copySnapshotObjects(ctx, db, cfg.RestorePath+".objects", contentfs.ObjectsDir(cfg.DataDir), missing); err != nil {
		return sqlite.BackupReport{}, err
	}
	st, err := sqlite.Open(db)
	if err != nil {
		return sqlite.BackupReport{}, err
	}
	svc := lineage.New(st, lineage.Options{})
	err = errors.Join(svc.RequireWorkspaceVerification(ctx, missing), st.Close())
	if err != nil {
		return sqlite.BackupReport{}, err
	}
	// Verify and stage the summary/attachment trees before touching the live
	// data directory. The marker below records the asset swap; the database is
	// the commit point, and a marker left by a crash is rolled back on the next
	// Hub/verify start.
	marker := restorePending{
		Version:    restorePendingFormatVersion,
		Phase:      restorePhaseAssets,
		BackupPath: cfg.RestorePath,
		CreatedAt:  time.Now().UTC(),
	}
	markerWritten := false
	_, assetCommit, err := restoreBackupAssets(ctx, cfg, stage, func(planned []installedAsset) error {
		dirs := make(map[string]string, len(planned))
		for _, item := range planned {
			old := ""
			if item.hadOld {
				old = item.old
			}
			dirs[item.kind] = old
		}
		marker.RollbackDirs = dirs
		if writeErr := writeRestorePending(cfg.DataDir, marker); writeErr != nil {
			return writeErr
		}
		markerWritten = true
		return nil
	})
	if err != nil {
		// installBackupAssets already restored the swapped trees when it can. If
		// that rollback succeeded, the marker is the only remaining trace.
		var failure *assetInstallFailure
		if markerWritten && (!errors.As(err, &failure) || failure.rollbackErr == nil) {
			err = errors.Join(err, clearRestorePending(cfg.DataDir))
		}
		return sqlite.BackupReport{}, err
	}
	// Phase 2: park the live database (and its sidecars), record the path, then
	// install the new snapshot. The on-disk phase stays swapping_assets until the
	// record is written, so a failure before that point only rolls the trees back.
	dbPath := databasePath(cfg.DataDir)
	info, statErr := os.Lstat(dbPath)
	hadDatabase := false
	switch {
	case statErr == nil:
		if !info.Mode().IsRegular() {
			return sqlite.BackupReport{}, errors.Join(
				fmt.Errorf("数据库路径不是普通文件，拒绝恢复：%s", dbPath),
				rollbackPendingRestore(cfg.DataDir, marker))
		}
		hadDatabase = true
	case errors.Is(statErr, fs.ErrNotExist):
	default:
		return sqlite.BackupReport{}, errors.Join(statErr, rollbackPendingRestore(cfg.DataDir, marker))
	}
	markerBeforeDB := marker
	marker.Phase = restorePhaseDB
	marker.DBBackupPath = ""
	if hadDatabase {
		marker.DBBackupPath = databaseRestoreBackupPath(cfg.DataDir)
	}
	if err := writeRestorePending(cfg.DataDir, marker); err != nil {
		return sqlite.BackupReport{}, errors.Join(err, rollbackPendingRestore(cfg.DataDir, markerBeforeDB))
	}
	if _, err := parkDatabaseForRestore(cfg.DataDir); err != nil {
		return sqlite.BackupReport{}, errors.Join(err, rollbackPendingRestore(cfg.DataDir, marker))
	}
	report, dbErr := restoreDatabase(ctx, db, cfg.DataDir)
	if dbErr != nil {
		return report, errors.Join(dbErr, rollbackPendingRestore(cfg.DataDir, marker))
	}
	// Clearing the marker is the commit point. Until it is gone, startup treats
	// the restore as uncommitted and rolls it back.
	if err := clearRestorePending(cfg.DataDir); err != nil {
		return report, fmt.Errorf("新数据库已安装，但无法清除恢复标记；下次启动将回滚本次恢复，请重新执行 restore：%w", err)
	}
	var cleanupErr error
	if commitErr := assetCommit(); commitErr != nil {
		cleanupErr = errors.Join(cleanupErr, fmt.Errorf("数据库恢复成功，但旧资产目录清理失败：%w", commitErr))
	}
	if discardErr := discardDatabaseBackup(marker.DBBackupPath); discardErr != nil {
		cleanupErr = errors.Join(cleanupErr, fmt.Errorf("数据库恢复成功，但旧数据库备份清理失败：%w", discardErr))
	}
	if cleanupErr != nil {
		return report, cleanupErr
	}
	for hash := range missing {
		report.UnavailableObjects = append(report.UnavailableObjects, hash)
	}
	sort.Strings(report.UnavailableObjects)
	return report, err
}
