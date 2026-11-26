package httpapi

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"agentrepo/internal/sessions/lineage"
)

// snapshotRead performs one GET and returns the response status, tag and body.
func snapshotRead(t *testing.T, url, token, ifNoneMatch string) (int, string, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url+"/api/hub/protocol/snapshot", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, res.Header.Get("ETag"), body
}

// A Runner polls its whole Hub state every few seconds. An unchanged snapshot
// answers 304 with no body, and the tag can never answer another principal.
func TestProtocolSnapshotConditionalETag(t *testing.T) {
	srv, st, cleanup := newHistoryServer(t, t.TempDir())
	defer cleanup()
	srv.Protocol = lineage.New(st, lineage.Options{})
	token := pairBlobDevice(t, srv, "protocol-etag", []string{"git:host/org/repo"})
	server := httptest.NewServer(srv.Handler())
	defer server.Close()
	srv.AllowedHosts[strings.TrimPrefix(server.URL, "http://")] = true

	status, tag, body := snapshotRead(t, server.URL, token, "")
	if status != http.StatusOK || len(body) == 0 {
		t.Fatalf("first snapshot status=%d bytes=%d", status, len(body))
	}
	if tag == "" {
		t.Fatal("snapshot response has no ETag")
	}
	// Conditional transport must never weaken the no-store contract.
	req, err := http.NewRequest(http.MethodGet, server.URL+"/api/hub/protocol/snapshot", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if got := res.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}

	status, _, body = snapshotRead(t, server.URL, token, tag)
	if status != http.StatusNotModified {
		t.Fatalf("conditional snapshot status=%d, want 304", status)
	}
	if len(body) != 0 {
		t.Fatalf("304 carried %d bytes", len(body))
	}

	// The same tag from a different principal must never be honored.
	other := pairBlobDevice(t, srv, "protocol-etag-other", []string{"git:host/org/repo"})
	status, _, body = snapshotRead(t, server.URL, other, tag)
	if status != http.StatusOK || len(body) == 0 {
		t.Fatalf("another principal reused a snapshot tag: status=%d bytes=%d", status, len(body))
	}

	// Any accepted state change invalidates the tag.
	runtime := lineage.Runtime{DeviceID: "protocol-etag", ID: "runtime-etag", MachineID: "machine-etag"}
	if _, err := srv.Protocol.Apply(context.Background(),
		lineage.Caller{Principal: "device:protocol-etag", DeviceID: "protocol-etag", Admin: true},
		lineage.Request{Version: lineage.Version, Action: "runtime.register", RequestID: "etag-register", Runtime: runtime}); err != nil {
		t.Fatal(err)
	}
	status, freshTag, body := snapshotRead(t, server.URL, token, tag)
	if status != http.StatusOK || len(body) == 0 {
		t.Fatalf("changed state was still answered with 304: status=%d bytes=%d", status, len(body))
	}
	if freshTag == tag {
		t.Fatal("changed state reused the old ETag")
	}
}
