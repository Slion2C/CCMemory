package sqlite

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"testing"
)

// TestRequiredBackupTablesMatchLatestMigrations fails when a migration creates a
// table that requiredBackupTables does not list, or when the list names a table
// the current schema does not create. It intentionally derives the expected set
// from a freshly migrated database instead of a second hand-maintained list, so
// a future migration cannot be forgotten behind a green backup test.
func TestRequiredBackupTablesMatchLatestMigrations(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "schema.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	rows, err := store.read.QueryContext(context.Background(),
		`SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	actual := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		actual[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	required := map[string]bool{}
	for _, name := range requiredBackupTables {
		if required[name] {
			t.Errorf("requiredBackupTables lists %q twice", name)
		}
		required[name] = true
	}
	var missing, extra []string
	for name := range actual {
		if !required[name] {
			missing = append(missing, name)
		}
	}
	for name := range required {
		if !actual[name] {
			extra = append(extra, name)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing) > 0 {
		t.Errorf("requiredBackupTables is missing tables created by migrations: %v", missing)
	}
	if len(extra) > 0 {
		t.Errorf("requiredBackupTables names tables the latest schema does not create: %v", extra)
	}
}

// TestRequiredTablesForHistoryFollowsRecordedMigrations pins the compatibility
// rule: a backup made before the handoff migrations must not be forced to carry
// handoff tables, while a backup with the full history must. The same helper
// keeps the legacy checkpoint-GC and PR #72 release-candidate shapes valid.
func TestRequiredTablesForHistoryFollowsRecordedMigrations(t *testing.T) {
	for _, version := range []int{17, lenMustEmbedded(t)} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "backup.db")
			store := openSchemaAt(t, path, version)
			required, err := requiredTablesForHistory(context.Background(), store.write)
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]bool{}
			for _, name := range required {
				got[name] = true
			}
			if version < 21 {
				if got["handoffs"] || got["handoff_events"] || got["execution_approvals"] {
					t.Fatalf("pre-handoff schema %d requires handoff tables: %v", version, required)
				}
				if !got["checkpoint_gc_queue"] || !got["project_workspace_catalog"] {
					t.Fatalf("schema %d lost tables its migrations created", version)
				}
			} else if !got["handoffs"] || !got["handoff_events"] || !got["handoff_event_actions"] || !got["execution_approvals"] {
				t.Fatalf("full schema does not require handoff tables: %v", required)
			}
		})
	}
}

func lenMustEmbedded(t *testing.T) int {
	t.Helper()
	migrations, err := EmbeddedMigrations()
	if err != nil {
		t.Fatal(err)
	}
	return len(migrations)
}
