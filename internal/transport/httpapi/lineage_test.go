package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/transport/hubclient"
)

func TestProtocolHTTPAuthenticatedRoundTripAndIsolation(t *testing.T) {
	srv, st, cleanup := newHistoryServer(t, t.TempDir())
	defer cleanup()
	srv.Protocol = lineage.New(st, lineage.Options{})
	aToken := pairBlobDevice(t, srv, "protocol-a", []string{"git:host/org/repo"})
	bToken := pairBlobDevice(t, srv, "protocol-b", []string{"git:host/other"})
	server := httptest.NewServer(srv.Handler())
	defer server.Close()
	srv.AllowedHosts[strings.TrimPrefix(server.URL, "http://")] = true
	client := &hubclient.ControlClient{HubURL: server.URL}
	ctx := context.Background()
	runtime := lineage.Runtime{DeviceID: "protocol-a", ID: "runtime-a", MachineID: "machine-a"}
	var seq int
	request := func(action string) lineage.Request {
		seq++
		return lineage.Request{Version: lineage.Version, Action: action, RequestID: fmt.Sprint(seq), Runtime: runtime, LineageID: "x0", Copy: lineage.Copy{ID: "copy-a"}}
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
	q.Copy = lineage.Copy{ID: "copy-a", DeviceID: runtime.DeviceID, HomeID: "home-a", FileInstanceID: "file-a", NativeKey: "codex:session", LineageID: "x0"}
	apply(q)
	q = request("observer.register")
	q.Base, q.LocalHead, q.WantLease = lineage.EmptyHead(), lineage.EmptyHead(), true
	claim := apply(q).State.Lease.Claim
	q = request("history.batch")
	q.Claim, q.BatchID, q.ExpectedHead, q.Lines = claim, "batch", lineage.EmptyHead(), []string{"{\"n\":1}\n", "{\"n\":2}\n"}
	q.ResultingHead, _ = lineage.Advance(q.ExpectedHead, q.Lines)
	q.RequestHash = lineage.HashRequest(q)
	apply(q)
	apply(q)
	page, err := client.ProtocolHistory(ctx, aToken, "x0", 1)
	if err != nil || len(page.Lines) != 1 || page.From.Records != 1 || page.Through != q.ResultingHead {
		t.Fatalf("history cursor lost in URL: %+v %v", page, err)
	}
	if _, err := client.ProtocolState(ctx, bToken, "x0"); !errors.Is(err, lineage.ErrMissing) {
		t.Fatalf("cross repo read: %v", err)
	}
	if _, err := client.ProtocolAction(ctx, bToken, q); !errors.Is(err, lineage.ErrMissing) {
		t.Fatalf("spoofed runtime: %v", err)
	}
	q.RequestID = "wrong-hash"
	if _, err := client.ProtocolAction(ctx, aToken, q); !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("hash mismatch: %v", err)
	}
	q = request("history.batch")
	q.Claim = claim
	q.Claim.Epoch++
	if _, err := client.ProtocolAction(ctx, aToken, q); !errors.Is(err, lineage.ErrFenced) {
		t.Fatalf("typed fence error: %v", err)
	}
	q = request("handoff.prepare")
	if _, err := client.ProtocolAction(ctx, aToken, q); !errors.Is(err, lineage.ErrUnsupported) {
		t.Fatalf("unimplemented action fell back: %v", err)
	}
	res := hubCall(t, srv, http.MethodPost, "/api/hub/protocol/actions", aToken, `{"version":1,"unexpected":true}`, "", nil)
	if res.Code != 400 {
		t.Fatalf("unknown field: %d", res.Code)
	}
	res = hubCall(t, srv, http.MethodPost, "/api/hub/protocol/actions", "", `{}`, "", nil)
	if res.Code != 401 {
		t.Fatalf("unauthenticated: %d", res.Code)
	}
}

func TestHubSessionDeleteHTTP(t *testing.T) {
	srv, st, cleanup := newHistoryServer(t, t.TempDir())
	defer cleanup()
	srv.Protocol = lineage.New(st, lineage.Options{})
	cookie := loginAdmin(t, srv)
	origin := "http://127.0.0.1:7433"
	created := hubCall(t, srv, http.MethodPost, "/api/hub/sessions", "", `{"id":"delete-http","title":"delete","agent":"claude"}`, origin, headerCookie(cookie))
	if created.Code != http.StatusOK {
		t.Fatalf("create = %d %s", created.Code, created.Body.String())
	}
	listed := hubCall(t, srv, http.MethodGet, "/api/hub/sessions", "", "", "", headerCookie(cookie))
	if !jsonContains(listed.Body.String(), "delete-http") {
		t.Fatalf("created session missing: %s", listed.Body.String())
	}
	removed := hubCall(t, srv, http.MethodDelete, "/api/hub/sessions/delete-http", "", "", origin, headerCookie(cookie))
	if removed.Code != http.StatusOK {
		t.Fatalf("delete = %d %s", removed.Code, removed.Body.String())
	}
	listed = hubCall(t, srv, http.MethodGet, "/api/hub/sessions", "", "", "", headerCookie(cookie))
	if jsonContains(listed.Body.String(), "delete-http") {
		t.Fatalf("deleted session still listed: %s", listed.Body.String())
	}
	again := hubCall(t, srv, http.MethodDelete, "/api/hub/sessions/delete-http", "", "", origin, headerCookie(cookie))
	if again.Code != http.StatusNotFound {
		t.Fatalf("repeat delete = %d", again.Code)
	}
}

func TestProtocolHTTPBrowserCannotForgeProcessEvidence(t *testing.T) {
	srv, st, cleanup := newHistoryServer(t, t.TempDir())
	defer cleanup()
	srv.Protocol = lineage.New(st, lineage.Options{})
	cookie := loginAdmin(t, srv)
	for _, action := range []string{"history.batch", "stop.evidence", "lease.activate", "lease.upgrade", "start_failed", "checkpoint.put"} {
		q := lineage.Request{Version: lineage.Version, Action: action, RequestID: "forged"}
		res := hubCall(t, srv, http.MethodPost, "/api/hub/protocol/actions", "", mustJSON(t, q), "http://127.0.0.1:7433", headerCookie(cookie))
		if res.Code != 404 {
			t.Fatalf("admin forged %s: %d %s", action, res.Code, res.Body.String())
		}
	}
}
