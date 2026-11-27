package runnerengine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/agents/codex"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/checkpointengine"
	"agentrepo/internal/codecheckpoint"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/gitcheckpoint"
	"agentrepo/internal/storage/gitmeta"
	"agentrepo/internal/transport/hubclient"
)

// Config aliases Options so the live tests keep their original fixture shape.
type Config = Options

// TEST-ONLY evidence. These helpers let protocol-flow tests reach a verified
// checkpoint without a real Agent. Production leaves State and ResumeProbe nil.
type testVerifier struct{}

func (testVerifier) Resume(_ context.Context, req agentstate.ResumeRequest) (agentstate.ResumeResult, error) {
	return agentstate.ResumeResult{Outcome: agentstate.ResumePassed, Detail: "test-only verifier", Binding: req.Binding}, nil
}

type verifiedDeps struct{ agentstate.Adapter }

func (verifiedDeps) Dependencies(agentstate.Layout, []agentstate.SourceFile) []agentstate.Dependency {
	return []agentstate.Dependency{{Name: "test-fixture", Status: agentstate.DependencyVerified, Reason: "test-only injected verdict"}}
}

func testVerifiedEngine() *agentstate.Engine {
	return agentstate.New(verifiedDeps{claude.State{}}, verifiedDeps{codex.State{}})
}

type fixedSource struct{ items []sessions.Session }

func (f fixedSource) Snapshot(context.Context, string) ([]sessions.Session, []sessions.RepoWorkspace, error) {
	return f.items, nil, nil
}

const captureSessionID = "11111111-1111-4111-8111-111111111111"

// newCaptureClaude writes one minimal Claude transcript under a fresh home.
func newCaptureClaude(t *testing.T) (sessions.Session, string) {
	t.Helper()
	home := t.TempDir()
	cwd := filepath.Join(home, "work")
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	projectDir := filepath.Join(home, "projects", claude.EncodeProjectDir(cwd))
	if err := os.MkdirAll(projectDir, 0o700); err != nil {
		t.Fatal(err)
	}
	main := filepath.Join(projectDir, captureSessionID+".jsonl")
	var lines []string
	for _, role := range []string{"user", "assistant"} {
		raw, _ := json.Marshal(map[string]any{
			"type": role, "sessionId": captureSessionID, "cwd": cwd, "version": "2.1.316",
			"message": map[string]any{"role": role, "content": "hello " + role},
		})
		lines = append(lines, string(raw))
	}
	if err := os.WriteFile(main, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return sessions.Session{Key: sessions.Key(claude.Agent, captureSessionID), ID: captureSessionID, Agent: claude.Agent, CWD: cwd, File: main, Home: home}, home
}

type testWorkspaces struct{}

func (testWorkspaces) Probe(ctx context.Context, deviceID, cwd string) checkpointengine.WorkspaceInfo {
	w := gitmeta.ProbeDirectory(ctx, deviceID, cwd)
	return checkpointengine.WorkspaceInfo{IsGit: w.IsGit, WorktreeRoot: w.WorktreeRoot, RepoKey: w.RepoKey, RemoteURL: w.RemoteURL}
}
func (testWorkspaces) HasRepository(ctx context.Context, cwd string) bool {
	return gitmeta.HasRepository(ctx, cwd)
}
func (testWorkspaces) HasRemote(ctx context.Context, cwd string) bool {
	return gitcheckpoint.HasRemote(ctx, cwd)
}
func (testWorkspaces) Capture(ctx context.Context, cwd string, opts checkpointengine.WorkspaceOptions) (checkpointengine.WorkspaceCapture, error) {
	s, err := gitcheckpoint.CaptureWithOptions(ctx, cwd, gitcheckpoint.CaptureOptions{
		AllowLFS:     opts.AllowLFS,
		MaxBlobBytes: opts.MaxBlobBytes,
		ExcludePaths: opts.ExcludePaths,
	})
	return checkpointengine.WorkspaceCapture{Commit: s.Commit, Bytes: s.Bytes, Included: s.Included, Excluded: s.Excluded, LFSUsed: s.LFSUsed}, err
}
func (testWorkspaces) PushRemote(ctx context.Context, cwd string) (string, error) {
	return gitcheckpoint.PushRemote(ctx, cwd)
}
func (testWorkspaces) RemoteURL(ctx context.Context, cwd, name string) string {
	return gitcheckpoint.RemoteURL(ctx, cwd, name)
}
func (testWorkspaces) Pin(ctx context.Context, cwd, manifest, commit string) error {
	return gitcheckpoint.Pin(ctx, cwd, manifest, commit)
}

type testBundles struct{}

func (testBundles) Capture(ctx context.Context, req codecheckpoint.CaptureRequest) (codecheckpoint.Package, error) {
	return codecheckpoint.Capture(ctx, req)
}

type testCheckpoints struct{ engine *checkpointengine.Engine }

func (c testCheckpoints) Capture(ctx context.Context, r runner.ProtocolReceipt, mode string, legacy bool, gate Quiescence) (lineage.Checkpoint, error) {
	return c.engine.Capture(ctx, checkpointengine.CaptureRequest{Receipt: r, Mode: mode, Legacy: legacy, Quiescence: gate})
}
func (c testCheckpoints) Publish(ctx context.Context, token string, r runner.ProtocolReceipt) error {
	return c.engine.Publish(ctx, token, r)
}

// runnerProtocol is the test-side protocol runner with a real checkpoint engine
// wired through the same ports app uses.
func runnerProtocol(cfg Config, source runner.WorkspaceSource, transport *hubclient.ControlClient, x *runner.Executor, adapters map[string]sessions.TranscriptAdapter) *runner.ProtocolRunner {
	cp := checkpointengine.New(checkpointengine.Options{
		DataDir: cfg.DataDir, State: cfg.State, Source: source, Adapters: adapters,
		Workspaces: testWorkspaces{}, Bundles: testBundles{}, ResumeProbe: cfg.ResumeProbe,
		Transport: transport, WorkspaceRef: WorkspaceRef, PublishWorkspace: gitcheckpoint.Publish,
	})
	cfg.Checkpoints = testCheckpoints{engine: cp}
	return NewProtocolRunner(cfg, source, transport, x, adapters)
}
