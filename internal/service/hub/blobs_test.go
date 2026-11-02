package hub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/model"
)

func blobSHA(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func deviceCaller(id string, repos ...string) BlobCaller {
	items := make([]model.Session, 0, len(repos))
	for _, repo := range repos {
		if repo == "*" {
			continue
		}
		key := repo
		if !strings.HasPrefix(key, "git:") && !strings.HasPrefix(key, "local:") {
			key = "local:" + key
		}
		items = append(items, model.Session{Key: "key-a", DeviceID: id, RepoKey: key, Project: repo})
	}
	return BlobCaller{Repos: repos, DeviceID: id, Sessions: items, SessionsProvided: true}
}

func browserCaller(repos ...string) BlobCaller {
	items := make([]model.Session, 0, len(repos))
	for _, repo := range repos {
		if repo == "*" {
			continue
		}
		key := repo
		if !strings.HasPrefix(key, "git:") && !strings.HasPrefix(key, "local:") {
			key = "local:" + key
		}
		items = append(items, model.Session{Key: "key-a", DeviceID: "dev-a", RepoKey: key, Project: repo})
	}
	return BlobCaller{Repos: repos, DeviceID: "dev-a", Sessions: items, SessionsProvided: true}
}

func putAllParts(t *testing.T, b *Blobs, state UploadState, caller BlobCaller, data []byte) {
	t.Helper()
	for n := 1; n <= state.PartCount; n++ {
		start := int64(n-1) * state.PartSize
		end := min(start+state.PartSize, int64(len(data)))
		chunk := data[start:end]
		if _, err := b.PutPart(context.Background(), state.UploadID, caller, n, blobSHA(chunk), bytes.NewReader(chunk)); err != nil {
			t.Fatalf("put part %d: %v", n, err)
		}
	}
}

func uploadBlob(t *testing.T, b *Blobs, spec BlobSpec, caller BlobCaller, data []byte) CompleteResult {
	t.Helper()
	ctx := context.Background()
	state, err := b.Init(ctx, spec, caller)
	if err != nil {
		t.Fatalf("init: %v", err)
	}
	if state.Deduplicated {
		return CompleteResult{Deduplicated: true}
	}
	putAllParts(t, b, state, caller, data)
	result, err := b.Complete(ctx, state.UploadID, caller)
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	return result
}

func TestBlobRoundTripAndDedupe(t *testing.T) {
	svc := openService(t)
	b := svc.Blobs()
	ctx := context.Background()
	data := []byte("0123456789")
	sha := blobSHA(data)
	spec := BlobSpec{SHA256: sha, Size: int64(len(data)), PartSize: 4, Project: "/work/a", SessionKey: "key-a", Kind: "native-session"}
	caller := deviceCaller("dev-a", "/work/a")

	state, err := b.Init(ctx, spec, caller)
	if err != nil {
		t.Fatal(err)
	}
	if upload, ok, err := b.store.GetBlobUpload(ctx, state.UploadID); err != nil || !ok || upload.RepoKey != "local:/work/a" {
		t.Fatalf("upload repo identity = %+v %v %v", upload, ok, err)
	}
	if state.PartCount != 3 || len(state.UploadedParts) != 0 {
		t.Fatalf("state = %+v", state)
	}
	// Parts may arrive out of order and a repeated part is idempotent.
	last := data[8:]
	if _, err := b.PutPart(ctx, state.UploadID, caller, 3, blobSHA(last), bytes.NewReader(last)); err != nil {
		t.Fatal(err)
	}
	putAllParts(t, b, state, caller, data)
	result, err := b.Complete(ctx, state.UploadID, caller)
	if err != nil {
		t.Fatal(err)
	}
	if result.Deduplicated || result.Ref.SHA256 != sha || result.Ref.OwnerDeviceID != "dev-a" {
		t.Fatalf("result = %+v", result)
	}
	objectFile := filepath.Join(ObjectsDir(svc.dataDir()), sha[:2], sha)
	if info, err := os.Stat(objectFile); err != nil || info.Size() != int64(len(data)) {
		t.Fatalf("object file = %v %v", info, err)
	}

	again, err := b.Init(ctx, spec, caller)
	if err != nil || !again.Deduplicated {
		t.Fatalf("dedupe init = %+v %v", again, err)
	}

	// Another device in the same repo proves possession again; the physical
	// file is reused and only a new reference is recorded.
	other := deviceCaller("dev-b", "/work/a")
	second, err := b.Init(ctx, spec, other)
	if err != nil {
		t.Fatal(err)
	}
	if second.Deduplicated {
		t.Fatal("other device saw a deduplicated init")
	}
	putAllParts(t, b, second, other, data)
	secondResult, err := b.Complete(ctx, second.UploadID, other)
	if err != nil {
		t.Fatal(err)
	}
	if !secondResult.Deduplicated {
		t.Fatalf("second complete = %+v", secondResult)
	}
	refs, err := b.store.ListAllBlobRefs(ctx)
	if err != nil || len(refs) != 2 {
		t.Fatalf("refs = %+v %v", refs, err)
	}
}

func TestBlobRejectsBadPartsAndWholeHash(t *testing.T) {
	svc := openService(t)
	b := svc.Blobs()
	ctx := context.Background()
	caller := deviceCaller("dev-a", "/work/a")
	data := []byte("abcdefgh")

	state, err := b.Init(ctx, BlobSpec{SHA256: blobSHA(data), Size: 8, PartSize: 4, Project: "/work/a"}, caller)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.PutPart(ctx, state.UploadID, caller, 1, blobSHA([]byte("other")), bytes.NewReader(data[:4])); !errors.Is(err, ErrPartHashMismatch) {
		t.Fatalf("bad part = %v", err)
	}
	status, err := b.Status(ctx, state.UploadID, caller)
	if err != nil || len(status.UploadedParts) != 0 {
		t.Fatalf("status after bad part = %+v %v", status, err)
	}
	if _, err := b.PutPart(ctx, state.UploadID, caller, 1, blobSHA(data[:4]), bytes.NewReader(data[:3])); !errors.Is(err, ErrPartSizeMismatch) {
		t.Fatalf("short part = %v", err)
	}

	// Declare a different whole hash than the bytes actually uploaded.
	wrong := blobSHA([]byte("someone-else"))
	bad, err := b.Init(ctx, BlobSpec{SHA256: wrong, Size: 8, PartSize: 4, Project: "/work/a"}, caller)
	if err != nil {
		t.Fatal(err)
	}
	putAllParts(t, b, bad, caller, data)
	if _, err := b.Complete(ctx, bad.UploadID, caller); !errors.Is(err, ErrBlobHashMismatch) {
		t.Fatalf("whole hash = %v", err)
	}
	if _, ok, err := b.store.GetBlobObject(ctx, wrong); err != nil || ok {
		t.Fatalf("bad object published: ok=%v err=%v", ok, err)
	}
	if _, err := b.Status(ctx, bad.UploadID, caller); !errors.Is(err, ErrUploadNotFound) {
		t.Fatalf("bad upload survived: %v", err)
	}
	if _, err := os.Stat(filepath.Join(ObjectsDir(svc.dataDir()), wrong[:2], wrong)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bad object file exists: %v", err)
	}
}

func TestBlobResumeAndIncomplete(t *testing.T) {
	svc := openService(t)
	b := svc.Blobs()
	ctx := context.Background()
	caller := deviceCaller("dev-a", "/work/a")
	data := []byte("0123456789")
	spec := BlobSpec{SHA256: blobSHA(data), Size: 10, PartSize: 4, Project: "/work/a", SessionKey: "key-a"}

	first, err := b.Init(ctx, spec, caller)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.PutPart(ctx, first.UploadID, caller, 1, blobSHA(data[:4]), bytes.NewReader(data[:4])); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Complete(ctx, first.UploadID, caller); !errors.Is(err, ErrBlobIncomplete) {
		t.Fatalf("incomplete = %v", err)
	}
	resumed, err := b.Init(ctx, spec, caller)
	if err != nil {
		t.Fatal(err)
	}
	if resumed.UploadID != first.UploadID || len(resumed.UploadedParts) != 1 || resumed.UploadedParts[0] != 1 {
		t.Fatalf("resume = %+v", resumed)
	}
	state, err := b.Status(ctx, first.UploadID, caller)
	if err != nil || len(state.UploadedParts) != 1 {
		t.Fatalf("status = %+v %v", state, err)
	}
	putAllParts(t, b, resumed, caller, data)
	if _, err := b.Complete(ctx, first.UploadID, caller); err != nil {
		t.Fatal(err)
	}
}

func TestBlobExpiredUploadAndCleanup(t *testing.T) {
	svc := openService(t)
	b := svc.Blobs()
	ctx := context.Background()
	caller := deviceCaller("dev-a", "/work/a")
	data := []byte("data")
	state, err := b.Init(ctx, BlobSpec{SHA256: blobSHA(data), Size: 4, PartSize: 4, Project: "/work/a"}, caller)
	if err != nil {
		t.Fatal(err)
	}
	b.now = func() time.Time { return time.Now().Add(2 * UploadTTL) }
	if _, err := b.Status(ctx, state.UploadID, caller); !errors.Is(err, ErrUploadNotFound) {
		t.Fatalf("expired status = %v", err)
	}
	if _, err := os.Stat(b.uploadDir(state.UploadID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staging dir survived: %v", err)
	}
	// A fresh Init after expiry creates a new upload.
	state2, err := b.Init(ctx, BlobSpec{SHA256: blobSHA(data), Size: 4, PartSize: 4, Project: "/work/a"}, caller)
	if err != nil || state2.UploadID == state.UploadID {
		t.Fatalf("fresh init = %+v %v", state2, err)
	}
}

func TestBlobAuthorization(t *testing.T) {
	svc := openService(t)
	b := svc.Blobs()
	ctx := context.Background()
	data := []byte("secret")
	sha := blobSHA(data)
	owner := deviceCaller("dev-a", "/work/a")
	if _, err := b.Init(ctx, BlobSpec{SHA256: sha, Size: int64(len(data)), PartSize: 4, Project: "/work/a"}, deviceCaller("dev-x", "/work/b")); !errors.Is(err, ErrForbidden) {
		t.Fatalf("out of scope init = %v", err)
	}
	uploadBlob(t, b, BlobSpec{SHA256: sha, Size: int64(len(data)), PartSize: 4, Project: "/work/a"}, owner, data)

	if _, err := b.AuthorizedRef(ctx, sha, owner); err != nil {
		t.Fatalf("owner ref = %v", err)
	}
	if _, err := b.AuthorizedRef(ctx, sha, deviceCaller("dev-b", "/work/a")); !errors.Is(err, ErrBlobNotFound) {
		t.Fatalf("same-repo other device = %v", err)
	}
	if _, err := b.AuthorizedRef(ctx, sha, browserCaller("/work/a")); err != nil {
		t.Fatalf("browser ref = %v", err)
	}
	if _, err := b.AuthorizedRef(ctx, sha, browserCaller("/work/b")); !errors.Is(err, ErrBlobNotFound) {
		t.Fatalf("browser other repo = %v", err)
	}
	if _, err := b.AuthorizedRef(ctx, sha, BlobCaller{Admin: true}); err != nil {
		t.Fatalf("admin ref = %v", err)
	}
	file, _, err := b.OpenObject(ctx, sha)
	if err != nil {
		t.Fatalf("open = %v", err)
	}
	_ = file.Close()
}

func TestBlobRepositoryAliasesUseCompleteSessionCollection(t *testing.T) {
	items := []model.Session{
		{Key: "one", DeviceID: "device-a", RepoKey: "git:host/org/one", RepoName: "demo", Project: "/one/demo"},
		{Key: "two", DeviceID: "device-b", RepoKey: "git:host/org/two", RepoName: "demo", Project: "/two/demo"},
	}
	ambiguous := BlobCaller{Repos: []string{"demo"}, Sessions: items}
	if ambiguous.canProject("/one/demo") || ambiguous.canProject("/two/demo") {
		t.Fatal("ambiguous short name authorized a blob project")
	}
	stable := BlobCaller{Repos: []string{items[0].RepoKey}, Sessions: items}
	if !stable.canProject(items[0].Project) || stable.canProject(items[1].Project) {
		t.Fatal("stable repo key did not isolate blob projects")
	}
	unique := BlobCaller{Repos: []string{"demo"}, Sessions: items[:1]}
	if !unique.canProject(items[0].Project) {
		t.Fatal("unique short name did not authorize its blob project")
	}
}

func TestBlobAuthorizationBindsOwnerSessionToRepository(t *testing.T) {
	svc := openService(t)
	b := svc.Blobs()
	ctx := context.Background()
	items := []model.Session{
		{Key: "session-a", DeviceID: "device-a", RepoKey: "git:host/org/a", RepoName: "demo", CWD: "/work/demo", Project: "/work/demo"},
		{Key: "session-b", DeviceID: "device-b", RepoKey: "git:host/org/b", RepoName: "demo", CWD: "/work/demo", Project: "/work/demo"},
	}
	callerA := BlobCaller{Repos: []string{items[0].RepoKey}, DeviceID: items[0].DeviceID, Sessions: items}
	callerB := BlobCaller{Repos: []string{items[1].RepoKey}, DeviceID: items[1].DeviceID, Sessions: items}

	dataA := []byte("repository-a")
	shaA := blobSHA(dataA)
	uploadBlob(t, b, BlobSpec{SHA256: shaA, Size: int64(len(dataA)), PartSize: 4,
		Project: items[0].Project, SessionKey: items[0].Key}, callerA, dataA)
	if _, err := b.AuthorizedRef(ctx, shaA, callerB); !errors.Is(err, ErrBlobNotFound) {
		t.Fatalf("repo B read repo A blob = %v", err)
	}

	dataB := []byte("repository-b")
	shaB := blobSHA(dataB)
	uploadBlob(t, b, BlobSpec{SHA256: shaB, Size: int64(len(dataB)), PartSize: 4,
		Project: items[1].Project, SessionKey: items[1].Key}, callerB, dataB)
	if ref, err := b.AuthorizedRef(ctx, shaB, callerB); err != nil || ref.OwnerDeviceID != items[1].DeviceID {
		t.Fatalf("repo B read its blob = %+v %v", ref, err)
	}

	// An old reference without owner/session metadata is ambiguous when the
	// same project path belongs to two stable repositories, so it stays hidden.
	dataOld := []byte("legacy-ambiguous")
	shaOld := blobSHA(dataOld)
	uploadBlob(t, b, BlobSpec{SHA256: shaOld, Size: int64(len(dataOld)), PartSize: 4,
		Project: items[0].Project}, BlobCaller{Admin: true}, dataOld)
	if _, err := b.AuthorizedRef(ctx, shaOld, callerA); !errors.Is(err, ErrBlobNotFound) {
		t.Fatalf("ambiguous legacy ref was authorized = %v", err)
	}
}

func TestBlobReferenceKeepsCreationRepoIdentityAcrossRepairingPair(t *testing.T) {
	svc := openService(t)
	b := svc.Blobs()
	ctx := context.Background()
	const project = "/work/reused"
	const session = "native-reused"
	oldRepo := model.Session{Key: session, DeviceID: "device-a", RepoKey: "git:host/org/old", Project: project}
	newRepo := oldRepo
	newRepo.RepoKey = "git:host/org/new"
	oldCaller := BlobCaller{Repos: []string{oldRepo.RepoKey}, DeviceID: oldRepo.DeviceID, Sessions: []model.Session{oldRepo}}
	data := []byte("before-repair")
	result := uploadBlob(t, b, BlobSpec{SHA256: blobSHA(data), Size: int64(len(data)), PartSize: 4,
		Project: project, SessionKey: session}, oldCaller, data)
	if result.Ref.RepoKey != oldRepo.RepoKey {
		t.Fatalf("reference lost creation repo key: %+v", result.Ref)
	}

	newCaller := BlobCaller{Repos: []string{newRepo.RepoKey}, DeviceID: newRepo.DeviceID, Sessions: []model.Session{newRepo}}
	if _, err := b.AuthorizedRef(ctx, result.Ref.SHA256, newCaller); !errors.Is(err, ErrBlobNotFound) {
		t.Fatalf("repaired repo accessed old reference: %v", err)
	}
}

func TestBlobPathGrantKeepsDeviceAndProjectBoundaryForSharedRepoKey(t *testing.T) {
	svc := openService(t)
	b := svc.Blobs()
	ctx := context.Background()
	items := []model.Session{
		{Key: "session-a", DeviceID: "device-a", RepoKey: "git:host/org/shared", Project: "/work/a"},
		{Key: "session-b", DeviceID: "device-b", RepoKey: "git:host/org/shared", Project: "/work/b"},
	}
	callerA := BlobCaller{Repos: []string{items[0].Project}, DeviceID: items[0].DeviceID, Sessions: items}
	callerB := BlobCaller{Repos: []string{items[1].Project}, DeviceID: items[1].DeviceID, Sessions: items}
	browserA := BlobCaller{Repos: []string{items[0].Project}, Sessions: items}

	dataA := []byte("shared-repo-a")
	resultA := uploadBlob(t, b, BlobSpec{SHA256: blobSHA(dataA), Size: int64(len(dataA)), PartSize: 4,
		Project: items[0].Project, SessionKey: items[0].Key}, callerA, dataA)
	if _, err := b.AuthorizedRef(ctx, resultA.Ref.SHA256, browserA); err != nil {
		t.Fatalf("path grant lost its device/project reference: %v", err)
	}

	dataB := []byte("shared-repo-b")
	resultB := uploadBlob(t, b, BlobSpec{SHA256: blobSHA(dataB), Size: int64(len(dataB)), PartSize: 4,
		Project: items[1].Project, SessionKey: items[1].Key}, callerB, dataB)
	if _, err := b.AuthorizedRef(ctx, resultB.Ref.SHA256, browserA); !errors.Is(err, ErrBlobNotFound) {
		t.Fatalf("path grant crossed shared repo key boundary: %v", err)
	}
}

func TestRestrictedBlobCallerRejectsEmptySnapshotAndLegacyReference(t *testing.T) {
	svc := openService(t)
	b := svc.Blobs()
	ctx := context.Background()
	data := []byte("legacy-blob")
	sha := blobSHA(data)
	legacy := BlobCaller{Admin: true}
	uploadBlob(t, b, BlobSpec{SHA256: sha, Size: int64(len(data)), PartSize: 4, Project: "/work/legacy"}, legacy, data)
	restricted := BlobCaller{
		Repos:            []string{"/work/legacy"},
		Sessions:         []model.Session{},
		SessionsProvided: true,
	}
	if _, err := b.AuthorizedRef(ctx, sha, restricted); !errors.Is(err, ErrBlobNotFound) {
		t.Fatalf("empty snapshot authorized legacy reference: %v", err)
	}
	if _, err := b.Init(ctx, BlobSpec{SHA256: blobSHA([]byte("new")), Size: 3, PartSize: 3, Project: "/work/legacy"}, restricted); !errors.Is(err, ErrForbidden) {
		t.Fatalf("empty snapshot admitted upload: %v", err)
	}
}

func TestRestrictedBlobCallerRequiresCurrentDeviceSnapshot(t *testing.T) {
	svc := openService(t)
	b := svc.Blobs()
	ctx := context.Background()
	const project = "/work/repaired"
	const owner = "dev-repaired01"
	item := model.Session{Key: "session-repaired", DeviceID: owner, RepoKey: "git:host/org/repaired", Project: project}
	ownerCaller := BlobCaller{
		Repos:            []string{item.RepoKey},
		DeviceID:         owner,
		Sessions:         []model.Session{item},
		SessionsProvided: true,
	}
	data := []byte("private-before-repair")
	result := uploadBlob(t, b, BlobSpec{SHA256: blobSHA(data), Size: int64(len(data)), PartSize: 4,
		Project: project, SessionKey: item.Key}, ownerCaller, data)

	// A path or short-name grant must not fall back to the old project-only
	// rule while the owner device has been re-paired and has not sent its first
	// snapshot in the new generation. This also covers legacy references whose
	// persisted repo_key is empty.
	withoutSnapshot := BlobCaller{Repos: []string{project}}
	if _, err := b.AuthorizedRef(ctx, result.Ref.SHA256, withoutSnapshot); !errors.Is(err, ErrBlobNotFound) {
		t.Fatalf("old private ref authorized before new snapshot: %v", err)
	}
	legacyData := []byte("legacy-before-repair")
	legacy := uploadBlob(t, b, BlobSpec{SHA256: blobSHA(legacyData), Size: int64(len(legacyData)), PartSize: 4,
		Project: project}, BlobCaller{Admin: true}, legacyData)
	if legacy.Ref.RepoKey != "" {
		t.Fatalf("test legacy ref unexpectedly has repo key: %+v", legacy.Ref)
	}
	if _, err := b.AuthorizedRef(ctx, legacy.Ref.SHA256, withoutSnapshot); !errors.Is(err, ErrBlobNotFound) {
		t.Fatalf("legacy ref authorized before new snapshot: %v", err)
	}

	// Once the current-generation snapshot contains the exact owner, repo and
	// session tuple, the same restricted grant is allowed again.
	current := BlobCaller{
		Repos:                    []string{item.RepoKey},
		Sessions:                 []model.Session{item},
		SnapshotProvidedByDevice: map[string]bool{owner: true},
	}
	if _, err := b.AuthorizedRef(ctx, result.Ref.SHA256, current); err != nil {
		t.Fatalf("current snapshot did not authorize ref: %v", err)
	}
}

// A verification failure while merging must never publish bytes or disturb an
// object row that already exists.
func TestFailedVerifyNeverTouchesExistingObject(t *testing.T) {
	svc := openService(t)
	b := svc.Blobs()
	ctx := context.Background()
	caller := deviceCaller("dev-a", "/work/a")
	original := []byte("original-object")
	sha := blobSHA(original)
	uploadBlob(t, b, BlobSpec{SHA256: sha, Size: int64(len(original)), PartSize: 5, Project: "/work/a"}, caller, original)

	// Keep the row but remove the file, so the next complete takes the merge
	// path instead of reusing an intact physical object.
	objectPath := b.objectPath(sha)
	if err := os.Remove(objectPath); err != nil {
		t.Fatal(err)
	}
	// Same length, different bytes: every part hash is self-consistent but the
	// combined hash does not match the declared object address.
	bogus := []byte("garbage-bytes!!")
	if len(bogus) != len(original) {
		t.Fatalf("test payloads differ in length: %d vs %d", len(bogus), len(original))
	}
	spec := BlobSpec{SHA256: sha, Size: int64(len(original)), PartSize: 5, Project: "/work/a"}
	state, err := b.Init(ctx, spec, caller)
	if err != nil {
		t.Fatal(err)
	}
	putAllParts(t, b, state, caller, bogus)
	if _, err := b.Complete(ctx, state.UploadID, caller); !errors.Is(err, ErrBlobHashMismatch) {
		t.Fatalf("complete with wrong bytes = %v", err)
	}
	if _, err := os.Stat(objectPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed merge published an object: %v", err)
	}
	if _, ok, err := b.store.GetBlobObject(ctx, sha); err != nil || !ok {
		t.Fatalf("existing row changed: ok=%v err=%v", ok, err)
	}
	if _, err := b.Status(ctx, state.UploadID, caller); !errors.Is(err, ErrUploadNotFound) {
		t.Fatalf("rejected upload survived: %v", err)
	}
	entries, err := os.ReadDir(filepath.Dir(objectPath))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		t.Fatalf("merge left a temporary file: %s", entry.Name())
	}

	// Re-uploading the correct bytes repairs the missing object.
	repair, err := b.Init(ctx, spec, caller)
	if err != nil {
		t.Fatal(err)
	}
	putAllParts(t, b, repair, caller, original)
	if _, err := b.Complete(ctx, repair.UploadID, caller); err != nil {
		t.Fatal(err)
	}
	restored, err := os.ReadFile(objectPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(restored, original) {
		t.Fatalf("repaired object = %q", restored)
	}
}

// An upload belongs to the device that created it, even when another device
// shares the repository scope.
func TestUploadStateIsOwnerOnly(t *testing.T) {
	svc := openService(t)
	b := svc.Blobs()
	ctx := context.Background()
	owner := deviceCaller("dev-a", "/work/a")
	other := deviceCaller("dev-b", "/work/a")
	data := []byte("owner-only")
	spec := BlobSpec{SHA256: blobSHA(data), Size: int64(len(data)), PartSize: 4, Project: "/work/a"}
	state, err := b.Init(ctx, spec, owner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Status(ctx, state.UploadID, other); !errors.Is(err, ErrUploadNotFound) {
		t.Fatalf("other device status = %v", err)
	}
	if _, err := b.PutPart(ctx, state.UploadID, other, 1, blobSHA(data[:4]), bytes.NewReader(data[:4])); !errors.Is(err, ErrUploadNotFound) {
		t.Fatalf("other device put = %v", err)
	}
	if _, err := b.Complete(ctx, state.UploadID, other); !errors.Is(err, ErrUploadNotFound) {
		t.Fatalf("other device complete = %v", err)
	}
	if err := b.Abort(ctx, state.UploadID, other); err != nil {
		t.Fatalf("other device abort must be a no-op: %v", err)
	}
	// The owner's upload is untouched by the rejected attempts.
	status, err := b.Status(ctx, state.UploadID, owner)
	if err != nil {
		t.Fatal(err)
	}
	if len(status.UploadedParts) != 0 {
		t.Fatalf("status after rejected attempts = %+v", status)
	}
	putAllParts(t, b, state, owner, data)
	if _, err := b.Complete(ctx, state.UploadID, owner); err != nil {
		t.Fatal(err)
	}
}

func TestBlobZeroByteObject(t *testing.T) {
	svc := openService(t)
	b := svc.Blobs()
	ctx := context.Background()
	caller := deviceCaller("dev-a", "/work/a")
	empty := blobSHA(nil)
	state, err := b.Init(ctx, BlobSpec{SHA256: empty, Size: 0, Project: "/work/a"}, caller)
	if err != nil {
		t.Fatal(err)
	}
	if state.PartCount != 0 {
		t.Fatalf("part count = %d", state.PartCount)
	}
	if _, err := b.Complete(ctx, state.UploadID, caller); err != nil {
		t.Fatal(err)
	}
	file, object, err := b.OpenObject(ctx, empty)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if object.Size != 0 {
		t.Fatalf("object = %+v", object)
	}
}

func TestVerifyContentDetectsDamage(t *testing.T) {
	svc := openService(t)
	b := svc.Blobs()
	ctx := context.Background()
	caller := deviceCaller("dev-a", "/work/a")
	data := []byte("verify-me")
	sha := blobSHA(data)
	uploadBlob(t, b, BlobSpec{SHA256: sha, Size: int64(len(data)), PartSize: 4, Project: "/work/a"}, caller, data)

	report, err := svc.VerifyContent(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !report.OK || report.Objects != 1 || report.Refs != 1 || len(report.Issues) != 0 {
		t.Fatalf("healthy report = %+v", report)
	}

	path := b.objectPath(sha)
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("verify-XX"), 0o600); err != nil {
		t.Fatal(err)
	}
	report, err = svc.VerifyContent(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if report.OK || report.Corrupt != 1 {
		t.Fatalf("corrupt report = %+v", report)
	}
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	report, err = svc.VerifyContent(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if report.OK || report.Missing != 1 {
		t.Fatalf("missing report = %+v", report)
	}

	// A stray object file does not fail the check; it is reported as orphan.
	stray := filepath.Join(ObjectsDir(svc.dataDir()), "ff", blobSHA([]byte("stray")))
	if err := os.MkdirAll(filepath.Dir(stray), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stray, []byte("stray"), 0o600); err != nil {
		t.Fatal(err)
	}
	report, err = svc.VerifyContent(ctx)
	if err != nil || report.Orphans != 1 {
		t.Fatalf("orphan report = %+v %v", report, err)
	}
}

func TestBlobUploadRowsSurviveReopen(t *testing.T) {
	dir := t.TempDir()
	svc, err := OpenHub(dir)
	if err != nil {
		t.Fatal(err)
	}
	caller := deviceCaller("dev-a", "/work/a")
	data := []byte("persist")
	state, err := svc.Blobs().Init(context.Background(), BlobSpec{SHA256: blobSHA(data), Size: int64(len(data)), PartSize: 4, Project: "/work/a"}, caller)
	if err != nil {
		t.Fatal(err)
	}
	putAllParts(t, svc.Blobs(), state, caller, data)
	if err := svc.Close(); err != nil {
		t.Fatal(err)
	}

	svc2, err := OpenHub(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc2.Close() })
	status, err := svc2.Blobs().Status(context.Background(), state.UploadID, caller)
	if err != nil {
		t.Fatal(err)
	}
	if len(status.UploadedParts) != state.PartCount {
		t.Fatalf("status after reopen = %+v", status)
	}
	if _, err := svc2.Blobs().Complete(context.Background(), state.UploadID, caller); err != nil {
		t.Fatal(err)
	}
}

// A reference belongs to one (project, session, owner, kind). Re-declaring the
// same bytes for a different purpose must prove possession again instead of
// silently returning the deduplicated short circuit.
func TestInitDedupeRequiresMatchingKind(t *testing.T) {
	svc := openService(t)
	b := svc.Blobs()
	ctx := context.Background()
	caller := deviceCaller("dev-a", "/work/a")
	data := []byte("same-bytes")
	sha := blobSHA(data)
	native := BlobSpec{SHA256: sha, Size: int64(len(data)), PartSize: 4,
		Project: "/work/a", SessionKey: "key-a", Kind: "native-session"}
	uploadBlob(t, b, native, caller, data)

	attachment := native
	attachment.Kind = "attachment"
	state, err := b.Init(ctx, attachment, caller)
	if err != nil {
		t.Fatal(err)
	}
	if state.Deduplicated {
		t.Fatal("different kind was deduplicated")
	}
	putAllParts(t, b, state, caller, data)
	if _, err := b.Complete(ctx, state.UploadID, caller); err != nil {
		t.Fatal(err)
	}
	refs, err := b.store.ListBlobRefs(ctx, sha)
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 2 {
		t.Fatalf("refs = %+v", refs)
	}
	kinds := map[string]bool{}
	for _, ref := range refs {
		kinds[ref.Kind] = true
	}
	if !kinds["native-session"] || !kinds["attachment"] {
		t.Fatalf("kinds = %v", kinds)
	}
}

// Knowing a digest is not possession. A same-repo device that declares an
// existing address and uploads same-size garbage must fail the whole-hash
// check instead of reusing the object and receiving a reference to it.
func TestForgedPartsCannotClaimExistingObject(t *testing.T) {
	svc := openService(t)
	b := svc.Blobs()
	ctx := context.Background()
	original := []byte("real-data")
	sha := blobSHA(original)
	owner := deviceCaller("dev-a", "/work/a")
	uploadBlob(t, b, BlobSpec{SHA256: sha, Size: int64(len(original)), PartSize: 4,
		Project: "/work/a", SessionKey: "key-a"}, owner, original)

	other := deviceCaller("dev-b", "/work/a")
	garbage := []byte("fake-data")
	if len(garbage) != len(original) {
		t.Fatalf("payloads differ in length: %d vs %d", len(garbage), len(original))
	}
	spec := BlobSpec{SHA256: sha, Size: int64(len(original)), PartSize: 4,
		Project: "/work/a", SessionKey: "key-a"}
	state, err := b.Init(ctx, spec, other)
	if err != nil {
		t.Fatal(err)
	}
	if state.Deduplicated {
		t.Fatal("other device was deduplicated on init")
	}
	putAllParts(t, b, state, other, garbage)
	if _, err := b.Complete(ctx, state.UploadID, other); !errors.Is(err, ErrBlobHashMismatch) {
		t.Fatalf("forged complete = %v", err)
	}
	if _, err := b.AuthorizedRef(ctx, sha, other); !errors.Is(err, ErrBlobNotFound) {
		t.Fatalf("forged upload obtained a ref: %v", err)
	}
	stored, err := os.ReadFile(b.objectPath(sha))
	if err != nil || !bytes.Equal(stored, original) {
		t.Fatalf("object changed: %q %v", stored, err)
	}
	refs, err := b.store.ListBlobRefs(ctx, sha)
	if err != nil || len(refs) != 1 || refs[0].OwnerDeviceID != "dev-a" {
		t.Fatalf("refs = %+v %v", refs, err)
	}
}

// A restored database can keep a reference whose object row is gone. The
// healthy-object loop cannot see it, so VerifyAll must cross-check both
// directions.
func TestVerifyDetectsDanglingRef(t *testing.T) {
	svc := openService(t)
	b := svc.Blobs()
	ctx := context.Background()
	caller := deviceCaller("dev-a", "/work/a")
	data := []byte("healthy")
	uploadBlob(t, b, BlobSpec{SHA256: blobSHA(data), Size: int64(len(data)), PartSize: 4, Project: "/work/a"}, caller, data)

	missing := strings.Repeat("ab", 32)
	dsn := "file:" + filepath.ToSlash(b.store.Path()) + "?_pragma=foreign_keys(OFF)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.ExecContext(ctx, `
		INSERT INTO blob_refs (sha256, project, session_key, owner_device_id, kind, created_at)
		VALUES (?, ?, '', '', 'generic', ?)
	`, missing, "/work/a", time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}

	report, err := svc.VerifyContent(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if report.OK || report.BrokenRefs != 1 {
		t.Fatalf("report = %+v", report)
	}
	found := false
	for _, issue := range report.Issues {
		if issue.Kind == "ref_missing_object" && issue.SHA256 == missing {
			found = true
		}
	}
	if !found {
		t.Fatalf("issues = %+v", report.Issues)
	}
}

// dataDir is a test-only view of the store path's parent for object checks.
func (s *Service) dataDir() string { return filepath.Dir(filepath.Dir(s.store.Path())) }
