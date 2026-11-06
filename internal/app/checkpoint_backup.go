package app

import (
	"context"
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

	"agentrepo/internal/agentstate"
	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/contentfs"
	"agentrepo/internal/storage/sqlite"
)

// Enumerate objects from the frozen database, since the live Hub can continue
// accepting uploads after VACUUM INTO finishes.
var errInvalidBackupObject = errors.New("对象长度或 SHA-256 不符")

func copySnapshotObjects(ctx context.Context, dbPath, source, target string, missing map[string]bool) error {
	st, err := sqlite.OpenReadOnly(dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	objects, err := st.ListBlobObjects(ctx)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(target, 0700); err != nil {
		return err
	}
	if err := checkRealDir(target); err != nil {
		return err
	}
	for _, o := range objects {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !lineage.ValidHash(o.SHA256) {
			return errors.New("备份包含无效对象摘要")
		}
		name := filepath.Join(o.SHA256[:2], o.SHA256)
		if err := copyVerifiedObject(filepath.Join(source, name), filepath.Join(target, name), o.SHA256, o.Size); err != nil {
			if missing != nil && (errors.Is(err, os.ErrNotExist) || errors.Is(err, errInvalidBackupObject)) {
				valid, verifyErr := agentstate.HashFile(filepath.Join(target, name))
				if verifyErr == nil && valid == o.SHA256 {
					continue
				}
				missing[o.SHA256] = true
				continue
			}
			return fmt.Errorf("备份对象 %s: %w", o.SHA256, err)
		}
	}
	return nil
}

// copyVerifiedObject writes one content object to dest. An existing regular
// file at dest with the right length and digest is reused and left in place.
// A symlink, junction, or other special file at dest or in its shard
// directory is refused, so the copy can never write through an alias. Replace
// swaps the directory entry, so a hard link at dest keeps its other name and
// its contents. A hard link to the source object is refused explicitly.
func copyVerifiedObject(src, dest, digest string, size int64) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	dir := filepath.Dir(dest)
	if err := ensureRealDir(dir); err != nil {
		return err
	}
	if info, err := os.Lstat(dest); err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("对象目标不是普通文件，拒绝：%s", dest)
		}
		if srcInfo, err := in.Stat(); err == nil && os.SameFile(info, srcInfo) {
			return fmt.Errorf("对象目标是源对象的硬链接，拒绝：%s", dest)
		}
		if valid, err := agentstate.HashFile(dest); err == nil && valid == digest {
			return nil
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	out, err := os.CreateTemp(dir, ".object-")
	if err != nil {
		return err
	}
	defer os.Remove(out.Name())
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), in)
	if err = errors.Join(err, out.Sync(), out.Close()); err != nil {
		return err
	}
	if n != size || hex.EncodeToString(h.Sum(nil)) != digest {
		return errInvalidBackupObject
	}
	return atomicfile.Replace(out.Name(), dest)
}

// checkRealDir fails unless dir is an existing directory, not a link or junction.
func checkRealDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return fmt.Errorf("对象目录不是普通目录，拒绝：%s", dir)
	}
	return nil
}

// ensureRealDir creates dir if it is missing, then applies checkRealDir. Its
// parent must already exist.
func ensureRealDir(dir string) error {
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return checkRealDir(dir)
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
	return refuseSourceDirOverlap(objects, layout)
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

// syncDir flushes a directory entry so a completed rename survives power loss.
// Windows cannot open a directory for fsync, so this is a no-op there.
func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// backupCheckpointBundle builds the snapshot in a private stage directory
// beside the output, copies every referenced content object (CAS) into the
// output's objects directory, and only then publishes the database. Any
// failure or cancellation before the publish leaves the previous backup and
// its objects untouched.
func backupCheckpointBundle(ctx context.Context, st *sqlite.Store, cfg Config) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := checkBackupOutput(cfg); err != nil {
		return err
	}
	out := cfg.BackupPath
	dir := filepath.Dir(out)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(dir, ".agentrepo-backup-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	db := filepath.Join(stage, "snapshot.db")
	if err = st.BackupTo(ctx, db); err != nil {
		return err
	}
	if err = copySnapshotObjects(ctx, db, contentfs.ObjectsDir(cfg.DataDir), out+".objects", nil); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	// The output path may have changed while objects were copied.
	if err = checkBackupOutput(cfg); err != nil {
		return err
	}
	if err = atomicfile.Replace(db, out); err != nil {
		return fmt.Errorf("无法发布备份数据库（旧备份保持不变）：%w", err)
	}
	// The rename already happened. A sync failure here means the new database
	// is in place but its directory entry is not confirmed durable. The old
	// backup has been replaced, so this error must not claim otherwise.
	if err = syncPublished(dir); err != nil {
		return fmt.Errorf("新备份已发布到 %s，旧备份已被替换，但目录持久性未确认：%w", out, err)
	}
	return nil
}

// syncPublished is a variable so tests can inject a directory sync failure.
var syncPublished = syncDir

// Mark the staged database before installation. A crash during restore can
// never expose pre-disaster Git attestations in the replacement database.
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
	report, err := sqlite.RestoreAndVerify(ctx, db, cfg.DataDir)
	for hash := range missing {
		report.UnavailableObjects = append(report.UnavailableObjects, hash)
	}
	sort.Strings(report.UnavailableObjects)
	return report, err
}
