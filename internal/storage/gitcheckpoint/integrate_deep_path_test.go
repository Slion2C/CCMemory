package gitcheckpoint_test

import (
	"agentrepo/internal/storage/gitcheckpoint"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The integration marker refs are nested under refs/agentrepo/integrations/<key>/. A deep
// repository path made the old 64-hex key exceed Windows MAX_PATH, so git reported
// "unable to create directory" and the integration failed with exit 128. This test pins the
// shorter key by making the repository path long enough that the old name would overflow.
func TestIntegrateSucceedsUnderDeepRepositoryPath(t *testing.T) {
	root := t.TempDir()
	dir := root
	// The repository directory must stay a valid process cwd, while the old 64-hex ref path
	// (dir + .git/refs/agentrepo/integrations/<64>/source) must exceed MAX_PATH (260).
	for len(dir) < 175 {
		dir = filepath.Join(dir, "dddddddddd")
	}
	if len(dir) > 200 {
		t.Skip("temporary directory is too long to build a valid repository path")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if len(filepath.Join(dir, ".git", "refs", "agentrepo", "integrations", strings.Repeat("0", 64), "source")) <= 260 {
		t.Fatal("test repository path is too short to exercise the path limit")
	}
	git(t, dir, "init", "-b", "main")
	git(t, dir, "config", "user.name", "test")
	git(t, dir, "config", "user.email", "test@example.invalid")
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("base\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-m", "base")
	base := git(t, dir, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(dir, "other"), []byte("incoming\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-m", "incoming")
	incoming := git(t, dir, "rev-parse", "HEAD")
	git(t, dir, "checkout", "--detach", base)
	receipt := filepath.Join(t.TempDir(), "merge.json")
	r, err := gitcheckpoint.Integrate(context.Background(), dir, receipt, incoming)
	if err != nil {
		t.Fatalf("integration failed under a deep repository path: %v", err)
	}
	if r.Status == "conflict" {
		t.Fatalf("clean merge reported conflict: %+v", r)
	}
}
