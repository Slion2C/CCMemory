package gitworktree

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// Requirements: a real git binary. These tests exercise the same CLI surface
// Local mode uses, so a fake would not prove that the arguments are accepted.

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(gitEnvironment(), "GIT_CONFIG_NOSYSTEM=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, stderr.String())
	}
	return strings.TrimSpace(stdout.String())
}

func newRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init", "-b", "main")
	runGit(t, dir, "config", "user.email", "agentrepo@example.invalid")
	runGit(t, dir, "config", "user.name", "AgentRepo Test")
	runGit(t, dir, "config", "commit.gpgsign", "false")
	runGit(t, dir, "config", "tag.gpgsign", "false")
	return dir
}

func commitFile(t *testing.T, dir, name, content, message string) string {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", "--", name)
	runGit(t, dir, "commit", "-m", message)
	return runGit(t, dir, "rev-parse", "HEAD")
}

func worktreePaths(entries []Worktree) []string {
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		out = append(out, entry.Path)
	}
	sort.Strings(out)
	return out
}

func TestInspectReportsWorktreesBranchesAndGraph(t *testing.T) {
	repo := newRepo(t)
	first := commitFile(t, repo, "a.txt", "one\n", "chore: first")
	runGit(t, repo, "checkout", "-b", "feat/topic")
	commitFile(t, repo, "b.txt", "two\n", "feat: topic")
	runGit(t, repo, "checkout", "main")
	second := commitFile(t, repo, "c.txt", "three\n", "feat: main work")

	snapshot, err := Inspect(context.Background(), repo, 0)
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if snapshot.MainRoot != repo || snapshot.RepositoryRoot != repo {
		t.Fatalf("roots = %q / %q, want %q", snapshot.RepositoryRoot, snapshot.MainRoot, repo)
	}
	if snapshot.RepoName != filepath.Base(repo) {
		t.Fatalf("repo name = %q", snapshot.RepoName)
	}
	if len(snapshot.Worktrees) != 1 || !snapshot.Worktrees[0].IsMain {
		t.Fatalf("worktrees = %+v", snapshot.Worktrees)
	}
	if !snapshot.Worktrees[0].StatusKnown || snapshot.Worktrees[0].Dirty {
		t.Fatalf("main status = %+v", snapshot.Worktrees[0])
	}
	if snapshot.CurrentBranch != "main" {
		t.Fatalf("current branch = %q", snapshot.CurrentBranch)
	}
	branches := strings.Join(snapshot.Branches, ",")
	if !strings.Contains(branches, "main") || !strings.Contains(branches, "feat/topic") {
		t.Fatalf("branches = %q", branches)
	}
	if len(snapshot.Commits) != 3 {
		t.Fatalf("commits = %d, want 3", len(snapshot.Commits))
	}
	var head, topic, base bool
	for _, commit := range snapshot.Commits {
		for _, ref := range commit.Refs {
			if ref.Kind == RefHead && commit.SHA == second {
				head = true
			}
			if ref.Kind == RefBranch && ref.Name == "feat/topic" && commit.SHA != first {
				topic = true
			}
			if ref.Kind == RefBranch && ref.Name == "main" && commit.SHA == second {
				base = true
			}
		}
	}
	if !head || !topic || !base {
		t.Fatalf("refs head=%v topic=%v main=%v: %+v", head, topic, base, snapshot.Commits)
	}
	for _, commit := range snapshot.Commits {
		if commit.SHA == second && len(commit.Worktrees) != 1 {
			t.Fatalf("HEAD commit worktrees = %v", commit.Worktrees)
		}
	}
}

func TestInspectRejectsNonRepository(t *testing.T) {
	dir := t.TempDir()
	if _, err := Inspect(context.Background(), dir, 0); !errors.Is(err, ErrNotGitRepo) {
		t.Fatalf("err = %v, want ErrNotGitRepo", err)
	}
	if _, err := Inspect(context.Background(), filepath.Join(dir, "missing"), 0); !errors.Is(err, ErrNotGitRepo) {
		t.Fatalf("missing dir err = %v, want ErrNotGitRepo", err)
	}
	if _, err := Inspect(context.Background(), "relative/path", 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("relative err = %v, want ErrInvalid", err)
	}
}

func TestInspectEmptyRepositoryHasNoCommits(t *testing.T) {
	repo := newRepo(t)
	snapshot, err := Inspect(context.Background(), repo, 0)
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if len(snapshot.Commits) != 0 {
		t.Fatalf("commits = %d, want 0", len(snapshot.Commits))
	}
	if len(snapshot.Worktrees) != 1 || !snapshot.Worktrees[0].IsMain {
		t.Fatalf("worktrees = %+v", snapshot.Worktrees)
	}
}

func TestCreateUsesSiblingDirectoryAndShowsUpInInspect(t *testing.T) {
	repo := newRepo(t)
	commitFile(t, repo, "a.txt", "one\n", "chore: first")
	created, err := Create(context.Background(), CreateRequest{
		RepoPath:     repo,
		Branch:       "feat/Side-Work",
		CreateBranch: true,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	want := DefaultPath(repo, "feat/Side-Work")
	if filepath.Clean(created.Path) != filepath.Clean(want) {
		t.Fatalf("path = %q, want %q", created.Path, want)
	}
	if created.Branch != "feat/Side-Work" || created.Detached {
		t.Fatalf("created = %+v", created)
	}
	if info, err := os.Stat(created.Path); err != nil || !info.IsDir() {
		t.Fatalf("worktree directory missing: %v", err)
	}
	if filepath.Base(filepath.Dir(created.Path)) != filepath.Base(repo)+"-worktrees" {
		t.Fatalf("parent = %q", filepath.Dir(created.Path))
	}
	snapshot, err := Inspect(context.Background(), repo, 0)
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if len(snapshot.Worktrees) != 2 {
		t.Fatalf("worktrees = %+v", snapshot.Worktrees)
	}
	if snapshot.DefaultParent != DefaultParent(repo) {
		t.Fatalf("default parent = %q", snapshot.DefaultParent)
	}
	// The default path must be reported to the UI so the form can prefill it.
	if got := DefaultPath(repo, "feat/Side-Work"); got != filepath.Join(snapshot.DefaultParent, "feat-Side-Work") {
		t.Fatalf("suggested path = %q", got)
	}
}

func TestCreateDetachedAtStartPoint(t *testing.T) {
	repo := newRepo(t)
	first := commitFile(t, repo, "a.txt", "one\n", "chore: first")
	commitFile(t, repo, "b.txt", "two\n", "feat: second")
	created, err := Create(context.Background(), CreateRequest{
		RepoPath:   repo,
		Path:       filepath.Join(t.TempDir(), "detached-wt"),
		StartPoint: first,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if !created.Detached || created.Branch != "" {
		t.Fatalf("created = %+v", created)
	}
	if head := runGit(t, created.Path, "rev-parse", "HEAD"); head != first {
		t.Fatalf("HEAD = %q, want %q", head, first)
	}
}

func TestCreateRejectsUnsafeTargets(t *testing.T) {
	repo := newRepo(t)
	commitFile(t, repo, "a.txt", "one\n", "chore: first")
	ctx := context.Background()

	for _, test := range []struct {
		name   string
		req    CreateRequest
		wanted error
	}{
		{
			name:   "inside the main worktree",
			req:    CreateRequest{RepoPath: repo, Path: filepath.Join(repo, "nested")},
			wanted: ErrConflict,
		},
		{
			name:   "the git directory",
			req:    CreateRequest{RepoPath: repo, Path: filepath.Join(repo, ".git", "inside")},
			wanted: ErrConflict,
		},
		{
			name:   "an existing directory",
			req:    CreateRequest{RepoPath: repo, Path: t.TempDir()},
			wanted: ErrConflict,
		},
		{
			name:   "a relative path",
			req:    CreateRequest{RepoPath: repo, Path: "somewhere/else"},
			wanted: ErrInvalid,
		},
		{
			name:   "an existing branch",
			req:    CreateRequest{RepoPath: repo, Branch: "main", CreateBranch: true},
			wanted: ErrConflict,
		},
		{
			name:   "a missing branch",
			req:    CreateRequest{RepoPath: repo, Branch: "does-not-exist"},
			wanted: ErrInvalid,
		},
		{
			name:   "an invalid branch name",
			req:    CreateRequest{RepoPath: repo, Branch: "bad name", CreateBranch: true},
			wanted: ErrInvalid,
		},
		{
			name:   "a missing start point",
			req:    CreateRequest{RepoPath: repo, StartPoint: "0000000000000000000000000000000000000000"},
			wanted: ErrInvalid,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := Create(ctx, test.req)
			if !errors.Is(err, test.wanted) {
				t.Fatalf("err = %v, want %v", err, test.wanted)
			}
		})
	}
}

func TestCreateRejectsBranchCheckedOutElsewhere(t *testing.T) {
	repo := newRepo(t)
	commitFile(t, repo, "a.txt", "one\n", "chore: first")
	first, err := Create(context.Background(), CreateRequest{
		RepoPath: repo, Branch: "feat/one", CreateBranch: true,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	_, err = Create(context.Background(), CreateRequest{
		RepoPath: repo,
		Path:     filepath.Join(t.TempDir(), "second"),
		Branch:   "feat/one",
	})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
	if _, statErr := os.Stat(first.Path); statErr != nil {
		t.Fatalf("existing worktree was disturbed: %v", statErr)
	}
}

func TestRemoveRejectsMainWorktree(t *testing.T) {
	repo := newRepo(t)
	commitFile(t, repo, "a.txt", "one\n", "chore: first")
	err := Remove(context.Background(), RemoveRequest{RepoPath: repo, Path: repo, Force: true})
	if !errors.Is(err, ErrMain) {
		t.Fatalf("err = %v, want ErrMain", err)
	}
	if _, statErr := os.Stat(repo); statErr != nil {
		t.Fatalf("main worktree was removed: %v", statErr)
	}
}

func TestRemoveRequiresExplicitForceForDirtyWorktree(t *testing.T) {
	repo := newRepo(t)
	commitFile(t, repo, "a.txt", "one\n", "chore: first")
	created, err := Create(context.Background(), CreateRequest{
		RepoPath: repo, Branch: "feat/dirty", CreateBranch: true,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := os.WriteFile(filepath.Join(created.Path, "notes.txt"), []byte("draft\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err = Remove(context.Background(), RemoveRequest{RepoPath: repo, Path: created.Path})
	if !errors.Is(err, ErrDirty) {
		t.Fatalf("err = %v, want ErrDirty", err)
	}
	if _, statErr := os.Stat(created.Path); statErr != nil {
		t.Fatalf("dirty worktree was removed without force: %v", statErr)
	}
	if err := Remove(context.Background(), RemoveRequest{RepoPath: repo, Path: created.Path, Force: true}); err != nil {
		t.Fatalf("forced Remove: %v", err)
	}
	if _, statErr := os.Stat(created.Path); !os.IsNotExist(statErr) {
		t.Fatalf("worktree directory still present: %v", statErr)
	}
	snapshot, err := Inspect(context.Background(), repo, 0)
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if len(snapshot.Worktrees) != 1 {
		t.Fatalf("worktrees after removal = %+v", snapshot.Worktrees)
	}
	// Removing a worktree never deletes its branch.
	if _, err := os.Stat(created.Path); !os.IsNotExist(err) {
		t.Fatalf("path still exists")
	}
	runGit(t, repo, "rev-parse", "--verify", "refs/heads/feat/dirty")
}

func TestRemovePrunesRegistrationOfMissingDirectory(t *testing.T) {
	repo := newRepo(t)
	commitFile(t, repo, "a.txt", "one\n", "chore: first")
	created, err := Create(context.Background(), CreateRequest{
		RepoPath: repo, Branch: "feat/gone", CreateBranch: true,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := os.RemoveAll(created.Path); err != nil {
		t.Fatal(err)
	}
	if err := Remove(context.Background(), RemoveRequest{RepoPath: repo, Path: created.Path}); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	snapshot, err := Inspect(context.Background(), repo, 0)
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if paths := worktreePaths(snapshot.Worktrees); len(paths) != 1 || paths[0] != repo {
		t.Fatalf("worktrees = %v", paths)
	}
}

func TestRemoveRejectsUnregisteredPath(t *testing.T) {
	repo := newRepo(t)
	commitFile(t, repo, "a.txt", "one\n", "chore: first")
	other := t.TempDir()
	err := Remove(context.Background(), RemoveRequest{RepoPath: repo, Path: other})
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid", err)
	}
	if err := Remove(context.Background(), RemoveRequest{RepoPath: repo, Path: "relative"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("relative err = %v, want ErrInvalid", err)
	}
}

func TestInspectWorktreeReadsOneEntry(t *testing.T) {
	repo := newRepo(t)
	commitFile(t, repo, "a.txt", "one\n", "chore: first")
	created, err := Create(context.Background(), CreateRequest{
		RepoPath: repo, Branch: "feat/one", CreateBranch: true,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	entry, err := InspectWorktree(context.Background(), created.Path)
	if err != nil {
		t.Fatalf("InspectWorktree: %v", err)
	}
	if entry.Branch != "feat/one" || entry.Dirty || !entry.StatusKnown {
		t.Fatalf("entry = %+v", entry)
	}
	if entry.IsMain {
		t.Fatalf("linked worktree reported as main")
	}
	if _, err := InspectWorktree(context.Background(), repo); err != nil {
		t.Fatalf("main worktree: %v", err)
	}
}

func TestSlugifyAndDefaultPath(t *testing.T) {
	for _, test := range []struct{ in, want string }{
		{"feat/runner-worktree", "feat-runner-worktree"},
		{"  spaced  ", "spaced"},
		{"a//b", "a-b"},
		{"..dots..", "dots"},
		{"", ""},
		{"con", "wt-con"},
		{"com1", "wt-com1"},
		{"ok.com2", "ok.com2"},
	} {
		if got := Slugify(test.in); got != test.want {
			t.Fatalf("Slugify(%q) = %q, want %q", test.in, got, test.want)
		}
	}
	if got, want := DefaultPath("/repos/demo", ""), filepath.Join("/repos", "demo-worktrees", "worktree"); got != want {
		t.Fatalf("DefaultPath = %q, want %q", got, want)
	}
	if got, want := DefaultParent("/repos/demo"), filepath.Join("/repos", "demo-worktrees"); got != want {
		t.Fatalf("DefaultParent = %q, want %q", got, want)
	}
}

func TestNormalizeLimitClamps(t *testing.T) {
	if NormalizeLimit(0) != DefaultCommitLimit {
		t.Fatalf("zero limit")
	}
	if NormalizeLimit(-3) != DefaultCommitLimit {
		t.Fatalf("negative limit")
	}
	if NormalizeLimit(MaxCommitLimit+50) != MaxCommitLimit {
		t.Fatalf("oversized limit")
	}
	if NormalizeLimit(7) != 7 {
		t.Fatalf("explicit limit")
	}
}

func TestParseDecorationsKeepsOnlyLocalRefs(t *testing.T) {
	branches := map[string]bool{"main": true, "feat/x": true}
	refs := parseDecorations("HEAD -> main, origin/main, origin/HEAD, tag: v1, feat/x", branches)
	var kinds []string
	for _, ref := range refs {
		kinds = append(kinds, string(ref.Kind)+":"+ref.Name)
	}
	want := []string{"head:HEAD", "branch:main", "tag:v1", "branch:feat/x"}
	if strings.Join(kinds, ",") != strings.Join(want, ",") {
		t.Fatalf("refs = %v, want %v", kinds, want)
	}
}
