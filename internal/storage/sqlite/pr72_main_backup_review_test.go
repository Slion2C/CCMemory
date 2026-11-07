package sqlite

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
)

// Published main schemas must remain usable by offline backup/restore after the
// PR72 migrations extend the embedded history to 19.
func TestVerifyAndRestoreMainBeforePR72(t *testing.T) {
	for _, version := range []int{16, 17} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "main.db")
			store := openSchemaAt(t, path, version)
			if _, err := store.write.Exec(`INSERT INTO checkpoint_gc_queue VALUES('preserved')`); err != nil {
				t.Fatal(err)
			}
			store.Close()
			if _, err := VerifyBackup(context.Background(), path); err != nil {
				t.Fatalf("valid main %d backup rejected: %v", version, err)
			}
			destination := t.TempDir()
			if _, err := RestoreAndVerify(context.Background(), path, destination); err != nil {
				t.Fatal(err)
			}
			upgraded, err := Open(pr72DBPath(destination))
			if err != nil {
				t.Fatalf("restored main database cannot upgrade: %v", err)
			}
			defer upgraded.Close()
			var queued string
			if err := upgraded.read.QueryRow(`SELECT sha256 FROM checkpoint_gc_queue`).Scan(&queued); err != nil || queued != "preserved" {
				t.Fatalf("queued GC work lost: %q, %v", queued, err)
			}
			requireMergedHistory(t, pr72DBPath(destination))
		})
	}
}
