package httpapi

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/transport/hubclient"
)

// TestLiveProtocolHTTPRejectsAndReadsWithAuthorization covers the live routes
// through the real client. The first projection of a lineage needs a checkpoint
// and an uploaded object, so accepted-receipt behaviour is tested at the service
// layer; these cases check the wire contract and read isolation.
func TestLiveProtocolHTTPRejectsAndReadsWithAuthorization(t *testing.T) {
	srv, st, cleanup := newHistoryServer(t, t.TempDir())
	defer cleanup()
	srv.Protocol = lineage.New(st, lineage.Options{})
	aToken := pairBlobDevice(t, srv, "live-device-a", []string{"git:host/org/repo"})
	bToken := pairBlobDevice(t, srv, "live-device-b", []string{"git:host/other"})
	server := httptest.NewServer(srv.Handler())
	defer server.Close()
	srv.AllowedHosts[strings.TrimPrefix(server.URL, "http://")] = true
	client := &hubclient.ControlClient{HubURL: server.URL}
	ctx := context.Background()

	runtime := lineage.Runtime{DeviceID: "live-device-a", ID: "runtime-live-a", MachineID: "machine-a"}
	var seq int
	request := func(action string) lineage.Request {
		seq++
		return lineage.Request{Version: lineage.Version, Action: action, RequestID: "live-" + strings.Repeat("x", seq), Runtime: runtime, LineageID: "live0", Copy: lineage.Copy{ID: "live-copy"}}
	}
	apply := func(q lineage.Request) lineage.Result {
		t.Helper()
		result, err := client.ProtocolAction(ctx, aToken, q)
		if err != nil {
			t.Fatalf("%s: %v", q.Action, err)
		}
		return result
	}
	runtime = *apply(request("runtime.register")).Runtime
	q := request("lineage.create")
	q.RepoKey = "git:host/org/repo"
	apply(q)
	q = request("copy.register")
	q.Copy = lineage.Copy{ID: "live-copy", DeviceID: runtime.DeviceID, HomeID: "home-a", FileInstanceID: "file-a", NativeKey: "codex:session", LineageID: "live0"}
	apply(q)
	q = request("observer.register")
	q.Base, q.LocalHead, q.WantLease = lineage.EmptyHead(), lineage.EmptyHead(), true
	claim := apply(q).State.Lease.Claim

	// A manifest whose object was never staged must be refused over HTTP.
	manifest := []byte(`{"schema":"history-projection/v1"}`)
	live := request("live.publish")
	live.Claim = claim
	live.ExpectedHead = lineage.EmptyHead()
	live.Live = lineage.NewLivePublish(lineage.KindProjection, "http-batch", manifest, true, "missing-checkpoint")
	if _, err := client.ProtocolLivePublish(ctx, aToken, live); !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("unstaged live publish over HTTP: %v", err)
	}
	alias := live
	alias.Action = "history.live.publish"
	alias.RequestID = "live-alias"
	if _, err := client.ProtocolLivePublish(ctx, aToken, alias); !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("alias action: %v", err)
	}
	if _, err := client.ProtocolLivePublish(ctx, aToken, request("live.publish")); !errors.Is(err, lineage.ErrConflict) { // rejected before sending
		t.Fatalf("publish without body was accepted: %v", err)
	}

	page, err := client.ProtocolLiveItems(ctx, aToken, "live0", lineage.KindProjection, 0, 10)
	if err != nil || page.Authority != lineage.AuthorityHistoryOnly || len(page.Items) != 0 || page.HasMore {
		t.Fatalf("empty projection page: %+v %v", page, err)
	}
	if _, err := client.ProtocolLiveItems(ctx, aToken, "live0", "canonical", 0, 10); err == nil {
		t.Fatal("invalid live kind accepted")
	}
	if _, err := client.ProtocolLiveItems(ctx, aToken, "live0", lineage.KindDelta, 0, 0); err == nil {
		t.Fatal("zero limit accepted")
	}
	if _, err := client.ProtocolLiveItems(ctx, bToken, "live0", lineage.KindProjection, 0, 10); !errors.Is(err, lineage.ErrMissing) {
		t.Fatalf("cross-repo live read: %v", err)
	}
	if _, err := client.ProtocolLiveSearch(ctx, bToken, "live0", "anything", 10); !errors.Is(err, lineage.ErrMissing) {
		t.Fatalf("cross-repo live search: %v", err)
	}
	search, err := client.ProtocolLiveSearch(ctx, aToken, "live0", "anything", 10)
	if err != nil || search.Authority != lineage.AuthorityHistoryOnly || len(search.Hits) != 0 {
		t.Fatalf("search: %+v %v", search, err)
	}
	if _, err := client.ProtocolLiveSearch(ctx, aToken, "live0", "", 10); err == nil {
		t.Fatal("empty search accepted")
	}
	// The canonical /history route is unaffected by live routes.
	if _, err := client.ProtocolHistory(ctx, aToken, "live0", 0); err != nil {
		t.Fatalf("canonical history: %v", err)
	}
}
