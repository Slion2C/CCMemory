package gitmeta

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"agentrepo/internal/sessions"
)

// Git writes below are fixture setup only, always inside t.TempDir().
func fixtureGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks", "-C", dir}, args...)...)
	cmd.Env = gitEnvironment()
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("fixture git %s: %v %s", args[0], err, b)
	}
	return strings.TrimSpace(string(b))
}

func committedRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	fixtureGit(t, dir, "init")
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("initial\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, dir, "add", "tracked.txt")
	fixtureGit(t, dir, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "fixture")
	return dir
}

func TestNormalizeRemoteURL(t *testing.T) {
	for _, raw := range []string{"https://GitHub.com/Slion2C/CCMemory.git/", "git@github.com:Slion2C/CCMemory", "ssh://user@GITHUB.com:22//Slion2C///CCMemory.GIT/", "https://user:secret@github.com:443/Slion2C/CCMemory.git?token=hidden#secret", "git://github.com:9418/slion2c/ccmemory.git"} {
		if got := sessions.NormalizeRemoteURL(raw); got != "git:github.com/slion2c/ccmemory" {
			t.Errorf("normalization = %q", got)
		}
		if strings.Contains(sessions.SanitizedRemote(raw), "secret") || strings.Contains(sessions.SanitizedRemote(raw), "@") {
			t.Fatal("userinfo leaked")
		}
	}
	for _, raw := range []string{"D:/work/repo", `D:\work\repo`, "file:///tmp/repo", "../repo", "/tmp/repo", "https://host/"} {
		if sessions.NormalizeRemoteURL(raw) != "" {
			t.Errorf("accepted local/invalid remote %q", raw)
		}
	}
	if sessions.NormalizeRemoteURL("ssh://git@example.com:2222/a/b.git") != "git:example.com:2222/a/b" {
		t.Fatal("custom port lost")
	}
	got := sessions.NormalizeRemoteURL("https://host/org/demo.git.git")
	if got != "git:host/org/demo.git" {
		t.Fatalf("repository suffix was over-normalized: %q", got)
	}
	if sanitized := sessions.SanitizedRemote("https://user:secret@host/org/demo.git.git?token=secret"); sanitized != "https://host/org/demo.git.git" || sessions.NormalizeRemoteURL(sanitized) != got {
		t.Fatalf("sanitized repeated suffix changed identity: %q -> %q", sanitized, sessions.NormalizeRemoteURL(sanitized))
	}
	for _, raw := range []string{"ssh://user:secret@host:443/a/b.git", "https://user@host:22/a/b.git"} {
		if sessions.NormalizeRemoteURL(sessions.SanitizedRemote(raw)) != sessions.NormalizeRemoteURL(raw) {
			t.Fatal("sanitizing changed nondefault port identity")
		}
	}
}

func TestGitEnvironmentDisablesLazyFetchAndCredentials(t *testing.T) {
	values := map[string]string{}
	for _, entry := range gitEnvironment() {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			values[key] = value
		}
	}
	for key, want := range map[string]string{
		"GIT_NO_LAZY_FETCH":      "1",
		"GIT_TERMINAL_PROMPT":    "0",
		"GIT_ASKPASS":            "",
		"GIT_ASKPASS_REQUIRE":    "0",
		"GIT_PROTOCOL_FROM_USER": "0",
		"GIT_CONFIG_VALUE_0":     "",
		"GIT_CONFIG_VALUE_1":     "never",
		"GIT_CONFIG_VALUE_2":     "false",
	} {
		if values[key] != want {
			t.Fatalf("%s = %q, want %q", key, values[key], want)
		}
	}
	if values["GIT_CONFIG_KEY_0"] != "credential.helper" || values["GIT_CONFIG_KEY_1"] != "protocol.allow" || values["GIT_CONFIG_KEY_2"] != "core.fsmonitor" {
		t.Fatalf("config safety overrides missing: %#v", values)
	}
}

func TestProbeMissingObjectReportsUnknownWithoutFetching(t *testing.T) {
	dir := committedRepo(t)
	head := fixtureGit(t, dir, "rev-parse", "HEAD")
	object := filepath.Join(dir, ".git", "objects", head[:2], head[2:])
	if err := os.Remove(object); err != nil {
		t.Skipf("fixture commit is packed or otherwise unavailable: %v", err)
	}
	before := objectFileSnapshot(t, filepath.Join(dir, ".git", "objects"))
	w := ProbeDirectory(context.Background(), "device", dir)
	after := objectFileSnapshot(t, filepath.Join(dir, ".git", "objects"))
	if w.StatusKnown || w.Clean || w.HeadSHA != "" {
		t.Fatalf("missing object was reported as usable: %+v", w)
	}
	if len(before) != len(after) {
		t.Fatalf("probe fetched or created objects: before=%v after=%v", before, after)
	}
	for path := range before {
		if !after[path] {
			t.Fatalf("probe changed object set: before=%v after=%v", before, after)
		}
	}
}

func objectFileSnapshot(t *testing.T, root string) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() {
			out[path] = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestNormalizeRemoteAndCommonDir(t *testing.T) {
	dir := committedRepo(t)
	wt := filepath.Join(t.TempDir(), "linked")
	fixtureGit(t, dir, "worktree", "add", "--detach", wt)
	ctx := context.Background()
	a, b := ProbeDirectory(ctx, "device-A", dir), ProbeDirectory(ctx, "device-A", wt)
	if a.RepoKey != b.RepoKey || !a.LocalOnly || a.CommonDir != b.CommonDir {
		t.Fatalf("common identity: %+v %+v", a, b)
	}
	fixtureGit(t, dir, "config", "remote.origin.url", "https://user:secret@GitHub.com/Org/Repo.git/")
	a, b = ProbeDirectory(ctx, "device-A", dir), ProbeDirectory(ctx, "device-B", wt)
	if a.RepoKey != b.RepoKey || a.RepoKey != "git:github.com/org/repo" || a.LocalOnly {
		t.Fatalf("remote identity: %+v %+v", a, b)
	}
	if strings.Contains(a.RemoteURL, "secret") || strings.Contains(a.RemoteURL, "@") {
		t.Fatal("credential retained")
	}
}

func TestLocalOnlyHubKeyUsesRunnerPathNormalization(t *testing.T) {
	a := sessions.ScopeWorkspace("device", sessions.RepoWorkspace{CWD: `C:\Repo`, CommonDir: `C:/Repo/.git`})
	b := sessions.ScopeWorkspace("device", sessions.RepoWorkspace{CWD: `c:\repo\.`, CommonDir: `c:\repo\.git`})
	if a.RepoKey != b.RepoKey || a.RepoKey != sessions.LocalRepoKey("device", `C:/Repo/.git`) {
		t.Fatalf("Windows local paths did not normalize together: %+v %+v", a, b)
	}
	if a.RepoName != "repo" || b.RepoName != "repo" {
		t.Fatalf("local repository name = %q, %q", a.RepoName, b.RepoName)
	}
	if sessions.LocalRepoKey("device", `\\SERVER\Share\Repo\.git`) != sessions.LocalRepoKey("device", `//server/share/repo/.git`) {
		t.Fatal("UNC paths did not receive Windows case normalization")
	}
}

func TestProbeDirectoryBoundsSymlinkResolution(t *testing.T) {
	original := evalSymlinks
	t.Cleanup(func() { evalSymlinks = original })
	originalTimeout := probeTimeout
	probeTimeout = 300 * time.Millisecond
	t.Cleanup(func() { probeTimeout = originalTimeout })
	started := make(chan struct{})
	release := make(chan struct{})
	evalSymlinks = func(string) (string, error) {
		close(started)
		<-release
		return "", os.ErrNotExist
	}
	done := make(chan sessions.RepoWorkspace, 1)
	go func() { done <- ProbeDirectory(context.Background(), "device", t.TempDir()) }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("EvalSymlinks was not called")
	}
	select {
	case w := <-done:
		if w.StatusKnown || w.Clean {
			t.Fatalf("timed-out probe claimed status: %+v", w)
		}
	case <-time.After(probeTimeout + time.Second):
		t.Fatal("ProbeDirectory remained blocked by EvalSymlinks")
	}
	close(release)
}

func TestLocalKeyDeduplicatesTimedOutSymlinkResolutions(t *testing.T) {
	original := evalSymlinks
	t.Cleanup(func() { evalSymlinks = original })
	started := make(chan struct{})
	release := make(chan struct{})
	var calls int
	var mu sync.Mutex
	evalSymlinks = func(string) (string, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		select {
		case <-started:
		default:
			close(started)
		}
		<-release
		return "", os.ErrNotExist
	}
	path := filepath.Join(t.TempDir(), "same")
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
			defer cancel()
			_ = localKey(ctx, "device", path)
		}()
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("EvalSymlinks did not start")
	}
	wg.Wait()
	mu.Lock()
	got := calls
	mu.Unlock()
	if got != 1 {
		t.Fatalf("same path spawned %d in-flight resolutions", got)
	}
	close(release)
}

func TestProbeHeadSHAAndCleanStatus(t *testing.T) {
	dir := committedRepo(t)
	head := fixtureGit(t, dir, "rev-parse", "HEAD")
	index := filepath.Join(dir, ".git", "index")
	before, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Unix(1234567890, 0)
	if err := os.Chtimes(index, old, old); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"clean", "modified", "untracked"} {
		t.Run(state, func(t *testing.T) {
			if state == "modified" {
				if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("changed\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if state == "untracked" {
				if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("initial\n"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "new.txt"), []byte("new"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			w := ProbeDirectory(context.Background(), "device", dir)
			if w.HeadSHA != head || !w.StatusKnown || w.Clean != (state == "clean") {
				t.Fatalf("probe = %+v", w)
			}
			after, err := os.ReadFile(index)
			if err != nil {
				t.Fatal(err)
			}
			st, err := os.Stat(index)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) || !st.ModTime().Equal(old) {
				t.Fatal("probe changed index")
			}
		})
	}
}

func TestLocalOnlyDeviceIsolationAndPromotion(t *testing.T) {
	dir := t.TempDir()
	a := ProbeDirectory(context.Background(), "device-A", dir)
	b := ProbeDirectory(context.Background(), "device-B", dir)
	if a.RepoKey == b.RepoKey || !a.LocalOnly || a.IsGit {
		t.Fatal("non-Git directories merged")
	}
	fixtureGit(t, dir, "init")
	a = ProbeDirectory(context.Background(), "device-A", dir)
	b = ProbeDirectory(context.Background(), "device-B", dir)
	if a.RepoKey == b.RepoKey || !a.LocalOnly || !a.IsGit || a.HeadSHA != "" {
		t.Fatal("local Git isolation failed")
	}
	fixtureGit(t, dir, "config", "remote.origin.url", "git@github.com:org/repo.git")
	a = ProbeDirectory(context.Background(), "device-A", dir)
	b = ProbeDirectory(context.Background(), "device-B", dir)
	if a.RepoKey != b.RepoKey || a.LocalOnly {
		t.Fatal("promotion failed")
	}
}

func TestProbeFailureAndCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	w := ProbeDirectory(ctx, "device", t.TempDir())
	if !w.LocalOnly || w.StatusKnown || w.Clean {
		t.Fatal("failed probe claimed clean")
	}
	t.Setenv("PATH", t.TempDir())
	w = ProbeDirectory(context.Background(), "device", t.TempDir())
	if !w.LocalOnly || w.IsGit || w.StatusKnown {
		t.Fatal("missing git fallback")
	}
}

func TestProbeIgnoresAmbientGitOverridesAndIncludes(t *testing.T) {
	dir := committedRepo(t)
	fixtureGit(t, dir, "config", "remote.origin.url", "https://host/org/demo.git")
	// An explicit config read must not follow repository includes, even when
	// they override a remote. Ordinary Git metadata reads do not use that URL.
	included := filepath.Join(t.TempDir(), "included.config")
	if err := os.WriteFile(included, []byte("[remote \"origin\"]\nurl = https://other/forged/repo\ncanary = NEVER_READ_CANARY\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, dir, "config", "include.path", included)
	global := filepath.Join(t.TempDir(), "global.config")
	if err := os.WriteFile(global, []byte("invalid config that must not be read\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), "missing.git"))
	t.Setenv("GIT_WORK_TREE", t.TempDir())
	t.Setenv("GIT_OPTIONAL_LOCKS", "1")
	t.Setenv("GIT_TERMINAL_PROMPT", "1")
	w := ProbeDirectory(context.Background(), "device", dir)
	if w.RepoKey != "git:host/org/demo" || !w.StatusKnown || !w.Clean {
		t.Fatalf("ambient overrides affected probe: %+v", w)
	}
	if strings.Contains(fmt.Sprintf("%+v", w), "NEVER_READ_CANARY") {
		t.Fatal("include target content appeared in probe result")
	}
}

func TestProbeDoesNotOpenRepositoryIncludeTarget(t *testing.T) {
	dir := committedRepo(t)
	fixtureGit(t, dir, "config", "remote.origin.url", "https://host/org/safe.git")
	includeDir := filepath.Join(t.TempDir(), "credential-canary")
	if err := os.MkdirAll(includeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, dir, "config", "include.path", includeDir)
	w := ProbeDirectory(context.Background(), "device", dir)
	if w.RepoKey != "git:host/org/safe" || !w.StatusKnown || !w.Clean {
		t.Fatalf("include target affected probe: %+v", w)
	}
}

func TestProbeRejectsConfigValueThatInjectsInclude(t *testing.T) {
	dir := committedRepo(t)
	target := filepath.Join(t.TempDir(), "include-canary.config")
	if err := os.WriteFile(target, []byte("[user]\nname = INCLUDE_CANARY\n"), 0600); err != nil {
		t.Fatal(err)
	}
	raw := fmt.Sprintf("[core]\nrepositoryformatversion = \"0\\n[include]\\npath = %s\\n[core]\\nbare = false\"\n", filepath.ToSlash(target))
	if err := os.WriteFile(filepath.Join(dir, ".git", "config"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}

	// Before validation, the decoded value was copied into the isolated config
	// and Git read this canary include. The malformed value must be rejected
	// before that config is written or any isolated Git command is run.
	if snapshot, err := newGitSnapshot(context.Background(), dir); err == nil {
		canary, readErr := readGitSnapshot(context.Background(), snapshot, "config", "--get", "user.name")
		snapshot.close()
		if readErr == nil && canary == "INCLUDE_CANARY" {
			t.Fatal("malformed repositoryformatversion let Git read the include canary")
		}
		t.Fatal("malformed repositoryformatversion was accepted and isolated config was written")
	}
	w := ProbeDirectory(context.Background(), "device", dir)
	if w.IsGit || w.StatusKnown || w.Clean {
		t.Fatalf("invalid repositoryformatversion claimed usable status: %+v", w)
	}
}

func TestProbeFallsBackFromInvalidOriginToSortedValidRemote(t *testing.T) {
	dir := committedRepo(t)
	fixtureGit(t, dir, "config", "remote.origin.url", filepath.Join(dir, "local-remote"))
	fixtureGit(t, dir, "config", "remote.zeta.url", "https://host/org/valid.git")
	w := ProbeDirectory(context.Background(), "device", dir)
	if w.RepoKey != "git:host/org/valid" || w.LocalOnly || w.RemoteURL != "https://host/org/valid.git" {
		t.Fatalf("valid fallback remote was not selected: %+v", w)
	}
}

func TestScopeWorkspaceRejectsForgedRemoteWhenNotGit(t *testing.T) {
	w := sessions.ScopeWorkspace("device", sessions.RepoWorkspace{
		CWD: "/tmp/plain", RemoteURL: "https://host/org/forged.git", IsGit: false,
		HeadSHA: strings.Repeat("a", 40), StatusKnown: true, Clean: true,
	})
	if w.RemoteURL != "" || !w.LocalOnly || !strings.HasPrefix(w.RepoKey, "local:device:") || w.HeadSHA != "" || w.StatusKnown || w.Clean {
		t.Fatalf("forged non-Git identity survived: %+v", w)
	}
}

func TestScopeWorkspaceInvalidHeadForcesUnknownStatus(t *testing.T) {
	w := sessions.ScopeWorkspace("device", sessions.RepoWorkspace{
		CWD: "/tmp/repo", RemoteURL: "https://host/org/repo.git", IsGit: true,
		HeadSHA: "not-a-commit", StatusKnown: true, Clean: true,
	})
	if w.HeadSHA != "" || w.StatusKnown || w.Clean {
		t.Fatalf("invalid HEAD retained clean status: %+v", w)
	}
}

func TestProbeStatusDoesNotRunConfiguredCleanFilter(t *testing.T) {
	dir := committedRepo(t)
	if err := os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte("tracked.txt filter=sideeffect\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, dir, "add", ".gitattributes")
	fixtureGit(t, dir, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "attributes")
	effect := filepath.Join(dir, "probe-side-effect.txt")
	// Git invokes configured filters through its shell. The command would
	// leave a marker and pass stdin through if ProbeDirectory ran status.
	command := fmt.Sprintf("printf touched >> %s && cat", shellQuote(effect))
	fixtureGit(t, dir, "config", "filter.sideeffect.clean", command)
	fixtureGit(t, dir, "config", "filter.sideeffect.required", "true")
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("changed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	w := ProbeDirectory(context.Background(), "device", dir)
	if w.StatusKnown {
		t.Fatalf("unsafe filter configuration was reported as known: %+v", w)
	}
	if _, err := os.Stat(effect); !os.IsNotExist(err) {
		t.Fatalf("clean filter ran and created %s", effect)
	}
}

func TestProbeStatusTreatsDisabledFSMonitorAsSafe(t *testing.T) {
	for _, value := range []string{"false", "0", "no", "off"} {
		t.Run(value, func(t *testing.T) {
			dir := committedRepo(t)
			fixtureGit(t, dir, "config", "core.fsmonitor", value)
			w := ProbeDirectory(context.Background(), "device", dir)
			if !w.StatusKnown || !w.Clean {
				t.Fatalf("disabled fsmonitor was treated as unknown: %+v", w)
			}
		})
	}
}

func TestProbeStatusDoesNotMisreportBuiltInLineEndingConversion(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, string)
	}{{
		name: "autocrlf",
		setup: func(t *testing.T, dir string) {
			fixtureGit(t, dir, "config", "core.autocrlf", "true")
		},
	}, {
		name: "attributes",
		setup: func(t *testing.T, dir string) {
			if err := os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte("tracked.txt text eol=lf\n"), 0600); err != nil {
				t.Fatal(err)
			}
			fixtureGit(t, dir, "add", ".gitattributes")
			fixtureGit(t, dir, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "attributes")
		},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := committedRepo(t)
			tc.setup(t, dir)
			if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("initial\r\n"), 0600); err != nil {
				t.Fatal(err)
			}
			w := ProbeDirectory(context.Background(), "device", dir)
			if w.StatusKnown {
				t.Fatalf("line ending conversion was misreported as known: %+v", w)
			}
		})
	}
}

func TestProbeInitializedSubmoduleReturnsUnknownWithoutRecursing(t *testing.T) {
	dir := committedRepo(t)
	child := committedRepo(t)
	childHead := fixtureGit(t, child, "rev-parse", "HEAD")
	marker := filepath.Join(dir, "submodule-filter-ran")
	fixtureGit(t, child, "config", "filter.sideeffect.clean", fmt.Sprintf("printf touched >> %s && cat", shellQuote(marker)))
	fixtureGit(t, child, "config", "filter.sideeffect.required", "true")
	if err := os.WriteFile(filepath.Join(child, "tracked.txt"), []byte("changed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	submodule := filepath.Join(dir, "submodule")
	if err := os.Rename(child, submodule); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, dir, "update-index", "--add", "--cacheinfo", "160000,"+childHead+",submodule")
	w := ProbeDirectory(context.Background(), "device", dir)
	if w.StatusKnown || w.Clean {
		t.Fatalf("initialized submodule was reported as known: %+v", w)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("submodule clean filter ran during probe: %v", err)
	}
}

func TestProbeIsolationFailureDoesNotFallbackToRepositoryGit(t *testing.T) {
	dir := committedRepo(t)
	invalidTemp := filepath.Join(t.TempDir(), "missing", "temp")
	for _, key := range []string{"TMP", "TEMP", "TMPDIR"} {
		t.Setenv(key, invalidTemp)
	}
	w := ProbeDirectory(context.Background(), "device", dir)
	if w.IsGit || w.StatusKnown || w.Clean {
		t.Fatalf("failed isolation claimed a repository status: %+v", w)
	}
}

func TestIsolatedGitDirHonorsCancellationBeforeMetadataCopy(t *testing.T) {
	dir := committedRepo(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cleanup, _, _, err := isolatedGitDir(ctx, dir)
	cleanup()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("isolated metadata copy error = %v, want cancellation", err)
	}
}

func TestProbeParsesQuotedRemoteComments(t *testing.T) {
	dir := committedRepo(t)
	configPath := filepath.Join(dir, ".git", "config")
	config, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	config = append(config, []byte("\n[remote \"origin\"]\n\turl = \"https://host/org/quoted.git\" # trailing comment\n")...)
	if err := os.WriteFile(configPath, config, 0600); err != nil {
		t.Fatal(err)
	}
	w := ProbeDirectory(context.Background(), "device", dir)
	if w.RepoKey != "git:host/org/quoted" || w.RemoteURL != "https://host/org/quoted.git" {
		t.Fatalf("quoted remote was not parsed: %+v", w)
	}
}

func TestProbeUsesDiscoveredWorktreeRootForSubdirectories(t *testing.T) {
	dir := committedRepo(t)
	subdir := filepath.Join(dir, "nested")
	if err := os.Mkdir(subdir, 0700); err != nil {
		t.Fatal(err)
	}
	w := ProbeDirectory(context.Background(), "device", subdir)
	if w.WorktreeRoot != dir || !w.StatusKnown || !w.Clean {
		t.Fatalf("subdirectory probe did not use repository root: %+v", w)
	}
}

func TestProbeReportsResolvedCommonDir(t *testing.T) {
	dir := committedRepo(t)
	_, commonDir, _, ok := discoverGit(dir)
	if !ok {
		t.Fatal("fixture is not a Git repository")
	}
	resolved := filepath.Join(t.TempDir(), "canonical", ".git")
	original := evalSymlinks
	t.Cleanup(func() { evalSymlinks = original })
	evalSymlinks = func(path string) (string, error) {
		if filepath.Clean(path) == filepath.Clean(commonDir) {
			return resolved, nil
		}
		return path, nil
	}
	w := ProbeDirectory(context.Background(), "device", dir)
	if w.CommonDir != resolved || w.RepoKey != sessions.LocalRepoKey("device", resolved) {
		t.Fatalf("resolved common directory was not reported: %+v", w)
	}
}

func TestProbePreservesSHA256ObjectFormat(t *testing.T) {
	dir := t.TempDir()
	fixtureGit(t, dir, "init", "--object-format=sha256")
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("initial\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, dir, "add", "tracked.txt")
	fixtureGit(t, dir, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "fixture")
	w := ProbeDirectory(context.Background(), "device", dir)
	if len(w.HeadSHA) != 64 || !w.StatusKnown || !w.Clean {
		t.Fatalf("SHA-256 repository was not probed safely: %+v", w)
	}
}

func TestParseConfigValue(t *testing.T) {
	for raw, want := range map[string]string{
		`"https://host/org/repo.git" # comment`: "https://host/org/repo.git",
		`https://host/org/repo.git ; comment`:   "https://host/org/repo.git",
		`"https://host/org/repo.git?x=1#frag"`:  "https://host/org/repo.git?x=1#frag",
	} {
		if got := parseConfigValue(raw); got != want {
			t.Errorf("parseConfigValue(%q) = %q, want %q", raw, got, want)
		}
	}
}

func shellQuote(path string) string {
	path = filepath.ToSlash(path)
	return "'" + strings.ReplaceAll(path, "'", "'\\''") + "'"
}
