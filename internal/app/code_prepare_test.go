package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/transport/hubclient"
)

// A checkpoint without a code binding does nothing on the code side. No code is guessed,
// and no code restore directory is created.
func TestPrepareCodeWorkspaceWithoutBindingDoesNothing(t *testing.T) {
	dataDir := t.TempDir()
	cfg := Config{DataDir: dataDir}
	attempt, err := prepareCodeWorkspace(context.Background(), cfg, nil, t.TempDir(), lineage.Checkpoint{ID: "ckpt-none"})
	if err != nil {
		t.Fatalf("no binding must not fail: %v", err)
	}
	if attempt.wt != "" || attempt.dir != "" {
		t.Fatalf("no binding must restore nothing: %+v", attempt)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "runner", "code-restore")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("no binding must not create a code restore directory: %v", err)
	}
}

// A binding whose code cannot be downloaded fails in the code step, before any restore work
// starts. The failure is reported as a code restore failure, and no restore directory exists.
func TestPrepareCodeWorkspaceFailureStopsBeforeRestore(t *testing.T) {
	dataDir := t.TempDir()
	cfg := Config{DataDir: dataDir}
	client := &hubclient.BlobClient{HubURL: "http://127.0.0.1:1", Token: "test", Attempts: 1}
	cp := lineage.Checkpoint{ID: "ckpt-down", Code: &lineage.CodeBinding{
		CheckpointID: "ckpt-down", ManifestSHA256: sha256Hex([]byte("m")), BundleSHA256: sha256Hex([]byte("b")),
	}}
	_, err := prepareCodeWorkspace(context.Background(), cfg, client, t.TempDir(), cp)
	if !errors.Is(err, errCodeRestore) {
		t.Fatalf("an undownloadable binding must fail as a code restore failure: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "runner", "code-restore")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a failed code step must leave no restore directory: %v", err)
	}
}
