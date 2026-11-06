package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"testing"

	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

func legacyExecutionDB(t *testing.T, raw string, collision bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "migration.db")
	// Construct the actual v9 schema instead of opening the newest Store and
	// deleting migration receipts. Replaying later ALTER TABLE migrations over
	// an already-upgraded schema would not represent a legacy database.
	dsn, err := fileDSN(path, writerQuery())
	if err != nil {
		t.Fatal(err)
	}
	write, err := openPool(dsn, 1)
	if err != nil {
		t.Fatal(err)
	}
	s := &Store{path: path, write: write}
	t.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()
	if _, err = s.write.ExecContext(ctx, `CREATE TABLE schema_migrations (
		version INTEGER PRIMARY KEY,
		name TEXT NOT NULL,
		checksum TEXT NOT NULL,
		applied_at TEXT NOT NULL
	)`); err != nil {
		t.Fatal(err)
	}
	migrations, err := EmbeddedMigrations()
	if err != nil {
		t.Fatal(err)
	}
	for _, migration := range migrations {
		if migration.Version > 9 {
			break
		}
		if err = s.applyOne(ctx, migration, false); err != nil {
			t.Fatal(err)
		}
	}
	if err = s.ensureLocalDevice(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = s.write.ExecContext(ctx, `INSERT INTO executions VALUES('old',?)`, raw); err != nil {
		t.Fatal(err)
	}
	if _, err = s.write.ExecContext(ctx, `INSERT INTO execution_ids VALUES('run','source','old'),('handoff','operation','old')`); err != nil {
		t.Fatal(err)
	}
	if collision {
		// Seed only the v9 row needed for the collision. Newer transaction
		// helpers may depend on tables that this legacy fixture must not have.
		state, err := json.Marshal(lineage.State{ID: "old", RepoKey: "git:existing"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = s.write.ExecContext(ctx, `INSERT INTO protocol_lineages(lineage_id,state_json) VALUES('old',?)`, string(state)); err != nil {
			t.Fatal(err)
		}
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCompatibilityMutationPreservesExactPhysicalCopy(t *testing.T) {
	f := newProtocolFixture(t)
	ctx := context.Background()
	second := f.ca
	second.ID = "copy-a-second"
	second.HomeID = "second-home"
	second.FileInstanceID = "second-file"
	q := f.q("copy.register", f.a)
	q.Copy = second
	f.apply(q)
	err := f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		s, err := tx.State("x0")
		if err != nil {
			return err
		}
		s.CurrentRun = "copy-run"
		s.Runs["copy-run"] = lineage.Run{ID: "copy-run", Runtime: f.a, CopyID: second.ID, State: "stopped", SessionAcquired: "yes"}
		return tx.PutState(s)
	})
	if err != nil {
		t.Fatal(err)
	}
	view, err := f.store.ChangeExecution(ctx, "x0", func(e *sessions.ExecutionView) error { e.InputVersion++; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if view.Runs["copy-run"].CopyID != second.ID || view.Runs["copy-run"].Home != second.HomeID {
		t.Fatalf("selected another native copy: %+v", view)
	}
}

const legacyExecution = `{"key":"old","ownerVersion":4,"currentRun":"source","runs":{"source":{"id":"source","deviceId":"a","runtimeId":"old-runtime","nativeKey":"native","ownerVersion":4,"state":"stopped"}},"handoffs":{"operation":{"id":"operation","sourceRun":"source","target":{"id":"target","deviceId":"b","runtimeId":"target-runtime","nativeKey":"native","state":"pending"},"state":"ready","evidence":{"supervisor":"windows-job","activeProcesses":0,"inputClosed":true,"historyOffset":100,"historyHead":"old-file-head","manifestSha256":"old-manifest"}}},"activeHandoff":"operation"}`

func TestExecutionMigrationConsolidatesFactsWithoutInventingProof(t *testing.T) {
	path := legacyExecutionDB(t, legacyExecution, false)
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	if err = s.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		state, err := tx.State("old")
		if err != nil {
			return err
		}
		if len(state.Runs) != 2 || state.Lease != nil || state.Reservation != nil || state.HistoryHead != lineage.EmptyHead() || state.Runs["source"].Runtime.Generation != 0 {
			t.Fatalf("fabricated protocol facts: %+v", state)
		}
		proof := state.Runs["source"].Evidence
		if proof == nil || proof.LegacyCursor == nil || proof.LegacyCursor.Offset != 100 || state.Checkpoints[proof.CheckpointID].Recoverability != "partial" {
			t.Fatalf("legacy evidence became certified: %+v", state)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view, err := s.ReadExecution(ctx, "old")
	if err != nil {
		t.Fatal(err)
	}
	if view.Handoffs["operation"].Target.DeviceID != "b" || view.Handoffs["operation"].Evidence.ManifestSHA256 != "old-manifest" {
		t.Fatalf("compatibility view lost data: %+v", view)
	}
	var journal string
	if err = s.read.QueryRow(`SELECT progress_json FROM execution_operation_journal WHERE lineage_id='old'`).Scan(&journal); err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err = json.Unmarshal([]byte(journal), &doc); err != nil {
		t.Fatal(err)
	}
	h := doc["handoffs"].(map[string]any)["operation"].(map[string]any)
	if h["evidence"] != nil || h["target"].(map[string]any)["deviceId"] != "" {
		t.Fatal("journal duplicated authoritative facts")
	}
	for _, table := range []string{"executions", "execution_bindings", "execution_ids"} {
		var n int
		s.read.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name=?`, table).Scan(&n)
		if n != 0 {
			t.Fatalf("old table retained: %s", table)
		}
	}
}
func TestExecutionMigrationConflictRollsBackWithoutDroppingLegacy(t *testing.T) {
	path := legacyExecutionDB(t, legacyExecution, true)
	if s, err := Open(path); err == nil {
		s.Close()
		t.Fatal("overwrote existing lineage")
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var raw string
	if err = db.QueryRow(`SELECT state_json FROM executions WHERE session_key='old'`).Scan(&raw); err != nil || raw != legacyExecution {
		t.Fatalf("legacy data lost: %v", err)
	}
	var n int
	if err = db.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version=10`).Scan(&n); err != nil || n != 0 {
		t.Fatal("failed migration recorded")
	}
}
