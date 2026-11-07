package sqlite

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func pr72DBPath(dataDir string) string {
	return filepath.Join(dataDir, "hub", "agentrepo.db")
}

// buildPR72RC creates a database with the PR #72 release-candidate history: migrations 1..15 from
// main, then the PR recovery migration recorded as 0016 and, optionally, the upload retention
// migration recorded as 0017. Both record the SQL bytes that now ship as 0018 and 0019.
func buildPR72RC(t *testing.T, dataDir string, withRetention bool) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dataDir, "hub"), 0o700); err != nil {
		t.Fatal(err)
	}
	s := openSchemaAt(t, pr72DBPath(dataDir), 15)
	defer s.Close()
	ms, err := EmbeddedMigrations()
	if err != nil {
		t.Fatal(err)
	}
	record := func(m Migration, version int, name string) {
		t.Helper()
		tx, err := s.write.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		for _, stmt := range splitSQL(m.SQL) {
			if _, err := tx.Exec(stmt); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := tx.Exec(`INSERT INTO schema_migrations (version, name, checksum, applied_at) VALUES (?, ?, ?, ?)`, version, name, m.Checksum, now()); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	record(ms[17], 16, pr72RecoveryName)
	if withRetention {
		record(ms[18], 17, pr72RetentionName)
	}
}

func rowsOf(t *testing.T, path string) map[int]schemaRow {
	t.Helper()
	db, err := openRawWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := readSchemaRows(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func requireMergedHistory(t *testing.T, path string) {
	t.Helper()
	ms, err := EmbeddedMigrations()
	if err != nil {
		t.Fatal(err)
	}
	rows := rowsOf(t, path)
	if len(rows) != len(ms) {
		t.Fatalf("rows = %d, want %d", len(rows), len(ms))
	}
	for _, m := range ms {
		r := rows[m.Version]
		if r.name != m.Name || r.checksum != m.Checksum {
			t.Fatalf("version %d = %+v, want %s", m.Version, r, m.Name)
		}
	}
}

func TestMigratePR72FreshMainDatabaseIsNoop(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(pr72DBPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	backup := filepath.Join(t.TempDir(), "bk")
	rep, err := MigratePR72(context.Background(), dir, backup)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Changed || rep.Shape != "merged" {
		t.Fatalf("report = %+v, want unchanged merged history", rep)
	}
	if _, err := os.Stat(backup); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a no-op wrote a backup")
	}
}

func TestMigratePR72SixteenOnlyHistory(t *testing.T) {
	dir := t.TempDir()
	buildPR72RC(t, dir, false)
	backup := filepath.Join(t.TempDir(), "bk")
	rep, err := MigratePR72(context.Background(), dir, backup)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Changed || rep.Shape != "pr72-rc-16" {
		t.Fatalf("report = %+v", rep)
	}
	if _, err := os.Stat(filepath.Join(backup, "agentrepo.db")); err != nil {
		t.Fatalf("backup database missing: %v", err)
	}
	requireMergedHistory(t, pr72DBPath(dir))

	// Normal startup must accept the rewritten history without applying anything again.
	s, err := Open(pr72DBPath(dir))
	if err != nil {
		t.Fatalf("reopen after migration: %v", err)
	}
	defer s.Close()
	// Expect every embedded migration, so adding a later migration does not break this check.
	embedded, err := EmbeddedMigrations()
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := s.migrationCount(context.Background()); n != len(embedded) {
		t.Fatalf("migration count after reopen = %d, want %d", n, len(embedded))
	}
}

func TestMigratePR72SixteenAndSeventeenHistory(t *testing.T) {
	dir := t.TempDir()
	buildPR72RC(t, dir, true)
	backup := filepath.Join(t.TempDir(), "bk")
	rep, err := MigratePR72(context.Background(), dir, backup)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Changed || rep.Shape != "pr72-rc-16-17" {
		t.Fatalf("report = %+v", rep)
	}
	requireMergedHistory(t, pr72DBPath(dir))
	rows := rowsOf(t, pr72DBPath(dir))
	if rows[18].name != "0018_recovery_evidence.sql" || rows[19].name != "0019_upload_retention.sql" {
		t.Fatalf("PR rows were not renamed: %+v %+v", rows[18], rows[19])
	}
}

func TestMigratePR72RollsBackOnFailure(t *testing.T) {
	dir := t.TempDir()
	buildPR72RC(t, dir, true)
	before := rowsOf(t, pr72DBPath(dir))
	pr72Fault = func(v int) error {
		if v == 17 {
			return errors.New("injected failure")
		}
		return nil
	}
	t.Cleanup(func() { pr72Fault = nil })
	backup := filepath.Join(t.TempDir(), "bk")
	if _, err := MigratePR72(context.Background(), dir, backup); err == nil {
		t.Fatal("injected failure was not reported")
	}
	after := rowsOf(t, pr72DBPath(dir))
	if len(after) != len(before) || after[16] != before[16] || after[17] != before[17] {
		t.Fatalf("rollback left rows changed: before %+v after %+v", before, after)
	}
	if _, ok := after[18]; ok {
		t.Fatal("rolled-back rename left version 18 behind")
	}
	if _, err := os.Stat(filepath.Join(backup, "agentrepo.db")); err != nil {
		t.Fatalf("backup was not kept after failure: %v", err)
	}
}

func TestMigratePR72RefusesUnknownChecksumWithoutWriting(t *testing.T) {
	dir := t.TempDir()
	buildPR72RC(t, dir, false)
	db, err := openRawWriter(pr72DBPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE schema_migrations SET checksum='deadbeef' WHERE version=5`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	backup := filepath.Join(t.TempDir(), "bk")
	if _, err := MigratePR72(context.Background(), dir, backup); err == nil {
		t.Fatal("unknown checksum was accepted")
	}
	if _, err := os.Stat(backup); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a refused migration wrote a backup")
	}
	if rows := rowsOf(t, pr72DBPath(dir)); rows[16].name != pr72RecoveryName {
		t.Fatalf("refused migration changed the history: %+v", rows[16])
	}
}

func TestMigratePR72RefusesMixedHistory(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(pr72DBPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.write.Exec(`UPDATE schema_migrations SET name=? WHERE version=18`, pr72RecoveryName); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if _, err := MigratePR72(context.Background(), dir, filepath.Join(t.TempDir(), "bk")); err == nil {
		t.Fatal("mixed merged and rc history was accepted")
	}
}

func TestMigratePR72RefusesLegacyHistoryBelowRC(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "hub"), 0o700); err != nil {
		t.Fatal(err)
	}
	s := openSchemaAt(t, pr72DBPath(dir), 12)
	_ = s.Close()
	if _, err := MigratePR72(context.Background(), dir, filepath.Join(t.TempDir(), "bk")); err == nil {
		t.Fatal("a legacy v12 history was accepted by the rc migrator")
	}
}
