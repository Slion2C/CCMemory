package app

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/devices"
	"agentrepo/internal/runnerengine"
	"agentrepo/internal/sessions"
	"agentrepo/internal/storage/gitcheckpoint"
)

// All writing Git commands in these tests only prepare isolated fixtures.
func repoGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks", "-C", dir}, args...)...)
	for _, e := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(e), "GIT_") {
			cmd.Env = append(cmd.Env, e)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	body, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("fixture git %s: %v %s", args[0], err, body)
	}
	return strings.TrimSpace(string(body))
}

func repoFixture(t *testing.T, remote string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "demo")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	repoGit(t, dir, "init")
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("initial\n"), 0600); err != nil {
		t.Fatal(err)
	}
	repoGit(t, dir, "add", "tracked.txt")
	repoGit(t, dir, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "fixture")
	if remote != "" {
		repoGit(t, dir, "config", "remote.origin.url", remote)
	}
	return dir
}

type repoHub struct{ addr, cookie string }

func startRepoHub(t *testing.T) repoHub {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	p := start(t, ctx, Config{Kind: Hub, Port: 0, DataDir: t.TempDir(), Assets: testAssets(), HubConfig: HubConfig{AdminPassword: hubPassword}})
	t.Cleanup(func() { cancel(); p.wait(t) })
	return repoHub{p.info.Addr, loginAdmin(t, p.info.Addr)}
}

func (h repoHub) runner(t *testing.T, name, cwd string, interval time.Duration) {
	t.Helper()
	home := t.TempDir()
	writeCodex(t, home, cwd)
	body, _ := json.Marshal(map[string]any{"deviceName": name, "allowedRepos": []string{"*"}, "confirmAllRepos": true})
	code, raw := hubJSON(t, h.addr, http.MethodPost, "/api/hub/devices/pairing-tokens", h.cookie, string(body))
	var pairing devices.PairingToken
	if code != 200 || json.Unmarshal(raw, &pairing) != nil {
		t.Fatalf("pairing %d", code)
	}
	ctx, cancel := context.WithCancel(context.Background())
	missing := filepath.Join(t.TempDir(), "missing.exe")
	p := start(t, ctx, Config{Kind: Runner, DataDir: t.TempDir(), RefreshInterval: interval, AgentConfig: AgentConfig{CodexHome: home, CodexBin: missing, ClaudeBin: missing}, RunnerConfig: RunnerConfig{HubURL: "http://" + h.addr, PairToken: pairing.Token, DeviceName: name}})
	t.Cleanup(func() { cancel(); p.wait(t) })
}

func (h repoHub) waitRepos(t *testing.T, match func([]sessions.RepositorySummary) bool) []sessions.RepositorySummary {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	var out struct {
		Repositories []sessions.RepositorySummary `json:"repositories"`
	}
	for time.Now().Before(deadline) {
		code, raw := hubJSON(t, h.addr, http.MethodGet, "/api/repos", h.cookie, "")
		if code != 200 || json.Unmarshal(raw, &out) != nil {
			t.Fatalf("repos %d %s", code, raw)
		}
		if match(out.Repositories) {
			return out.Repositories
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("repository snapshot did not converge: %+v", out.Repositories)
	return nil
}

func (h repoHub) refresh(t *testing.T) {
	t.Helper()
	code, raw := hubJSON(t, h.addr, http.MethodPost, "/api/refresh", h.cookie, "{}")
	if code != 200 {
		t.Fatalf("refresh %d %s", code, raw)
	}
}

func TestMultiRunnerSameRemoteMergesRepo(t *testing.T) {
	a := repoFixture(t, "https://user:secret@GitHub.com/Org/Demo.git/")
	b := repoFixture(t, "git@github.com:org/demo")
	h := startRepoHub(t)
	h.runner(t, "desk-A", a, time.Hour)
	h.runner(t, "desk-B", b, time.Hour)
	repos := h.waitRepos(t, func(rs []sessions.RepositorySummary) bool { return len(rs) == 1 && len(rs[0].Workspaces) == 2 })
	r := repos[0]
	if r.RepoKey != "git:github.com/org/demo" || r.LocalOnly || r.SessionCount != 2 {
		t.Fatalf("merged repo %+v", r)
	}
	paths := map[string]string{}
	for _, w := range r.Workspaces {
		paths[w.CWD] = w.DeviceName
		if !w.Online || !w.StatusKnown || !w.Clean || len(w.HeadSHA) != 40 || strings.Contains(w.RemoteURL, "@") || strings.Contains(w.RemoteURL, "secret") {
			t.Fatalf("mapping %+v", w)
		}
	}
	if paths[a] != "desk-A" || paths[b] != "desk-B" {
		t.Fatalf("device attribution %v", paths)
	}
	code, raw := hubJSON(t, h.addr, http.MethodGet, "/api/sessions", h.cookie, "")
	var listed struct {
		Sessions     []sessions.Session
		Repositories []sessions.RepositorySummary
	}
	if code != 200 || json.Unmarshal(raw, &listed) != nil || len(listed.Sessions) != 2 || len(listed.Repositories) != 1 || listed.Sessions[0].Key == listed.Sessions[1].Key {
		t.Fatalf("sessions %d %s", code, raw)
	}
	if listed.Sessions[0].ID != listed.Sessions[1].ID {
		t.Fatal("fixture must exercise duplicate native IDs")
	}
}

func TestSameDirNameWithoutSharedRemoteNeverMerges(t *testing.T) {
	for _, kind := range []string{"non-git", "no-remote", "different-remote"} {
		t.Run(kind, func(t *testing.T) {
			var a, b string
			if kind == "non-git" {
				a = t.TempDir()
				b = a
			} else if kind == "no-remote" {
				a = repoFixture(t, "")
				b = a
			} else {
				a = repoFixture(t, "https://host/org/a")
				b = repoFixture(t, "https://host/org/b")
			}
			h := startRepoHub(t)
			h.runner(t, "A", a, time.Hour)
			h.runner(t, "B", b, time.Hour)
			rs := h.waitRepos(t, func(rs []sessions.RepositorySummary) bool { return len(rs) == 2 })
			if rs[0].RepoKey == rs[1].RepoKey {
				t.Fatal("unrelated directories merged")
			}
			for _, r := range rs {
				if kind != "different-remote" && (!r.LocalOnly || !strings.HasPrefix(r.RepoKey, "local:")) {
					t.Fatalf("missing local-only marker %+v", r)
				}
			}
		})
	}
}

func TestLocalOnlyRepoPromotesAfterAddingRemote(t *testing.T) {
	a := repoFixture(t, "")
	b := repoFixture(t, "https://github.com/org/demo.git")
	h := startRepoHub(t)
	h.runner(t, "A", a, time.Hour)
	h.runner(t, "B", b, time.Hour)
	rs := h.waitRepos(t, func(rs []sessions.RepositorySummary) bool { return len(rs) == 2 })
	locals := 0
	for _, r := range rs {
		if r.LocalOnly {
			locals++
		}
	}
	if locals != 1 {
		t.Fatal("expected one local-only entry")
	}
	repoGit(t, a, "config", "remote.origin.url", "git@GitHub.com:Org/Demo.GIT")
	h.refresh(t)
	rs = h.waitRepos(t, func(rs []sessions.RepositorySummary) bool { return len(rs) == 1 && len(rs[0].Workspaces) == 2 })
	if rs[0].LocalOnly || rs[0].SessionCount != 2 {
		t.Fatalf("promotion %+v", rs)
	}
}

func TestRunnerReportsHeadAndCleanState(t *testing.T) {
	dir := repoFixture(t, "https://host/org/demo")
	head := repoGit(t, dir, "rev-parse", "HEAD")
	h := startRepoHub(t)
	h.runner(t, "A", dir, 100*time.Millisecond)
	for _, state := range []string{"clean", "modified", "untracked", "restored"} {
		t.Run(state, func(t *testing.T) {
			if state == "modified" {
				if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("changed"), 0600); err != nil {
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
			if state == "restored" {
				if err := os.Remove(filepath.Join(dir, "new.txt")); err != nil {
					t.Fatal(err)
				}
			}
			clean := state == "clean" || state == "restored"
			if state != "clean" {
				h.refresh(t)
			}
			h.waitRepos(t, func(rs []sessions.RepositorySummary) bool {
				return len(rs) == 1 && len(rs[0].Workspaces) == 1 && rs[0].Workspaces[0].HeadSHA == head && rs[0].Workspaces[0].StatusKnown && rs[0].Workspaces[0].Clean == clean
			})
		})
	}
}

func TestSessionWorkspaceBindingsAreIndependent(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	first := sessions.WorkspaceCheckpoint{Remote: "origin", RemoteURL: "https://example.invalid/Org/First.git", RepoKey: "git:example.invalid/org/first"}
	second := sessions.WorkspaceCheckpoint{Remote: "fork", RemoteURL: "git@example.invalid:me/Second.git", IdentityURL: "https://example.invalid/Org/Second.git", RepoKey: "git:example.invalid/org/second"}
	a, err := runnerengine.CheckpointRepository(ctx, dataDir, "first-session", "B", "", first)
	if err != nil {
		t.Fatal(err)
	}
	b, err := runnerengine.CheckpointRepository(ctx, dataDir, "second-session", "B", "", second)
	if err != nil {
		t.Fatal(err)
	}
	if a == b || gitcheckpoint.RemoteURL(ctx, b, "fork") != second.RemoteURL {
		t.Fatal("sessions shared or lost their repository")
	}
	if _, err := runnerengine.CheckpointRepository(ctx, dataDir, "first-session", "B", b, first); err == nil {
		t.Fatal("accepted a different repository")
	}
	if _, err := runnerengine.CheckpointRepository(ctx, dataDir, "first-session", "B", "relative", first); err == nil {
		t.Fatal("accepted relative path")
	}
	bound, err := runnerengine.CheckpointRepository(ctx, dataDir, "first-session", "B", a, first)
	if err != nil || bound != a {
		t.Fatalf("saved path did not resolve: %q %v", bound, err)
	}
}
