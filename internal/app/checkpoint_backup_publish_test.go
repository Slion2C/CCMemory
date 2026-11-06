package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/storage/contentfs"
	"agentrepo/internal/storage/sqlite"
)

// publishSource creates an empty source database and returns its data dir.
func publishSource(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	st, err := sqlite.Open(databasePath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	return dir
}

// addBlob writes a content object into the source store and registers it in
// blob_objects. When present is false the row is added without its file.
func addBlob(t *testing.T, dir, payload string, present bool) string {
	t.Helper()
	sum := sha256.Sum256([]byte(payload))
	digest := hex.EncodeToString(sum[:])
	if present {
		target := filepath.Join(contentfs.ObjectsDir(dir), digest[:2], digest)
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(payload), 0600); err != nil {
			t.Fatal(err)
		}
	}
	db, err := sql.Open("sqlite", databasePath(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("INSERT INTO blob_objects(sha256,size,created_at) VALUES(?,?,'2026-01-01T00:00:00Z')", digest, len(payload)); err != nil {
		t.Fatal(err)
	}
	return digest
}

func runCheckpointBackup(dir, out string) error {
	var output bytes.Buffer
	return Run(context.Background(), Config{Kind: Backup, DataDir: dir, BackupPath: out, Output: &output})
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestCheckpointBackupPublishReplacesExistingBackup(t *testing.T) {
	dir := publishSource(t)
	first := addBlob(t, dir, "first object", true)
	out := filepath.Join(t.TempDir(), "backup.db")
	if err := runCheckpointBackup(dir, out); err != nil {
		t.Fatalf("first backup: %v", err)
	}
	second := addBlob(t, dir, "second object", true)
	if err := runCheckpointBackup(dir, out); err != nil {
		t.Fatalf("replacing backup: %v", err)
	}
	report, err := sqlite.VerifyBackup(context.Background(), out)
	if err != nil || report.Integrity != "ok" || report.ForeignKeys != "ok" {
		t.Fatalf("published backup invalid: %+v %v", report, err)
	}
	for _, digest := range []string{first, second} {
		if _, err := os.Stat(filepath.Join(out+".objects", digest[:2], digest)); err != nil {
			t.Fatalf("object %s missing from published backup: %v", digest, err)
		}
	}
	entries, err := os.ReadDir(filepath.Dir(out))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "backup.db" && e.Name() != "backup.db.objects" {
			t.Fatalf("staging residue left behind: %s", e.Name())
		}
	}
}

func TestCheckpointBackupPublishCASFailureKeepsPreviousBackup(t *testing.T) {
	dir := publishSource(t)
	addBlob(t, dir, "kept object", true)
	out := filepath.Join(t.TempDir(), "backup.db")
	if err := runCheckpointBackup(dir, out); err != nil {
		t.Fatalf("first backup: %v", err)
	}
	before := mustRead(t, out)
	// A row whose object file is absent makes the CAS copy fail before publish.
	addBlob(t, dir, "missing object", false)
	if err := runCheckpointBackup(dir, out); err == nil {
		t.Fatal("backup with a missing content object reported success")
	}
	if !bytes.Equal(mustRead(t, out), before) {
		t.Fatal("failed backup changed the previous database")
	}
	if _, err := sqlite.VerifyBackup(context.Background(), out); err != nil {
		t.Fatalf("previous backup no longer verifies: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out + ".objects")); err != nil {
		t.Fatalf("previous objects directory removed: %v", err)
	}
	entries, err := os.ReadDir(filepath.Dir(out))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "backup.db" && e.Name() != "backup.db.objects" {
			t.Fatalf("staging residue left behind after failure: %s", e.Name())
		}
	}
}

func TestCheckpointBackupRefusesSymlinkTarget(t *testing.T) {
	dir := publishSource(t)
	victim := filepath.Join(t.TempDir(), "victim.db")
	if err := os.WriteFile(victim, []byte("victim"), 0600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "backup.db")
	if err := os.Symlink(victim, out); err != nil {
		t.Skipf("cannot create a symbolic link (Windows needs Developer Mode or an elevated shell): %v", err)
	}
	if err := runCheckpointBackup(dir, out); err == nil {
		t.Fatal("backup through a symbolic link target was accepted")
	}
	if string(mustRead(t, victim)) != "victim" {
		t.Fatal("symlink target was overwritten")
	}
	if info, err := os.Lstat(out); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("output link was replaced: %v", err)
	}
}

func TestCheckpointBackupRefusesSymlinkObjectsDirectory(t *testing.T) {
	dir := publishSource(t)
	out := filepath.Join(t.TempDir(), "backup.db")
	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, out+".objects"); err != nil {
		t.Skipf("cannot create a symbolic link (Windows needs Developer Mode or an elevated shell): %v", err)
	}
	if err := runCheckpointBackup(dir, out); err == nil {
		t.Fatal("backup with a symlinked objects directory was accepted")
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatal("refused backup still published a database")
	}
}

func TestCheckpointBackupRefusesSourceHardLink(t *testing.T) {
	dir := publishSource(t)
	source := databasePath(dir)
	before := mustRead(t, source)
	out := filepath.Join(t.TempDir(), "backup.db")
	if err := os.Link(source, out); err != nil {
		t.Skipf("cannot create a hard link on this volume: %v", err)
	}
	if err := runCheckpointBackup(dir, out); err == nil {
		t.Fatal("backup through a hard link to the source database was accepted")
	}
	if !bytes.Equal(mustRead(t, source), before) {
		t.Fatal("source database changed through the hard link")
	}
}

// A backup kept under the data directory, such as data/backups, is a valid
// layout and must keep working. Its objects go to its own sibling directory,
// not the source content store.
func TestCheckpointBackupPublishAllowsBackupInsideDataDir(t *testing.T) {
	dir := publishSource(t)
	digest := addBlob(t, dir, "inside data", true)
	casBefore := countEntries(t, contentfs.ObjectsDir(dir))
	out := filepath.Join(dir, "backups", "backup.db")
	if err := runCheckpointBackup(dir, out); err != nil {
		t.Fatalf("backup under data/backups refused: %v", err)
	}
	if _, err := sqlite.VerifyBackup(context.Background(), out); err != nil {
		t.Fatalf("backup under data/backups does not verify: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out+".objects", digest[:2], digest)); err != nil {
		t.Fatalf("object not copied beside the backup: %v", err)
	}
	if got := countEntries(t, contentfs.ObjectsDir(dir)); got != casBefore {
		t.Fatalf("source content store changed: %d entries, want %d", got, casBefore)
	}
}

func TestCheckpointBackupPublishRefusesSourceSidecarName(t *testing.T) {
	dir := publishSource(t)
	source := databasePath(dir)
	before := mustRead(t, source)
	if err := runCheckpointBackup(dir, source+"-wal"); err == nil {
		t.Fatal("backup named as the SQLite WAL sidecar was accepted")
	}
	if !bytes.Equal(mustRead(t, source), before) {
		t.Fatal("source database changed")
	}
}

func TestCheckpointBackupPublishRefusesObjectsDirIntoSourceStore(t *testing.T) {
	dir := publishSource(t)
	addBlob(t, dir, "source object", true)
	out := filepath.Join(t.TempDir(), "backup.db")
	if err := os.Symlink(contentfs.ObjectsDir(dir), out+".objects"); err != nil {
		t.Skipf("cannot create a symbolic link (Windows needs Developer Mode or an elevated shell): %v", err)
	}
	if err := runCheckpointBackup(dir, out); err == nil {
		t.Fatal("objects directory pointing into the source content store was accepted")
	}
}

func TestCheckpointBackupPublishRefusesShardDirectoryAlias(t *testing.T) {
	dir := publishSource(t)
	digest := addBlob(t, dir, "shard alias", true)
	out := filepath.Join(t.TempDir(), "backup.db")
	elsewhere := t.TempDir()
	if err := os.MkdirAll(out+".objects", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(out+".objects", digest[:2])); err != nil {
		t.Skipf("cannot create a symbolic link (Windows needs Developer Mode or an elevated shell): %v", err)
	}
	if err := runCheckpointBackup(dir, out); err == nil {
		t.Fatal("backup through a symlinked shard directory was accepted")
	}
	entries, err := os.ReadDir(elsewhere)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("copy wrote through the shard alias: %d entries", len(entries))
	}
}

func TestCheckpointBackupPublishRefusesObjectFileAlias(t *testing.T) {
	dir := publishSource(t)
	digest := addBlob(t, dir, "object alias", true)
	out := filepath.Join(t.TempDir(), "backup.db")
	shard := filepath.Join(out+".objects", digest[:2])
	if err := os.MkdirAll(shard, 0700); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("victim"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(shard, digest)); err != nil {
		t.Skipf("cannot create a symbolic link (Windows needs Developer Mode or an elevated shell): %v", err)
	}
	if err := runCheckpointBackup(dir, out); err == nil {
		t.Fatal("object destination that is a symbolic link was accepted")
	}
	if string(mustRead(t, victim)) != "victim" {
		t.Fatal("object alias target was overwritten")
	}
}

// A valid object left by the previous backup is reused, not rewritten.
func TestCheckpointBackupPublishReusesValidObject(t *testing.T) {
	dir := publishSource(t)
	digest := addBlob(t, dir, "reused object", true)
	out := filepath.Join(t.TempDir(), "backup.db")
	if err := runCheckpointBackup(dir, out); err != nil {
		t.Fatalf("first backup: %v", err)
	}
	objPath := filepath.Join(out+".objects", digest[:2], digest)
	first, err := os.Stat(objPath)
	if err != nil {
		t.Fatal(err)
	}
	addBlob(t, dir, "second object", true)
	if err := runCheckpointBackup(dir, out); err != nil {
		t.Fatalf("second backup: %v", err)
	}
	second, err := os.Stat(objPath)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(first, second) {
		t.Fatal("valid existing object was rewritten instead of reused")
	}
}

// After the database is published, a directory sync failure must be reported
// as a published-but-unconfirmed state. It must not claim the old backup still
// stands.
func TestCheckpointBackupPublishReportsUnconfirmedDurability(t *testing.T) {
	dir := publishSource(t)
	addBlob(t, dir, "first generation", true)
	out := filepath.Join(t.TempDir(), "backup.db")
	if err := runCheckpointBackup(dir, out); err != nil {
		t.Fatalf("first backup: %v", err)
	}
	second := addBlob(t, dir, "second generation", true)
	original := syncPublished
	syncPublished = func(string) error { return errors.New("injected directory sync failure") }
	t.Cleanup(func() { syncPublished = original })
	err := runCheckpointBackup(dir, out)
	if err == nil {
		t.Fatal("directory sync failure was reported as success")
	}
	if !strings.Contains(err.Error(), "已发布") || !strings.Contains(err.Error(), "持久性未确认") {
		t.Fatalf("error does not describe the published state: %v", err)
	}
	if _, verr := sqlite.VerifyBackup(context.Background(), out); verr != nil {
		t.Fatalf("published database does not verify: %v", verr)
	}
	if _, serr := os.Stat(filepath.Join(out+".objects", second[:2], second)); serr != nil {
		t.Fatalf("new generation's object missing after publish: %v", serr)
	}
}

func countEntries(t *testing.T, dir string) int {
	t.Helper()
	count := 0
	err := filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		count++
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return count
}
