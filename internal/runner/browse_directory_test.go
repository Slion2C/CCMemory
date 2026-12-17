package runner

import (
	"os"
	"path/filepath"
	"testing"

	"agentrepo/internal/devices"
)

func TestBrowseDirectoryListsSubdirsAndGitFlag(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "repo-a", ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "plain-b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".hidden"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "secret.txt"), []byte("nope"), 0o600); err != nil {
		t.Fatal(err)
	}

	res := browseDirectory(devices.BrowseDirectory{RequestID: "req-1", Path: root})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	if res.Path != filepath.Clean(root) {
		t.Fatalf("path = %q, want %q", res.Path, filepath.Clean(root))
	}
	if len(res.Entries) != 3 {
		t.Fatalf("entries = %+v, want 3 subdirs (no regular files)", res.Entries)
	}
	// Non-hidden sorted alphabetically before hidden.
	if res.Entries[0].Name != "plain-b" || res.Entries[0].IsGit {
		t.Fatalf("entry[0] = %+v, want plain-b non-git", res.Entries[0])
	}
	if res.Entries[1].Name != "repo-a" || !res.Entries[1].IsGit {
		t.Fatalf("entry[1] = %+v, want repo-a git", res.Entries[1])
	}
	if res.Entries[2].Name != ".hidden" {
		t.Fatalf("entry[2] = %+v, want .hidden last", res.Entries[2])
	}
}

func TestBrowseDirectoryRejectsFileAndControlChars(t *testing.T) {
	file := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if res := browseDirectory(devices.BrowseDirectory{RequestID: "req-2", Path: file}); res.Error == "" {
		t.Fatal("expected error for regular file path")
	}
	if res := browseDirectory(devices.BrowseDirectory{RequestID: "req-3", Path: "C:\\bad\npath"}); res.Error == "" {
		t.Fatal("expected error for control characters")
	}
}
