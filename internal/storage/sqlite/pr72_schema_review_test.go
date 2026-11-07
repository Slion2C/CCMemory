package sqlite

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMigratePR72RejectsSchemaDriftBeforeBackup(t *testing.T) {
	ms, err := EmbeddedMigrations()
	if err != nil {
		t.Fatal(err)
	}
	alteredTrustKeys := strings.Replace(splitSQL(ms[17].SQL)[0], "state_json TEXT NOT NULL", "state_json TEXT\u00a0NOT NULL", 1)
	for _, alteration := range []string{
		`ALTER TABLE protocol_recovery_trust_keys RENAME COLUMN state_json TO broken_json`,
		`DROP INDEX blob_uploads_owner_expiry_idx; CREATE INDEX blob_uploads_owner_expiry_idx ON blob_uploads(expires_at)`,
		// SQLite treats NBSP as part of the type name, while strings.Fields
		// treats it as whitespace. TEXT<NBSP>NOT NULL is a nullable column.
		"DROP TABLE protocol_recovery_trust_keys; " + alteredTrustKeys,
	} {
		t.Run(alteration, func(t *testing.T) {
			dir := t.TempDir()
			buildPR72RC(t, dir, true)
			db, err := openRawWriter(pr72DBPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(alteration); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(alteration, "\u00a0") {
				var notNull int
				if err := db.QueryRow(`SELECT "notnull" FROM pragma_table_info('protocol_recovery_trust_keys') WHERE name='state_json'`).Scan(&notNull); err != nil || notNull != 0 {
					t.Fatalf("fixture must remove NOT NULL constraint: %d, %v", notNull, err)
				}
			}
			db.Close()
			before := fileBytes(t, pr72DBPath(dir))
			backup := filepath.Join(t.TempDir(), "backup")
			if _, err := MigratePR72(context.Background(), dir, backup); err == nil {
				t.Fatal("schema drift accepted as a known RC database")
			}
			if _, err := os.Stat(backup); !os.IsNotExist(err) {
				t.Fatalf("backup created before recognizing schema: %v", err)
			}
			if !bytes.Equal(before, fileBytes(t, pr72DBPath(dir))) {
				t.Fatal("refused migration modified database")
			}
		})
	}
}

func TestMigratePR72RefusalPreservesDeleteJournalDatabase(t *testing.T) {
	dir := t.TempDir()
	buildPR72RC(t, dir, false)
	db, err := openRawWriter(pr72DBPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE schema_migrations SET checksum='unknown' WHERE version=16`); err != nil {
		t.Fatal(err)
	}
	var mode string
	if err := db.QueryRow(`PRAGMA journal_mode=DELETE`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != "delete" {
		t.Fatalf("fixture mode = %q", mode)
	}
	db.Close()
	before := fileBytes(t, pr72DBPath(dir))
	backup := filepath.Join(t.TempDir(), "backup")
	if _, err := MigratePR72(context.Background(), dir, backup); err == nil {
		t.Fatal("unknown history accepted")
	}
	if !bytes.Equal(before, fileBytes(t, pr72DBPath(dir))) {
		t.Error("unknown-history refusal changed database bytes")
	}
	dsn, err := fileDSN(pr72DBPath(dir), readerQuery())
	if err != nil {
		t.Fatal(err)
	}
	check, err := openPool(dsn, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close()
	if err := check.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != "delete" {
		t.Errorf("unknown-history refusal changed journal_mode to %q", mode)
	}
	if _, err := os.Stat(backup); !os.IsNotExist(err) {
		t.Fatalf("refusal created backup: %v", err)
	}
}

func TestOfflineRawOpenDoesNotCreateMissingDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.db")
	db, err := openRawWriter(path)
	if err == nil {
		db.Close()
		t.Fatal("offline open created a missing database")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("missing database now exists: %v", err)
	}
}

func TestMigratePR72AcceptsKnownDDLAfterAnalyze(t *testing.T) {
	dir := t.TempDir()
	buildPR72RC(t, dir, true)
	db, err := openRawWriter(pr72DBPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`ANALYZE`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA journal_mode=DELETE`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if _, err := MigratePR72(context.Background(), dir, filepath.Join(t.TempDir(), "backup")); err != nil {
		t.Fatalf("known DDL rejected with SQLite statistics and DELETE journal mode: %v", err)
	}
	requireMergedHistory(t, pr72DBPath(dir))
}

func TestSchemaSQLNormalizationPreservesSignificantWhitespace(t *testing.T) {
	for _, sql := range []string{
		`CHECK(col <> 'a  b')`,
		`CHECK(col <> 'a''  b')`,
		`CREATE TABLE "a  b" (id TEXT)`,
		"CREATE TABLE `a  b` (id TEXT)",
		`CREATE TABLE [a  b] (id TEXT)`,
		"CREATE TABLE t (id TEXT\u00a0NOT NULL)",
		"CREATE TABLE t (-- a  b\n id TEXT)",
		"CREATE TABLE t (/* a  b */ id TEXT)",
	} {
		other := strings.ReplaceAll(strings.ReplaceAll(sql, "  ", " "), "\u00a0", " ")
		if normalizeSchemaSQL(sql) == normalizeSchemaSQL(other) {
			t.Errorf("distinct SQL collapsed to one schema: %q and %q", sql, other)
		}
	}
	if normalizeSchemaSQL(" \nCREATE\tTABLE t (id TEXT)\r\n") != "CREATE TABLE t (id TEXT)" {
		t.Fatal("ordinary SQL whitespace was not normalized")
	}
}
