package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"agentrepo/internal/codecheckpoint"
	"agentrepo/internal/runner"
	"agentrepo/internal/runnerengine"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/gitcheckpoint"
	"agentrepo/internal/transport/hubclient"
)

func TestHubWorkspaceRestoreUsesGitCheckpointWithLegacyRawCode(t *testing.T) {
	ctx := context.Background()
	remote := filepath.Join(t.TempDir(), "remote.git")
	repoGit(t, filepath.Dir(remote), "init", "--bare", remote)
	url := "https://example.invalid/restore/repo.git"
	source := repoFixture(t, url)
	repoGit(t, source, "config", "url."+filepath.ToSlash(remote)+".insteadOf", url)
	repoGit(t, source, "config", "core.autocrlf", "true")
	for name, value := range map[string]string{"tracked.txt": "latest WIP\r\n", ".env": "FIXTURE=git-included\r\n"} {
		if err := os.WriteFile(filepath.Join(source, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	snapshot, err := gitcheckpoint.Capture(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := codecheckpoint.Capture(ctx, codecheckpoint.CaptureRequest{SourceRoot: source, OutputDir: t.TempDir(), CheckpointID: "latest"})
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Tree == legacy.Manifest.TreeSHA {
		t.Fatal("fixture must reproduce differing Git and raw-byte trees")
	}
	cp := lineage.Checkpoint{ID: "latest", Recoverability: "partial", CoversThrough: lineage.EmptyHead(),
		Workspace: &sessions.WorkspaceCheckpoint{Remote: "origin", RemoteURL: url, RepoKey: sessions.NormalizeRemoteURL(url), SourceLineage: "session", Commit: snapshot.Commit, Subdir: "."},
		Code:      &lineage.CodeBinding{TreeSHA: legacy.Manifest.TreeSHA}}
	if err := gitcheckpoint.Publish(ctx, source, "origin", runnerengine.WorkspaceRef("session", cp.ID), snapshot.Commit); err != nil {
		t.Fatal(err)
	}
	target := repoFixture(t, url)
	repoGit(t, target, "config", "url."+filepath.ToSlash(remote)+".insteadOf", url)
	repoGit(t, target, "config", "core.autocrlf", "false")
	// Both workspaces share a history, as a real clone would. Separate fixture
	// init commits can have different timestamps and are unrelated histories.
	repoGit(t, target, "fetch", source, "HEAD")
	repoGit(t, target, "reset", "--hard", "FETCH_HEAD")
	for _, wrongCommit := range []bool{false, true} {
		t.Run(map[bool]string{false: "restores latest Git content", true: "rejects changed remote commit"}[wrongCommit], func(t *testing.T) {
			selected := cp
			w := *cp.Workspace
			selected.Workspace = &w
			if wrongCommit {
				w.Commit = repoGit(t, source, "rev-parse", "HEAD")
			}
			var reported atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var q lineage.Request
				if json.NewDecoder(r.Body).Decode(&q) == nil && q.Action == "workspace.integration" {
					_ = json.NewEncoder(w).Encode(lineage.Result{})
					return
				}
				if q.Action == "worktree.report" {
					reported.Store(true)
				}
				// Stop after the production Git restore, before native restoration.
				http.Error(w, "test reached restored worktree", http.StatusServiceUnavailable)
			}))
			defer server.Close()
			state := lineage.State{ID: "session", HistoryHead: cp.CoversThrough, RecoverableCheckpoint: cp.ID, Checkpoints: map[string]lineage.Checkpoint{cp.ID: selected}}
			data := t.TempDir()
			err := runnerengine.PrepareHubStart(ctx, runnerengine.Options{DataDir: data}, nil, &runner.ProtocolRunner{}, &hubclient.ControlClient{HubURL: server.URL}, "token", state,
				lineage.Run{ID: "run", WorkspacePath: target, Runtime: lineage.Runtime{DeviceID: "B"}}, lineage.Snapshot{}, nil)
			if reported.Load() == wrongCommit {
				t.Fatalf("restored report = %v, wrong commit = %v, error = %v", reported.Load(), wrongCommit, err)
			}
			if wrongCommit {
				if err == nil {
					t.Fatal("changed commit accepted")
				}
				return
			}
			worktree := target
			for name, want := range map[string]string{"tracked.txt": "latest WIP\n", ".env": "FIXTURE=git-included\n"} {
				raw, err := os.ReadFile(filepath.Join(worktree, name))
				if err != nil || string(raw) != want {
					t.Fatalf("restored %s = %q, %v", name, raw, err)
				}
			}
			if got := repoGit(t, worktree, "rev-parse", "HEAD"); got != snapshot.Commit {
				t.Fatal("did not restore selected checkpoint commit")
			}
		})
	}
}
