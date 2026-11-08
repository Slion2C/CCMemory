package sqlite

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

func digestOfContent(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func writeObjectAt(t *testing.T, dataDir, digest string, content []byte) {
	t.Helper()
	dir := filepath.Join(dataDir, "hub", "objects", digest[:2])
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, digest), content, 0o600); err != nil {
		t.Fatal(err)
	}
}

func addBlobRow(t *testing.T, dbPath, digest string) {
	t.Helper()
	db, err := openRawWriter(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO blob_objects (sha256, size, created_at) VALUES (?, 3, ?)`, digest, now()); err != nil {
		t.Fatal(err)
	}
}

func fileBytes(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func validateSchemaAt(t *testing.T, path string) error {
	t.Helper()
	db, err := openRawWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	return validateSchema(context.Background(), db)
}

// A main database at 17 has no recovery tables and must still validate. The recovery requirement
// follows the recorded migration name, not the version number.
func TestValidateSchemaAcceptsMainSeventeenWithoutRecoveryTables(t *testing.T) {
	dataDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dataDir, "hub"), 0o700); err != nil {
		t.Fatal(err)
	}
	openSchemaAt(t, pr72DBPath(dataDir), 17).Close()
	if err := validateSchemaAt(t, pr72DBPath(dataDir)); err != nil {
		t.Fatalf("main 17 backup rejected: %v", err)
	}
}

func TestValidateSchemaAcceptsMergedHistoryWithRecovery(t *testing.T) {
	dataDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dataDir, "hub"), 0o700); err != nil {
		t.Fatal(err)
	}
	ms, err := EmbeddedMigrations()
	if err != nil {
		t.Fatal(err)
	}
	openSchemaAt(t, pr72DBPath(dataDir), len(ms)).Close()
	if err := validateSchemaAt(t, pr72DBPath(dataDir)); err != nil {
		t.Fatalf("merged backup rejected: %v", err)
	}
}

func TestValidateSchemaAcceptsRCSixteenAndSeventeen(t *testing.T) {
	for _, withRetention := range []bool{false, true} {
		dataDir := t.TempDir()
		buildPR72RC(t, dataDir, withRetention)
		if err := validateSchemaAt(t, pr72DBPath(dataDir)); err != nil {
			t.Fatalf("rc backup (retention=%v) rejected: %v", withRetention, err)
		}
	}
}

// A history that records the recovery migration must still carry its tables. The name, not the
// version, is what makes them required.
func TestValidateSchemaRequiresRecoveryTablesWhenRecorded(t *testing.T) {
	dataDir := t.TempDir()
	buildPR72RC(t, dataDir, false)
	db, err := openRawWriter(pr72DBPath(dataDir))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DROP TABLE protocol_recovery_trust_keys`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if err := validateSchemaAt(t, pr72DBPath(dataDir)); err == nil {
		t.Fatal("recorded recovery migration without its tables was accepted")
	}
}

func TestMigratePR72RefusesMissingObjectWithoutWriting(t *testing.T) {
	dataDir := t.TempDir()
	buildPR72RC(t, dataDir, true)
	dbPath := pr72DBPath(dataDir)
	addBlobRow(t, dbPath, digestOfContent("missing"))
	before := fileBytes(t, dbPath)
	backup := filepath.Join(t.TempDir(), "bk")
	if _, err := MigratePR72(context.Background(), dataDir, backup); err == nil {
		t.Fatal("missing content object was migrated")
	}
	if !bytes.Equal(before, fileBytes(t, dbPath)) {
		t.Fatal("database changed after a refused migration")
	}
	if _, err := os.Stat(backup); err == nil {
		t.Fatal("backup was written before the closure check passed")
	}
}

func TestMigratePR72RefusesCorruptObjectWithoutWriting(t *testing.T) {
	dataDir := t.TempDir()
	buildPR72RC(t, dataDir, true)
	dbPath := pr72DBPath(dataDir)
	digest := digestOfContent("abc")
	addBlobRow(t, dbPath, digest)
	writeObjectAt(t, dataDir, digest, []byte("zzz"))
	before := fileBytes(t, dbPath)
	if _, err := MigratePR72(context.Background(), dataDir, filepath.Join(t.TempDir(), "bk")); err == nil {
		t.Fatal("corrupt content object was migrated")
	}
	if !bytes.Equal(before, fileBytes(t, dbPath)) {
		t.Fatal("database changed after a refused migration")
	}
}

func TestMigratePR72RefusesForeignKeyFailureWithoutWriting(t *testing.T) {
	dataDir := t.TempDir()
	buildPR72RC(t, dataDir, true)
	dbPath := pr72DBPath(dataDir)
	db, err := openRawWriter(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA foreign_keys=OFF`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO blob_refs (sha256, project, created_at) VALUES (?, 'p', ?)`, digestOfContent("nowhere"), now()); err != nil {
		t.Fatal(err)
	}
	db.Close()
	before := fileBytes(t, dbPath)
	if _, err := MigratePR72(context.Background(), dataDir, filepath.Join(t.TempDir(), "bk")); err == nil {
		t.Fatal("dangling reference was migrated")
	}
	if !bytes.Equal(before, fileBytes(t, dbPath)) {
		t.Fatal("database changed after a refused migration")
	}
}

func TestMigratePR72RefusesBackupInsideDataDirectory(t *testing.T) {
	dataDir := t.TempDir()
	buildPR72RC(t, dataDir, true)
	dbPath := pr72DBPath(dataDir)
	before := fileBytes(t, dbPath)
	inside := filepath.Join(dataDir, "hub", "objects", "bk")
	if _, err := MigratePR72(context.Background(), dataDir, inside); err == nil {
		t.Fatal("backup inside the content store was accepted")
	}
	if _, err := os.Stat(inside); err == nil {
		t.Fatal("backup directory was created inside the source")
	}
	if !bytes.Equal(before, fileBytes(t, dbPath)) {
		t.Fatal("database changed after a refused backup path")
	}
}

func TestMigratePR72RollbackLeavesDatabaseBytesUnchanged(t *testing.T) {
	dataDir := t.TempDir()
	buildPR72RC(t, dataDir, false)
	dbPath := pr72DBPath(dataDir)
	before := fileBytes(t, dbPath)
	pr72Fault = func(version int) error {
		if version == 17 {
			return os.ErrInvalid
		}
		return nil
	}
	defer func() { pr72Fault = nil }()
	if _, err := MigratePR72(context.Background(), dataDir, filepath.Join(t.TempDir(), "bk")); err == nil {
		t.Fatal("injected failure did not stop the migration")
	}
	if !bytes.Equal(before, fileBytes(t, dbPath)) {
		t.Fatal("rollback changed database bytes")
	}
}
