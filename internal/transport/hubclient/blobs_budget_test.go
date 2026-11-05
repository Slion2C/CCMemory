package hubclient

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// blobHub is a minimal blob endpoint. It can report an existing object as a
// dedupe hit, and it can return 503 once for a chosen part.
type blobHub struct {
	mu           sync.Mutex
	dedupe       bool
	fail503      map[string]int // part path -> remaining 503 responses
	partBodies   []int
	sha          string
	failComplete int
	wire         []blobWireAttempt
}

type blobWireAttempt struct {
	method string
	path   string
	body   []byte
}

func (h *blobHub) wireAttempts() []blobWireAttempt {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]blobWireAttempt(nil), h.wire...)
}

func (h *blobHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	h.wire = append(h.wire, blobWireAttempt{method: r.Method, path: r.URL.Path, body: raw})
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/hub/blob-uploads":
		var body struct {
			SHA256   string `json:"sha256"`
			Size     int64  `json:"size"`
			PartSize int64  `json:"partSize"`
		}
		_ = json.Unmarshal(raw, &body)
		h.sha = body.SHA256
		part := body.PartSize
		if part <= 0 {
			part = 1 << 20
		}
		count := (body.Size + part - 1) / part
		if count == 0 {
			count = 1
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"uploadId": "u1", "sha256": body.SHA256, "size": body.Size, "partSize": part,
			"partCount": count, "uploadedParts": []int{}, "deduplicated": h.dedupe,
		})
	case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/parts/"):
		if h.fail503 == nil {
			h.fail503 = map[string]int{}
		}
		if h.fail503[r.URL.Path] > 0 {
			h.fail503[r.URL.Path]--
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		h.partBodies = append(h.partBodies, len(raw))
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/complete"):
		if h.failComplete > 0 {
			h.failComplete--
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"sha256": h.sha})
	default:
		http.NotFound(w, r)
	}
}

func digestOf(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

var errBudgetForTest = errors.New("budget refused")

// A retried part is charged again, because its bytes go out again. The charges
// equal the bytes that actually left the Runner.
func TestBlobRetryChargesEveryWireAttempt(t *testing.T) {
	srv := httptest.NewServer(&blobHub{fail503: map[string]int{}})
	defer srv.Close()
	hub := srv.Config.Handler.(*blobHub)
	hub.fail503["/api/hub/blob-uploads/u1/parts/1"] = 1 // first attempt of part 1 is refused

	path := filepath.Join(t.TempDir(), "scope")
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), 2500), 0o600); err != nil {
		t.Fatal(err)
	}
	var charged []int64
	client := &BlobClient{HubURL: srv.URL, Token: "t", Attempts: 3,
		OnSend: func(n int64) error { charged = append(charged, n); return nil }}
	meta := BlobMeta{Project: "p/<quoted>&中文", SessionKey: "k\"\\escaped", Kind: "event-delta-scope", PartSize: 1000}
	got, err := client.Upload(context.Background(), path, meta)
	if err != nil {
		t.Fatal(err)
	}
	if got != digestOf(t, path) {
		t.Fatal("digest mismatch")
	}
	// Capture the real request bodies, including failed attempts. Init, part
	// attempts and completion must each have exactly one pre-send charge.
	wire := hub.wireAttempts()
	if len(charged) != 6 || len(wire) != len(charged) {
		t.Fatalf("charged %v for %d requests, want init + 4 parts + complete", charged, len(wire))
	}
	for i, attempt := range wire {
		if charged[i] != int64(len(attempt.body)) {
			t.Fatalf("wire attempt %d (%s %s): charged=%d sent=%d", i, attempt.method, attempt.path, charged[i], len(attempt.body))
		}
	}
	initSize, err := meta.InitRequestSize(got, 2500)
	if err != nil || initSize != int64(len(wire[0].body)) {
		t.Fatalf("planned init overhead %d differs from actual wire %d: %v", initSize, len(wire[0].body), err)
	}
	if wire[0].path != "/api/hub/blob-uploads" || wire[len(wire)-1].path != "/api/hub/blob-uploads/u1/complete" || string(wire[len(wire)-1].body) != "{}" {
		t.Fatalf("missing init/complete request accounting: %+v", wire)
	}
	parts := charged[1 : len(charged)-1]
	want := []int64{1000, 1000, 1000, 500}
	var total int64
	for i := range parts {
		if parts[i] != want[i] {
			t.Fatalf("attempt %d charged %d, want %d", i, parts[i], want[i])
		}
		total += parts[i]
	}
	if total != 3500 {
		t.Fatalf("the refused attempt must be charged too: total %d, want 3500", total)
	}
}

// A dedupe hit already has the object, so no part is sent and only the init
// request is charged. This is what stops an existing body from being resent.
func TestBlobDedupeHitSendsNoPartPayload(t *testing.T) {
	srv := httptest.NewServer(&blobHub{dedupe: true, fail503: map[string]int{}})
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "scope")
	if err := os.WriteFile(path, bytes.Repeat([]byte("y"), 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	var charged []int64
	client := &BlobClient{HubURL: srv.URL, Token: "t", OnSend: func(n int64) error { charged = append(charged, n); return nil }}
	if _, err := client.Upload(context.Background(), path, BlobMeta{Project: "p", SessionKey: "k", Kind: "event-delta-scope"}); err != nil {
		t.Fatal(err)
	}
	if len(charged) != 1 {
		t.Fatalf("a dedupe hit must charge only the init request, got %v", charged)
	}
	wire := srv.Config.Handler.(*blobHub).wireAttempts()
	if len(wire) != 1 || wire[0].path != "/api/hub/blob-uploads" || charged[0] != int64(len(wire[0].body)) {
		t.Fatalf("dedupe must send and charge exactly its init body, got %+v charges=%v", wire, charged)
	}
}

// A refused charge stops the transfer before the bytes are sent.
func TestBlobRefusedChargeSendsNoPart(t *testing.T) {
	srv := httptest.NewServer(&blobHub{fail503: map[string]int{}})
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "scope")
	if err := os.WriteFile(path, bytes.Repeat([]byte("z"), 100), 0o600); err != nil {
		t.Fatal(err)
	}
	calls := 0
	client := &BlobClient{HubURL: srv.URL, Token: "t", OnSend: func(int64) error {
		calls++
		if calls > 1 {
			return errBudgetForTest
		}
		return nil
	}}
	if _, err := client.Upload(context.Background(), path, BlobMeta{Project: "p", SessionKey: "k", Kind: "event-delta-scope"}); err == nil {
		t.Fatal("a refused charge must fail the upload")
	}
	if len(srv.Config.Handler.(*blobHub).partBodies) != 0 {
		t.Fatal("no part may be sent after a refused charge")
	}
}
