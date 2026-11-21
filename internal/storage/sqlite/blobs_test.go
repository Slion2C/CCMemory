package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	content "agentrepo/internal/content"
	devices "agentrepo/internal/devices"
)

const testSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestInterruptedCheckpointGC(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	if _, err := s.write.Exec("INSERT INTO blob_objects(sha256,size,created_at) VALUES(?,0,'2026-01-01T00:00:00Z')", testSHA); err != nil {
		t.Fatal(err)
	}
	errUnlink := errors.New("unlink failed")
	if err := s.PruneUnreferenced(ctx, func(string) error { return errUnlink }); !errors.Is(err, errUnlink) {
		t.Fatal(err)
	}
	if objects, err := s.ListBlobObjects(ctx); err != nil || len(objects) != 0 {
		t.Fatalf("backup still references GC files: %v %v", objects, err)
	}
	calls := 0
	remove := func(hash string) error {
		if hash != testSHA {
			t.Fatal(hash)
		}
		calls++
		return nil
	}
	for i := 0; i < 2; i++ {
		if err := s.PruneUnreferenced(ctx, remove); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("retried file removals: %d", calls)
	}
}

func TestBlobUploadLifecycle(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	upload := content.BlobUpload{
		UploadID:      "up-1",
		SHA256:        testSHA,
		Size:          10,
		PartSize:      4,
		OwnerDeviceID: "dev-a",
		RepoKey:       "local:dev-a/work",
		Project:       "/work/a",
		SessionKey:    "key-a",
		Kind:          "generic",
		CreatedAt:     now,
		ExpiresAt:     now.Add(UploadTTLForTest),
	}
	if err := s.CreateBlobUpload(ctx, upload); err != nil {
		t.Fatal(err)
	}

	found, ok, err := s.FindReusableUpload(ctx, testSHA, "dev-a", upload.RepoKey, "/work/a", "key-a", "generic", 10, now)
	if err != nil || !ok {
		t.Fatalf("reusable = %+v %v %v", found, ok, err)
	}
	if found.UploadID != "up-1" || found.PartSize != 4 || found.RepoKey != upload.RepoKey {
		t.Fatalf("found = %+v", found)
	}
	if _, ok, err := s.FindReusableUpload(ctx, testSHA, "dev-b", upload.RepoKey, "/work/a", "key-a", "generic", 10, now); err != nil || ok {
		t.Fatalf("other owner matched: ok=%v err=%v", ok, err)
	}
	if _, ok, err := s.FindReusableUpload(ctx, testSHA, "dev-a", upload.RepoKey, "/work/a", "key-a", "generic", 11, now); err != nil || ok {
		t.Fatalf("different size matched: ok=%v err=%v", ok, err)
	}

	loaded, ok, err := s.GetBlobUpload(ctx, "up-1")
	if err != nil || !ok || loaded.SHA256 != testSHA || loaded.RepoKey != upload.RepoKey {
		t.Fatalf("get = %+v %v %v", loaded, ok, err)
	}

	if err := s.PutBlobPart(ctx, content.BlobPart{UploadID: "up-1", PartNo: 2, SHA256: testSHA, Size: 2}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutBlobPart(ctx, content.BlobPart{UploadID: "up-1", PartNo: 1, SHA256: testSHA, Size: 4}); err != nil {
		t.Fatal(err)
	}
	parts, err := s.ListBlobParts(ctx, "up-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != 2 || parts[0].PartNo != 1 || parts[1].PartNo != 2 {
		t.Fatalf("parts = %+v", parts)
	}

	ref := content.BlobRef{
		SHA256: testSHA, RepoKey: upload.RepoKey, Project: "/work/a", SessionKey: "key-a",
		OwnerDeviceID: "dev-a", Kind: "generic", CreatedAt: now,
	}
	created, err := s.FinishBlobUpload(ctx, "up-1",
		content.BlobObject{SHA256: testSHA, Size: 10, CreatedAt: now}, ref, now)
	if err != nil || !created {
		t.Fatalf("finish = %v %v", created, err)
	}
	if _, ok, err := s.GetBlobUpload(ctx, "up-1"); err != nil || ok {
		t.Fatalf("upload survived: ok=%v err=%v", ok, err)
	}
	if _, err := s.ListBlobParts(ctx, "up-1"); err != nil {
		t.Fatal(err)
	}
	object, ok, err := s.GetBlobObject(ctx, testSHA)
	if err != nil || !ok || object.Size != 10 || object.VerifiedAt == nil {
		t.Fatalf("object = %+v %v %v", object, ok, err)
	}
	refs, err := s.ListBlobRefs(ctx, testSHA)
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 1 || refs[0].SessionKey != "key-a" || refs[0].RepoKey != upload.RepoKey {
		t.Fatalf("refs = %+v", refs)
	}

	// A second reference from another owner is added without a new object row.
	second := ref
	second.OwnerDeviceID = "dev-b"
	created, err = s.FinishBlobUpload(ctx, "up-2",
		content.BlobObject{SHA256: testSHA, Size: 10, CreatedAt: now}, second, now)
	if err != nil || created {
		t.Fatalf("second finish = %v %v", created, err)
	}
	if refs, err = s.ListAllBlobRefs(ctx); err != nil || len(refs) != 2 {
		t.Fatalf("all refs = %+v %v", refs, err)
	}

	// Same hash with a different size is a conflict, never an overwrite.
	_, err = s.FinishBlobUpload(ctx, "up-3",
		content.BlobObject{SHA256: testSHA, Size: 11, CreatedAt: now}, ref, now)
	if !errors.Is(err, content.ErrBlobConflict) {
		t.Fatalf("mismatched size = %v", err)
	}
}

func TestBlobUploadExpiryAndDelete(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	expired := content.BlobUpload{
		UploadID: "up-old", SHA256: testSHA, Size: 1, PartSize: 1,
		Project: "/work/a", CreatedAt: now.Add(-2 * time.Hour), ExpiresAt: now.Add(-time.Hour),
	}
	if err := s.CreateBlobUpload(ctx, expired); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.FindReusableUpload(ctx, testSHA, "", "", "/work/a", "", "", 1, now); err != nil || ok {
		t.Fatalf("expired upload matched: ok=%v err=%v", ok, err)
	}
	ids, err := s.ExpiredBlobUploads(ctx, now)
	if err != nil || len(ids) != 1 || ids[0] != "up-old" {
		t.Fatalf("expired = %+v %v", ids, err)
	}
	if err := s.PutBlobPart(ctx, content.BlobPart{UploadID: "up-old", PartNo: 1, SHA256: testSHA, Size: 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteBlobUpload(ctx, "up-old"); err != nil {
		t.Fatal(err)
	}
	if parts, err := s.ListBlobParts(ctx, "up-old"); err != nil || len(parts) != 0 {
		t.Fatalf("parts after delete = %+v %v", parts, err)
	}
	// Deleting a missing upload stays idempotent.
	if err := s.DeleteBlobUpload(ctx, "up-old"); err != nil {
		t.Fatal(err)
	}
}

func TestRedeemCopiesAllowedRepos(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	if err := s.InsertPairingToken(ctx, "p1", "pair-1", "desk", []string{"/work/a"}, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := s.RedeemPairingToken(ctx, "pair-1", devices.Device{ID: "dev-a", RuntimeID: "rt-a"}, "dev-hash-1"); err != nil {
		t.Fatal(err)
	}
	device, ok, err := s.DeviceByToken(ctx, "dev-hash-1")
	if err != nil || !ok {
		t.Fatalf("device = %+v %v %v", device, ok, err)
	}
	if len(device.AllowedRepos) != 1 || device.AllowedRepos[0] != "/work/a" {
		t.Fatalf("repos = %+v", device.AllowedRepos)
	}

	// Re-pairing replaces the scope on the same device row.
	if err := s.InsertPairingToken(ctx, "p2", "pair-2", "desk", []string{"/work/b"}, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := s.RedeemPairingToken(ctx, "pair-2", devices.Device{ID: "dev-a", RuntimeID: "rt-b"}, "dev-hash-2"); err != nil {
		t.Fatal(err)
	}
	device, ok, err = s.DeviceByToken(ctx, "dev-hash-2")
	if err != nil || !ok {
		t.Fatalf("device = %+v %v %v", device, ok, err)
	}
	if len(device.AllowedRepos) != 1 || device.AllowedRepos[0] != "/work/b" {
		t.Fatalf("repos after re-pair = %+v", device.AllowedRepos)
	}

	// The local catalog device defaults to full access.
	var localRepos string
	if err := s.read.QueryRowContext(ctx, `SELECT allowed_repos FROM devices WHERE role = 'local'`).Scan(&localRepos); err != nil {
		t.Fatal(err)
	}
	if localRepos != `["*"]` {
		t.Fatalf("local repos = %s", localRepos)
	}
}

// UploadTTLForTest mirrors the service TTL without importing it here.
const UploadTTLForTest = 24 * time.Hour
