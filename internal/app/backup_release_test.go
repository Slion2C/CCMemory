package app

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"agentrepo/internal/platform/datalock"
	"agentrepo/internal/storage/sqlite"
)

func TestReleaseBackupMissingSourceDoesNotInitialize(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(map[bool]string{false: "missing-dir", true: "missing-db"}[existing], func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "source")
			if existing {
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
			}
			out := filepath.Join(t.TempDir(), "backup.db")
			var output bytes.Buffer
			if err := Run(context.Background(), Config{Kind: Backup, DataDir: dir, BackupPath: out, Output: &output}); err == nil {
				t.Fatal("missing source reported successful backup")
			}
			if _, err := os.Stat(databasePath(dir)); !os.IsNotExist(err) {
				t.Fatal("backup initialized a missing source database")
			}
			if _, err := os.Stat(out); !os.IsNotExist(err) {
				t.Fatal("missing source produced a backup file")
			}
			if !existing {
				if _, err := os.Stat(dir); !os.IsNotExist(err) {
					t.Fatal("missing data directory was created")
				}
			}
			if output.Len() != 0 {
				t.Fatal("failed backup emitted a success report")
			}
		})
	}
}

func TestReleaseBackupLocksSourceAndLeavesPreviousOutput(t *testing.T) {
	dir := t.TempDir()
	store, err := sqlite.Open(databasePath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "backup.db")
	old := []byte("previous backup sentinel")
	if err := os.WriteFile(out, old, 0600); err != nil {
		t.Fatal(err)
	}
	lock, err := datalock.Acquire(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	defer lock.Unlock()
	if err := Run(context.Background(), Config{Kind: Backup, DataDir: dir, BackupPath: out}); err == nil {
		t.Fatal("backup opened a data directory already in use")
	}
	actual, err := os.ReadFile(out)
	if err != nil || !bytes.Equal(actual, old) {
		t.Fatal("occupied-source rejection changed the prior backup")
	}
}

func TestReleaseBackupSuccessIsVerifiedAndReleasesLock(t *testing.T) {
	dir := t.TempDir()
	store, err := sqlite.Open(databasePath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "backup.db")
	var output bytes.Buffer
	if err := Run(context.Background(), Config{Kind: Backup, DataDir: dir, BackupPath: out, Output: &output}); err != nil {
		t.Fatal(err)
	}
	report, err := sqlite.VerifyBackup(context.Background(), out)
	if err != nil || report.Integrity != "ok" || report.ForeignKeys != "ok" {
		t.Fatalf("invalid published backup: %+v %v", report, err)
	}
	if output.Len() == 0 {
		t.Fatal("verified backup has no report")
	}
	lock, err := datalock.Acquire(dir)
	if err != nil {
		t.Fatal("backup did not release source lock", err)
	}
	_ = lock.Unlock()
	_ = lock.Close()
}
