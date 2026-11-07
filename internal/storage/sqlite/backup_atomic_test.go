package sqlite

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const backupAtomicTempPrefix = ".agentrepo-backup-"

func backupAtomicRead(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return raw
}

func backupAtomicNoTemp(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir %s: %v", dir, err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), backupAtomicTempPrefix) {
			t.Fatalf("backup temp file %q was not cleaned up", entry.Name())
		}
	}
}

func backupAtomicSeed(t *testing.T, s *Store, sessionKey string) {
	t.Helper()
	if _, err := s.write.Exec(`INSERT INTO sessions (device_id,session_key,agent,native_id,title,cwd,project,updated_at,size,file_path,home,repo_key,repo_name,local_only) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, s.DeviceID(), sessionKey, "codex", "id", "title", "/repo", "/repo", now(), 0, "", "", "git:host/repo", "repo", 0); err != nil {
		t.Fatalf("seed session: %v", err)
	}
}

func backupAtomicMakeGood(t *testing.T, s *Store, out string) []byte {
	t.Helper()
	if err := s.BackupTo(context.Background(), out); err != nil {
		t.Fatalf("initial backup: %v", err)
	}
	if _, err := VerifyBackup(context.Background(), out); err != nil {
		t.Fatalf("initial backup verification: %v", err)
	}
	return backupAtomicRead(t, out)
}

func TestBackupToAtomicallyReplacesWithVerifiedPrivateDatabase(t *testing.T) {
	root := t.TempDir()
	s := openAt(t, filepath.Join(root, "source", "agentrepo.db"))
	backupAtomicSeed(t, s, "backup-atomic")
	out := filepath.Join(root, "backup.db")
	if err := os.WriteFile(out, []byte("previous backup bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	sourceBefore := backupAtomicRead(t, s.Path())
	oldBytes := backupAtomicRead(t, out)

	if err := s.BackupTo(context.Background(), out); err != nil {
		t.Fatalf("BackupTo: %v", err)
	}
	report, err := VerifyBackup(context.Background(), out)
	if err != nil {
		t.Fatalf("VerifyBackup: %v", err)
	}
	if report.Integrity != "ok" || report.ForeignKeys != "ok" {
		t.Fatalf("replacement is not a verified database: %+v", report)
	}
	if report.Sessions != 1 {
		t.Fatalf("replacement lost rows: %+v", report)
	}
	if bytes.Equal(oldBytes, backupAtomicRead(t, out)) {
		t.Fatal("BackupTo did not replace the previous backup")
	}
	if sourceAfter := backupAtomicRead(t, s.Path()); !bytes.Equal(sourceBefore, sourceAfter) {
		t.Fatal("BackupTo changed the source database")
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(out)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("backup mode = %04o, want 0600", got)
		}
	}
	backupAtomicNoTemp(t, root)
}

func TestBackupToPreservesExistingBackupWhenVacuumFails(t *testing.T) {
	root := t.TempDir()
	s := openAt(t, filepath.Join(root, "source", "agentrepo.db"))
	out := filepath.Join(root, "backup.db")
	before := backupAtomicMakeGood(t, s, out)

	// Closing the writer makes VACUUM INTO fail after the temporary snapshot
	// path has been created, which is the failure the old implementation turned
	// into data loss by removing out first.
	if err := s.write.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}
	if err := s.BackupTo(context.Background(), out); err == nil {
		t.Fatal("BackupTo succeeded with a closed source database")
	}
	if after := backupAtomicRead(t, out); !bytes.Equal(before, after) {
		t.Fatal("failed VACUUM changed the existing backup")
	}
	backupAtomicNoTemp(t, root)

	// A fully closed store must also fail without touching out.
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	if err := s.BackupTo(context.Background(), out); err == nil {
		t.Fatal("BackupTo succeeded on a closed store")
	}
	if after := backupAtomicRead(t, out); !bytes.Equal(before, after) {
		t.Fatal("closed store changed the existing backup")
	}
	backupAtomicNoTemp(t, root)
}

func TestBackupToPreservesExistingBackupWhenContextCancelled(t *testing.T) {
	root := t.TempDir()
	s := openAt(t, filepath.Join(root, "source", "agentrepo.db"))
	out := filepath.Join(root, "backup.db")
	before := backupAtomicMakeGood(t, s, out)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.BackupTo(ctx, out); err == nil {
		t.Fatal("BackupTo succeeded with a cancelled context")
	}
	if after := backupAtomicRead(t, out); !bytes.Equal(before, after) {
		t.Fatal("cancelled backup changed the existing backup")
	}
	backupAtomicNoTemp(t, root)
}

func TestBackupToPreservesExistingBackupWhenVerificationFails(t *testing.T) {
	root := t.TempDir()
	s := openAt(t, filepath.Join(root, "source", "agentrepo.db"))
	out := filepath.Join(root, "backup.db")
	before := backupAtomicMakeGood(t, s, out)

	// Create a real foreign-key violation in the source. Disable enforcement
	// only for this fixture so VACUUM INTO can copy it; verification reopens the
	// snapshot with foreign_keys(ON) and must refuse to publish it.
	if _, err := s.write.Exec("PRAGMA foreign_keys=OFF"); err != nil {
		t.Fatalf("disable foreign keys: %v", err)
	}
	if _, err := s.write.Exec(`INSERT INTO session_messages (device_id,session_key,repo_key,line_offset,line_end_offset,msg_index,msg_seq,role,kind,text,timestamp,created_at) VALUES ('missing-device','missing-session','',0,0,0,1,'user','message','orphan','',?)`, now()); err != nil {
		t.Fatalf("insert foreign-key violation: %v", err)
	}

	err := s.BackupTo(context.Background(), out)
	if err == nil {
		t.Fatal("BackupTo published a snapshot that fails foreign-key verification")
	}
	if !strings.Contains(err.Error(), "完整性校验失败") {
		t.Fatalf("BackupTo failed before verification: %v", err)
	}
	if after := backupAtomicRead(t, out); !bytes.Equal(before, after) {
		t.Fatal("failed verification changed the existing backup")
	}
	backupAtomicNoTemp(t, root)
}

func TestBackupToPreservesExistingBackupWhenRenameFails(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("an open destination does not block rename outside Windows")
	}
	root := t.TempDir()
	s := openAt(t, filepath.Join(root, "source", "agentrepo.db"))
	out := filepath.Join(root, "backup.db")
	before := backupAtomicMakeGood(t, s, out)

	// Windows refuses to replace a file that another handle has open. The
	// verified temporary file must be discarded while the old backup survives.
	hold, err := os.Open(out)
	if err != nil {
		t.Fatalf("open old backup: %v", err)
	}
	defer func() { _ = hold.Close() }()
	if err := s.BackupTo(context.Background(), out); err == nil {
		t.Fatal("BackupTo succeeded while the destination was locked")
	}
	if after := backupAtomicRead(t, out); !bytes.Equal(before, after) {
		t.Fatal("failed rename changed the existing backup")
	}
	backupAtomicNoTemp(t, root)
}

func TestBackupToRefusesSourceAliasesAndNonRegularDestinations(t *testing.T) {
	root := t.TempDir()
	s := openAt(t, filepath.Join(root, "source", "agentrepo.db"))
	sourceBefore := backupAtomicRead(t, s.Path())

	for _, alias := range []string{
		s.Path(),
		s.Path() + string(os.PathSeparator) + ".",
	} {
		if err := s.BackupTo(context.Background(), alias); err == nil {
			t.Fatalf("BackupTo accepted source alias %q", alias)
		}
	}
	if after := backupAtomicRead(t, s.Path()); !bytes.Equal(sourceBefore, after) {
		t.Fatal("source alias check changed the database")
	}

	link := filepath.Join(root, "hardlink.db")
	if err := os.Link(s.Path(), link); err == nil {
		if err := s.BackupTo(context.Background(), link); err == nil {
			t.Fatal("BackupTo accepted a hardlink to the source database")
		}
		if after := backupAtomicRead(t, s.Path()); !bytes.Equal(sourceBefore, after) {
			t.Fatal("hardlink alias check changed the database")
		}
	}

	dir := filepath.Join(root, "backup-dir")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := s.BackupTo(context.Background(), dir); err == nil {
		t.Fatal("BackupTo accepted a directory as the destination")
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		t.Fatalf("destination directory was replaced: info=%v err=%v", info, err)
	}
	backupAtomicNoTemp(t, root)
}
