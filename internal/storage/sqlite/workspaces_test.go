package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/sessions"
)

func TestWorkspaceSnapshotPersistsAndRollsBackAtomically(t *testing.T) {
	path := filepath.Join(t.TempDir(), "snapshot.db")
	s := openAt(t, path)
	ctx := context.Background()
	id := s.DeviceID()
	items := []sessions.Session{{Key: "one", CWD: "/a/demo", Project: "/a/demo", RepoKey: "git:host/org/demo", RepoName: "demo", Updated: time.Now().UTC()}}
	ws := []sessions.RepoWorkspace{{DeviceID: "forged", CWD: "/a/demo", RepoKey: items[0].RepoKey, RepoName: "demo", RemoteURL: "https://user:secret@host/org/demo.git?token=secret", HeadSHA: strings.Repeat("a", 40), Clean: true, StatusKnown: true, IsGit: true}}
	if err := s.ReplaceDirectory(ctx, id, items, nil, ws); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceDirectory(ctx, id, append(items, items[0]), nil, nil); err == nil {
		t.Fatal("duplicate session accepted")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openAt(t, path)
	got, err := s.ListSessions(ctx, id)
	if err != nil || len(got) != 1 || got[0].RepoKey != items[0].RepoKey {
		t.Fatalf("persisted session %+v %v", got, err)
	}
	mappings, err := s.Workspaces(ctx)
	if err != nil || len(mappings) != 1 || mappings[0].DeviceID != id || mappings[0].HeadSHA != ws[0].HeadSHA || !mappings[0].Clean || !mappings[0].StatusKnown {
		t.Fatalf("persisted mapping %+v %v", mappings, err)
	}
	var raw string
	if err := s.read.QueryRowContext(ctx, `SELECT observation_json FROM device_workspaces`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(raw, "secret") || strings.Contains(raw, "user:") {
		t.Fatal("raw credentials persisted")
	}
	if err := s.ReplaceDirectory(ctx, id, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	provided, err := s.DeviceSnapshotProvided(ctx, id)
	if err != nil || !provided {
		t.Fatalf("empty snapshot marker = %v %v", provided, err)
	}
	mappings, err = s.Workspaces(ctx)
	if err != nil || len(mappings) != 0 {
		t.Fatal("removed session mapping retained")
	}
}

func TestUpgradeV2PreservesPairedRepositoryScopes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v2.db")
	raw, err := sql.Open("sqlite", mustDSN(t, path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = raw.Exec(`CREATE TABLE schema_migrations(version INTEGER PRIMARY KEY,name TEXT NOT NULL,checksum TEXT NOT NULL,applied_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	st := &Store{write: raw}
	migrations, err := EmbeddedMigrations()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations[:2] {
		if err = st.applyOne(context.Background(), m, false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = raw.Exec(`INSERT INTO devices(id,name,role,created_at)VALUES('old-device','desk','runner',?)`, now()); err != nil {
		t.Fatal(err)
	}
	grant, _ := json.Marshal([]string{"legacy-project"})
	if _, err = raw.Exec(`INSERT INTO pairing_tokens(id,token_hash,device_name,allowed_repos,created_at,expires_at,used_at,used_device_id)VALUES('pair','hash','desk',?,?,?,?, 'old-device')`, string(grant), now(), now(), now()); err != nil {
		t.Fatal(err)
	}
	if err = raw.Close(); err != nil {
		t.Fatal(err)
	}
	s := openAt(t, path)
	repos, err := s.DeviceRepos(context.Background(), "old-device")
	if err != nil || len(repos) != 1 || repos[0] != "legacy-project" {
		t.Fatalf("migrated grant %v %v", repos, err)
	}
}

// A hub created on the workspace branch may already contain queued removals.
func TestUpgradeWorkspaceBranchV12(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workspace.db")
	raw, err := sql.Open("sqlite", mustDSN(t, path))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err = raw.Exec("CREATE TABLE schema_migrations(version INTEGER PRIMARY KEY,name TEXT NOT NULL,checksum TEXT NOT NULL,applied_at TEXT NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	ms, err := EmbeddedMigrations()
	if err != nil {
		t.Fatal(err)
	}
	old := ms[15]
	old.Version, old.Name = 12, "0012_checkpoint_gc.sql"
	st := &Store{write: raw}
	for _, m := range append(append([]Migration{}, ms[:11]...), old) {
		if err := st.applyOne(context.Background(), m, false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := raw.Exec("INSERT INTO checkpoint_gc_queue VALUES('queued')"); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyBackup(context.Background(), path); err != nil {
		t.Fatal(err)
	}
	s := openAt(t, path)
	var id string
	if err := s.read.QueryRow("SELECT sha256 FROM checkpoint_gc_queue").Scan(&id); err != nil || id != "queued" {
		t.Fatal(id, err)
	}
	var n int
	if err := s.read.QueryRow("SELECT count(*) FROM protocol_live_heads").Scan(&n); err != nil {
		t.Fatal(err)
	}
}
