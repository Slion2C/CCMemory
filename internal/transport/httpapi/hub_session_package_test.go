package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/content"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/transport/hubclient"
)

// The session-object download route must answer 404 when the server has no
// content store attached. Local tooling and partially assembled tests set
// Protocol without Blobs; a nil pointer dereference here was a real panic.
func TestHubSessionPackageRequiresBlobStore(t *testing.T) {
	data := t.TempDir()
	srv, st, cleanup := newHistoryServer(t, data)
	defer cleanup()
	srv.Blobs = content.NewBlobs(st, data)
	srv.Protocol = lineage.New(st, lineage.Options{})
	token := pairBlobDevice(t, srv, "nilblobs", []string{"git:host/org/repo"})
	httpServer := httptest.NewServer(srv.Handler())
	defer httpServer.Close()
	srv.AllowedHosts[strings.TrimPrefix(httpServer.URL, "http://")] = true
	server := httpServer.URL
	client := &hubclient.ControlClient{HubURL: server}
	ctx := context.Background()

	rt := lineage.Runtime{DeviceID: "nilblobs", ID: "nilblobs-rt", MachineID: "nilblobs-machine"}
	seq := 0
	request := func(action string) lineage.Request {
		seq++
		return lineage.Request{Version: lineage.Version, Action: action, RequestID: fmt.Sprintf("nilblobs-%d", seq),
			Runtime: rt, LineageID: "nilblobs-lineage", Copy: lineage.Copy{ID: "nilblobs-copy"}}
	}
	apply := func(q lineage.Request) lineage.Result {
		t.Helper()
		res, err := client.ProtocolAction(ctx, token, q)
		if err != nil {
			t.Fatalf("%s: %v", q.Action, err)
		}
		return res
	}
	rt = *apply(request("runtime.register")).Runtime
	q := request("lineage.create")
	q.RepoKey = "git:host/org/repo"
	apply(q)
	q = request("copy.register")
	q.Copy = lineage.Copy{ID: "nilblobs-copy", DeviceID: rt.DeviceID, HomeID: "nilblobs-home",
		FileInstanceID: "nilblobs-file", NativeKey: "codex:session", LineageID: "nilblobs-lineage"}
	apply(q)
	q = request("observer.register")
	q.Base, q.LocalHead, q.WantLease = lineage.EmptyHead(), lineage.EmptyHead(), true
	claim := apply(q).State.Lease.Claim

	manifestPath := filepath.Join(t.TempDir(), "manifest")
	if err := os.WriteFile(manifestPath, []byte("native manifest"), 0o600); err != nil {
		t.Fatal(err)
	}
	bc := &hubclient.BlobClient{HubURL: server, Token: token, LineageID: "nilblobs-lineage",
		CopyID: "nilblobs-copy", Project: "/work"}
	manifest, err := bc.Upload(ctx, manifestPath, hubclient.BlobMeta{
		Project: "/work", SessionKey: "device:nilblobs:codex:session", Kind: "session-manifest",
	})
	if err != nil {
		t.Fatal(err)
	}
	q = request("checkpoint.put")
	q.Claim = claim
	q.Checkpoint = &lineage.Checkpoint{ID: "nilblobs-checkpoint", Claim: claim, CoversThrough: lineage.EmptyHead(),
		Manifest: manifest, Objects: []string{manifest}, Recoverability: "partial", CaptureMode: "live",
		NativeCut: lineage.NativeCut{Hash: lineage.EmptyHead().Hash, AdapterVersion: "fixture"}}
	apply(q)

	srv.Blobs = nil
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		server+"/api/hub/sessions/nilblobs-lineage/objects/"+manifest, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("missing blob store = %d, want 404", res.StatusCode)
	}
	if !strings.Contains(res.Header.Get("Content-Type"), "application/json") {
		t.Fatalf("missing blob store response content type = %q", res.Header.Get("Content-Type"))
	}
}
