package hubclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeBlobHub implements the three blob endpoints. An object it has stored is
// reported as deduplicated, so its parts are never sent again. The first part
// PUT answers 503 when failFirstPart is set, which forces the retry path.
type fakeBlobHub struct {
	mu            sync.Mutex
	stored        map[string]bool
	pending       string
	failFirstPart bool
	partPuts      int
}

func (h *fakeBlobHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/hub/blob-uploads":
		var body struct {
			SHA256 string `json:"sha256"`
			Size   int64  `json:"size"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if h.stored[body.SHA256] {
			_ = json.NewEncoder(w).Encode(map[string]any{"deduplicated": true, "sha256": body.SHA256, "size": body.Size})
			return
		}
		h.pending = body.SHA256
		_ = json.NewEncoder(w).Encode(map[string]any{"uploadId": "u1", "sha256": body.SHA256, "size": body.Size, "partSize": 1 << 20, "partCount": 1, "uploadedParts": []int{}})
	case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/parts/"):
		h.partPuts++
		if h.failFirstPart && h.partPuts == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/complete"):
		h.stored[h.pending] = true
		_ = json.NewEncoder(w).Encode(map[string]any{"sha256": h.pending, "deduplicated": false})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func writeBlob(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "blob")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

// Every attempt that puts a part on the wire is charged, including the retry.
// A dedupe hit sends no part and is charged only for its init request.
func TestBlobOnSendChargesEveryRetryButNotDedupedPayload(t *testing.T) {
	hub := &fakeBlobHub{stored: map[string]bool{}, failFirstPart: true}
	srv := httptest.NewServer(hub)
	defer srv.Close()
	content := strings.Repeat("payload-", 512)
	path := writeBlob(t, content)

	var charged int64
	client := &BlobClient{HubURL: srv.URL, Token: "t", Attempts: 3, OnSend: func(n int64) error { charged += n; return nil }}
	meta := BlobMeta{Project: "p", SessionKey: "k", Kind: "history-projection"}
	if _, err := client.Upload(context.Background(), path, meta); err != nil {
		t.Fatal(err)
	}
	if hub.partPuts != 2 {
		t.Fatalf("expected one retry, got %d part attempts", hub.partPuts)
	}
	// Both attempts put the whole part on the wire.
	if charged < 2*int64(len(content)) {
		t.Fatalf("charged %d bytes, want at least the retried payload twice (%d)", charged, 2*len(content))
	}

	charged = 0
	partsBefore := hub.partPuts
	if _, err := client.Upload(context.Background(), path, meta); err != nil {
		t.Fatal(err)
	}
	if hub.partPuts != partsBefore {
		t.Fatal("a dedupe hit must not send any part")
	}
	if charged >= int64(len(content)) {
		t.Fatalf("a dedupe hit charged %d bytes, which is payload-sized", charged)
	}
}

// A refused charge stops the transfer before the part leaves the Runner.
func TestBlobOnSendRefusalStopsBeforeSend(t *testing.T) {
	hub := &fakeBlobHub{stored: map[string]bool{}}
	srv := httptest.NewServer(hub)
	defer srv.Close()
	content := "payload-bytes"
	path := writeBlob(t, content)
	client := &BlobClient{HubURL: srv.URL, Token: "t", OnSend: func(n int64) error {
		if n == int64(len(content)) {
			return errBlobRefused
		}
		return nil
	}}
	if _, err := client.Upload(context.Background(), path, BlobMeta{Project: "p", SessionKey: "k", Kind: "x"}); err == nil {
		t.Fatal("a refused charge must fail the upload")
	}
	if hub.partPuts != 0 {
		t.Fatalf("part sent after refusal: %d", hub.partPuts)
	}
}

var errBlobRefused = &refusedError{}

type refusedError struct{}

func (*refusedError) Error() string { return "budget refused" }
