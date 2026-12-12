package runnerengine

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFreshManagedRestorePath(t *testing.T) {
	dataDir := t.TempDir()
	managed := filepath.Join(dataDir, "runner", "workspaces", "hub-x")
	if err := os.MkdirAll(managed, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(managed, "app.js"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	fresh, changed := freshManagedRestorePath(dataDir, "hub-x", "run-1", managed)
	if !changed || fresh == managed {
		t.Fatalf("non-empty managed dir = %q changed=%v", fresh, changed)
	}
	if filepath.Dir(fresh) != filepath.Join(dataDir, "runner", "workspaces") {
		t.Fatalf("fresh path escaped the managed root: %q", fresh)
	}
	if _, err := os.Stat(fresh); !os.IsNotExist(err) {
		t.Fatalf("fresh path already exists: %v", err)
	}

	empty := filepath.Join(dataDir, "runner", "workspaces", "hub-y")
	if err := os.MkdirAll(empty, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, changed := freshManagedRestorePath(dataDir, "hub-y", "run-2", empty); changed {
		t.Fatal("empty managed dir was redirected")
	}

	user := t.TempDir()
	if err := os.WriteFile(filepath.Join(user, "notes.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, changed := freshManagedRestorePath(dataDir, "hub-z", "run-3", user); changed {
		t.Fatal("user directory was redirected")
	}
}
