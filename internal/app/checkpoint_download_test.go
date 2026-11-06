package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"agentrepo/internal/checkpointengine"
	"agentrepo/internal/runnerengine"
	"agentrepo/internal/transport/hubclient"
)

func TestCheckpointDownloadReusesVerifiedObjectsAndRepairsCorruptCache(t *testing.T) {
	raw := []byte("native checkpoint contents")
	digest := checkpointengine.SHA256Hex(raw)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1); _, _ = w.Write(raw) }))
	defer server.Close()
	dir := t.TempDir()
	download := runnerengine.CachedCheckpointDownload(dir, &hubclient.BlobClient{HubURL: server.URL})
	for i := 0; i < 2; i++ {
		dest := filepath.Join(t.TempDir(), "object")
		if err := download(context.Background(), digest, dest); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(dest)
		if err != nil || string(got) != string(raw) {
			t.Fatal("incorrect staged bytes", err)
		}
	}
	if requests.Load() != 1 {
		t.Fatal("unchanged object downloaded again")
	}
	if err := os.WriteFile(filepath.Join(dir, "runner", "checkpoint-objects", digest), []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := download(context.Background(), digest, filepath.Join(t.TempDir(), "object")); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 2 {
		t.Fatal("corrupt cached object reused")
	}
}
