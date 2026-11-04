package hubclient

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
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
	mu         sync.Mutex
	dedupe     bool
	fail503    map[string]int // part path -> remaining 503 responses
	partBodies []int
	sha        string
}

func (h *blobHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/hub/blob-uploads":
		var body struct {
			SHA256   string `json:"sha256"`
			Size     int64  `json:"size"`
			PartSize int64  `json:"partSize"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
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
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(r.Body)
		h.partBodies = append(h.partBodies, buf.Len())
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/complete"):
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
	got, err := client.Upload(context.Background(), path, BlobMeta{Project: "p", SessionKey: "k", Kind: "event-delta-scope", PartSize: 1000})
	if err != nil {
		t.Fatal(err)
	}
	if got != digestOf(t, path) {
		t.Fatal("digest mismatch")
	}
	// charged[0] is the init body. The rest are part attempts, in order:
	// part 1 (refused), part 1 (retry), part 2, part 3.
	parts := charged[1:]
	want := []int64{1000, 1000, 1000, 500}
	if len(parts) != len(want) {
		t.Fatalf("charged %v, want part attempts %v after the init body", charged, want)
	}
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
	if len(srv.Config.Handler.(*blobHub).partBodies) != 0 {
		t.Fatal("a dedupe hit must not send any part")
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
