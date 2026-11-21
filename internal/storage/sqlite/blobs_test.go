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

// TestPruneUnreferencedKeepsProtocolPins pins P0-11: protocol_live_pins and
// protocol_recovery_pins are ON DELETE RESTRICT foreign keys. PruneUnreferenced
// must treat both as GC barriers, deleting only the truly unreferenced object
// instead of failing the whole transaction with a foreign-key error.
func TestPruneUnreferencedKeepsProtocolPins(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	const (
		liveSHA     = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		recoverySHA = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
		orphanSHA   = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := s.write.Exec(query, args...); err != nil {
			t.Fatalf("seed %q: %v", query, err)
		}
	}
	exec(`INSERT INTO blob_objects(sha256,size,created_at) VALUES(?,0,'2026-01-01T00:00:00Z')`, liveSHA)
	exec(`INSERT INTO blob_objects(sha256,size,created_at) VALUES(?,0,'2026-01-01T00:00:00Z')`, recoverySHA)
	exec(`INSERT INTO blob_objects(sha256,size,created_at) VALUES(?,0,'2026-01-01T00:00:00Z')`, orphanSHA)
	// A live batch pin needs only a lineage row.
	exec(`INSERT INTO protocol_lineages(lineage_id,state_json) VALUES('lin-pins','{}')`)
	exec(`INSERT INTO protocol_live_pins(lineage_id,kind,batch_id,sha256) VALUES('lin-pins','projection','batch-pins',?)`, liveSHA)
	// A recovery pin needs its acceptance chain: trust key, profile, task, acceptance.
	exec(`INSERT INTO protocol_recovery_trust_keys(key_id,verifier_id,public_key,state_json) VALUES('key-pins','verifier-pins',?,'{}')`, make([]byte, 32))
	exec(`INSERT INTO protocol_recovery_profiles(profile_id,profile_version,state_json) VALUES('prof-pins','v1','{}')`)
	exec(`INSERT INTO protocol_recovery_challenges(task_id,lineage_id,checkpoint_id,target_device_id,key_id,profile_id,profile_version,nonce_sha256,state,state_json) VALUES('task-pins','lin-pins','cp-pins','dev-pins','key-pins','prof-pins','v1','nonce-pins','accepted','{}')`)
	exec(`INSERT INTO protocol_recovery_acceptances(acceptance_id,task_id,lineage_id,checkpoint_id,target_device_id,state_json) VALUES('acc-pins','task-pins','lin-pins','cp-pins','dev-pins','{}')`)
	exec(`INSERT INTO protocol_recovery_pins(acceptance_id,lineage_id,sha256) VALUES('acc-pins','lin-pins',?)`, recoverySHA)

	var removed []string
	remove := func(hash string) error { removed = append(removed, hash); return nil }
	for pass := 0; pass < 2; pass++ {
		if err := s.PruneUnreferenced(ctx, remove); err != nil {
			t.Fatalf("pass %d pruned pinned objects: %v", pass, err)
		}
	}
	if len(removed) != 1 || removed[0] != orphanSHA {
		t.Fatalf("removed = %v, want only the unreferenced object", removed)
	}
	objects, err := s.ListBlobObjects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	kept := map[string]bool{}
	for _, object := range objects {
		kept[object.SHA256] = true
	}
	if !kept[liveSHA] || !kept[recoverySHA] || kept[orphanSHA] {
		t.Fatalf("objects after prune = %v", kept)
	}
	// The queue must be drained for the pinned objects: a retried pass must not
	// attempt their removal again.
	rows, err := s.read.QueryContext(ctx, `SELECT sha256 FROM checkpoint_gc_queue`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var hash string
		if err := rows.Scan(&hash); err != nil {
			t.Fatal(err)
		}
		if hash != orphanSHA {
			t.Fatalf("pinned hash %s stayed in the GC queue", hash)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

// UploadTTLForTest mirrors the service TTL without importing it here.
const UploadTTLForTest = 24 * time.Hour
