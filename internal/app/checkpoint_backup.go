package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"

	"agentrepo/internal/agentstate"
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

func copyVerifiedObject(src, dest, digest string, size int64) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	dir := filepath.Dir(dest)
	if err := os.MkdirAll(dir, 0700); err != nil {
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
	return os.Rename(out.Name(), dest)
}

func backupCheckpointBundle(ctx context.Context, st *sqlite.Store, cfg Config) error {
	if same, err := os.Stat(cfg.BackupPath); err == nil {
		s, e := os.Stat(databasePath(cfg.DataDir))
		if e != nil {
			return e
		}
		if os.SameFile(s, same) {
			return errors.New("备份不能覆盖当前数据库")
		}
	}
	dir := filepath.Dir(cfg.BackupPath)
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
	if err = copySnapshotObjects(ctx, db, contentfs.ObjectsDir(cfg.DataDir), cfg.BackupPath+".objects", nil); err != nil {
		return err
	}
	return os.Rename(db, cfg.BackupPath)
}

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
