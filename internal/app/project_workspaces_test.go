package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestWorkspaceRootMatchesLocalNativeSubdirectory(t *testing.T) {
	repo := repoFixture(t, "https://example.invalid/project.git")
	sub := filepath.Join(repo, "sub", "project")
	if err := os.MkdirAll(sub, 0700); err != nil {
		t.Fatal(err)
	}
	if !sameSessionWorkspace(context.Background(), "A", repo, sub) {
		t.Fatal("canonical root must retain local native resume path for sessions in subdirectories")
	}
	other := repoFixture(t, "https://example.invalid/project.git")
	if sameSessionWorkspace(context.Background(), "A", other, sub) {
		t.Fatal("same remote is insufficient: physical workspaces differ")
	}
}
