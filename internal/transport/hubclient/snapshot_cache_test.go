package hubclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A Runner compares whole Hub snapshots every few seconds. The client must send
// a conditional request and answer a 304 from its own cache without a body, and
// it must never reuse that cache for another token.
func TestProtocolSnapshotUsesConditionalRequests(t *testing.T) {
	var calls, conditional, notModified int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/hub/protocol/snapshot" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		calls++
		if r.Header.Get("If-None-Match") == `"v1"` {
			conditional++
			w.Header().Set("ETag", `"v1"`)
			w.WriteHeader(http.StatusNotModified)
			notModified++
			return
		}
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write([]byte(`{"runtime":{"deviceId":"d","runtimeId":"r","generation":1},"states":[{"lineageId":"x0"}],"copies":[],"capabilities":["live-prefix-fence"]}`))
	}))
	defer server.Close()

	client := &ControlClient{HubURL: server.URL}
	ctx := context.Background()
	first, err := client.ProtocolSnapshot(ctx, "token-a")
	if err != nil {
		t.Fatal(err)
	}
	if first.Runtime.ID != "r" || len(first.States) != 1 {
		t.Fatalf("first snapshot = %+v", first)
	}
	// A caller that mutates the returned value must not corrupt the cache.
	first.States[0].ID = "mutated"
	second, err := client.ProtocolSnapshot(ctx, "token-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(second.States) != 1 || second.States[0].ID != "x0" {
		t.Fatalf("304 was not decoded from an independent cache copy: %+v", second.States)
	}
	if calls != 2 || conditional != 1 || notModified != 1 {
		t.Fatalf("calls=%d conditional=%d notModified=%d, want 2/1/1", calls, conditional, notModified)
	}

	// The cache is bound to one token, so another Runner identity re-reads.
	if _, err := client.ProtocolSnapshot(ctx, "token-b"); err != nil {
		t.Fatal(err)
	}
	if calls != 3 || conditional != 1 {
		t.Fatalf("another token reused the cache: calls=%d conditional=%d", calls, conditional)
	}
}

func TestProtocolSnapshotRejectsBodylessNotModifiedWithoutCache(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"v1"`)
		w.WriteHeader(http.StatusNotModified)
	}))
	defer server.Close()
	client := &ControlClient{HubURL: server.URL}
	if _, err := client.ProtocolSnapshot(context.Background(), "token"); err == nil {
		t.Fatal("a 304 without any cached body must fail")
	}
}
