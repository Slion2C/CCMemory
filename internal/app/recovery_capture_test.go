package app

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
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/sqlite"
)

// TEST-ONLY evidence. The two helpers below let protocol-flow tests produce a
// checkpoint with the structural "verified" label without a real Agent. They are
// never set in production: Config.resumeProbe and Config.stateEngine stay nil
// there. The label is not native resume evidence and never authorizes recovery;
// TestCaptureVerifiedLabelGrantsNoStoreRecoveryAuthority pins that boundary.

// testVerifier claims a passed native resume for whatever package it is asked
// about. It runs nothing and proves nothing about a real Agent.
type testVerifier struct{}

func (testVerifier) Resume(_ context.Context, req agentstate.ResumeRequest) (agentstate.ResumeResult, error) {
	return agentstate.ResumeResult{Outcome: agentstate.ResumePassed, Detail: "test-only verifier", Binding: req.Binding}, nil
}

// verifiedDeps replaces the adapter's dependency declaration with verified
// entries. It is the only way a fixture reaches verified history.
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

// captureCheckpoint drives the real Capture closure of runnerProtocol.
func captureCheckpoint(t *testing.T, cfg Config) lineage.Checkpoint {
	t.Helper()
	cp, _ := captureCheckpointIn(t, cfg, "")
	return cp
}

// captureCheckpointIn is captureCheckpoint with the session's working directory fixed.
// An empty cwd keeps the fixture's own directory, which is not a Git repository. It
// returns the data directory, so tests can inspect the objects the capture wrote.
func captureCheckpointIn(t *testing.T, cfg Config, cwd string) (lineage.Checkpoint, string) {
	t.Helper()
	item, _ := newCaptureClaude(t)
	if cwd != "" {
		item.CWD = cwd
	}
	cfg.DataDir = t.TempDir()
	evalHome, err := filepath.EvalSymlinks(item.Home)
	if err != nil {
		t.Fatal(err)
	}
	p := runnerProtocol(cfg, fixedSource{items: []sessions.Session{item}}, nil, nil, map[string]sessions.TranscriptAdapter{claude.Agent: claude.Transcript{}})
	r := runner.ProtocolReceipt{
		LineageID: "lineage-capture",
		Copy:      lineage.Copy{ID: "copy-capture", NativeKey: item.Key, HomeID: evalHome},
		Claim:     lineage.Claim{Runtime: lineage.Runtime{DeviceID: "dev-capture"}},
		Run:       lineage.Run{ID: "run-capture"},
	}
	cp, err := p.Capture(context.Background(), r, "live")
	if err != nil {
		t.Fatal(err)
	}
	return cp, cfg.DataDir
}

// Production default: no probe and no injected verdict. The checkpoint must be
// partial, never verified, whatever the adapter declares.
func TestRealCaptureWithoutProbeIsPartial(t *testing.T) {
	cp := captureCheckpoint(t, Config{})
	if cp.Recoverability != "partial" {
		t.Fatalf("recoverability = %q, want partial without a passed native resume", cp.Recoverability)
	}
	if cp.Manifest == "" || cp.NativeCut.Offset == 0 {
		t.Fatalf("checkpoint must carry the manifest and cut it describes: %+v", cp)
	}
}

func TestObservedManualCheckpointSavesNativeFilesInGitRepo(t *testing.T) {
	item, _ := newCaptureClaude(t)
	item.CWD = repoFixture(t, "https://example.invalid/org/repo.git")
	home, err := filepath.EvalSymlinks(item.Home)
	if err != nil {
		t.Fatal(err)
	}
	p := runnerProtocol(Config{DataDir: t.TempDir()}, fixedSource{items: []sessions.Session{item}}, nil, nil, map[string]sessions.TranscriptAdapter{claude.Agent: claude.Transcript{}})
	r := runner.ProtocolReceipt{
		LineageID: "local-lineage", Copy: lineage.Copy{ID: "copy", NativeKey: item.Key, HomeID: home},
		Claim: lineage.Claim{Runtime: lineage.Runtime{DeviceID: "A"}}, WorkspaceCapture: true,
	}
	if _, err := p.Capture(context.Background(), r, "live"); err == nil {
		t.Fatal("automatic workspace capture requires a supervised idle boundary")
	}
	r.ManualCheckpoint = true
	cp, err := p.Capture(context.Background(), r, "live")
	if err != nil {
		t.Fatal(err)
	}
	if cp.Manifest == "" || cp.NativeCut.Offset == 0 || cp.Workspace != nil || cp.Recoverability != "partial" || cp.CaptureMode != "live" {
		t.Fatalf("unexpected native checkpoint: %+v", cp)
	}
	// Repeating a manual save must freeze the same package, not a new manifest
	// solely because its export wall clock changed.
	again, err := p.Capture(context.Background(), r, "live")
	if err != nil {
		t.Fatal(err)
	}
	if again.Manifest != cp.Manifest || again.ID == cp.ID {
		t.Fatalf("new captures need distinct snapshot IDs but stable native content: %s/%s -> %s/%s", cp.ID, cp.Manifest, again.ID, again.Manifest)
	}
	r.Run.ID = "managed"
	if _, err := p.Capture(context.Background(), r, "live"); err == nil {
		t.Fatal("manual managed workspace capture must still require its supervisor")
	}
}

// Protocol-flow check only: with the labelled test fixtures, the same real
// Capture reaches the structural "verified" label, so the mapping is not stuck
// at partial. This label is not native resume evidence and authorizes nothing;
// TestCaptureVerifiedLabelGrantsNoStoreRecoveryAuthority shows the Hub keeps the
// package closed unless accepted evidence exists.
func TestRealCaptureWithTestFixturesReachesVerified(t *testing.T) {
	// verified needs a code binding. The session's working tree is a Git repository, so
	// the capture produces one. Without it the checkpoint would be downgraded.
	cp, _ := captureCheckpointIn(t, Config{RunnerConfig: RunnerConfig{stateEngine: testVerifiedEngine(), resumeProbe: testVerifier{}}}, makeGitRepo(t))
	if cp.Recoverability != "verified" {
		t.Fatalf("recoverability = %q, want verified with injected fixtures and a code binding", cp.Recoverability)
	}
	if cp.Code == nil || cp.Code.CheckpointID != cp.ID {
		t.Fatal("a structurally verified checkpoint must carry its own code binding")
	}
	if !lineage.ValidHash(cp.Manifest) || len(cp.Objects) == 0 {
		t.Fatalf("checkpoint must carry the frozen manifest and objects: %+v", cp)
	}
	if !cp.CoversThrough.Valid() || cp.CaptureMode != "live" ||
		cp.NativeCut.Offset <= 0 || !lineage.ValidHash(cp.NativeCut.Hash) || cp.NativeCut.AdapterVersion == "" {
		t.Fatalf("checkpoint must freeze an exact live native tail: %+v", cp)
	}
}

// A capture can carry the structural "verified" label and a sound code binding,
// and still prove nothing about a native resume. Storing that exact package in a
// real SQL lineage must not advertise recovery: the checked-in default is closed,
// and enabling the resolver changes nothing without a signed acceptance. The
// immutable checkpoint keeps its label, cut and covered head throughout.
func TestCaptureVerifiedLabelGrantsNoStoreRecoveryAuthority(t *testing.T) {
	ctx := context.Background()
	cp, dataDir := captureCheckpointIn(t, Config{RunnerConfig: RunnerConfig{stateEngine: testVerifiedEngine(), resumeProbe: testVerifier{}}}, makeGitRepo(t))
	if cp.Recoverability != "verified" || cp.Code == nil {
		t.Fatalf("fixture must capture a structurally verified package: %q code=%v", cp.Recoverability, cp.Code)
	}
	store, err := sqlite.Open(filepath.Join(dataDir, "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	const lineageID = "lineage-capture-label"
	state := lineage.State{
		ID: lineageID, RepoKey: "git:repo", Agent: claude.Agent, Epoch: 1,
		HistoryHead: cp.CoversThrough,
		Checkpoints: map[string]lineage.Checkpoint{cp.ID: cp},
	}
	if err := store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error { return tx.PutState(state) }); err != nil {
		t.Fatal(err)
	}
	read := func() lineage.State {
		t.Helper()
		var got lineage.State
		if err := store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
			var err error
			got, err = tx.State(lineageID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return got
	}
	assertNoStoreAuthority := func(s lineage.State) {
		t.Helper()
		if s.Recoverable || s.RecoverableCheckpoint != "" {
			t.Fatalf("a capture label advertised recovery: recoverable=%v checkpoint=%q",
				s.Recoverable, s.RecoverableCheckpoint)
		}
		if got := s.Checkpoints[cp.ID]; !lineage.SameCheckpointContent(got, cp) {
			t.Fatalf("resolved read changed the immutable checkpoint:\n got %+v\nwant %+v", got, cp)
		}
		hint, ok := s.Recovery[cp.ID]
		if !ok || hint.EffectiveRecoverability != "partial" ||
			len(hint.EvidenceIDs) != 0 || len(hint.Targets) != 0 {
			t.Fatalf("capture label must resolve to partial without evidence: %+v", hint)
		}
	}

	assertNoStoreAuthority(read())
	store.SetRecoveryVerificationEnabled(true)
	assertNoStoreAuthority(read())
}

func TestTestProbeWithoutVerifiedDependenciesStaysPartial(t *testing.T) {
	cp := captureCheckpoint(t, Config{RunnerConfig: RunnerConfig{resumeProbe: testVerifier{}}})
	if cp.Recoverability != "partial" {
		t.Fatalf("passed resume alone must not verify history, got %q", cp.Recoverability)
	}
}

// installSyntheticVerifier is TEST-ONLY and SYNTHETIC. It lets a checkpoint
// labelled verified pass the Hub's structural verifier, so real-runner protocol
// flows can exercise capture and stop paths. It proves no native resume and grants
// no SQL recovery authority: the store's resolver still requires a signed
// acceptance. Production never installs this, and the previous value is restored
// when the test ends.
func installSyntheticVerifier(t *testing.T) {
	t.Helper()
	prev := testVerifierFactory
	testVerifierFactory = func(dataDir string) lineage.CheckpointVerifier {
		production := protocolCheckpointVerifier(dataDir)
		return func(ctx context.Context, copy lineage.Copy, cp lineage.Checkpoint) error {
			if cp.Recoverability == "verified" {
				return nil // SYNTHETIC: structural acceptance, not native resume proof.
			}
			return production(ctx, copy, cp)
		}
	}
	t.Cleanup(func() { testVerifierFactory = prev })
}
