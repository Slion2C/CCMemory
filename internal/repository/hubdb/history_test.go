package hubdb

import (
	"context"
	"path/filepath"
	"testing"

	"agentrepo/internal/model"
)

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
	batch := model.RunnerFrame{Type: "history_batch", SessionKey: "sess", FileHeadHash: "head", EndOffset: 10, SyncedRecords: 1, Messages: []model.SyncedMessage{{LineOffset: 0, LineEndOffset: 10, MsgIndex: 0, Role: "user", Kind: "message", Text: "hello"}}}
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
