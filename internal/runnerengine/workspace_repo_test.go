package runnerengine

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/storage/gitmeta"
)

func fixtureGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks", "-C", dir}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture git %s: %v %s", args[0], err, out)
	}
}

func fixtureRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	fixtureGit(t, dir, "init")
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("initial\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, dir, "add", "tracked.txt")
	fixtureGit(t, dir, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
		"-c", "commit.gpgsign=false", "commit", "-m", "fixture")
	// A remote gives the repository its stable git: identity; without one the
	// probe reports a path-based local: key.
	fixtureGit(t, dir, "remote", "add", "origin", "https://example.invalid/fixture/repo.git")
	return dir
}

// A session created on the Hub has no Git repository and must accept a plain
// directory; a Git session must still reject a directory from another repo.
func TestCheckWorkspaceRepoRequiresGitOnlyForGitSessions(t *testing.T) {
	ctx := context.Background()
	plain := t.TempDir()
	repo := fixtureRepo(t)
	repoKey := gitmeta.ProbeDirectory(ctx, "dev-test", repo).RepoKey
	if !strings.HasPrefix(repoKey, "git:") {
		t.Fatalf("fixture repo key = %q, want a git: key", repoKey)
	}
	sub := filepath.Join(repo, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		repoKey string
		path    string
		wantErr bool
	}{
		{"hub session plain directory", "local:hub:hub-abc", plain, false},
		{"imported local session plain directory", "local:dev-test:3f2a", plain, false},
		{"session without repo key", "", plain, false},
		{"git session foreign directory", repoKey, plain, true},
		{"git session matching repository", repoKey, repo, false},
		{"git session subdirectory", repoKey, sub, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkWorkspaceRepo(ctx, "dev-test", tc.repoKey, tc.path)
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "请选择与会话匹配的本地 Git 仓库") {
					t.Fatalf("err = %v, want the Git mismatch error", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}
