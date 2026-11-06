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
	"sync/atomic"
	"testing"
)

func TestBlobUploadPlanUsesActualReturnedResumeState(t *testing.T) {
	for _, tc := range []struct {
		name      string
		stored    []int
		maxUnsent int64
		puts      int32
	}{
		{"none-stored", nil, 200, 2},
		{"full-part-stored", []int{1}, 100, 1},
		{"all-stored", []int{1, 2}, 0, 0},
		{"duplicate-stored-number", []int{1, 1}, 100, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := bytes.Repeat([]byte("x"), 300)
			sum := sha256.Sum256(payload)
			digest := hex.EncodeToString(sum[:])
			path := filepath.Join(t.TempDir(), "blob")
			if err := os.WriteFile(path, payload, 0o600); err != nil {
				t.Fatal(err)
			}
			var initBytes atomic.Int64
			var puts, completes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/api/hub/blob-uploads":
					raw, err := io.ReadAll(r.Body)
					if err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					initBytes.Store(int64(len(raw)))
					// The new request hints 10 bytes, but the old upload owns 200.
					_ = json.NewEncoder(w).Encode(blobUploadState{UploadID: "old-upload", SHA256: digest, Size: 300, PartSize: 200, PartCount: 2, UploadedParts: tc.stored})
				case r.Method == http.MethodPut:
					puts.Add(1)
					w.WriteHeader(http.StatusOK)
				case strings.HasSuffix(r.URL.Path, "/complete"):
					completes.Add(1)
					_ = json.NewEncoder(w).Encode(map[string]string{"sha256": digest})
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			plans := 0
			client := &BlobClient{HubURL: server.URL, OnUploadPlan: func(init, maxPart int64) error {
				plans++
				if init != initBytes.Load() || maxPart != tc.maxUnsent || puts.Load() != 0 || completes.Load() != 0 {
					t.Fatalf("plan must run before part work with exact init/resume sizes: init=%d actual=%d max=%d", init, initBytes.Load(), maxPart)
				}
				return nil
			}}
			if got, err := client.Upload(context.Background(), path, BlobMeta{Project: "<project>", SessionKey: "key", Kind: "scope", PartSize: 10}); err != nil || got != digest {
				t.Fatalf("upload = %s, %v", got, err)
			}
			if plans != 1 || puts.Load() != tc.puts || completes.Load() != 1 {
				t.Fatalf("resume execution mismatch: plans=%d puts=%d completes=%d", plans, puts.Load(), completes.Load())
			}
		})
	}
}

func TestBlobUploadPlanRefusalStopsBeforePartSend(t *testing.T) {
	payload := []byte("object with an old large part")
	sum := sha256.Sum256(payload)
	digest := hex.EncodeToString(sum[:])
	path := filepath.Join(t.TempDir(), "blob")
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_ = json.NewEncoder(w).Encode(blobUploadState{UploadID: "old", SHA256: digest, Size: int64(len(payload)), PartSize: 8 << 20, PartCount: 1})
	}))
	defer server.Close()
	stop := errors.New("actual upload plan refused")
	charges := 0
	client := &BlobClient{HubURL: server.URL,
		OnSend: func(int64) error { charges++; return nil },
		OnUploadPlan: func(_, maxPart int64) error {
			if maxPart != int64(len(payload)) {
				t.Fatalf("actual first/last-part payload = %d", maxPart)
			}
			return stop
		},
	}
	if _, err := client.Upload(context.Background(), path, BlobMeta{PartSize: 1}); !errors.Is(err, stop) {
		t.Fatalf("plan refusal = %v", err)
	}
	if requests.Load() != 1 || charges != 1 {
		t.Fatalf("refusal must leave only init on the wire: requests=%d charges=%d", requests.Load(), charges)
	}
}

func TestBlobUploadPlanNotCalledForDedupe(t *testing.T) {
	payload := []byte("deduped object")
	sum := sha256.Sum256(payload)
	digest := hex.EncodeToString(sum[:])
	path := filepath.Join(t.TempDir(), "blob")
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(blobUploadState{SHA256: digest, Size: int64(len(payload)), Deduplicated: true})
	}))
	defer server.Close()
	charges, plans := 0, 0
	client := &BlobClient{HubURL: server.URL,
		OnSend:       func(int64) error { charges++; return nil },
		OnUploadPlan: func(int64, int64) error { plans++; return errors.New("must not plan deduped payload") },
	}
	if got, err := client.Upload(context.Background(), path, BlobMeta{}); err != nil || got != digest {
		t.Fatalf("dedupe = %s, %v", got, err)
	}
	if charges != 1 || plans != 0 {
		t.Fatalf("dedupe must charge only init and skip plan: charges=%d plans=%d", charges, plans)
	}
}

func TestBlobUploadPlanRejectsMalformedResumeState(t *testing.T) {
	for _, state := range []blobUploadState{
		{Size: -1, PartSize: 1, PartCount: 0},
		{Size: 1, PartSize: 0, PartCount: 1},
		{Size: 1, PartSize: 1, PartCount: -1},
		{Size: 2, PartSize: 1, PartCount: 1},
		{Size: 1, PartSize: 1, PartCount: 1, UploadedParts: []int{0}},
		{Size: 1, PartSize: 1, PartCount: 1, UploadedParts: []int{2}},
	} {
		if _, err := maxUnsentBlobPart(state); err == nil {
			t.Fatalf("malformed state accepted: %+v", state)
		}
	}
	if n, err := maxUnsentBlobPart(blobUploadState{Size: 0, PartSize: 1, PartCount: 0}); err != nil || n != 0 {
		t.Fatalf("empty object must have no pending payload: %d, %v", n, err)
	}
}
