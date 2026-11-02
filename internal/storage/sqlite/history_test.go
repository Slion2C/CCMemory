package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"agentrepo/internal/devices"
	"agentrepo/internal/sessions"
)

func TestReplaceDirectoryClearsHistoryWhenRepositoryChanges(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	device := s.DeviceID()
	base := sessions.Session{Key: "rebound", ID: "id", Agent: "codex", Title: "title", CWD: "/repo", Project: "/repo", RepoKey: "git:host/old", RepoName: "old"}
	if err := s.ReplaceDirectory(ctx, device, []sessions.Session{base}, nil); err != nil {
		t.Fatal(err)
	}
	batch := devices.Presence{SessionKey: base.Key, FileHeadHash: "head", EndOffset: 10, SyncedRecords: 1, Messages: []sessions.SyncedMessage{{LineOffset: 0, LineEndOffset: 10, MsgIndex: 0, Role: "user", Kind: "message", Text: "old"}}}
	if _, _, err := s.AppendHistoryBatch(ctx, device, batch); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceDirectory(ctx, device, []sessions.Session{{Key: base.Key, ID: base.ID, Agent: base.Agent, Title: base.Title, CWD: base.CWD, Project: base.Project, RepoKey: "git:host/new", RepoName: "new"}}, nil); err != nil {
		t.Fatal(err)
	}
	var messages, cursors int
	if err := s.read.QueryRow(`SELECT COUNT(*) FROM session_messages WHERE device_id=? AND session_key=?`, device, base.Key).Scan(&messages); err != nil {
		t.Fatal(err)
	}
	if err := s.read.QueryRow(`SELECT COUNT(*) FROM session_sync_cursors WHERE device_id=? AND session_key=?`, device, base.Key).Scan(&cursors); err != nil {
		t.Fatal(err)
	}
	if messages != 0 || cursors != 0 {
		t.Fatalf("rebound history was retained: messages=%d cursors=%d", messages, cursors)
	}
}

func TestReadPersistedHistoryRequiresCurrentRepository(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	device := s.DeviceID()
	item := sessions.Session{Key: "stale", ID: "id", Agent: "codex", Title: "title", CWD: "/repo", Project: "/repo", RepoKey: "git:host/new", RepoName: "new"}
	if err := s.ReplaceDirectory(ctx, device, []sessions.Session{item}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.write.Exec(`INSERT INTO session_messages (device_id,session_key,repo_key,line_offset,line_end_offset,msg_index,msg_seq,role,kind,text,timestamp,created_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`, device, item.Key, "git:host/old", 0, 1, 0, 1, "user", "message", "old", "", now()); err != nil {
		t.Fatal(err)
	}
	history, found, err := s.ReadPersistedHistory(ctx, device, item.Key, 0)
	if err != nil || !found {
		t.Fatalf("history found=%v err=%v", found, err)
	}
	if len(history.Messages) != 0 {
		t.Fatalf("stale repository history leaked: %+v", history.Messages)
	}
}

func TestAppendHistoryBatchIdempotentAndAtomic(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	device := "dev_hist01"
	if _, err := s.write.Exec(`INSERT INTO devices (id,name,role,status,token_hash,allowed_repos,created_at) VALUES (?,?,'runner','active','',?,?)`, device, "runner", `["*"]`, now()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.write.Exec(`INSERT INTO sessions (device_id,session_key,agent,native_id,title,cwd,project,updated_at,size,file_path,home,repo_key,repo_name,local_only) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, device, "sess", "codex", "id", "title", "/repo", "/repo", now(), 0, "", "", "git:host/repo", "repo", 0); err != nil {
		t.Fatal(err)
	}
	batch := devices.Presence{Type: "history_batch", SessionKey: "sess", FileHeadHash: "head", EndOffset: 10, SyncedRecords: 1, Messages: []sessions.SyncedMessage{{LineOffset: 0, LineEndOffset: 10, MsgIndex: 0, Role: "user", Kind: "message", Text: "hello"}}}
	_, seq, err := s.AppendHistoryBatch(ctx, device, batch)
	if err != nil {
		t.Fatal(err)
	}
	if seq <= 0 {
		t.Fatal("missing event")
	}
	_, seq2, err := s.AppendHistoryBatch(ctx, device, batch)
	if err != nil {
		t.Fatal(err)
	}
	if seq2 != 0 {
		t.Fatalf("duplicate event %d", seq2)
	}
	var messages int
	_ = s.read.QueryRow(`SELECT COUNT(*) FROM session_messages`).Scan(&messages)
	if messages != 1 {
		t.Fatalf("messages=%d", messages)
	}
	var offset int64
	_ = s.read.QueryRow(`SELECT committed_offset FROM session_sync_cursors`).Scan(&offset)
	if offset != 10 {
		t.Fatalf("offset=%d", offset)
	}
	events, err := s.ListEventsAfter(ctx, 0)
	if err != nil || len(events) != 1 {
		t.Fatalf("events=%+v err=%v", events, err)
	}
}

func TestBackupAndRestoreVerification(t *testing.T) {
	root := t.TempDir()
	s := openAt(t, filepath.Join(root, "hub", "agentrepo.db"))
	ctx := context.Background()
	device := s.DeviceID()
	if _, err := s.write.Exec(`INSERT INTO sessions (device_id,session_key,agent,native_id,title,cwd,project,updated_at,size,file_path,home,repo_key,repo_name,local_only) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, device, "backup-sess", "codex", "id", "title", "/repo", "/repo", now(), 0, "", "", "git:host/repo", "repo", 0); err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(root, "backup.db")
	if err := s.BackupTo(ctx, backup); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyBackup(ctx, backup); err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	report, err := RestoreAndVerify(ctx, backup, other)
	if err != nil {
		t.Fatal(err)
	}
	if report.Sessions != 1 {
		t.Fatalf("report=%+v", report)
	}
}

func TestRestoreRejectsIncompleteBackupWithoutReplacingTarget(t *testing.T) {
	root := t.TempDir()
	targetStore := openAt(t, filepath.Join(root, "data", "hub", "agentrepo.db"))
	if err := targetStore.Close(); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "data", "hub", "agentrepo.db")
	before, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(root, "incomplete.db")
	raw, err := sql.Open("sqlite", mustDSN(t, backup))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`CREATE TABLE sessions (id INTEGER)`); err != nil {
		raw.Close()
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := RestoreAndVerify(context.Background(), backup, filepath.Join(root, "data")); err == nil {
		t.Fatal("incomplete backup must be rejected")
	}
	after, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("failed restore replaced the existing database")
	}
}

func TestVerifyBackupRejectsUnknownMigrationVersion(t *testing.T) {
	root := t.TempDir()
	s := openAt(t, filepath.Join(root, "source", "hub", "agentrepo.db"))
	backup := filepath.Join(root, "backup.db")
	if err := s.BackupTo(context.Background(), backup); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", mustDSN(t, backup))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO schema_migrations (version,name,checksum,applied_at) VALUES (99,'future.sql','future','now')`); err != nil {
		raw.Close()
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyBackup(context.Background(), backup); err == nil {
		t.Fatal("unknown migration version must be rejected")
	}
}
