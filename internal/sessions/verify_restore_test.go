package sessions_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	content "agentrepo/internal/content"
	"agentrepo/internal/storage/contentfs"
	"agentrepo/internal/testsupport"
)

// TestRestoreDrillCopiesDatabaseAndObjects mirrors the documented backup
// procedure: stop the hub, copy the SQLite file and the object tree, then check
// the restored copy. Upload staging directories are not part of a backup.
func TestRestoreDrillCopiesDatabaseAndObjects(t *testing.T) {
	source := t.TempDir()
	svc, err := testsupport.OpenHub(source)
	if err != nil {
		t.Fatal(err)
	}
	caller := content.BlobCaller{Repos: []string{"*"}, Local: true}
	dataOne := []byte("restore-one")
	dataTwo := []byte("restore-two!")
	testsupport.UploadBlob(t, svc.Blobs(), content.BlobSpec{SHA256: testsupport.BlobSHA(dataOne), Size: int64(len(dataOne)), PartSize: 4, Project: "/work/a"}, caller, dataOne)
	testsupport.UploadBlob(t, svc.Blobs(), content.BlobSpec{SHA256: testsupport.BlobSHA(dataTwo), Size: int64(len(dataTwo)), PartSize: 4, Project: "/work/a"}, caller, dataTwo)
	if err := svc.Close(); err != nil {
		t.Fatal(err)
	}

	restored := t.TempDir()
	destination := testsupport.DatabasePath(restored)
	if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		t.Fatal(err)
	}
	copyFileForRestore(t, testsupport.DatabasePath(source), destination)
	// A stopped SQLite database normally checkpoints its WAL away, but copy it
	// if a build leaves one behind so the drill does not depend on that detail.
	if _, err := os.Stat(testsupport.DatabasePath(source) + "-wal"); err == nil {
		copyFileForRestore(t, testsupport.DatabasePath(source)+"-wal", destination+"-wal")
	}
	copyTreeForRestore(t, contentfs.ObjectsDir(source), contentfs.ObjectsDir(restored))

	restoredSvc, err := testsupport.OpenHub(restored)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restoredSvc.Close() })
	report, err := restoredSvc.VerifyContent(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !report.OK || report.Objects != 2 || report.Refs != 2 {
		t.Fatalf("restored report = %+v", report)
	}

	// Damage the restored copy only: one object disappears, one keeps its size
	// but changes content.
	shaOne := testsupport.BlobSHA(dataOne)
	shaTwo := testsupport.BlobSHA(dataTwo)
	if err := os.Remove(testsupport.ObjectPath(restoredSvc.DataDir, shaOne)); err != nil {
		t.Fatal(err)
	}
	corruptPath := testsupport.ObjectPath(restoredSvc.DataDir, shaTwo)
	if err := os.Chmod(corruptPath, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(corruptPath, bytes.Repeat([]byte("x"), len(dataTwo)), 0o600); err != nil {
		t.Fatal(err)
	}

	report, err = restoredSvc.VerifyContent(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.OK || report.Missing != 1 || report.Corrupt != 1 {
		t.Fatalf("damaged restored report = %+v", report)
	}
	kinds := map[string]bool{}
	for _, issue := range report.Issues {
		kinds[issue.Kind] = true
	}
	if !kinds["object_missing"] || !kinds["object_hash_mismatch"] {
		t.Fatalf("issue kinds = %+v", report.Issues)
	}
}

func copyFileForRestore(t *testing.T, source, destination string) {
	t.Helper()
	in, err := os.Open(source)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.OpenFile(destination, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
}

func copyTreeForRestore(t *testing.T, source, destination string) {
	t.Helper()
	err := filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		target := filepath.Join(destination, relative)
		if entry.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		copyFileForRestore(t, path, target)
		return nil
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}
