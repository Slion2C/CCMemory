package sqlite

import (
	"context"
	"testing"
)

// openSchemaAt creates the database at path with exactly the first version embedded migrations
// applied, using the same applyOne path and checksums as migrate. It does not run Open, so no
// later migration runs. A test then calls Open on the file to migrate the rest. Nothing is dropped
// or rewound by hand, so a future migration cannot leave a stale object behind. The applied
// version is checked, so a mismatch fails the test instead of being masked.
func openSchemaAt(t *testing.T, path string, version int) *Store {
	t.Helper()
	migrations, err := EmbeddedMigrations()
	if err != nil {
		t.Fatal(err)
	}
	if version < 1 || version > len(migrations) {
		t.Fatalf("schema version %d outside embedded range 1..%d", version, len(migrations))
	}
	dsn, err := fileDSN(path, writerQuery())
	if err != nil {
		t.Fatal(err)
	}
	db, err := openPool(dsn, 1)
	if err != nil {
		t.Fatal(err)
	}
	s := &Store{path: path, write: db}
	t.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()
	// Same table that migrate creates before it applies anything.
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version INTEGER PRIMARY KEY,
			name TEXT NOT NULL,
			checksum TEXT NOT NULL,
			applied_at TEXT NOT NULL
		)
	`); err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations[:version] {
		if err := s.applyOne(ctx, m, false); err != nil {
			t.Fatal(err)
		}
	}
	var got int
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != version {
		t.Fatalf("fixture reached schema %d, want %d", got, version)
	}
	return s
}
