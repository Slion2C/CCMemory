package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	sessions "agentrepo/internal/sessions"

	_ "modernc.org/sqlite"
)

func TestFileDSNUsesURIAndSpaces(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dir with space", "agentrepo.db")
	dsn, err := fileDSN(path, writerQuery())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(dsn, `\`) || !strings.HasPrefix(dsn, "file:") {
		t.Fatalf("dsn = %s", dsn)
	}
	if !strings.Contains(dsn, "foreign_keys") || !strings.Contains(dsn, "_txlock=immediate") {
		t.Fatalf("dsn missing pragmas: %s", dsn)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestOpenEnablesWALForeignKeysAndPools(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	assertPragma(t, s.write, "journal_mode", "wal")
	assertPragma(t, s.write, "foreign_keys", "1")
	assertPragma(t, s.read, "foreign_keys", "1")
	assertPragma(t, s.write, "busy_timeout", "5000")
	assertPragma(t, s.read, "busy_timeout", "5000")
	assertPragma(t, s.read, "query_only", "1")

	if _, err := s.read.ExecContext(ctx, `
		INSERT INTO annotations (session_key, title, favorite, hidden, updated_at)
		VALUES ('nope', '', 0, 0, 't')
	`); err == nil {
		t.Fatal("read pool must reject writes")
	}

	_, err := s.write.ExecContext(ctx, `
		INSERT INTO sessions (
			device_id, session_key, agent, native_id, title, cwd, project,
			updated_at, size, file_path, home
		) VALUES ('missing-device', 'k', 'codex', 'id', 't', '', '', 't', 0, '', '')
	`)
	if err == nil {
		t.Fatal("foreign key violation must be rejected")
	}
}

func TestOpenReadOnlyLeavesDatabaseUntouched(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agentrepo.db")

	missing := filepath.Join(dir, "absent.db")
	if _, err := OpenReadOnly(missing); err == nil {
		t.Fatal("missing database must fail")
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read-only open created a file: %v", err)
	}

	s := openAt(t, path)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ro.Close() })
	var count int
	if err := ro.read.QueryRow(`SELECT count(*) FROM schema_migrations`).Scan(&count); err != nil || count == 0 {
		t.Fatalf("read = %d %v", count, err)
	}
	if _, err := ro.read.Exec(`DELETE FROM schema_migrations`); err == nil {
		t.Fatal("read-only pool must reject writes")
	}
}

func TestMigrationsApplyOnceAndRejectChecksumDrift(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agentrepo.db")
	s := openAt(t, path)
	ctx := context.Background()

	embedded, err := EmbeddedMigrations()
	if err != nil {
		t.Fatal(err)
	}
	if len(embedded) < 4 || embedded[0].Version != 1 || embedded[1].Version != 2 || embedded[2].Version != 3 || embedded[3].Version != 4 {
		t.Fatalf("embedded migrations = %+v", embedded)
	}
	rows, err := s.write.QueryContext(ctx, `SELECT version, name, checksum FROM schema_migrations ORDER BY version`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	recorded := 0
	for rows.Next() {
		var version int
		var name, checksum string
		if err := rows.Scan(&version, &name, &checksum); err != nil {
			t.Fatal(err)
		}
		if version != embedded[recorded].Version || name != embedded[recorded].Name || checksum != embedded[recorded].Checksum {
			t.Fatalf("recorded migration %d = %s %s, embedded = %+v", version, name, checksum, embedded[recorded])
		}
		recorded++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if recorded != len(embedded) {
		t.Fatalf("recorded %d migrations, embedded %d", recorded, len(embedded))
	}
	n, err := s.migrationCount(ctx)
	if err != nil || n != len(embedded) {
		t.Fatalf("migration count = %d, %v", n, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	reopened := openAt(t, path)
	n, err = reopened.migrationCount(ctx)
	if err != nil || n != len(embedded) {
		t.Fatalf("reopen reapplied migrations: %d, %v", n, err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}

	raw, err := sql.Open("sqlite", mustDSN(t, path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`UPDATE schema_migrations SET checksum = 'deadbeef' WHERE version = 1`); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil {
		t.Fatal("checksum mismatch must refuse to open")
	}
}

func TestNewerDatabaseIsNotDowngraded(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agentrepo.db")
	s := openAt(t, path)
	ctx := context.Background()
	if _, err := s.write.ExecContext(ctx, `
		INSERT INTO schema_migrations (version, name, checksum, applied_at)
		VALUES (99, 'future.sql', 'abc', 't')
	`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil {
		t.Fatal("a database newer than the binary must not open")
	}
}

func TestAnnotationsSurviveReopen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agentrepo.db")
	s := openAt(t, path)
	ctx := context.Background()
	want := sessions.Annotation{Title: "我的会话", Favorite: true, Hidden: true}
	if err := s.SetAnnotation(ctx, "abc", want); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	reopened := openAt(t, path)
	defer reopened.Close()
	got, err := reopened.Annotation(ctx, "abc")
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("annotation = %+v", got)
	}
	if err := reopened.SetAnnotation(ctx, "abc", sessions.Annotation{}); err != nil {
		t.Fatal(err)
	}
	got, err = reopened.Annotation(ctx, "abc")
	if err != nil {
		t.Fatal(err)
	}
	if got != (sessions.Annotation{}) {
		t.Fatalf("cleared annotation = %+v", got)
	}
}

func TestConcurrentReadersDuringWrites(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	const writers = 1
	const readers = 8
	const rounds = 40

	var wg sync.WaitGroup
	errCh := make(chan error, readers+writers)
	wg.Add(readers + writers)
	for r := 0; r < readers; r++ {
		go func() {
			defer wg.Done()
			for n := 0; n < rounds; n++ {
				if _, err := s.Annotations(ctx); err != nil {
					errCh <- err
					return
				}
			}
		}()
	}
	go func() {
		defer wg.Done()
		for n := 0; n < rounds; n++ {
			err := s.SetAnnotation(ctx, "k", sessions.Annotation{Title: time.Now().Format(time.RFC3339Nano), Favorite: n%2 == 0})
			if err != nil {
				errCh <- err
				return
			}
		}
	}()
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	got, err := s.Annotation(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	if got.Title == "" {
		t.Fatal("final annotation missing")
	}
}

func TestWriterWaitsForBusyLock(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agentrepo.db")
	s := openAt(t, path)
	defer s.Close()

	dsn, err := fileDSN(path, writerQuery())
	if err != nil {
		t.Fatal(err)
	}
	ext, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer ext.Close()
	ext.SetMaxOpenConns(1)
	tx, err := ext.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`SELECT 1`); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		done <- s.SetAnnotation(context.Background(), "busy", sessions.Annotation{Title: "after"})
	}()
	select {
	case err := <-done:
		t.Fatalf("write finished while the external transaction holds the lock: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("writer did not proceed after the lock was released")
	}
}

func openTestStore(t *testing.T) *Store {
	t.Helper()
	return openAt(t, filepath.Join(t.TempDir(), "agentrepo.db"))
}

func openAt(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func mustDSN(t *testing.T, path string) string {
	t.Helper()
	dsn, err := fileDSN(path, writerQuery())
	if err != nil {
		t.Fatal(err)
	}
	return dsn
}

func assertPragma(t *testing.T, db *sql.DB, name, want string) {
	t.Helper()
	var got string
	if err := db.QueryRow("PRAGMA " + name).Scan(&got); err != nil {
		t.Fatalf("pragma %s: %v", name, err)
	}
	if got != want {
		t.Fatalf("pragma %s = %q, want %q", name, got, want)
	}
}
