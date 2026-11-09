package gitcheckpoint_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"agentrepo/internal/storage/gitcheckpoint"
)

func TestCaptureReusesCleanHEADAndRestoredSnapshot(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	source := filepath.Join(root, "source")
	remote := filepath.Join(root, "remote.git")
	git(t, root, "init", "--bare", remote)
	git(t, root, "init", "-b", "main", source)
	git(t, source, "config", "user.name", "fixture")
	git(t, source, "config", "user.email", "test@example.invalid")
	git(t, source, "config", "core.autocrlf", "true")
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(source, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("file.txt", "base\r\n")
	write(".gitignore", "ignored\n")
	git(t, source, "add", ".")
	git(t, source, "commit", "-m", "base")
	git(t, source, "remote", "add", "origin", remote)
	head := git(t, source, "rev-parse", "HEAD")
	capture := func(dir string) gitcheckpoint.Snapshot {
		t.Helper()
		s, err := gitcheckpoint.Capture(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	first := capture(source)
	if first.Commit != head {
		t.Fatalf("unchanged code created an empty commit: got %s want existing HEAD %s", first.Commit, head)
	}
	write("ignored", "not included")
	if again := capture(source); again.Commit != first.Commit {
		t.Fatal("ignored file changed code snapshot")
	}
	// The disk content, not a staged-but-reverted edit, determines code identity.
	write("file.txt", "staged\r\n")
	git(t, source, "add", "file.txt")
	write("file.txt", "base\r\n")
	idx := filepath.Join(source, ".git", "index")
	before, err := os.ReadFile(idx)
	if err != nil {
		t.Fatal(err)
	}
	if again := capture(source); again.Commit != head {
		t.Fatal("staged content overrode unchanged working files")
	}
	after, err := os.ReadFile(idx)
	if err != nil || string(before) != string(after) {
		t.Fatal("capture modified the real index")
	}
	write("file.txt", "actual edit\r\n")
	dirty := capture(source)
	if dirty.Commit == head || dirty.Tree == first.Tree {
		t.Fatal("real code edit was lost")
	}
	if parent := git(t, source, "rev-parse", dirty.Commit+"^"); parent != head {
		t.Fatal("workspace snapshot lost merge ancestry")
	}
	if again := capture(source); again.Commit != dirty.Commit {
		t.Fatal("unchanged dirty worktree produced another snapshot")
	}
	ref := "refs/agentrepo/checkpoints/reuse/saved"
	if err := gitcheckpoint.Publish(ctx, source, "origin", ref, dirty.Commit); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "restored")
	if err := gitcheckpoint.Restore(ctx, source, "origin", ref, dirty.Commit, target); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		again := capture(target)
		if again.Commit != dirty.Commit || again.Tree != dirty.Tree {
			t.Fatalf("restore/save cycle %d generated empty commit: %+v, saved %+v", i, again, dirty)
		}
	}
	if got := git(t, source, "rev-parse", "HEAD"); got != head {
		t.Fatal("capture moved source HEAD")
	}
}
