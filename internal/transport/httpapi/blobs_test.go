package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	content "agentrepo/internal/content"
	devices "agentrepo/internal/devices"
	"agentrepo/internal/sessions"
	"agentrepo/internal/storage/contentfs"
	"agentrepo/internal/testsupport"
)

func newBlobServer(t *testing.T) (*Server, string) {
	t.Helper()
	data := t.TempDir()
	svc, err := testsupport.OpenHub(data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	svc.EnableAuth("admin-pass")
	return &Server{
		Sessions: svc, Blobs: svc.Blobs(),
		Auth:         svc.Authenticator(),
		Devices:      svc.DeviceHub(),
		AllowedHosts: Hosts("7433"),
	}, data
}

func pairBlobDevice(t *testing.T, srv *Server, id string, repos []string) string {
	t.Helper()
	pairing, err := srv.Devices.CreatePairing(context.Background(), "desk", repos)
	if err != nil {
		t.Fatal(err)
	}
	token, err := srv.Devices.Pair(context.Background(), devices.PairInput{
		Token: pairing.Token, DeviceID: id, RuntimeID: "rt-" + id, Name: "desk",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, repo := range repos {
		if repo == "*" || strings.HasPrefix(repo, "git:") || strings.HasPrefix(repo, "local:") {
			continue
		}
		if err := srv.Devices.(*devices.Devices).ApplyWorkspaces(context.Background(), id, devices.Presence{
			Workspaces: []sessions.RepoWorkspace{{CWD: repo, WorktreeRoot: repo}},
			Sessions:   []sessions.Session{{Key: "session-" + id, CWD: repo, Updated: time.Now().UTC()}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	return token
}

func blobSHAOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func blobInit(t *testing.T, srv *Server, token string, spec map[string]any) content.UploadState {
	t.Helper()
	rec := hubCall(t, srv, http.MethodPost, "/api/hub/blob-uploads", token, mustJSON(t, spec), "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("init = %d %s", rec.Code, rec.Body.String())
	}
	var state content.UploadState
	if err := json.Unmarshal(rec.Body.Bytes(), &state); err != nil {
		t.Fatal(err)
	}
	return state
}

func blobPutPart(t *testing.T, srv *Server, token, uploadID string, partNo int, chunk []byte) *httptest.ResponseRecorder {
	t.Helper()
	path := "/api/hub/blob-uploads/" + uploadID + "/parts/" + strconv.Itoa(partNo)
	req := httptest.NewRequest(http.MethodPut, path, bytes.NewReader(chunk))
	req.Host = "127.0.0.1:7433"
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Part-SHA256", blobSHAOf(chunk))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func blobComplete(t *testing.T, srv *Server, token, uploadID string) *httptest.ResponseRecorder {
	t.Helper()
	return hubCall(t, srv, http.MethodPost, "/api/hub/blob-uploads/"+uploadID+"/complete", token, "{}", "", nil)
}

func blobDownloadReq(srv *Server, token, sha string, header http.Header) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/api/hub/blobs/"+sha, nil)
	req.Host = "127.0.0.1:7433"
	req.Header.Set("Authorization", "Bearer "+token)
	for key, values := range header {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func uploadOverHTTP(t *testing.T, srv *Server, token, project string, data []byte, partSize int64) content.UploadState {
	t.Helper()
	sha := blobSHAOf(data)
	spec := map[string]any{
		"sha256": sha, "size": len(data), "partSize": partSize, "project": project,
	}
	state := blobInit(t, srv, token, spec)
	for n := 1; n <= state.PartCount; n++ {
		start := int64(n-1) * state.PartSize
		end := min(start+state.PartSize, int64(len(data)))
		rec := blobPutPart(t, srv, token, state.UploadID, n, data[start:end])
		if rec.Code != http.StatusOK {
			t.Fatalf("part %d = %d %s", n, rec.Code, rec.Body.String())
		}
	}
	rec := blobComplete(t, srv, token, state.UploadID)
	if rec.Code != http.StatusOK {
		t.Fatalf("complete = %d %s", rec.Code, rec.Body.String())
	}
	return state
}

func TestBlobHTTPResumeDedupeRange(t *testing.T) {
	srv, _ := newBlobServer(t)
	token := pairBlobDevice(t, srv, "dev-blob-a", []string{"/work/a"})
	data := []byte("0123456789")
	sha := blobSHAOf(data)

	state := blobInit(t, srv, token, map[string]any{
		"sha256": sha, "size": 10, "partSize": 4, "project": "/work/a",
	})
	if state.PartCount != 3 {
		t.Fatalf("state = %+v", state)
	}
	if rec := blobPutPart(t, srv, token, state.UploadID, 1, data[:4]); rec.Code != http.StatusOK {
		t.Fatalf("binary part rejected: %d %s", rec.Code, rec.Body.String())
	}
	resumed := blobInit(t, srv, token, map[string]any{
		"sha256": sha, "size": 10, "partSize": 4, "project": "/work/a",
	})
	if resumed.UploadID != state.UploadID || len(resumed.UploadedParts) != 1 || resumed.UploadedParts[0] != 1 {
		t.Fatalf("resume = %+v", resumed)
	}
	for n := 2; n <= 3; n++ {
		start := int64(n-1) * 4
		end := min(start+4, int64(len(data)))
		if rec := blobPutPart(t, srv, token, state.UploadID, n, data[start:end]); rec.Code != http.StatusOK {
			t.Fatalf("part %d = %d %s", n, rec.Code, rec.Body.String())
		}
	}
	if rec := blobComplete(t, srv, token, state.UploadID); rec.Code != http.StatusOK {
		t.Fatalf("complete = %d %s", rec.Code, rec.Body.String())
	}

	again := blobInit(t, srv, token, map[string]any{
		"sha256": sha, "size": 10, "partSize": 4, "project": "/work/a",
	})
	if !again.Deduplicated || again.UploadID != "" {
		t.Fatalf("dedupe = %+v", again)
	}

	downloaded := blobDownloadReq(srv, token, sha, nil)
	if downloaded.Code != http.StatusOK || !bytes.Equal(downloaded.Body.Bytes(), data) {
		t.Fatalf("download = %d %q", downloaded.Code, downloaded.Body.String())
	}
	if downloaded.Header().Get("ETag") != `"`+sha+`"` ||
		downloaded.Header().Get("X-Content-SHA256") != sha ||
		downloaded.Header().Get("Accept-Ranges") != "bytes" {
		t.Fatalf("download headers = %+v", downloaded.Header())
	}

	ranged := blobDownloadReq(srv, token, sha, http.Header{"Range": []string{"bytes=2-5"}})
	if ranged.Code != http.StatusPartialContent {
		t.Fatalf("range = %d %s", ranged.Code, ranged.Body.String())
	}
	if !bytes.Equal(ranged.Body.Bytes(), data[2:6]) {
		t.Fatalf("range body = %q", ranged.Body.String())
	}
	if got := ranged.Header().Get("Content-Range"); got != "bytes 2-5/10" {
		t.Fatalf("content-range = %q", got)
	}

	verified := hubCall(t, srv, http.MethodGet, "/api/hub/blobs/"+sha+"/verify", token, "", "", nil)
	if verified.Code != http.StatusOK || !strings.Contains(verified.Body.String(), `"ok":true`) {
		t.Fatalf("verify = %d %s", verified.Code, verified.Body.String())
	}
}

func TestBlobHTTPAuthorizationBoundaries(t *testing.T) {
	srv, dataDir := newBlobServer(t)
	owner := pairBlobDevice(t, srv, "dev-owner01", []string{"/work/a"})
	otherRepo := pairBlobDevice(t, srv, "dev-other02", []string{"/work/b"})

	data := []byte("secret-bytes")
	sha := blobSHAOf(data)
	uploadOverHTTP(t, srv, owner, "/work/a", data, 4)
	sameRepo := pairBlobDevice(t, srv, "dev-other01", []string{"/work/a"})

	if rec := blobDownloadReq(srv, sameRepo, sha, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("same-repo device download = %d %s", rec.Code, rec.Body.String())
	}
	if rec := blobDownloadReq(srv, otherRepo, sha, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("other-repo device download = %d %s", rec.Code, rec.Body.String())
	}
	if rec := hubCall(t, srv, http.MethodPost, "/api/hub/blob-uploads", otherRepo,
		mustJSON(t, map[string]any{"sha256": blobSHAOf([]byte("x")), "size": 1, "project": "/work/a"}), "", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("out-of-scope init = %d %s", rec.Code, rec.Body.String())
	}

	admin := loginAdmin(t, srv)
	if rec := hubCall(t, srv, http.MethodGet, "/api/hub/blobs/"+sha, "", "", "", headerCookie(admin)); rec.Code != http.StatusOK {
		t.Fatalf("admin download = %d %s", rec.Code, rec.Body.String())
	}
	items, _, err := srv.Sessions.(*testsupport.Service).List()
	if err != nil || len(items) == 0 {
		t.Fatalf("list snapshots = %+v %v", items, err)
	}
	var ownerRepoKey string
	for _, item := range items {
		if item.DeviceID == "dev-owner01" {
			ownerRepoKey = item.RepoKey
			break
		}
	}
	if ownerRepoKey == "" {
		t.Fatalf("owner repo key missing: %+v", items)
	}
	browser, _, _, err := srv.Auth.IssueToken(context.Background(), "reader", []string{ownerRepoKey})
	if err != nil {
		t.Fatal(err)
	}
	if rec := blobDownloadReq(srv, browser, sha, nil); rec.Code != http.StatusOK {
		t.Fatalf("browser download = %d %s", rec.Code, rec.Body.String())
	}
	outsider, _, _, err := srv.Auth.IssueToken(context.Background(), "outsider", []string{"/work/b"})
	if err != nil {
		t.Fatal(err)
	}
	if rec := blobDownloadReq(srv, outsider, sha, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("outsider download = %d %s", rec.Code, rec.Body.String())
	}

	// Device tokens stay confined to the blob routes.
	if rec := hubCall(t, srv, http.MethodGet, "/api/sessions", owner, "", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("device token on sessions = %d %s", rec.Code, rec.Body.String())
	}
	// A corrupt physical file is reported, not served.
	if err := os.Remove(filepath.Join(contentfs.ObjectsDir(dataDir), sha[:2], sha)); err != nil {
		t.Fatal(err)
	}
	if rec := blobDownloadReq(srv, browser, sha, nil); rec.Code != http.StatusGone {
		t.Fatalf("corrupt download = %d %s", rec.Code, rec.Body.String())
	}
}

func TestBlobHTTPAuthorizationBindsRepositoryIdentity(t *testing.T) {
	srv, _ := newBlobServer(t)
	ctx := context.Background()
	tokenA := pairBlobDevice(t, srv, "dev-blob-repo-a", []string{"*"})
	tokenB := pairBlobDevice(t, srv, "dev-blob-repo-b", []string{"*"})
	const cwd = "/work/demo"
	if err := srv.Devices.(*devices.Devices).ApplyWorkspaces(ctx, "dev-blob-repo-a", devices.Presence{
		Workspaces: []sessions.RepoWorkspace{{CWD: cwd, WorktreeRoot: cwd, RemoteURL: "https://host/org/a.git", IsGit: true}},
		Sessions:   []sessions.Session{{Key: "session-a", ID: "id-a", CWD: cwd, Updated: time.Now().UTC()}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := srv.Devices.(*devices.Devices).ApplyWorkspaces(ctx, "dev-blob-repo-b", devices.Presence{
		Workspaces: []sessions.RepoWorkspace{{CWD: cwd, WorktreeRoot: cwd, RemoteURL: "https://host/org/b.git", IsGit: true}},
		Sessions:   []sessions.Session{{Key: "session-b", ID: "id-b", CWD: cwd, Updated: time.Now().UTC()}},
	}); err != nil {
		t.Fatal(err)
	}
	browserB, _, _, err := srv.Auth.IssueToken(ctx, "repo-b", []string{"git:host/org/b"})
	if err != nil {
		t.Fatal(err)
	}

	dataA := []byte("blob-from-repository-a")
	shaA := blobSHAOf(dataA)
	uploadOverHTTP(t, srv, tokenA, cwd, dataA, 4)
	if rec := blobDownloadReq(srv, browserB, shaA, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("repo B downloaded repo A blob = %d %s", rec.Code, rec.Body.String())
	}
	if rec := hubCall(t, srv, http.MethodGet, "/api/hub/blobs/"+shaA+"/verify", browserB, "", "", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("repo B verified repo A blob = %d %s", rec.Code, rec.Body.String())
	}

	dataB := []byte("blob-from-repository-b")
	shaB := blobSHAOf(dataB)
	uploadOverHTTP(t, srv, tokenB, cwd, dataB, 4)
	if rec := blobDownloadReq(srv, browserB, shaB, nil); rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), dataB) {
		t.Fatalf("repo B download = %d %q", rec.Code, rec.Body.String())
	}
	if rec := hubCall(t, srv, http.MethodGet, "/api/hub/blobs/"+shaB+"/verify", browserB, "", "", nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("repo B verify = %d %s", rec.Code, rec.Body.String())
	}
}

func TestBlobHTTPWildcardRunnerStaysOnOwnDevice(t *testing.T) {
	srv, _ := newBlobServer(t)
	owner := pairBlobDevice(t, srv, "dev-wild-owner", []string{"*"})
	other := pairBlobDevice(t, srv, "dev-wild-other", []string{"*"})
	data := []byte("wildcard-owner-blob")
	sha := blobSHAOf(data)
	uploadOverHTTP(t, srv, owner, "/work/wild", data, 4)
	if rec := blobDownloadReq(srv, other, sha, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("wildcard runner downloaded another device blob = %d %s", rec.Code, rec.Body.String())
	}

	pending := []byte("wildcard-owner-upload")
	state := blobInit(t, srv, owner, map[string]any{
		"sha256": blobSHAOf(pending), "size": len(pending), "partSize": 4, "project": "/work/wild",
	})
	if rec := hubCall(t, srv, http.MethodGet, "/api/hub/blob-uploads/"+state.UploadID, other, "", "", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("wildcard runner inspected another device upload = %d %s", rec.Code, rec.Body.String())
	}
	if rec := hubCall(t, srv, http.MethodDelete, "/api/hub/blob-uploads/"+state.UploadID, other, "{}", "", nil); rec.Code != http.StatusOK {
		t.Fatalf("wildcard runner abort response = %d %s", rec.Code, rec.Body.String())
	}
	if rec := hubCall(t, srv, http.MethodGet, "/api/hub/blob-uploads/"+state.UploadID, owner, "", "", nil); rec.Code != http.StatusOK {
		t.Fatalf("owner upload disappeared after cross-device abort = %d %s", rec.Code, rec.Body.String())
	}
}

func TestBlobHTTPPathGrantWaitsForRepairedDeviceSnapshot(t *testing.T) {
	srv, _ := newBlobServer(t)
	ctx := context.Background()
	const deviceID = "dev-repair-blob"
	const project = "/work/repaired"
	runner := pairBlobDevice(t, srv, deviceID, []string{project})
	data := []byte("private-before-repair")
	sha := blobSHAOf(data)
	uploadOverHTTP(t, srv, runner, project, data, 4)
	browser, _, _, err := srv.Auth.IssueToken(ctx, "path-reader", []string{project})
	if err != nil {
		t.Fatal(err)
	}
	if rec := blobDownloadReq(srv, browser, sha, nil); rec.Code != http.StatusOK {
		t.Fatalf("path grant before repair = %d %s", rec.Code, rec.Body.String())
	}

	// Re-pairing clears the old sessions and snapshot marker. Until the new
	// runner reports its first snapshot, the old private reference is hidden.
	pairing, err := srv.Devices.CreatePairing(ctx, "desk", []string{project})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Devices.Pair(ctx, devices.PairInput{
		Token: pairing.Token, DeviceID: deviceID, RuntimeID: "rt-repaired-blob", Name: "desk",
	}); err != nil {
		t.Fatal(err)
	}
	if rec := blobDownloadReq(srv, browser, sha, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("path grant before repaired snapshot = %d %s", rec.Code, rec.Body.String())
	}
}

func TestBlobHTTPRejectsCompleteEmptyDeviceSnapshot(t *testing.T) {
	srv, _ := newBlobServer(t)
	ctx := context.Background()
	pairing, err := srv.Devices.CreatePairing(ctx, "desk", []string{"/work/a"})
	if err != nil {
		t.Fatal(err)
	}
	token, err := srv.Devices.Pair(ctx, devices.PairInput{
		Token: pairing.Token, DeviceID: "dev-empty-snapshot", RuntimeID: "rt-empty-snapshot", Name: "desk",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Devices.(*devices.Devices).ApplyWorkspaces(ctx, "dev-empty-snapshot", devices.Presence{}); err != nil {
		t.Fatal(err)
	}
	if rec := hubCall(t, srv, http.MethodPost, "/api/hub/blob-uploads", token,
		mustJSON(t, map[string]any{"sha256": blobSHAOf([]byte("empty-snapshot")), "size": 14, "partSize": 4, "project": "/work/a"}), "", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("empty snapshot upload = %d %s", rec.Code, rec.Body.String())
	}
}

func TestBlobHTTPPartAndUploadErrors(t *testing.T) {
	srv, _ := newBlobServer(t)
	token := pairBlobDevice(t, srv, "dev-errors01", []string{"/work/a"})
	data := []byte("abcdefgh")
	sha := blobSHAOf(data)
	state := blobInit(t, srv, token, map[string]any{"sha256": sha, "size": 8, "partSize": 4, "project": "/work/a"})

	req := httptest.NewRequest(http.MethodPut, "/api/hub/blob-uploads/"+state.UploadID+"/parts/1", bytes.NewReader(data[:4]))
	req.Host = "127.0.0.1:7433"
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Part-SHA256", blobSHAOf([]byte("wrong")))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad part = %d %s", rec.Code, rec.Body.String())
	}

	if rec := blobComplete(t, srv, token, state.UploadID); rec.Code != http.StatusConflict {
		t.Fatalf("incomplete = %d %s", rec.Code, rec.Body.String())
	}
	if rec := hubCall(t, srv, http.MethodGet, "/api/hub/blob-uploads/"+state.UploadID, token, "", "", nil); rec.Code != http.StatusOK {
		t.Fatalf("status = %d %s", rec.Code, rec.Body.String())
	}
	if rec := hubCall(t, srv, http.MethodPost, "/api/hub/blob-uploads", token,
		mustJSON(t, map[string]any{"sha256": "not-a-hash", "size": 1, "project": "/work/a"}), "", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad hash = %d %s", rec.Code, rec.Body.String())
	}
	if rec := hubCall(t, srv, http.MethodDelete, "/api/hub/blob-uploads/"+state.UploadID, token, "{}", "", nil); rec.Code != http.StatusOK {
		t.Fatalf("abort = %d %s", rec.Code, rec.Body.String())
	}
	if rec := hubCall(t, srv, http.MethodGet, "/api/hub/blob-uploads/"+state.UploadID, token, "", "", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("status after abort = %d %s", rec.Code, rec.Body.String())
	}
}

func TestBlobContentVerifyRequiresAdmin(t *testing.T) {
	srv, _ := newBlobServer(t)
	device := pairBlobDevice(t, srv, "dev-verify01", []string{"/work/a"})
	if rec := hubCall(t, srv, http.MethodGet, "/api/hub/content/verify", device, "", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("device verify = %d %s", rec.Code, rec.Body.String())
	}
	browser, _, _, err := srv.Auth.IssueToken(context.Background(), "reader", []string{"*"})
	if err != nil {
		t.Fatal(err)
	}
	if rec := hubCall(t, srv, http.MethodGet, "/api/hub/content/verify", browser, "", "", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin verify = %d %s", rec.Code, rec.Body.String())
	}
	admin := loginAdmin(t, srv)
	rec := hubCall(t, srv, http.MethodGet, "/api/hub/content/verify", "", "", "", headerCookie(admin))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("admin verify = %d %s", rec.Code, rec.Body.String())
	}
}

// The guard still rejects non-JSON writes outside the chunk route.
func TestBlobPartExemptionDoesNotLeak(t *testing.T) {
	srv, _ := newBlobServer(t)
	req := httptest.NewRequest(http.MethodPost, "/api/refresh", strings.NewReader("{}"))
	req.Host = "127.0.0.1:7433"
	req.Header.Set("Content-Type", "text/plain")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("plain refresh = %d %s", rec.Code, rec.Body.String())
	}
}
