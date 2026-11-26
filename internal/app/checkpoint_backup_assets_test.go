package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/promptattachments"
	"agentrepo/internal/storage/contentfs"
	"agentrepo/internal/storage/sqlite"
)

const assetTestSession = "device:a:session"

func assetPromptStore(dataDir string) *promptattachments.Store {
	return promptattachments.New(filepath.Join(dataDir, "hub", "prompt-attachments"))
}

func putSummaryFixture(t *testing.T, dataDir, body string) string {
	t.Helper()
	digest, err := contentfs.NewSummaryStore(dataDir).PutSummary(context.Background(), []byte(body))
	if err != nil {
		t.Fatalf("put summary: %v", err)
	}
	return digest.SHA256
}

func putAttachmentFixture(t *testing.T, dataDir, name string, payload []byte) promptattachments.Attachment {
	t.Helper()
	attachment, err := assetPromptStore(dataDir).Put(bytes.NewReader(payload), int64(len(payload)), assetTestSession, name, "image/png")
	if err != nil {
		t.Fatalf("put attachment: %v", err)
	}
	return attachment
}

func readAssetManifestFile(t *testing.T, path string) backupAssetManifest {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var manifest backupAssetManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	return manifest
}

func backupAssetPath(backup, kind string) string {
	return backup + backupAssetSuffix(kind)
}

// TestCheckpointBackupRestoreRoundTripsSummariesAndAttachments is the P1-9
// acceptance test: a backup must carry Hub handoff summaries and prompt
// attachments, verify them against their manifests, and restore them atomically
// into a fresh data directory.
func TestCheckpointBackupRestoreRoundTripsSummariesAndAttachments(t *testing.T) {
	ctx := context.Background()
	source := publishSource(t)
	summaryBody := `# 摘要

- 目标：把会话交给另一个 Agent。
`
	summaryDigest := putSummaryFixture(t, source, summaryBody)
	image := []byte("\x89PNG\r\n\x1a\nfake-image-bytes")
	attachment := putAttachmentFixture(t, source, "截图 1.png", image)

	backup := filepath.Join(t.TempDir(), "backup.db")
	if err := runCheckpointBackup(source, backup); err != nil {
		t.Fatalf("backup: %v", err)
	}
	for _, kind := range backupAssetKinds() {
		manifest := readAssetManifestFile(t, filepath.Join(backupAssetPath(backup, kind), backupAssetManifestName))
		if manifest.Version != backupAssetFormatVersion || manifest.Kind != kind {
			t.Fatalf("%s manifest = %+v", kind, manifest)
		}
		if len(manifest.Files) == 0 {
			t.Fatalf("%s manifest has no files", kind)
		}
	}
	manifest := readAssetManifestFile(t, filepath.Join(backupAssetPath(backup, backupAssetSummaries), backupAssetManifestName))
	if len(manifest.Files) != 1 || manifest.Files[0].Path != summaryDigest[:2]+"/"+summaryDigest {
		t.Fatalf("summary manifest = %+v", manifest)
	}

	restored := t.TempDir()
	if _, err := restoreCheckpointBundle(ctx, Config{DataDir: restored, RestorePath: backup}); err != nil {
		t.Fatalf("restore: %v", err)
	}
	body, err := contentfs.NewSummaryStore(restored).GetSummary(ctx, summaryDigest)
	if err != nil || string(body) != summaryBody {
		t.Fatalf("restored summary = %q, %v", body, err)
	}
	got, reader, err := assetPromptStore(restored).Open(assetTestSession, attachment.SHA256)
	if err != nil {
		t.Fatalf("open restored attachment: %v", err)
	}
	payload, err := io.ReadAll(reader)
	reader.Close()
	if err != nil || !bytes.Equal(payload, image) {
		t.Fatalf("restored attachment = %q, %v", payload, err)
	}
	if got.Name != "截图 1.png" || got.Size != int64(len(image)) || got.MIME != "image/png" {
		t.Fatalf("restored attachment metadata = %+v", got)
	}
}

// A tampered asset fails its manifest check and leaves the destination data
// directory untouched: no database, and no partially installed asset tree.
func TestCheckpointBackupRestoreRejectsTamperedAssetAtomically(t *testing.T) {
	ctx := context.Background()
	source := publishSource(t)
	summaryDigest := putSummaryFixture(t, source, "trusted summary body")
	backup := filepath.Join(t.TempDir(), "backup.db")
	if err := runCheckpointBackup(source, backup); err != nil {
		t.Fatalf("backup: %v", err)
	}
	tampered := filepath.Join(backup+backupAssetSuffix(backupAssetSummaries), summaryDigest[:2], summaryDigest)
	raw, err := os.ReadFile(tampered)
	if err != nil {
		t.Fatal(err)
	}
	changed := append([]byte(nil), raw...)
	changed[0] ^= 0xff
	if err := os.WriteFile(tampered, changed, 0600); err != nil {
		t.Fatal(err)
	}

	restored := t.TempDir()
	sentinel := filepath.Join(restored, "hub", "handoff-summaries", "sentinel")
	if err := os.MkdirAll(filepath.Dir(sentinel), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sentinel, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := restoreCheckpointBundle(ctx, Config{DataDir: restored, RestorePath: backup}); err == nil {
		t.Fatal("tampered summary accepted")
	}
	if _, err := os.Stat(databasePath(restored)); !os.IsNotExist(err) {
		t.Fatal("failed restore installed the database")
	}
	if body, err := os.ReadFile(sentinel); err != nil || string(body) != "keep" {
		t.Fatalf("failed restore changed the destination summary tree: %q %v", body, err)
	}
}

// A backup from the earlier format has no asset siblings. Restore must accept it
// and leave the destination asset trees alone rather than deleting them.
func TestCheckpointBackupRestoreAcceptsLegacyFormat(t *testing.T) {
	ctx := context.Background()
	source := publishSource(t)
	putSummaryFixture(t, source, "summary only in the new format")
	backup := filepath.Join(t.TempDir(), "backup.db")
	if err := runCheckpointBackup(source, backup); err != nil {
		t.Fatalf("backup: %v", err)
	}
	for _, kind := range backupAssetKinds() {
		if err := os.RemoveAll(backupAssetPath(backup, kind)); err != nil {
			t.Fatal(err)
		}
	}
	restored := t.TempDir()
	sentinel := filepath.Join(restored, "hub", "handoff-summaries", "existing")
	if err := os.MkdirAll(filepath.Dir(sentinel), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sentinel, []byte("existing"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := restoreCheckpointBundle(ctx, Config{DataDir: restored, RestorePath: backup}); err != nil {
		t.Fatalf("legacy restore: %v", err)
	}
	if _, err := os.Stat(databasePath(restored)); err != nil {
		t.Fatalf("legacy restore did not install the database: %v", err)
	}
	if body, err := os.ReadFile(sentinel); err != nil || string(body) != "existing" {
		t.Fatalf("legacy restore replaced the destination asset tree: %q %v", body, err)
	}
}

// A manifest path that escapes the asset root is rejected before any filesystem
// write, even when the rest of the manifest is valid.
func TestCheckpointBackupRestoreRejectsUnsafeManifestPath(t *testing.T) {
	ctx := context.Background()
	source := publishSource(t)
	putSummaryFixture(t, source, "summary body")
	backup := filepath.Join(t.TempDir(), "backup.db")
	if err := runCheckpointBackup(source, backup); err != nil {
		t.Fatalf("backup: %v", err)
	}
	manifestPath := filepath.Join(backupAssetPath(backup, backupAssetSummaries), backupAssetManifestName)
	manifest := readAssetManifestFile(t, manifestPath)
	manifest.Files = append(manifest.Files, backupAssetEntry{Path: "../escape", SHA256: strings.Repeat("a", 64), Size: 1})
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	restored := t.TempDir()
	_, err = restoreCheckpointBundle(ctx, Config{DataDir: restored, RestorePath: backup})
	if err == nil || !strings.Contains(err.Error(), "路径不安全") {
		t.Fatalf("unsafe manifest path err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(restored), "escape")); !os.IsNotExist(err) {
		t.Fatal("unsafe manifest path wrote outside the staging tree")
	}
}

// Install and rollback are the atomic swap mechanism: the previous asset trees
// stay parked as ".restore.old" until the database restore commits, so a failed
// database restore can put them back exactly as they were.
func TestInstallBackupAssetsRollsBackToPreviousTrees(t *testing.T) {
	cfg := Config{DataDir: t.TempDir()}
	stage := t.TempDir()
	summaryDigest := strings.Repeat("ab", 32)
	stagedSummary := filepath.Join(stage, "assets", backupAssetSummaries, summaryDigest[:2], summaryDigest)
	if err := os.MkdirAll(filepath.Dir(stagedSummary), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stagedSummary, []byte(`{"version":1,"kind":"summaries","files":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	attachmentDigest := strings.Repeat("cd", 32)
	stagedObject := filepath.Join(stage, "assets", backupAssetAttachments, "objects", attachmentDigest)
	if err := os.MkdirAll(filepath.Dir(stagedObject), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stagedObject, []byte("new object"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, kind := range backupAssetKinds() {
		dir := assetTargetDir(kind, cfg.DataDir)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "previous"), []byte(kind), 0600); err != nil {
			t.Fatal(err)
		}
	}

	rollback, commit, err := installBackupAssets(cfg, stage, nil)
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	summaryTarget := assetTargetDir(backupAssetSummaries, cfg.DataDir)
	if body, err := os.ReadFile(filepath.Join(summaryTarget, summaryDigest[:2], summaryDigest)); err != nil || len(body) == 0 {
		t.Fatalf("installed summary tree = %v", err)
	}
	if _, err := os.Stat(filepath.Join(summaryTarget, "previous")); !os.IsNotExist(err) {
		t.Fatal("old tree still at the live path before commit")
	}
	if err := rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	for _, kind := range backupAssetKinds() {
		dir := assetTargetDir(kind, cfg.DataDir)
		if body, err := os.ReadFile(filepath.Join(dir, "previous")); err != nil || string(body) != kind {
			t.Fatalf("rollback did not restore %s: %q %v", kind, body, err)
		}
	}
	if _, err := os.Stat(filepath.Join(summaryTarget, summaryDigest[:2], summaryDigest)); !os.IsNotExist(err) {
		t.Fatal("rollback left the staged tree installed")
	}

	// A successful restore commits by deleting the parked previous trees.
	for _, kind := range backupAssetKinds() {
		dir := filepath.Join(stage, "assets", kind)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "staged"), []byte(kind), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := installBackupAssets(cfg, stage, nil); err != nil {
		t.Fatalf("reinstall: %v", err)
	}
	if err := commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	for _, kind := range backupAssetKinds() {
		if _, err := os.Stat(assetTargetDir(kind, cfg.DataDir) + ".restore.old"); !os.IsNotExist(err) {
			t.Fatalf("commit left the old %s tree behind", kind)
		}
	}
}

// A backup output whose asset sibling would overlap the live asset tree is
// refused, so the walker can never read its own output.
func TestCheckpointBackupRefusesAssetOutputInsideSourceTree(t *testing.T) {
	source := publishSource(t)
	putSummaryFixture(t, source, "summary body")
	out := filepath.Join(source, "hub", "handoff-summaries", "backup.db")
	if err := runCheckpointBackup(source, out); err == nil {
		t.Fatal("backup output inside the source summary tree was accepted")
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatal("refused backup published a database")
	}
}

// Restore must refuse a backup whose asset tree lies inside the destination tree
// it would replace: installing would rename or delete the backup mid-read.
func TestCheckpointBackupRestoreRefusesBackupInsideTargetTree(t *testing.T) {
	ctx := context.Background()
	source := publishSource(t)
	putSummaryFixture(t, source, "summary body")
	backup := filepath.Join(t.TempDir(), "backup.db")
	if err := runCheckpointBackup(source, backup); err != nil {
		t.Fatalf("backup: %v", err)
	}
	restored := t.TempDir()
	inside := filepath.Join(restored, "hub", "prompt-attachments")
	if err := os.MkdirAll(inside, 0700); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(inside, "backup.db")
	for _, suffix := range []string{"", ".objects", backupAssetSuffix(backupAssetSummaries), backupAssetSuffix(backupAssetAttachments)} {
		if err := os.Rename(backup+suffix, moved+suffix); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := restoreCheckpointBundle(ctx, Config{DataDir: restored, RestorePath: moved}); err == nil {
		t.Fatal("restore read a backup nested inside the destination asset tree")
	}
}

// A crash after the asset trees were swapped but before the database was
// replaced leaves hub/.restore-pending.json behind. Startup recovery must put
// the previous trees back, leave the untouched database alone, clear the marker,
// and be safe to run again.
func TestRecoverPendingRestoreRollsBackAssetsBeforeDatabaseSwap(t *testing.T) {
	dataDir := t.TempDir()
	db := databasePath(dataDir)
	if err := os.MkdirAll(filepath.Dir(db), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(db, []byte("old-database"), 0600); err != nil {
		t.Fatal(err)
	}
	marker := restorePending{
		Version:      restorePendingFormatVersion,
		Phase:        restorePhaseAssets,
		BackupPath:   filepath.Join(t.TempDir(), "backup.db"),
		RollbackDirs: map[string]string{},
		CreatedAt:    time.Now().UTC(),
	}
	for _, kind := range backupAssetKinds() {
		target := assetTargetDir(kind, dataDir)
		old := target + ".restore.old"
		if err := os.MkdirAll(old, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(old, "old-"+kind), []byte("old"), 0600); err != nil {
			t.Fatal(err)
		}
		// The crash window: the new tree is already live, the old one parked.
		if err := os.MkdirAll(target, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(target, "new-"+kind), []byte("new"), 0600); err != nil {
			t.Fatal(err)
		}
		marker.RollbackDirs[kind] = old
	}
	if err := writeRestorePending(dataDir, marker); err != nil {
		t.Fatal(err)
	}

	if err := recoverPendingRestore(dataDir); err != nil {
		t.Fatalf("recover: %v", err)
	}
	for _, kind := range backupAssetKinds() {
		target := assetTargetDir(kind, dataDir)
		if body, err := os.ReadFile(filepath.Join(target, "old-"+kind)); err != nil || string(body) != "old" {
			t.Fatalf("restored %s old tree = %q %v", kind, body, err)
		}
		if _, err := os.Stat(filepath.Join(target, "new-"+kind)); !os.IsNotExist(err) {
			t.Fatalf("recover left the new %s tree installed", kind)
		}
		if _, err := os.Stat(target + ".restore.old"); !os.IsNotExist(err) {
			t.Fatalf("recover left the parked %s tree behind", kind)
		}
	}
	if body, err := os.ReadFile(db); err != nil || string(body) != "old-database" {
		t.Fatalf("phase swapping_assets touched the database: %q %v", body, err)
	}
	if _, err := os.Stat(restorePendingPath(dataDir)); !os.IsNotExist(err) {
		t.Fatal("recover did not clear the marker")
	}
	// Idempotent: a second startup with no marker is a no-op.
	if err := recoverPendingRestore(dataDir); err != nil {
		t.Fatalf("second recover: %v", err)
	}
}

// A marker that cannot be proven complete must stop startup with a repair hint,
// not guess at a data directory whose assets/database may be mismatched.
func TestRecoverPendingRestoreRefusesIncompleteSnapshot(t *testing.T) {
	dataDir := t.TempDir()
	marker := restorePending{
		Version:      restorePendingFormatVersion,
		Phase:        restorePhaseDB,
		BackupPath:   filepath.Join(t.TempDir(), "backup.db"),
		DBBackupPath: databaseRestoreBackupPath(dataDir),
		CreatedAt:    time.Now().UTC(),
	}
	if err := writeRestorePending(dataDir, marker); err != nil {
		t.Fatal(err)
	}
	err := recoverPendingRestore(dataDir)
	if err == nil || !strings.Contains(err.Error(), "拒绝启动") || !strings.Contains(err.Error(), "数据库快照缺失") {
		t.Fatalf("incomplete marker err = %v", err)
	}
	if _, statErr := os.Stat(restorePendingPath(dataDir)); statErr != nil {
		t.Fatalf("failed recovery removed the marker: %v", statErr)
	}
}

func TestRecoverPendingRestoreRefusesCorruptMarker(t *testing.T) {
	dataDir := t.TempDir()
	path := restorePendingPath(dataDir)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{not-json"), 0600); err != nil {
		t.Fatal(err)
	}
	err := recoverPendingRestore(dataDir)
	if err == nil || !strings.Contains(err.Error(), "标记无效") {
		t.Fatalf("corrupt marker err = %v", err)
	}
}

// A normal startup has no marker and must not create the hub directory or any
// other file just to prove that.
func TestRecoverPendingRestoreWithoutMarkerCreatesNothing(t *testing.T) {
	dataDir := t.TempDir()
	if err := recoverPendingRestore(dataDir); err != nil {
		t.Fatalf("recover without marker: %v", err)
	}
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("no-marker recovery created %d entries", len(entries))
	}
}

// A failed database swap after the asset swap must restore both sides and leave
// no marker behind, so the next startup does not roll back a second time.
func TestCheckpointBackupRestoreRollsBackAssetsAndDatabaseOnInstallFailure(t *testing.T) {
	ctx := context.Background()
	source := publishSource(t)
	firstDigest := putSummaryFixture(t, source, "summary before")
	firstBackup := filepath.Join(t.TempDir(), "first.db")
	if err := runCheckpointBackup(source, firstBackup); err != nil {
		t.Fatalf("first backup: %v", err)
	}
	restored := t.TempDir()
	if _, err := restoreCheckpointBundle(ctx, Config{DataDir: restored, RestorePath: firstBackup}); err != nil {
		t.Fatalf("baseline restore: %v", err)
	}
	beforeDB := append([]byte(nil), mustRead(t, databasePath(restored))...)

	secondDigest := putSummaryFixture(t, source, "summary after")
	secondBackup := filepath.Join(t.TempDir(), "second.db")
	if err := runCheckpointBackup(source, secondBackup); err != nil {
		t.Fatalf("second backup: %v", err)
	}

	original := restoreDatabase
	restoreDatabase = func(context.Context, string, string) (sqlite.BackupReport, error) {
		return sqlite.BackupReport{}, errInjectedRestoreFailure
	}
	t.Cleanup(func() { restoreDatabase = original })

	if _, err := restoreCheckpointBundle(ctx, Config{DataDir: restored, RestorePath: secondBackup}); err == nil {
		t.Fatal("injected database install failure was not reported")
	}
	if got := mustRead(t, databasePath(restored)); !bytes.Equal(got, beforeDB) {
		t.Fatal("failed restore did not put the previous database back")
	}
	if _, err := contentfs.NewSummaryStore(restored).GetSummary(ctx, firstDigest); err != nil {
		t.Fatalf("previous summary tree missing: %v", err)
	}
	if _, err := contentfs.NewSummaryStore(restored).GetSummary(ctx, secondDigest); err == nil {
		t.Fatal("failed restore left the new summary tree installed")
	}
	if _, err := os.Stat(restorePendingPath(restored)); !os.IsNotExist(err) {
		t.Fatal("failed restore left the marker behind")
	}
	if _, err := os.Stat(databaseRestoreBackupPath(restored)); !os.IsNotExist(err) {
		t.Fatal("failed restore left the parked database behind")
	}
}

var errInjectedRestoreFailure = errors.New("injected restore failure")

// A crash in the middle of the asset swap leaves later kinds untouched: their
// ".restore.old" path does not exist yet and the live tree is still the old one.
// Recovery must finish the kinds that had been swapped and leave the rest alone.
func TestRecoverPendingRestoreHandlesCrashMidAssetSwap(t *testing.T) {
	dataDir := t.TempDir()
	marker := restorePending{
		Version:      restorePendingFormatVersion,
		Phase:        restorePhaseAssets,
		BackupPath:   filepath.Join(t.TempDir(), "backup.db"),
		RollbackDirs: map[string]string{},
		CreatedAt:    time.Now().UTC(),
	}
	// summaries: already swapped.
	summaryTarget := assetTargetDir(backupAssetSummaries, dataDir)
	summaryOld := summaryTarget + ".restore.old"
	if err := os.MkdirAll(summaryOld, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(summaryOld, "old"), []byte("old-summary"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(summaryTarget, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(summaryTarget, "new"), []byte("new-summary"), 0600); err != nil {
		t.Fatal(err)
	}
	marker.RollbackDirs[backupAssetSummaries] = summaryOld
	// attachments: not swapped yet; the live tree is still the previous one.
	attachmentTarget := assetTargetDir(backupAssetAttachments, dataDir)
	if err := os.MkdirAll(attachmentTarget, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(attachmentTarget, "old"), []byte("old-attachment"), 0600); err != nil {
		t.Fatal(err)
	}
	marker.RollbackDirs[backupAssetAttachments] = attachmentTarget + ".restore.old"
	if err := writeRestorePending(dataDir, marker); err != nil {
		t.Fatal(err)
	}

	if err := recoverPendingRestore(dataDir); err != nil {
		t.Fatalf("recover mid-swap: %v", err)
	}
	if body, err := os.ReadFile(filepath.Join(summaryTarget, "old")); err != nil || string(body) != "old-summary" {
		t.Fatalf("swapped summary not rolled back: %q %v", body, err)
	}
	if _, err := os.Stat(filepath.Join(summaryTarget, "new")); !os.IsNotExist(err) {
		t.Fatal("recover left the new summary tree installed")
	}
	if body, err := os.ReadFile(filepath.Join(attachmentTarget, "old")); err != nil || string(body) != "old-attachment" {
		t.Fatalf("unswapped attachment tree changed: %q %v", body, err)
	}
	if _, err := os.Stat(restorePendingPath(dataDir)); !os.IsNotExist(err) {
		t.Fatal("recover did not clear the marker")
	}
}
