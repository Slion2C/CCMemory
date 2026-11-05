package gitcheckpoint_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/storage/gitcheckpoint"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s %v", args, out, err)
	}
	return strings.TrimSpace(string(out))
}

func TestIsolatedContentCheckpoint(t *testing.T) {
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	source := filepath.Join(root, "source")
	target := filepath.Join(root, "target")
	git(t, root, "init", "--bare", remote)
	git(t, root, "init", "-b", "main", source)
	write := func(dir, name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git(t, source, "config", "user.name", "fixture")
	git(t, source, "config", "user.email", "test@example.org")
	write(source, "tracked", "base")
	write(source, ".gitignore", "ignored\n")
	git(t, source, "add", ".")
	git(t, source, "commit", "-m", "base")
	git(t, source, "remote", "add", "origin", remote)
	git(t, source, "push", "origin", "main")
	git(t, root, "clone", "-b", "main", remote, target)
	write(target, "tracked", "target edits")
	write(source, "tracked", "staged")
	git(t, source, "add", "tracked")
	write(source, "tracked", "disk")
	write(source, "ignored", "secret")
	write(source, ".env", "git includes this")
	before := git(t, source, "status", "--porcelain")
	idx := filepath.Join(source, ".git", "index")
	old, err := os.ReadFile(idx)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	snap, err := gitcheckpoint.Capture(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	ref := "refs/agentrepo/checkpoints/session/cp1"
	if err := gitcheckpoint.Publish(ctx, source, "origin", ref, snap.Commit); err != nil {
		t.Fatal(err)
	}
	index, err := os.ReadFile(idx)
	if err != nil || string(index) != string(old) {
		t.Fatal("source index changed")
	}
	if got := git(t, source, "status", "--porcelain"); got != before {
		t.Fatal(got)
	}
	isolated := filepath.Join(root, "isolated")
	if err := gitcheckpoint.Restore(ctx, target, "origin", ref, snap.Commit, isolated); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"tracked": "disk", ".env": "git includes this"} {
		b, err := os.ReadFile(filepath.Join(isolated, name))
		if err != nil || string(b) != want {
			t.Fatal(name, string(b), err)
		}
	}
	if _, err := os.Stat(filepath.Join(isolated, "ignored")); !os.IsNotExist(err) {
		t.Fatal("ignored file restored")
	}
	if got := git(t, isolated, "status", "--porcelain"); got != "" {
		t.Fatal(got)
	}
	b, _ := os.ReadFile(filepath.Join(target, "tracked"))
	if string(b) != "target edits" {
		t.Fatal("target overwritten")
	}
	if got := git(t, remote, "rev-parse", "refs/heads/main"); got != git(t, source, "rev-parse", "HEAD") {
		t.Fatal("branch moved")
	}
}
