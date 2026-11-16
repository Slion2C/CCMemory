package handoffadapter_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffadapter"
	"agentrepo/internal/handoffengine"
	"agentrepo/internal/sessions"
)

type fakeSourceNative struct {
	agent     string
	home      string
	probe     handoffadapter.NativeProbe
	probeErr  error
	body      string
	runErr    error
	users     []string
	usersHome string
	seedCalls int
	turn      handoffadapter.SummaryTurn
}

func (f *fakeSourceNative) Agent() string         { return f.agent }
func (f *fakeSourceNative) Home() (string, error) { return f.home, nil }
func (f *fakeSourceNative) Probe(context.Context, handoff.Record) (handoffadapter.NativeProbe, error) {
	return f.probe, f.probeErr
}
func (f *fakeSourceNative) SeedHome(context.Context, string) error {
	f.seedCalls++
	return nil
}
func (f *fakeSourceNative) RunSummaryTurn(_ context.Context, turn handoffadapter.SummaryTurn) (string, error) {
	f.turn = turn
	return f.body, f.runErr
}
func (f *fakeSourceNative) UserMessages(home, _ string) ([]string, error) {
	f.usersHome = home
	return f.users, nil
}

type fakeSharedSourceNative struct {
	fakeSourceNative
	shared bool
}

func (f *fakeSharedSourceNative) SharedNativeStore() bool { return f.shared }

type recordingUploader struct {
	body   string
	digest handoff.SummaryDigest
}

func (r *recordingUploader) UploadHandoffSummary(_ context.Context, token, id string, body []byte) (handoff.SummaryDigest, error) {
	if token != "ard_test" {
		return handoff.SummaryDigest{}, errors.New("unexpected token")
	}
	r.body = string(body)
	sum := sha256.Sum256(body)
	r.digest = handoff.SummaryDigest{SHA256: hex.EncodeToString(sum[:]), Bytes: int64(len(body))}
	return r.digest, nil
}

type sourceFixture struct {
	dataDir   string
	workspace string
	home      string
	sessionID string
	handoffID string
	cutID     string
	engine    *agentstate.Engine
}

func newSourceFixture(t *testing.T) sourceFixture {
	t.Helper()
	dataDir := t.TempDir()
	workspace := t.TempDir()
	home := t.TempDir()
	sessionID := "11111111-1111-1111-1111-111111111111"
	project := claude.EncodeProjectDir(workspace)
	mainPath := filepath.Join(home, "projects", project, sessionID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(mainPath), 0o700); err != nil {
		t.Fatal(err)
	}
	lines := strings.Join([]string{
		`{"type":"user","sessionId":"` + sessionID + `","cwd":"` + jsonEscape(workspace) + `","version":"2.1.316","message":{"role":"user","content":"请实现摘要"}}`,
		`{"type":"assistant","sessionId":"` + sessionID + `","cwd":"` + jsonEscape(workspace) + `","version":"2.1.316","message":{"role":"assistant","content":"已完成"}}`,
		"",
	}, "\n")
	if err := os.WriteFile(mainPath, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}

	handoffID := "ho-source"
	store := handoffadapter.CutStore{DataDir: dataDir}
	cutDir := store.Dir(handoffID, 1)
	if err := os.MkdirAll(filepath.Join(cutDir, "objects"), 0o700); err != nil {
		t.Fatal(err)
	}
	engine := agentstate.New(claude.State{})
	session := sessions.Session{
		Key: sessions.Key(claude.Agent, sessionID), ID: sessionID, Agent: claude.Agent,
		CWD: workspace, File: mainPath, Home: home,
	}
	result, err := engine.Export(context.Background(), session, func(_ context.Context, path, kind string) (string, error) {
		digest, err := agentstate.HashFile(path)
		if err != nil {
			return "", err
		}
		destination := filepath.Join(cutDir, "objects", digest)
		if kind == agentstate.KindManifest {
			destination = filepath.Join(cutDir, "manifest.json")
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
			return "", err
		}
		return digest, os.WriteFile(destination, raw, 0o600)
	})
	if err != nil {
		t.Fatalf("export snapshot: %v", err)
	}
	if err := store.Write(cutDir, handoffadapter.Cut{
		HandoffID: handoffID, CutID: result.ManifestSHA256,
		SourceHead: strings.Repeat("a", 64), SourceAdapter: result.Manifest.CLIVersion,
	}); err != nil {
		t.Fatal(err)
	}
	return sourceFixture{
		dataDir: dataDir, workspace: workspace, home: home,
		sessionID: sessionID, handoffID: handoffID,
		cutID: result.ManifestSHA256, engine: engine,
	}
}

func jsonEscape(value string) string {
	raw, _ := json.Marshal(value)
	return strings.Trim(string(raw), `"`)
}

func sourceTask(fixture sourceFixture) handoffengine.Task {
	return handoffengine.Task{Handoff: handoff.Record{
		ID: fixture.handoffID, Status: handoff.StatusSummarizing, Attempt: 1,
		SourceLineageID: "lin-source", SourceAgent: "claude", SourceDeviceID: "dev-source",
		SourceCWD: fixture.workspace, CutID: fixture.cutID,
		TargetAgent: "codex", TargetDeviceID: "dev-target", TargetCwd: fixture.workspace,
	}}
}

func newSourcePipeline(fixture sourceFixture, native *fakeSourceNative, upload *recordingUploader) *handoffadapter.Source {
	return handoffadapter.NewSource(handoffadapter.SourceConfig{
		DeviceConfig: handoffadapter.DeviceConfig{
			DataDir: fixture.dataDir,
			Display: "Claude",
			Token:   func() (string, bool) { return "ard_test", true },
			Environ: func() []string { return []string{"PATH=/bin"} },
		},
		Engine: fixture.engine,
		Upload: upload,
		Skill:  func() []byte { return []byte("# 摘要技能") },
	}, native)
}

func TestSourceRestoresIsolatedCutAndFinalizesSummary(t *testing.T) {
	fixture := newSourceFixture(t)
	upload := &recordingUploader{}
	native := &fakeSourceNative{
		agent: "claude",
		probe: handoffadapter.NativeProbe{AgentVersion: "2.1.316", AuthReady: true},
		body:  targetBody,
		users: []string{"请实现摘要"},
	}
	pipeline := newSourcePipeline(fixture, native, upload)
	summary, err := pipeline.Summarize(context.Background(), sourceTask(fixture))
	if err != nil {
		t.Fatal(err)
	}
	if summary.SHA256 == "" || summary.Bytes == 0 || summary.SkillVersion == "" {
		t.Fatalf("summary = %+v", summary)
	}
	if upload.body != targetBody {
		t.Fatalf("uploaded body = %q", upload.body)
	}
	if native.seedCalls != 1 {
		t.Fatalf("seed calls = %d", native.seedCalls)
	}
	if native.turn.SessionID != fixture.sessionID || native.turn.CWD != fixture.workspace {
		t.Fatalf("turn = %+v", native.turn)
	}
	if native.turn.Home == "" || native.turn.Home == fixture.home || !strings.Contains(native.turn.Home, "handoff-summary") {
		t.Fatalf("turn did not use isolated home: %q", native.turn.Home)
	}
	if !strings.Contains(string(native.turn.Skill), "摘要技能") {
		t.Fatal("summary skill missing from turn")
	}
}

func TestSourceMapsSummaryFailures(t *testing.T) {
	fixture := newSourceFixture(t)
	tests := []struct {
		name    string
		native  *fakeSourceNative
		max     int64
		wantErr error
	}{
		{
			name: "timeout",
			native: &fakeSourceNative{
				agent: "claude", body: targetBody,
				runErr: &handoffadapter.NativeError{Kind: handoffadapter.NativeTimeout, Err: errors.New("超时")},
			},
			wantErr: handoffengine.ErrSummarizeTimeout,
		},
		{
			name: "empty",
			native: &fakeSourceNative{
				agent: "claude", body: " ",
			},
			wantErr: handoffengine.ErrSummarizeEmpty,
		},
		{
			name: "output limit",
			native: &fakeSourceNative{
				agent: "claude", body: targetBody,
			},
			max:     8,
			wantErr: handoffengine.ErrSummarizeOutputLimit,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.native.users = []string{"请实现摘要"}
			cfg := handoffadapter.SourceConfig{
				DeviceConfig: handoffadapter.DeviceConfig{
					DataDir: fixture.dataDir, Display: "Claude",
					Token:     func() (string, bool) { return "ard_test", true },
					MaxOutput: tt.max,
				},
				Engine: fixture.engine,
				Upload: &recordingUploader{},
			}
			pipeline := handoffadapter.NewSource(cfg, tt.native)
			if _, err := pipeline.Summarize(context.Background(), sourceTask(fixture)); !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestSourceRejectsCutForAnotherAgent(t *testing.T) {
	fixture := newSourceFixture(t)
	native := &fakeSourceNative{
		agent: "codex", body: targetBody, users: []string{"请实现摘要"},
	}
	pipeline := newSourcePipeline(fixture, native, &recordingUploader{})
	_, err := pipeline.Summarize(context.Background(), sourceTask(fixture))
	if err == nil || !strings.Contains(err.Error(), "源切点") {
		t.Fatalf("wrong-agent cut accepted: %v", err)
	}
}

func TestSourceProbeFormatsNativeFacts(t *testing.T) {
	fixture := newSourceFixture(t)
	native := &fakeSourceNative{
		agent: "claude",
		probe: handoffadapter.NativeProbe{AgentVersion: "2.1.316", AuthReady: true},
	}
	pipeline := newSourcePipeline(fixture, native, &recordingUploader{})
	if outcome := pipeline.Probe(context.Background(), sourceTask(fixture)); !outcome.Passed {
		t.Fatalf("probe = %+v", outcome)
	}
	native.probe = handoffadapter.NativeProbe{AgentVersion: ""}
	if outcome := pipeline.Probe(context.Background(), sourceTask(fixture)); outcome.Passed ||
		!strings.Contains(outcome.Message, "未安装") {
		t.Fatalf("missing version probe = %+v", outcome)
	}
}

func TestSourceSharedNativeStoreSkipsCutRestoreAndSeedHome(t *testing.T) {
	fixture := newSourceFixture(t)
	sharedHome := t.TempDir()

	// Remove the staged blob from cutDir/objects: any attempt by Source.Summarize
	// to run restoreSummaryCut would fail immediately.
	cutDir := (handoffadapter.CutStore{DataDir: fixture.dataDir}).Dir(fixture.handoffID, 1)
	if err := os.RemoveAll(filepath.Join(cutDir, "objects")); err != nil {
		t.Fatal(err)
	}

	shared := &fakeSharedSourceNative{
		fakeSourceNative: fakeSourceNative{
			agent: "claude",
			home:  sharedHome,
			probe: handoffadapter.NativeProbe{AgentVersion: "2.1.316", AuthReady: true},
			body:  targetBody,
			users: []string{"请实现摘要"},
		},
		shared: true,
	}
	upload := &recordingUploader{}
	pipeline := handoffadapter.NewSource(handoffadapter.SourceConfig{
		DeviceConfig: handoffadapter.DeviceConfig{
			DataDir: fixture.dataDir,
			Display: "Claude",
			Token:   func() (string, bool) { return "ard_test", true },
			Environ: func() []string { return []string{"PATH=/bin"} },
		},
		Engine: fixture.engine,
		Upload: upload,
		Skill:  func() []byte { return []byte("# 摘要技能") },
	}, shared)

	if _, err := pipeline.Summarize(context.Background(), sourceTask(fixture)); err != nil {
		t.Fatalf("shared-store Summarize failed: %v", err)
	}
	if shared.seedCalls != 0 {
		t.Fatalf("SeedHome called %d times, want 0", shared.seedCalls)
	}
	if shared.turn.Home != sharedHome || shared.usersHome != sharedHome {
		t.Fatalf("homes = (turn=%q, users=%q), want %q", shared.turn.Home, shared.usersHome, sharedHome)
	}

	// When SharedNativeStore returns false, the isolated cut restore path runs
	// and fails because the cut object is missing.
	shared.shared = false
	if _, err := pipeline.Summarize(context.Background(), sourceTask(fixture)); err == nil {
		t.Fatal("expected restoreSummaryCut failure when SharedNativeStore() == false")
	}
}
