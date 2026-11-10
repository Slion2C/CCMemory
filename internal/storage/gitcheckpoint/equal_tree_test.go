package gitcheckpoint_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"agentrepo/internal/storage/gitcheckpoint"
)

func TestIntegrateEqualTreesAcrossUnrelatedHistoriesPreservesEdits(t *testing.T) {
	dir := t.TempDir()
	git(t, dir, "init", "-b", "main")
	git(t, dir, "config", "user.name", "fixture")
	git(t, dir, "config", "user.email", "test@example.invalid")
	file := filepath.Join(dir, "file.txt")
	if err := os.WriteFile(file, []byte("base\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-m", "repository history")
	incoming := git(t, dir, "rev-parse", "HEAD")
	git(t, dir, "checkout", "--orphan", "restored")
	git(t, dir, "commit", "-m", "independent restored snapshot")
	before := git(t, dir, "rev-parse", "HEAD")
	if err := os.WriteFile(file, []byte("staged\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", ".")
	if err := os.WriteFile(file, []byte("local edits\n"), 0600); err != nil {
		t.Fatal(err)
	}
	index := git(t, dir, "ls-files", "--stage")
	receipt := filepath.Join(t.TempDir(), "integration.json")
	result, err := gitcheckpoint.Integrate(context.Background(), dir, receipt, incoming)
	if err != nil || result.Status != "unchanged" || result.Result != before {
		t.Fatalf("identical source content should not require a merge: %+v %v", result, err)
	}
	if git(t, dir, "rev-parse", "HEAD") != before || git(t, dir, "ls-files", "--stage") != index {
		t.Fatal("changed HEAD/index")
	}
	raw, _ := os.ReadFile(file)
	if string(raw) != "local edits\n" {
		t.Fatal("overwrote local edits")
	}
	again, err := gitcheckpoint.Integrate(context.Background(), dir, receipt, incoming)
	if err != nil || again.Status != "unchanged" {
		t.Fatalf("retry: %+v %v", again, err)
	}
}
