package hubclient

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	devices "agentrepo/internal/devices"
	"agentrepo/internal/runner"
	"agentrepo/internal/storage/contentfs"
	"agentrepo/internal/testsupport"
	httpapi "agentrepo/internal/transport/httpapi"
)

type blobTestHub struct {
	srv   *httptest.Server
	svc   *testsupport.Service
	token string
	data  string
}

// newBlobTestHub wires the real hub HTTP stack so the client is tested against
// the actual protocol instead of a hand-written fake.
func newBlobTestHub(t *testing.T, wraps ...func(http.Handler) http.Handler) *blobTestHub {
	t.Helper()
	data := t.TempDir()
	svc, err := testsupport.OpenHub(data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	svc.EnableAuth("admin-pass")
	pairing, err := svc.DeviceHub().CreatePairing(context.Background(), "desk", []string{"/work/a"})
	if err != nil {
		t.Fatal(err)
	}
	token, err := svc.DeviceHub().Pair(context.Background(), devices.PairInput{
		Token: pairing.Token, DeviceID: "dev-runner-blobs-01", RuntimeID: "rt-runner-blobs-01", Name: "desk",
	})
	if err != nil {
		t.Fatal(err)
	}
	unstarted := httptest.NewUnstartedServer(nil)
	port := strconv.Itoa(unstarted.Listener.Addr().(*net.TCPAddr).Port)
	server := &httpapi.Server{
		Sessions: svc, Blobs: svc.Blobs(),
		Auth:         svc.Authenticator(),
		Devices:      svc.DeviceHub(),
		AllowedHosts: httpapi.Hosts(port),
	}
	var root http.Handler = server.Handler()
	for _, wrap := range slices.Backward(wraps) {
		root = wrap(root)
	}
	unstarted.Config.Handler = root
	unstarted.Start()
	t.Cleanup(unstarted.Close)
	return &blobTestHub{srv: unstarted, svc: svc, token: token, data: data}
}

func blobClient(h *blobTestHub) *BlobClient {
	return &BlobClient{HubURL: h.srv.URL, Token: h.token}
}

func blobDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func writeBlobPayload(t *testing.T, data []byte) string {
	t.Helper()
	name := filepath.Join(t.TempDir(), "payload.bin")
	if err := os.WriteFile(name, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return name
}

func blobPartNo(r *http.Request) (int, bool) {
	if r.Method != http.MethodPut || !strings.Contains(r.URL.Path, "/parts/") {
		return 0, false
	}
	n, err := strconv.Atoi(path.Base(r.URL.Path))
	return n, err == nil
}

func TestBlobClientUploadRetriesSkipsAndDedupes(t *testing.T) {
	var mu sync.Mutex
	var seen []int
	injected := false
	h := newBlobTestHub(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n, ok := blobPartNo(r)
			if !ok {
				next.ServeHTTP(w, r)
				return
			}
			mu.Lock()
			seen = append(seen, n)
			fail := n == 2 && !injected
			if fail {
				injected = true
			}
			mu.Unlock()
			if fail {
				http.Error(w, "injected", http.StatusInternalServerError)
				return
			}
			next.ServeHTTP(w, r)
		})
	})

	data := []byte("0123456789")
	file := writeBlobPayload(t, data)
	digest, err := blobClient(h).Upload(context.Background(), file, BlobMeta{Project: "/work/a", PartSize: 4})
	if err != nil {
		t.Fatal(err)
	}
	if digest != blobDigest(data) {
		t.Fatalf("digest = %s", digest)
	}
	mu.Lock()
	got := append([]int(nil), seen...)
	mu.Unlock()
	want := []int{1, 2, 2, 3}
	if len(got) != len(want) {
		t.Fatalf("part requests = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("part requests = %v, want %v", got, want)
		}
	}

	// The hub already holds the object, so init answers deduplicated and no
	// part is sent again.
	mu.Lock()
	before := len(seen)
	mu.Unlock()
	if digest, err := blobClient(h).Upload(context.Background(), file, BlobMeta{Project: "/work/a", PartSize: 4}); err != nil || digest != blobDigest(data) {
		t.Fatalf("second upload = %s, %v", digest, err)
	}
	mu.Lock()
	after := len(seen)
	mu.Unlock()
	if after != before {
		t.Fatalf("deduplicated upload sent %d extra parts", after-before)
	}

	dest := filepath.Join(t.TempDir(), "restored.bin")
	if err := blobClient(h).Download(context.Background(), digest, dest); err != nil {
		t.Fatal(err)
	}
	restored, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(restored, data) {
		t.Fatalf("restored = %q", restored)
	}

	var window bytes.Buffer
	if err := blobClient(h).DownloadRange(context.Background(), digest, 2, 4, &window); err != nil {
		t.Fatal(err)
	}
	if got := window.String(); got != string(data[2:6]) {
		t.Fatalf("range = %q", got)
	}
}

func TestBlobClientResumesInterruptedUpload(t *testing.T) {
	var failPart2 atomic.Bool
	failPart2.Store(true)
	var mu sync.Mutex
	var seen []int
	h := newBlobTestHub(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n, ok := blobPartNo(r)
			if !ok {
				next.ServeHTTP(w, r)
				return
			}
			mu.Lock()
			seen = append(seen, n)
			mu.Unlock()
			if n == 2 && failPart2.Load() {
				http.Error(w, "offline", http.StatusInternalServerError)
				return
			}
			next.ServeHTTP(w, r)
		})
	})

	data := []byte("resume-me!")
	file := writeBlobPayload(t, data)
	first := blobClient(h)
	first.Attempts = 1
	if _, err := first.Upload(context.Background(), file, BlobMeta{Project: "/work/a", PartSize: 4}); err == nil {
		t.Fatal("upload should fail while part 2 is rejected")
	}

	failPart2.Store(false)
	mu.Lock()
	seen = nil
	mu.Unlock()
	digest, err := blobClient(h).Upload(context.Background(), file, BlobMeta{Project: "/work/a", PartSize: 4})
	if err != nil {
		t.Fatal(err)
	}
	if digest != blobDigest(data) {
		t.Fatalf("digest = %s", digest)
	}
	mu.Lock()
	got := append([]int(nil), seen...)
	mu.Unlock()
	if len(got) != 2 || got[0] != 2 || got[1] != 3 {
		t.Fatalf("resume resent verified parts: %v", got)
	}
}

func TestBlobClientDownloadRejectsCorruptObject(t *testing.T) {
	h := newBlobTestHub(t)
	data := []byte("integrity matters")
	file := writeBlobPayload(t, data)
	digest, err := blobClient(h).Upload(context.Background(), file, BlobMeta{Project: "/work/a", PartSize: 4})
	if err != nil {
		t.Fatal(err)
	}
	objectPath := filepath.Join(contentfs.ObjectsDir(h.data), digest[:2], digest)
	if err := os.Chmod(objectPath, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(objectPath, bytes.Repeat([]byte("x"), len(data)), 0o600); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	dest := filepath.Join(dir, "restored.bin")
	err = blobClient(h).Download(context.Background(), digest, dest)
	if !errors.Is(err, ErrBlobDigestMismatch) {
		t.Fatalf("download error = %v", err)
	}
	if _, statErr := os.Stat(dest); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("destination exists after mismatch: %v", statErr)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("temporary files left behind: %v", entries)
	}
}

func TestBlobClientRejectsBadToken(t *testing.T) {
	h := newBlobTestHub(t)
	file := writeBlobPayload(t, []byte("denied"))
	client := &BlobClient{HubURL: h.srv.URL, Token: "ard_invalid", Attempts: 1}
	if _, err := client.Upload(context.Background(), file, BlobMeta{Project: "/work/a", PartSize: 4}); !errors.Is(err, runner.ErrUnauthorized) {
		t.Fatalf("upload error = %v", err)
	}
	dest := filepath.Join(t.TempDir(), "denied.bin")
	if err := client.Download(context.Background(), blobDigest([]byte("denied")), dest); !errors.Is(err, runner.ErrUnauthorized) {
		t.Fatalf("download error = %v", err)
	}
}

func TestBlobClientEmptyFile(t *testing.T) {
	var parts atomic.Int64
	h := newBlobTestHub(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, ok := blobPartNo(r); ok {
				parts.Add(1)
			}
			next.ServeHTTP(w, r)
		})
	})
	file := writeBlobPayload(t, nil)
	digest, err := blobClient(h).Upload(context.Background(), file, BlobMeta{Project: "/work/a"})
	if err != nil {
		t.Fatal(err)
	}
	if digest != blobDigest(nil) {
		t.Fatalf("digest = %s", digest)
	}
	if parts.Load() != 0 {
		t.Fatalf("empty upload sent %d parts", parts.Load())
	}
	dest := filepath.Join(t.TempDir(), "empty.bin")
	if err := blobClient(h).Download(context.Background(), digest, dest); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != 0 {
		t.Fatalf("empty download size = %d", info.Size())
	}
}

func TestBlobClientDownloadRangeRejectsFullResponse(t *testing.T) {
	h := newBlobTestHub(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/api/hub/blobs/") {
				r.Header.Del("Range")
			}
			next.ServeHTTP(w, r)
		})
	})
	data := []byte("range-check")
	file := writeBlobPayload(t, data)
	digest, err := blobClient(h).Upload(context.Background(), file, BlobMeta{Project: "/work/a"})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := blobClient(h).DownloadRange(context.Background(), digest, 0, 3, &out); err == nil {
		t.Fatal("expected an error when the server ignores Range")
	}
	if out.Len() != 0 {
		t.Fatalf("wrote %d bytes from a full response", out.Len())
	}
}
