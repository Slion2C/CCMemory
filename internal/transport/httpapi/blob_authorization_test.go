package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	auth "agentrepo/internal/auth"
	content "agentrepo/internal/content"
	"agentrepo/internal/sessions"
)

// A copy-scoped blob request identifies its session through the protocol
// snapshot, so it must not scan the whole directory first. A repository denial on
// that branch is a 403, not the 500 the old error mapping produced.
func TestBlobCopyDenialReturnsForbiddenWithoutDirectoryList(t *testing.T) {
	srv, _ := newBlobServer(t)
	dir := &countingSessionDirectory{listErr: errors.New("directory List must not run")}
	srv.Sessions = dir
	token := pairBlobDevice(t, srv, "blob-copy-denied", []string{"*"})
	rec := hubCall(t, srv, http.MethodPost, "/api/hub/blob-uploads", token, "{}",
		"", http.Header{
			"X-AgentRepo-Copy":    {"copy-1"},
			"X-AgentRepo-Lineage": {"lineage-1"},
		})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("copy-scoped blob upload without a protocol snapshot = %d %s", rec.Code, rec.Body.String())
	}
	if dir.listCalls != 0 {
		t.Fatalf("directory List calls = %d, want 0", dir.listCalls)
	}
}

// countingBlobDirectory proves the legacy chunk path did not materialize the
// whole session snapshot. It keeps the repository-directory capability so the
// historical fallback behaves exactly as it did before.
type countingBlobDirectory struct {
	SessionDirectory
	RepositoryDirectory
	listCalls int
}

func (d *countingBlobDirectory) List() ([]sessions.Session, string, error) {
	d.listCalls++
	return d.SessionDirectory.List()
}

type forbiddenSessionKeyAuthorizer struct{}

func (forbiddenSessionKeyAuthorizer) AuthorizeSessionKey(context.Context, []string, string) (sessions.Session, bool, error) {
	return sessions.Session{}, false, auth.ErrForbidden
}

func legacyBlobServer(t *testing.T) (*Server, *countingBlobDirectory, string, content.UploadState, []byte) {
	t.Helper()
	srv, _ := newBlobServer(t)
	const (
		deviceID   = "dev-legacy-scope"
		project    = "/work/legacy"
		repoKey    = "git:host/legacy"
		sessionKey = "session-legacy"
	)
	item := sessions.Session{Key: sessionKey, SyncKey: "native-legacy", DeviceID: deviceID, RepoKey: repoKey, Project: project}
	data := []byte("legacy-chunked-upload")
	caller := content.BlobCaller{
		Repos:                    []string{repoKey},
		DeviceID:                 deviceID,
		Sessions:                 []sessions.Session{item},
		SessionsProvided:         true,
		SnapshotProvidedByDevice: map[string]bool{deviceID: true},
	}
	state, err := srv.Blobs.(*content.Blobs).Init(context.Background(), content.BlobSpec{
		SHA256: blobSHAOf(data), Size: int64(len(data)), PartSize: 4, Project: project, SessionKey: sessionKey,
	}, caller)
	if err != nil {
		t.Fatalf("seed upload: %v", err)
	}
	token := pairBlobDevice(t, srv, deviceID, []string{repoKey})
	base := srv.Sessions
	repoDir, ok := base.(RepositoryDirectory)
	if !ok {
		t.Fatal("test session directory lacks the repository capability")
	}
	dir := &countingBlobDirectory{SessionDirectory: base, RepositoryDirectory: repoDir}
	srv.Sessions = dir
	return srv, dir, token, state, data
}

// A legacy chunk upload (no X-AgentRepo-Copy header) is bound to its exact
// session key, so part PUT and complete authorize from that one key instead of
// listing the whole directory. Unauthorized callers still lose.
func TestLegacyBlobPartUsesUploadScopeWithoutDirectoryList(t *testing.T) {
	srv, dir, token, state, data := legacyBlobServer(t)
	srv.SessionKeys = &recordingSessionKeyAuthorizer{items: map[string]sessions.Session{
		"session-legacy": {Key: "session-legacy", SyncKey: "native-legacy", DeviceID: "dev-legacy-scope", RepoKey: "git:host/legacy", Project: "/work/legacy"},
	}}
	for n := 1; n <= state.PartCount; n++ {
		start := int64(n-1) * state.PartSize
		end := min(start+state.PartSize, int64(len(data)))
		if rec := blobPutPart(t, srv, token, state.UploadID, n, data[start:end]); rec.Code != http.StatusOK {
			t.Fatalf("part %d = %d %s", n, rec.Code, rec.Body.String())
		}
	}
	if rec := blobComplete(t, srv, token, state.UploadID); rec.Code != http.StatusOK {
		t.Fatalf("complete = %d %s", rec.Code, rec.Body.String())
	}
	if dir.listCalls != 0 {
		t.Fatalf("directory List calls = %d, want 0", dir.listCalls)
	}
}

func TestLegacyBlobPartRevokedSessionIsRejectedWithoutDirectoryList(t *testing.T) {
	srv, dir, token, state, data := legacyBlobServer(t)
	srv.SessionKeys = forbiddenSessionKeyAuthorizer{}
	rec := blobPutPart(t, srv, token, state.UploadID, 1, data[:4])
	if rec.Code != http.StatusForbidden {
		t.Fatalf("revoked session part = %d %s", rec.Code, rec.Body.String())
	}
	if dir.listCalls != 0 {
		t.Fatalf("directory List calls = %d, want 0", dir.listCalls)
	}
}

// Without an upload row there is no scope to resolve. The historical snapshot
// path must still run and produce the same not-found answer, so old clients and
// aborted uploads keep their behaviour.
func TestLegacyBlobPartUnknownUploadFallsBackToSnapshot(t *testing.T) {
	srv, _ := newBlobServer(t)
	token := pairBlobDevice(t, srv, "dev-blob-fallback", []string{"/work/fallback"})
	base := srv.Sessions
	repoDir, ok := base.(RepositoryDirectory)
	if !ok {
		t.Fatal("test session directory lacks the repository capability")
	}
	dir := &countingBlobDirectory{SessionDirectory: base, RepositoryDirectory: repoDir}
	srv.Sessions = dir
	authorizer := &recordingSessionKeyAuthorizer{}
	srv.SessionKeys = authorizer
	rec := blobPutPart(t, srv, token, strings.Repeat("a", 32), 1, []byte("x"))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown upload part = %d %s", rec.Code, rec.Body.String())
	}
	if dir.listCalls != 1 {
		t.Fatalf("directory List calls = %d, want 1 (fallback path)", dir.listCalls)
	}
	if len(authorizer.calls) != 0 {
		t.Fatalf("exact authorizer calls = %v, want none without an upload row", authorizer.calls)
	}
}
