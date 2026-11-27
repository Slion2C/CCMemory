package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"time"

	"agentrepo/internal/platform/atomicfile"
)

// Restore is a multi-step, crash-prone operation: asset trees are swapped in
// before the SQLite database, which is the commit point. This file records that
// transaction in hub/.restore-pending.json so a Hub or verify process that
// starts after a crash can either finish the rollback idempotently or refuse to
// open a data directory whose state it cannot prove. A normal startup has no
// marker and therefore performs no filesystem writes here.
const (
	restorePendingFormatVersion = 1
	restorePendingFileName      = ".restore-pending.json"

	restorePhaseAssets = "swapping_assets"
	restorePhaseDB     = "swapping_db"
)

// restorePending is the on-disk crash marker. RollbackDirs maps an asset kind to
// the path that holds its previous tree; an empty value means the kind had no
// previous tree, so rollback only removes the newly installed one. DBBackupPath
// is empty when the data directory had no database before the restore.
type restorePending struct {
	Version      int               `json:"version"`
	Phase        string            `json:"phase"`
	BackupPath   string            `json:"backupPath"`
	RollbackDirs map[string]string `json:"rollbackDirs"`
	DBBackupPath string            `json:"dbBackupPath"`
	CreatedAt    time.Time         `json:"createdAt"`
}

func restorePendingPath(dataDir string) string {
	return filepath.Join(dataDir, "hub", restorePendingFileName)
}

// databaseRestoreBackupPath is where Restore parks the live database (and its
// sidecars under derived names) while the new snapshot is installed.
func databaseRestoreBackupPath(dataDir string) string {
	return databasePath(dataDir) + ".restore-backup"
}

// writeRestorePending atomically replaces the marker. A crash can therefore
// only leave the previous marker or the new one, never a half-written document.
func writeRestorePending(dataDir string, marker restorePending) error {
	dir := filepath.Join(dataDir, "hub")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("无法创建恢复标记目录：%w", err)
	}
	body, err := json.MarshalIndent(marker, "", "  ")
	if err != nil {
		return err
	}
	body = append(body, '\n')
	return atomicfile.Write(restorePendingPath(dataDir), body)
}

func clearRestorePending(dataDir string) error {
	err := os.Remove(restorePendingPath(dataDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// recoverPendingRestore is called after the data-directory lock is taken and
// before SQLite is opened. With no marker it is a pure read. A complete marker
// rolls the data directory back to its pre-restore state and clears the marker;
// a marker that cannot be proven complete is an error, so the caller refuses to
// start on inconsistent data.
func recoverPendingRestore(dataDir string) error {
	marker, ok, err := readRestorePending(dataDir)
	if err != nil {
		return fmt.Errorf("检测到 Hub 恢复事务标记 %s，但标记无效：%w\n请检查数据目录或删除该标记后重试；若无法确认状态，请从备份重新执行 restore；修复前拒绝启动，以免对外提供不一致数据", restorePendingPath(dataDir), err)
	}
	if !ok {
		return nil
	}
	if err := rollbackPendingRestore(dataDir, marker); err != nil {
		return fmt.Errorf("检测到未完成的 Hub 恢复事务（阶段 %s），自动回滚失败：%w\n请检查 %s 与 %s 后手动恢复；修复前拒绝启动，以免对外提供不一致数据", marker.Phase, err, dataDir, restorePendingPath(dataDir))
	}
	return nil
}

func readRestorePending(dataDir string) (restorePending, bool, error) {
	body, err := os.ReadFile(restorePendingPath(dataDir))
	if errors.Is(err, fs.ErrNotExist) {
		return restorePending{}, false, nil
	}
	if err != nil {
		return restorePending{}, false, err
	}
	var marker restorePending
	if err := json.Unmarshal(body, &marker); err != nil {
		return restorePending{}, false, fmt.Errorf("无法解析恢复标记：%w", err)
	}
	if err := validateRestorePending(dataDir, marker); err != nil {
		return restorePending{}, false, err
	}
	return marker, true, nil
}

// validateRestorePending proves the marker describes the only paths this
// process writes. Anything else is treated as incomplete/corrupt, never as an
// instruction to rename or delete an arbitrary directory.
func validateRestorePending(dataDir string, marker restorePending) error {
	if marker.Version != restorePendingFormatVersion {
		return fmt.Errorf("恢复标记版本不支持：%d", marker.Version)
	}
	switch marker.Phase {
	case restorePhaseAssets, restorePhaseDB:
	default:
		return fmt.Errorf("恢复标记阶段未知：%q", marker.Phase)
	}
	if marker.BackupPath == "" {
		return errors.New("恢复标记缺少备份路径")
	}
	known := map[string]bool{}
	for _, kind := range backupAssetKinds() {
		known[kind] = true
	}
	for kind, old := range marker.RollbackDirs {
		if !known[kind] {
			return fmt.Errorf("恢复标记含未知资产类型：%q", kind)
		}
		if old == "" {
			continue
		}
		expected := assetTargetDir(kind, dataDir) + ".restore.old"
		if !samePath(old, expected) {
			return fmt.Errorf("恢复标记的资产回滚路径不在预期位置：%s", old)
		}
	}
	if marker.DBBackupPath != "" {
		if expected := databaseRestoreBackupPath(dataDir); !samePath(marker.DBBackupPath, expected) {
			return fmt.Errorf("恢复标记的数据库回滚路径不在预期位置：%s", marker.DBBackupPath)
		}
	}
	return nil
}

// rollbackPendingRestore restores the old database and asset trees, clears the
// marker (the point at which the rollback is committed), and then removes the
// parked copies. Every restore step is copy-based, so an interrupted recovery
// can run again: the parked copies survive until the marker is gone.
func rollbackPendingRestore(dataDir string, marker restorePending) error {
	if marker.Phase == restorePhaseDB {
		if err := rollbackPendingDatabase(dataDir, marker); err != nil {
			return fmt.Errorf("回滚数据库：%w", err)
		}
	}
	if err := rollbackPendingAssets(dataDir, marker); err != nil {
		return fmt.Errorf("回滚资产：%w", err)
	}
	if err := clearRestorePending(dataDir); err != nil {
		return fmt.Errorf("清除恢复标记：%w", err)
	}
	discardRestoreParkedCopies(dataDir, marker)
	return nil
}

// discardRestoreParkedCopies removes the old trees and database copy after the
// rollback is committed. Failure only leaks files that the next restore
// removes before parking new state; it can never make live data inconsistent.
func discardRestoreParkedCopies(dataDir string, marker restorePending) {
	if err := discardDatabaseBackup(marker.DBBackupPath); err != nil {
		log.Printf("警告：旧数据库恢复备份清理失败：%v", err)
	}
	for kind, old := range marker.RollbackDirs {
		if old == "" {
			continue
		}
		if err := os.RemoveAll(old); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Printf("警告：旧资产恢复备份清理失败（%s）：%v", kind, err)
		}
	}
}

func rollbackPendingAssets(dataDir string, marker restorePending) error {
	for _, kind := range backupAssetKinds() {
		old, installed := marker.RollbackDirs[kind]
		if !installed {
			continue
		}
		target := assetTargetDir(kind, dataDir)
		if old == "" {
			if err := os.RemoveAll(target); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("移除新资产目录 %s：%w", target, err)
			}
			continue
		}
		info, err := os.Lstat(old)
		if errors.Is(err, fs.ErrNotExist) {
			// The swap for this kind had not happened before the crash (or an
			// interrupted rollback already renamed it back): the live tree is
			// still the old one. Require it to exist so a lost tree stays
			// fail-closed instead of being mistaken for a completed rollback.
			if _, statErr := os.Lstat(target); statErr != nil {
				return fmt.Errorf("旧资产目录和当前资产目录都不存在：%s", old)
			}
			continue
		}
		if err != nil {
			return fmt.Errorf("旧资产目录不可用 %s：%w", old, err)
		}
		if !info.IsDir() || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return fmt.Errorf("旧资产目录不是普通目录，拒绝：%s", old)
		}
		if err := os.RemoveAll(target); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("移除新资产目录 %s：%w", target, err)
		}
		if err := copyRestoreTree(old, target); err != nil {
			return fmt.Errorf("恢复旧资产目录 %s：%w", old, err)
		}
	}
	return nil
}

// rollbackPendingDatabase restores the database recorded by the marker. An empty
// path means the data directory had no database before the restore, so rollback
// removes whatever the interrupted restore installed.
func rollbackPendingDatabase(dataDir string, marker restorePending) error {
	if marker.DBBackupPath == "" {
		for _, path := range []string{databasePath(dataDir), databasePath(dataDir) + "-wal", databasePath(dataDir) + "-shm"} {
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
		return nil
	}
	return restoreDatabaseFromBackup(dataDir, marker.DBBackupPath)
}

// restoreDatabaseFromBackup copies the parked database back over the live path.
// Parking moves sidecars before the main file, so a crash can leave either a
// complete parked database, only parked sidecars, or an untouched live database;
// all three states are handled and re-runnable.
func restoreDatabaseFromBackup(dataDir, backup string) error {
	target := databasePath(dataDir)
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(backup)
	if errors.Is(err, fs.ErrNotExist) {
		if _, statErr := os.Lstat(target); statErr != nil {
			return fmt.Errorf("恢复标记记录的数据库快照缺失：%s", backup)
		}
		// Parking had not moved the main file yet; put back any parked sidecars.
		return restoreDatabaseSidecars(target, backup)
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("恢复标记记录的数据库快照不是普通文件，拒绝：%s", backup)
	}
	if err := copyRestoreFile(backup, target); err != nil {
		return err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Remove(target + suffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if _, err := os.Lstat(backup + suffix); err == nil {
			if err := copyRestoreFile(backup+suffix, target+suffix); err != nil {
				return err
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func restoreDatabaseSidecars(target, backup string) error {
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Lstat(backup + suffix); err == nil {
			if err := copyRestoreFile(backup+suffix, target+suffix); err != nil {
				return err
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// parkDatabaseForRestore moves the live database and its sidecars aside. It
// returns the parked path, or "" when there was no database. Sidecars move
// first so a crash at any point is recoverable from the marker.
func parkDatabaseForRestore(dataDir string) (string, error) {
	target := databasePath(dataDir)
	backup := databaseRestoreBackupPath(dataDir)
	for _, path := range []string{backup, backup + "-wal", backup + "-shm"} {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
	}
	info, err := os.Lstat(target)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("数据库路径不是普通文件，拒绝恢复：%s", target)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return "", err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Lstat(target + suffix); err == nil {
			if err := os.Rename(target+suffix, backup+suffix); err != nil {
				return "", err
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
	}
	if err := os.Rename(target, backup); err != nil {
		return "", err
	}
	return backup, nil
}

func discardDatabaseBackup(backup string) error {
	if backup == "" {
		return nil
	}
	var errs []error
	for _, path := range []string{backup, backup + "-wal", backup + "-shm"} {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// copyRestoreFile installs src at dst through a sibling temporary file, so a
// reader sees the old file or the complete new one.
func copyRestoreFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".restore-copy-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, copyErr := io.Copy(tmp, in)
	err = errors.Join(copyErr, tmp.Sync(), tmp.Close())
	if err != nil {
		_ = os.Remove(name)
		return err
	}
	return atomicfile.Replace(name, dst)
}

// copyRestoreTree copies a parked asset tree back into place. The source is
// never modified, so an interrupted recovery can simply be retried.
func copyRestoreTree(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return fmt.Errorf("源目录不是普通目录，拒绝：%s", src)
	}
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return err
	}
	return filepath.WalkDir(src, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		target := filepath.Join(dst, rel)
		if entry.IsDir() {
			if entry.Type()&fs.ModeSymlink != 0 {
				return fmt.Errorf("资产目录含符号链接，拒绝：%s", path)
			}
			return os.MkdirAll(target, 0o700)
		}
		if entry.Type()&fs.ModeSymlink != 0 || !entry.Type().IsRegular() {
			return fmt.Errorf("资产目录含非普通文件，拒绝：%s", path)
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			_ = in.Close()
			return err
		}
		_, copyErr := io.Copy(out, in)
		err = errors.Join(copyErr, in.Close(), out.Sync(), out.Close())
		return err
	})
}

// samePath compares two paths, case-insensitively on Windows.
func samePath(a, b string) bool {
	return sameOrWithin(a, b) && sameOrWithin(b, a)
}
