package httpapi

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/content"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/contentfs"
	"agentrepo/internal/transport/hubclient"
)

// Uploaded and pinned code objects must be downloadable through the real restore
// endpoint, without making unrelated CAS objects accessible.
func TestIndependentCheckpointCodeDownloadScope(t *testing.T) {
	data := t.TempDir()
	srv, st, cleanup := newHistoryServer(t, data)
	defer cleanup()
	srv.Blobs = content.NewBlobs(st, contentfs.New(data))
	srv.Protocol = lineage.New(st, lineage.Options{})
	token := pairBlobDevice(t, srv, "code-device", []string{"git:host/org/repo"})
	server := httptest.NewServer(srv.Handler())
	defer server.Close()
	srv.AllowedHosts[strings.TrimPrefix(server.URL, "http://")] = true
	client := &hubclient.ControlClient{HubURL: server.URL}
	ctx := context.Background()
	rt := lineage.Runtime{DeviceID: "code-device", ID: "code-rt", MachineID: "code-machine"}
	seq := 0
	request := func(action string) lineage.Request {
		seq++
		return lineage.Request{Version: lineage.Version, Action: action, RequestID: fmt.Sprintf("code-%d", seq), Runtime: rt, LineageID: "code-lineage", Copy: lineage.Copy{ID: "code-copy"}}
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
	q.Copy = lineage.Copy{ID: "code-copy", DeviceID: rt.DeviceID, HomeID: "code-home", FileInstanceID: "code-file", NativeKey: "codex:session", LineageID: "code-lineage"}
	apply(q)
	q = request("observer.register")
	q.Base, q.LocalHead, q.WantLease = lineage.EmptyHead(), lineage.EmptyHead(), true
	claim := apply(q).State.Lease.Claim
	upload := func(raw []byte, kind string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "object")
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		bc := &hubclient.BlobClient{HubURL: server.URL, Token: token, LineageID: "code-lineage", CopyID: "code-copy", Project: "/work"}
		sha, err := bc.Upload(ctx, path, hubclient.BlobMeta{Project: "/work", SessionKey: "device:code-device:codex:session", Kind: kind})
		if err != nil {
			t.Fatal(err)
		}
		return sha
	}
	native := upload([]byte("native manifest"), "session-manifest")
	cmRaw, cbRaw := []byte("code manifest fixture"), []byte("code bundle fixture")
	cm := upload(cmRaw, "code-manifest")
	cb := upload(cbRaw, "code-bundle")
	unrelated := upload([]byte("unreferenced object"), "code-bundle")
	q = request("checkpoint.put")
	q.Claim = claim
	q.Checkpoint = &lineage.Checkpoint{ID: "code-checkpoint", Claim: claim, CoversThrough: lineage.EmptyHead(), Manifest: native, Objects: []string{native}, Recoverability: "partial", CaptureMode: "live", NativeCut: lineage.NativeCut{Hash: lineage.EmptyHead().Hash, AdapterVersion: "fixture"}, Code: &lineage.CodeBinding{CheckpointID: "code-checkpoint", ManifestSHA256: cm, BundleSHA256: cb}}
	apply(q)
	for _, tc := range []struct {
		sha    string
		body   []byte
		status int
	}{{cm, cmRaw, 200}, {cb, cbRaw, 200}, {unrelated, nil, 404}} {
		req, err := http.NewRequestWithContext(ctx, "GET", server.URL+"/api/hub/sessions/code-lineage/objects/"+tc.sha, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != tc.status {
			t.Errorf("object %s: status=%d want=%d", tc.sha, res.StatusCode, tc.status)
			continue
		}
		if tc.status == 200 && string(raw) != string(tc.body) {
			t.Error("downloaded bytes differ")
		}
	}
}
