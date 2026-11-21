package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"agentrepo/internal/storage/contentfs"
	"agentrepo/internal/storage/sqlite"
)

// publishSource creates an empty source database and returns its data dir.
func publishSource(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	st, err := sqlite.Open(databasePath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	return dir
}

// addBlob writes a content object into the source store and registers it in
// blob_objects. When present is false the row is added without its file.
func addBlob(t *testing.T, dir, payload string, present bool) string {
	t.Helper()
	sum := sha256.Sum256([]byte(payload))
	digest := hex.EncodeToString(sum[:])
	if present {
		target := filepath.Join(contentfs.ObjectsDir(dir), digest[:2], digest)
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(payload), 0600); err != nil {
			t.Fatal(err)
		}
	}
	db, err := sql.Open("sqlite", databasePath(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("INSERT INTO blob_objects(sha256,size,created_at) VALUES(?,?,'2026-01-01T00:00:00Z')", digest, len(payload)); err != nil {
		t.Fatal(err)
	}
	return digest
}

func runCheckpointBackup(dir, out string) error {
	var output bytes.Buffer
	return Run(context.Background(), Config{Kind: Backup, DataDir: dir, BackupPath: out, Output: &output})
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestCheckpointBackupPublishReplacesExistingBackup(t *testing.T) {
	dir := publishSource(t)
	first := addBlob(t, dir, "first object", true)
	out := filepath.Join(t.TempDir(), "backup.db")
	if err := runCheckpointBackup(dir, out); err != nil {
		t.Fatalf("first backup: %v", err)
	}
	second := addBlob(t, dir, "second object", true)
	if err := runCheckpointBackup(dir, out); err != nil {
		t.Fatalf("replacing backup: %v", err)
	}
	report, err := sqlite.VerifyBackup(context.Background(), out)
	if err != nil || report.Integrity != "ok" || report.ForeignKeys != "ok" {
		t.Fatalf("published backup invalid: %+v %v", report, err)
	}
	for _, digest := range []string{first, second} {
		if _, err := os.Stat(filepath.Join(out+".objects", digest[:2], digest)); err != nil {
			t.Fatalf("object %s missing from published backup: %v", digest, err)
		}
	}
	entries, err := os.ReadDir(filepath.Dir(out))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !isBackupArtifact(e.Name(), filepath.Base(out)) {
			t.Fatalf("staging residue left behind: %s", e.Name())
		}
	}
}

// isBackupArtifact names every current backup output entry: the database plus the
// object CAS and the two asset trees.
func isBackupArtifact(name, base string) bool {
	return name == base || name == base+".objects" || name == base+".summaries" || name == base+".prompt-attachments"
}

func TestCheckpointBackupPublishCASFailureKeepsPreviousBackup(t *testing.T) {
	dir := publishSource(t)
	addBlob(t, dir, "kept object", true)
	out := filepath.Join(t.TempDir(), "backup.db")
	if err := runCheckpointBackup(dir, out); err != nil {
		t.Fatalf("first backup: %v", err)
	}
	before := mustRead(t, out)
	// A row whose object file is absent makes the CAS copy fail before publish.
	addBlob(t, dir, "missing object", false)
	if err := runCheckpointBackup(dir, out); err == nil {
		t.Fatal("backup with a missing content object reported success")
	}
	if !bytes.Equal(mustRead(t, out), before) {
		t.Fatal("failed backup changed the previous database")
	}
	if _, err := sqlite.VerifyBackup(context.Background(), out); err != nil {
		t.Fatalf("previous backup no longer verifies: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out + ".objects")); err != nil {
		t.Fatalf("previous objects directory removed: %v", err)
	}
	entries, err := os.ReadDir(filepath.Dir(out))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !isBackupArtifact(e.Name(), filepath.Base(out)) {
			t.Fatalf("staging residue left behind after failure: %s", e.Name())
		}
	}
}

func TestCheckpointBackupRefusesSymlinkTarget(t *testing.T) {
	dir := publishSource(t)
	victim := filepath.Join(t.TempDir(), "victim.db")
	if err := os.WriteFile(victim, []byte("victim"), 0600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "backup.db")
	if err := os.Symlink(victim, out); err != nil {
		t.Skipf("cannot create a symbolic link (Windows needs Developer Mode or an elevated shell): %v", err)
	}
	if err := runCheckpointBackup(dir, out); err == nil {
		t.Fatal("backup through a symbolic link target was accepted")
	}
	if string(mustRead(t, victim)) != "victim" {
		t.Fatal("symlink target was overwritten")
	}
	if info, err := os.Lstat(out); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("output link was replaced: %v", err)
	}
}

func TestCheckpointBackupRefusesSymlinkObjectsDirectory(t *testing.T) {
	dir := publishSource(t)
	out := filepath.Join(t.TempDir(), "backup.db")
	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, out+".objects"); err != nil {
		t.Skipf("cannot create a symbolic link (Windows needs Developer Mode or an elevated shell): %v", err)
	}
	if err := runCheckpointBackup(dir, out); err == nil {
		t.Fatal("backup with a symlinked objects directory was accepted")
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatal("refused backup still published a database")
	}
}

func TestCheckpointBackupRefusesSourceHardLink(t *testing.T) {
	dir := publishSource(t)
	source := databasePath(dir)
	before := mustRead(t, source)
	out := filepath.Join(t.TempDir(), "backup.db")
	if err := os.Link(source, out); err != nil {
		t.Skipf("cannot create a hard link on this volume: %v", err)
	}
	if err := runCheckpointBackup(dir, out); err == nil {
		t.Fatal("backup through a hard link to the source database was accepted")
	}
	if !bytes.Equal(mustRead(t, source), before) {
		t.Fatal("source database changed through the hard link")
	}
}

// A backup kept under the data directory, such as data/backups, is a valid
// layout and must keep working. Its objects go to its own sibling directory,
// not the source content store.
func TestCheckpointBackupPublishAllowsBackupInsideDataDir(t *testing.T) {
	dir := publishSource(t)
	digest := addBlob(t, dir, "inside data", true)
	casBefore := countEntries(t, contentfs.ObjectsDir(dir))
	out := filepath.Join(dir, "backups", "backup.db")
	if err := runCheckpointBackup(dir, out); err != nil {
		t.Fatalf("backup under data/backups refused: %v", err)
	}
	if _, err := sqlite.VerifyBackup(context.Background(), out); err != nil {
		t.Fatalf("backup under data/backups does not verify: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out+".objects", digest[:2], digest)); err != nil {
		t.Fatalf("object not copied beside the backup: %v", err)
	}
	if got := countEntries(t, contentfs.ObjectsDir(dir)); got != casBefore {
		t.Fatalf("source content store changed: %d entries, want %d", got, casBefore)
	}
}

func TestCheckpointBackupPublishRefusesSourceSidecarName(t *testing.T) {
	dir := publishSource(t)
	source := databasePath(dir)
	before := mustRead(t, source)
	if err := runCheckpointBackup(dir, source+"-wal"); err == nil {
		t.Fatal("backup named as the SQLite WAL sidecar was accepted")
	}
	if !bytes.Equal(mustRead(t, source), before) {
		t.Fatal("source database changed")
	}
}

func TestCheckpointBackupPublishRefusesObjectsDirIntoSourceStore(t *testing.T) {
	dir := publishSource(t)
	addBlob(t, dir, "source object", true)
	out := filepath.Join(t.TempDir(), "backup.db")
	if err := os.Symlink(contentfs.ObjectsDir(dir), out+".objects"); err != nil {
		t.Skipf("cannot create a symbolic link (Windows needs Developer Mode or an elevated shell): %v", err)
	}
	if err := runCheckpointBackup(dir, out); err == nil {
		t.Fatal("objects directory pointing into the source content store was accepted")
	}
}

func TestCheckpointBackupPublishRefusesShardDirectoryAlias(t *testing.T) {
	dir := publishSource(t)
	digest := addBlob(t, dir, "shard alias", true)
	out := filepath.Join(t.TempDir(), "backup.db")
	elsewhere := t.TempDir()
	if err := os.MkdirAll(out+".objects", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(out+".objects", digest[:2])); err != nil {
		t.Skipf("cannot create a symbolic link (Windows needs Developer Mode or an elevated shell): %v", err)
	}
	if err := runCheckpointBackup(dir, out); err == nil {
		t.Fatal("backup through a symlinked shard directory was accepted")
	}
	entries, err := os.ReadDir(elsewhere)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("copy wrote through the shard alias: %d entries", len(entries))
	}
}

func TestCheckpointBackupPublishRefusesObjectFileAlias(t *testing.T) {
	dir := publishSource(t)
	digest := addBlob(t, dir, "object alias", true)
	out := filepath.Join(t.TempDir(), "backup.db")
	shard := filepath.Join(out+".objects", digest[:2])
	if err := os.MkdirAll(shard, 0700); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("victim"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(shard, digest)); err != nil {
		t.Skipf("cannot create a symbolic link (Windows needs Developer Mode or an elevated shell): %v", err)
	}
	if err := runCheckpointBackup(dir, out); err == nil {
		t.Fatal("object destination that is a symbolic link was accepted")
	}
	if string(mustRead(t, victim)) != "victim" {
		t.Fatal("object alias target was overwritten")
	}
}

// A valid object left by the previous backup is reused, not rewritten.
func TestCheckpointBackupPublishReusesValidObject(t *testing.T) {
	dir := publishSource(t)
	digest := addBlob(t, dir, "reused object", true)
	out := filepath.Join(t.TempDir(), "backup.db")
	if err := runCheckpointBackup(dir, out); err != nil {
		t.Fatalf("first backup: %v", err)
	}
	objPath := filepath.Join(out+".objects", digest[:2], digest)
	first, err := os.Stat(objPath)
	if err != nil {
		t.Fatal(err)
	}
	addBlob(t, dir, "second object", true)
	if err := runCheckpointBackup(dir, out); err != nil {
		t.Fatalf("second backup: %v", err)
	}
	second, err := os.Stat(objPath)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(first, second) {
		t.Fatal("valid existing object was rewritten instead of reused")
	}
}

// After the database is published, a directory sync failure must be reported
// as a published-but-unconfirmed state. It must not claim the old backup still
// stands.
func TestCheckpointBackupPublishReportsUnconfirmedDurability(t *testing.T) {
	dir := publishSource(t)
	addBlob(t, dir, "first generation", true)
	out := filepath.Join(t.TempDir(), "backup.db")
	if err := runCheckpointBackup(dir, out); err != nil {
		t.Fatalf("first backup: %v", err)
	}
	second := addBlob(t, dir, "second generation", true)
	original := syncPublished
	syncPublished = func(*os.Root) error { return errors.New("injected directory sync failure") }
	t.Cleanup(func() { syncPublished = original })
	err := runCheckpointBackup(dir, out)
	if err == nil {
		t.Fatal("directory sync failure was reported as success")
	}
	if !strings.Contains(err.Error(), "已发布") || !strings.Contains(err.Error(), "持久性未确认") {
		t.Fatalf("error does not describe the published state: %v", err)
	}
	if _, verr := sqlite.VerifyBackup(context.Background(), out); verr != nil {
		t.Fatalf("published database does not verify: %v", verr)
	}
	if _, serr := os.Stat(filepath.Join(out+".objects", second[:2], second)); serr != nil {
		t.Fatalf("new generation's object missing after publish: %v", serr)
	}
}

func countEntries(t *testing.T, dir string) int {
	t.Helper()
	count := 0
	err := filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		count++
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return count
}

// Two independently locked source data directories may still select the same
// output. Their immutable CAS merge must support either database winning.
func TestCheckpointBackupConcurrentSourcesShareOutput(t *testing.T) {
	first, second := publishSource(t), publishSource(t)
	shared := addBlob(t, first, "shared immutable object", true)
	addBlob(t, second, "shared immutable object", true)
	a := addBlob(t, first, "first source only", true)
	b := addBlob(t, second, "second source only", true)
	out := filepath.Join(t.TempDir(), "backup.db")
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, source := range []string{first, second} {
		st, err := sqlite.Open(databasePath(source))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		go func(source string, st *sqlite.Store) {
			<-start
			results <- backupCheckpointBundle(context.Background(), st, Config{DataDir: source, BackupPath: out})
		}(source, st)
	}
	close(start)
	for i := 0; i < 2; i++ {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if _, err := sqlite.VerifyBackup(context.Background(), out); err != nil {
		t.Fatal(err)
	}
	for _, digest := range []string{shared, a, b} {
		got := mustRead(t, filepath.Join(out+".objects", digest[:2], digest))
		sum := sha256.Sum256(got)
		if hex.EncodeToString(sum[:]) != digest {
			t.Fatalf("invalid merged object %s", digest)
		}
	}
}

// These handles are the primitive used for the output parent, objects root,
// and each shard. An attacker replacing an already opened pathname must not
// redirect either temporary-file creation or final rename to a victim tree.
func TestCheckpointBackupPinnedDirectoryCannotRedirectWrites(t *testing.T) {
	for _, depth := range []int{0, 1, 2} {
		t.Run(string(rune('0'+depth)), func(t *testing.T) {
			base := t.TempDir()
			dir := filepath.Join(base, "output")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			root, err := openCheckedRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			for i := 0; i < depth; i++ {
				next, err := openBackupChild(root, "child")
				if err != nil {
					t.Fatal(err)
				}
				defer next.Close()
				root = next
				dir = filepath.Join(dir, "child")
			}
			moved := dir + ".moved"
			victim := t.TempDir()
			renamed := os.Rename(dir, moved)
			if renamed != nil {
				if runtime.GOOS != "windows" {
					t.Fatal(renamed)
				}
				// Windows may deny moving a directory while its handle is open. That
				// exclusion is also safe and must not be mistaken for an untested skip.
				t.Logf("Windows denied moving the pinned directory: %v", renamed)
				moved = dir
			} else {
				if err := os.Symlink(victim, dir); err != nil {
					t.Skipf("cannot create a symbolic link: %v", err)
				}
			}
			f, name, err := createBackupTemp(root)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteString("pinned"); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			if err := replaceBackupFile(root, name, "published"); err != nil {
				t.Fatal(err)
			}
			if string(mustRead(t, filepath.Join(moved, "published"))) != "pinned" {
				t.Fatal("write lost")
			}
			entries, err := os.ReadDir(victim)
			if err != nil || len(entries) != 0 {
				t.Fatalf("writes escaped to victim: %v %v", entries, err)
			}
		})
	}
}

func TestCheckpointBackupRefusesWindowsJunctions(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows junction regression")
	}
	for _, shardAlias := range []bool{false, true} {
		label := "objects"
		if shardAlias {
			label = "shard"
		}
		t.Run(label, func(t *testing.T) {
			source := publishSource(t)
			digest := addBlob(t, source, "junction object", true)
			out := filepath.Join(t.TempDir(), "backup.db")
			target := out + ".objects"
			if shardAlias {
				if err := os.Mkdir(target, 0700); err != nil {
					t.Fatal(err)
				}
				target = filepath.Join(target, digest[:2])
			}
			victim := t.TempDir()
			output, err := exec.Command("cmd", "/c", "mklink", "/J", target, victim).CombinedOutput()
			if err != nil {
				t.Fatalf("create junction: %v %s", err, output)
			}
			if err := runCheckpointBackup(source, out); err == nil {
				t.Fatal("junction accepted")
			}
			if _, err := os.Stat(out); !os.IsNotExist(err) {
				t.Fatalf("database published: %v", err)
			}
			entries, err := os.ReadDir(victim)
			if err != nil || len(entries) != 0 {
				t.Fatalf("writes escaped through junction: %v %v", entries, err)
			}
		})
	}
}

func TestCheckpointBackupRenameCannotWriteThroughLateFileAlias(t *testing.T) {
	dir := t.TempDir()
	root, err := openCheckedRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("untouched"), 0600); err != nil {
		t.Fatal(err)
	}
	staged, name, err := createBackupTemp(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := staged.WriteString("replacement"); err != nil {
		t.Fatal(err)
	}
	if err := staged.Close(); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(dir, "published")
	if err := os.Symlink(victim, dest); err != nil {
		t.Skipf("cannot create a symbolic link: %v", err)
	}
	if err := replaceBackupFile(root, name, "published"); err != nil {
		t.Fatal(err)
	}
	if string(mustRead(t, victim)) != "untouched" {
		t.Fatal("late symlink changed victim contents")
	}
	if string(mustRead(t, dest)) != "replacement" {
		t.Fatal("replacement missing")
	}
}

// A stable parent handle is insufficient when the populated objects directory
// is detached and a fresh, empty ordinary directory takes its public name.
func TestCheckpointBackupPublishRefusesDetachedObjectsRoot(t *testing.T) {
	source := publishSource(t)
	addBlob(t, source, "old valid object", true)
	out := filepath.Join(t.TempDir(), "backup.db")
	if err := runCheckpointBackup(source, out); err != nil {
		t.Fatal(err)
	}
	before := mustRead(t, out)
	parent, err := openCheckedRoot(filepath.Dir(out))
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	objects, err := openBackupChild(parent, filepath.Base(out)+".objects")
	if err != nil {
		t.Fatal(err)
	}
	defer objects.Close()
	staged, name, err := createBackupTemp(parent)
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Remove(name)
	if _, err := staged.WriteString("new database must not publish"); err != nil {
		t.Fatal(err)
	}
	if err := staged.Close(); err != nil {
		t.Fatal(err)
	}
	objectName := filepath.Base(out) + ".objects"
	if err := parent.Rename(objectName, objectName+".old"); err != nil {
		t.Fatal(err)
	}
	if err := parent.Mkdir(objectName, 0700); err != nil {
		t.Fatal(err)
	}
	err = publishCheckpointBackup(parent, objects, name, Config{DataDir: source, BackupPath: out}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "对象目录在发布前发生变化") {
		t.Fatalf("detached root accepted: %v", err)
	}
	if !bytes.Equal(mustRead(t, out), before) {
		t.Fatal("detached object root changed the old database")
	}
}

func TestCheckpointBackupPublishRefusesReplacedShardOrObject(t *testing.T) {
	for _, replaceShard := range []bool{true, false} {
		label := "object"
		if replaceShard {
			label = "shard"
		}
		t.Run(label, func(t *testing.T) {
			source := publishSource(t)
			payload := "original immutable object"
			digest := addBlob(t, source, payload, true)
			out := filepath.Join(t.TempDir(), "backup.db")
			if err := runCheckpointBackup(source, out); err != nil {
				t.Fatal(err)
			}
			before := mustRead(t, out)
			parent, err := openCheckedRoot(filepath.Dir(out))
			if err != nil {
				t.Fatal(err)
			}
			defer parent.Close()
			objects, err := openBackupChild(parent, filepath.Base(out)+".objects")
			if err != nil {
				t.Fatal(err)
			}
			defer objects.Close()
			copied := make(map[string]os.FileInfo)
			if err := copySnapshotObjectsRoot(context.Background(), out, contentfs.ObjectsDir(source), objects, nil, copied); err != nil {
				t.Fatal(err)
			}
			staged, name, err := createBackupTemp(parent)
			if err != nil {
				t.Fatal(err)
			}
			defer parent.Remove(name)
			if _, err := staged.WriteString("must not publish"); err != nil {
				t.Fatal(err)
			}
			if err := staged.Close(); err != nil {
				t.Fatal(err)
			}
			if replaceShard {
				if err := objects.Rename(digest[:2], digest[:2]+".old"); err != nil {
					t.Fatal(err)
				}
				if err := objects.Mkdir(digest[:2], 0700); err != nil {
					t.Fatal(err)
				}
			} else {
				shard, err := objects.OpenRoot(digest[:2])
				if err != nil {
					t.Fatal(err)
				}
				defer shard.Close()
				if err := shard.Rename(digest, digest+".old"); err != nil {
					t.Fatal(err)
				}
				// A replacement with the expected size must still fail by inode identity.
				if err := shard.WriteFile(digest, []byte(strings.Repeat("x", len(payload))), 0600); err != nil {
					t.Fatal(err)
				}
			}
			err = publishCheckpointBackup(parent, objects, name, Config{DataDir: source, BackupPath: out}, copied, nil)
			if err == nil || !strings.Contains(err.Error(), "备份对象在发布前发生变化") {
				t.Fatalf("replaced entry accepted: %v", err)
			}
			if !bytes.Equal(mustRead(t, out), before) {
				t.Fatal("replaced object entry changed the old database")
			}
			if string(mustRead(t, filepath.Join(contentfs.ObjectsDir(source), digest[:2], digest))) != payload {
				t.Fatal("source object changed")
			}
		})
	}
}
