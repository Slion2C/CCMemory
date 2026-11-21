package runnerengine

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/sessions"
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

// A launch that names its new session is bound by that ID even when the shared
// home already holds other sessions; the lone-session rule stays for the rest.
func TestDiscoverNewSession(t *testing.T) {
	other := sessions.Session{Key: "native-a", Agent: "opencode", ID: "ses_other"}
	created := sessions.Session{Key: "native-b", Agent: "opencode", ID: "ses_created"}
	cases := []struct {
		name        string
		items       []sessions.Session
		preassigned string
		wantID      string
		wantFound   bool
		wantErr     bool
	}{
		{"preassigned among many", []sessions.Session{other, created}, "ses_created", "ses_created", true, false},
		{"preassigned not created yet", []sessions.Session{other}, "ses_created", "", false, false},
		{"no preassignment single session", []sessions.Session{created}, "", "ses_created", true, false},
		{"no preassignment ambiguous", []sessions.Session{other, created}, "", "", false, true},
		{"no preassignment empty", nil, "", "", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			item, found, err := discoverNewSession(tc.items, tc.preassigned)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want error %v", err, tc.wantErr)
			}
			if found != tc.wantFound || item.ID != tc.wantID {
				t.Fatalf("found=%v id=%q, want found=%v id=%q", found, item.ID, tc.wantFound, tc.wantID)
			}
		})
	}
}

func TestDiscoverNewSessionWithSnapshot(t *testing.T) {
	other := sessions.Session{Key: "agy-a", Agent: "agy", ID: "11111111-1111-4111-8111-111111111111"}
	created := sessions.Session{Key: "agy-b", Agent: "agy", ID: "22222222-2222-4222-8222-222222222222"}

	item, found, err := discoverNewSessionWithSnapshot([]sessions.Session{other, created}, "", true, []string{other.ID})
	if err != nil || !found || item.ID != created.ID {
		t.Fatalf("got item=%+v found=%v err=%v, want %s", item, found, err, created.ID)
	}

	_, found, err = discoverNewSessionWithSnapshot([]sessions.Session{other}, "", true, []string{other.ID})
	if err != nil || found {
		t.Fatalf("expected not found before new session appears, got found=%v err=%v", found, err)
	}
}
