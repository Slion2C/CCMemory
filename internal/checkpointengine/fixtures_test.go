package checkpointengine

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// preflightSessionID is a fixture native session ID used by attempt tests.
const preflightSessionID = "01a18d6f-a029-7690-92fe-96476f11c38b"

// makeGitRepo creates a Git worktree with one committed file and returns its top level.
func makeGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.email=t@example.test", "-c", "user.name=t"}, args...)...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("code\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("add", "a.txt")
	run("commit", "-q", "-m", "init")
	return dir
}
