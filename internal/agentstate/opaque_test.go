package agentstate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	command "agentrepo/internal/agents/command"
	"agentrepo/internal/sessions"
)

const opaqueTestSessionID = "9b2e5e6c-4a62-4e27-9d31-8b4d7c1e2a10"

type fakeBaseAdapter struct {
	name          string
	targetRoot    func(home, targetCWD string) (string, error)
	targetRel     func(m Manifest, logical, targetCWD string) (string, error)
	layoutCalls   int
	collectCalls  int
	rewriteCalls  int
	exportCalls   int
	restoreCalls  int
	lastStaged    Staged
	lastTarget    Target
	exportPayload []byte
}

func newFakeBaseAdapter(name string) *fakeBaseAdapter {
	return &fakeBaseAdapter{
		name:          name,
		exportPayload: []byte(`{"info":{"id":"` + opaqueTestSessionID + `"},"messages":[]}`),
	}
}

func (a *fakeBaseAdapter) Name() string { return a.name }

func (a *fakeBaseAdapter) VersionRange() (Version, Version) {
	return Version{1, 0, 0}, Version{2, 0, 0}
}

func (a *fakeBaseAdapter) Layout(session sessions.Session) (Layout, error) {
	a.layoutCalls++
	return Layout{
		Home:       session.Home,
		MainFile:   session.File,
		SessionID:  session.ID,
		ProjectDir: "proj",
	}, nil
}

func (a *fakeBaseAdapter) Collect(layout Layout) ([]SourceFile, []string, error) {
	a.collectCalls++
	info, err := os.Stat(layout.MainFile)
	if err != nil {
		return nil, nil, err
	}
	return []SourceFile{{
		NativePath: layout.MainFile,
		Logical:    "sessions/" + layout.SessionID + ".jsonl",
		Kind:       KindTranscript,
		Size:       info.Size(),
		ModTime:    info.ModTime(),
		SessionID:  layout.SessionID,
	}}, nil, nil
}

func (a *fakeBaseAdapter) MainKind() string { return KindTranscript }

func (a *fakeBaseAdapter) RecordInfo(payload []byte) (RecordInfo, error) {
	var doc struct {
		SessionID string `json:"sessionId"`
		CWD       string `json:"cwd"`
		Version   string `json:"version"`
	}
	if err := json.Unmarshal(payload, &doc); err != nil {
		return RecordInfo{}, err
	}
	return RecordInfo{SessionID: doc.SessionID, CWD: doc.CWD, Version: doc.Version}, nil
}

func (a *fakeBaseAdapter) SourceCWD(scans map[string]Scan, layout Layout, sourceOS string) (string, error) {
	for _, s := range scans {
		for cwd := range s.CWDs {
			return cwd, nil
		}
	}
	return "", errors.New("missing cwd")
}

func (a *fakeBaseAdapter) EncodeData(context.Context, sessions.Session, Layout, []SourceFile) (json.RawMessage, error) {
	return nil, nil
}

func (a *fakeBaseAdapter) ValidateManifest(Manifest) error       { return nil }
func (a *fakeBaseAdapter) ValidateFile(Manifest, File) error     { return nil }
func (a *fakeBaseAdapter) FileKinds() map[string]bool            { return map[string]bool{KindTranscript: true} }
func (a *fakeBaseAdapter) ValidateData(json.RawMessage) error    { return nil }
func (a *fakeBaseAdapter) ValidateTarget(Manifest, Target) error { return nil }

func (a *fakeBaseAdapter) TargetRoot(home, targetCWD string) (string, error) {
	if a.targetRoot != nil {
		return a.targetRoot(home, targetCWD)
	}
	return filepath.Join(home, "sessions"), nil
}

func (a *fakeBaseAdapter) TargetRel(m Manifest, logical, targetCWD string) (string, error) {
	if a.targetRel != nil {
		return a.targetRel(m, logical, targetCWD)
	}
	return logical, nil
}

func (a *fakeBaseAdapter) Transforms(kind string) bool { return kind == KindTranscript }

func (a *fakeBaseAdapter) Rewrite(ctx context.Context, dst io.Writer, src io.Reader, opts RewriteOptions) (RewriteStats, error) {
	a.rewriteCalls++
	data, err := io.ReadAll(src)
	if err != nil {
		return RewriteStats{}, err
	}
	if _, err := dst.Write(data); err != nil {
		return RewriteStats{}, err
	}
	return RewriteStats{Lines: 1, Rewritten: 1}, nil
}

func (a *fakeBaseAdapter) CLI() command.CLI                             { return command.CLI{} }
func (a *fakeBaseAdapter) ResolveHome(explicit string) (string, error)  { return explicit, nil }
func (a *fakeBaseAdapter) ProbeEnv(base []string, home string) []string { return base }
func (a *fakeBaseAdapter) VersionArgs() []string                        { return []string{"--version"} }
func (a *fakeBaseAdapter) AuthArgs() []string                           { return []string{"auth"} }
func (a *fakeBaseAdapter) ParseVersion(text string) (Version, bool) {
	return ParseVersion(text)
}
func (a *fakeBaseAdapter) ParseAuth(string) (AuthStatus, error) {
	return AuthStatus{Ready: true}, nil
}

// fakeOpaqueAdapter wraps fakeBaseAdapter and implements OpaquePackageAdapter.
type fakeOpaqueAdapter struct {
	*fakeBaseAdapter
	overrideAgent     string
	overrideSessionID string
}

var (
	_ Adapter              = (*fakeOpaqueAdapter)(nil)
	_ OpaquePackageAdapter = (*fakeOpaqueAdapter)(nil)
)

func (a *fakeOpaqueAdapter) FileKinds() map[string]bool {
	return map[string]bool{KindOpaque: true}
}

func (a *fakeOpaqueAdapter) TargetRoot(home, targetCWD string) (string, error) {
	if a.targetRoot != nil {
		return a.targetRoot(home, targetCWD)
	}
	return home, nil
}

func (a *fakeOpaqueAdapter) ExportPackage(ctx context.Context, session sessions.Session, upload UploadFunc) (ExportResult, error) {
	a.exportCalls++
	temp, err := os.CreateTemp("", "fake-opaque-*")
	if err != nil {
		return ExportResult{}, err
	}
	tempName := temp.Name()
	defer os.Remove(tempName)
	if _, err := temp.Write(a.exportPayload); err != nil {
		_ = temp.Close()
		return ExportResult{}, err
	}
	if err := temp.Close(); err != nil {
		return ExportResult{}, err
	}
	sum := sha256.Sum256(a.exportPayload)
	wantDigest := hex.EncodeToString(sum[:])
	digest, err := upload(ctx, tempName, KindOpaque)
	if err != nil {
		return ExportResult{}, err
	}
	if digest != wantDigest {
		return ExportResult{}, ErrDigestMismatch
	}

	agentName := session.Agent
	if a.overrideAgent != "" {
		agentName = a.overrideAgent
	}
	sessionID := session.ID
	if a.overrideSessionID != "" {
		sessionID = a.overrideSessionID
	}
	manifest := Manifest{
		Format:          ManifestFormat,
		Agent:           agentName,
		CLIVersion:      "1.2.3",
		NativeSessionID: sessionID,
		SessionKey:      sessions.Key(agentName, sessionID),
		SourceOS:        runtime.GOOS,
		SourceCWD:       session.CWD,
		Files: []File{{
			Path:   "package.json",
			Kind:   KindOpaque,
			SHA256: digest,
		}},
		CreatedAt: time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC),
	}
	manifestJSON, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return ExportResult{}, err
	}
	manifestJSON = append(manifestJSON, '\n')
	mSum := sha256.Sum256(manifestJSON)
	manifestSHA := hex.EncodeToString(mSum[:])
	if err := uploadManifest(ctx, upload, manifestJSON, manifestSHA); err != nil {
		return ExportResult{}, err
	}
	return ExportResult{
		Manifest:       manifest,
		ManifestJSON:   manifestJSON,
		ManifestSHA256: manifestSHA,
	}, nil
}

func (a *fakeOpaqueAdapter) RestorePackage(ctx context.Context, staged Staged, target Target) error {
	a.restoreCalls++
	a.lastStaged = staged
	a.lastTarget = target
	path, ok := staged.Files["package.json"]
	if !ok {
		return errors.New("missing staged package.json")
	}
	got, err := HashFile(path)
	if err != nil {
		return err
	}
	wantSum := sha256.Sum256(a.exportPayload)
	if got != hex.EncodeToString(wantSum[:]) {
		return ErrDigestMismatch
	}
	return nil
}

type fakeCAS struct {
	blobs   map[string][]byte
	uploads []string
}

func newFakeCAS() *fakeCAS {
	return &fakeCAS{blobs: map[string][]byte{}}
}

func (c *fakeCAS) upload(_ context.Context, path, kind string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	c.blobs[digest] = data
	c.uploads = append(c.uploads, kind)
	return digest, nil
}

func (c *fakeCAS) fetch(_ context.Context, digest, dest string) error {
	data, ok := c.blobs[digest]
	if !ok {
		return os.ErrNotExist
	}
	return os.WriteFile(dest, data, 0o600)
}

func TestOpaqueExportDelegatesAndUploadsTwoObjects(t *testing.T) {
	opaque := &fakeOpaqueAdapter{fakeBaseAdapter: newFakeBaseAdapter("fake-opaque")}
	engine := New(opaque)
	cas := newFakeCAS()

	session := sessions.Session{
		ID:    opaqueTestSessionID,
		Agent: "fake-opaque",
		CWD:   t.TempDir(),
	}
	result, err := engine.Export(context.Background(), session, cas.upload)
	if err != nil {
		t.Fatalf("opaque Export failed: %v", err)
	}
	if opaque.exportCalls != 1 {
		t.Fatalf("exportCalls = %d, want 1", opaque.exportCalls)
	}
	if opaque.layoutCalls != 0 || opaque.collectCalls != 0 {
		t.Fatalf("opaque Export touched transcript path: layout=%d collect=%d", opaque.layoutCalls, opaque.collectCalls)
	}
	wantUploads := []string{KindOpaque, KindManifest}
	if !reflect.DeepEqual(cas.uploads, wantUploads) {
		t.Fatalf("uploads = %v, want %v", cas.uploads, wantUploads)
	}
	sum := sha256.Sum256(result.ManifestJSON)
	if result.ManifestSHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("ManifestSHA256 = %q, want %x", result.ManifestSHA256, sum)
	}
	if _, ok := cas.blobs[result.ManifestSHA256]; !ok {
		t.Fatalf("manifest digest %s missing from CAS", result.ManifestSHA256)
	}
	if _, ok := cas.blobs[result.Manifest.Files[0].SHA256]; !ok {
		t.Fatalf("payload digest %s missing from CAS", result.Manifest.Files[0].SHA256)
	}
	if err := engine.ValidateManifest(result.Manifest); err != nil {
		t.Fatalf("exported opaque manifest failed ValidateManifest: %v", err)
	}
	if _, err := engine.ReadManifest(result.ManifestJSON); err != nil {
		t.Fatalf("exported opaque manifest failed ReadManifest: %v", err)
	}

	// ReadOnly attachment policy still blocks opaque Export before delegating.
	readOnlyEngine, err := NewWithAttachmentPolicy(AttachmentPolicy{ReadOnly: true}, opaque)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readOnlyEngine.Export(context.Background(), session, cas.upload); !errors.Is(err, ErrAttachmentReadOnly) {
		t.Fatalf("readOnly Export err = %v, want ErrAttachmentReadOnly", err)
	}
	if opaque.exportCalls != 1 {
		t.Fatalf("readOnly Export still called ExportPackage (%d)", opaque.exportCalls)
	}

	// Returned manifest identity must match the requested session.
	mismatch := &fakeOpaqueAdapter{
		fakeBaseAdapter:   newFakeBaseAdapter("fake-opaque"),
		overrideSessionID: "00000000-0000-4000-8000-000000000000",
	}
	if _, err := New(mismatch).Export(context.Background(), session, cas.upload); !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("session mismatch Export err = %v, want ErrInvalidManifest", err)
	}
}

func TestNonOpaqueFakeAdapterUsesTranscriptPath(t *testing.T) {
	base := newFakeBaseAdapter("fake-transcript")
	engine := New(base)
	cas := newFakeCAS()

	home := t.TempDir()
	cwd := t.TempDir()
	mainFile := filepath.Join(home, opaqueTestSessionID+".jsonl")
	line, err := json.Marshal(map[string]any{
		"sessionId": opaqueTestSessionID,
		"cwd":       cwd,
		"version":   "1.2.3",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mainFile, append(line, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}

	session := sessions.Session{
		ID:    opaqueTestSessionID,
		Agent: "fake-transcript",
		Home:  home,
		File:  mainFile,
		CWD:   cwd,
	}
	result, err := engine.Export(context.Background(), session, cas.upload)
	if err != nil {
		t.Fatalf("transcript Export failed: %v", err)
	}
	if base.layoutCalls != 1 || base.collectCalls != 1 {
		t.Fatalf("expected transcript path calls, got layout=%d collect=%d", base.layoutCalls, base.collectCalls)
	}
	if base.exportCalls != 0 {
		t.Fatalf("unexpected opaque exportCalls = %d", base.exportCalls)
	}
	wantUploads := []string{KindTranscript, KindManifest}
	if !reflect.DeepEqual(cas.uploads, wantUploads) {
		t.Fatalf("uploads = %v, want %v", cas.uploads, wantUploads)
	}
	if err := engine.ValidateManifest(result.Manifest); err != nil {
		t.Fatalf("ValidateManifest failed: %v", err)
	}
}

func TestOpaqueValidateManifest(t *testing.T) {
	opaque := &fakeOpaqueAdapter{fakeBaseAdapter: newFakeBaseAdapter("fake-opaque")}
	transcript := newFakeBaseAdapter("fake-transcript")

	v2Engine, err := NewWithAttachmentPolicy(AttachmentPolicy{
		AllowedRoots: []string{t.TempDir()},
	}, opaque, transcript)
	if err != nil {
		t.Fatal(err)
	}

	validSHA := strings.Repeat("a", 64)
	baseOpaqueManifest := func() Manifest {
		return Manifest{
			Format:          ManifestFormat,
			Agent:           "fake-opaque",
			CLIVersion:      "1.2.3",
			NativeSessionID: opaqueTestSessionID,
			SessionKey:      sessions.Key("fake-opaque", opaqueTestSessionID),
			SourceOS:        runtime.GOOS,
			SourceCWD:       "/repo",
			Files: []File{{
				Path:   "package.json",
				Kind:   KindOpaque,
				SHA256: validSHA,
			}},
			CreatedAt: time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC),
		}
	}

	if err := v2Engine.ValidateManifest(baseOpaqueManifest()); err != nil {
		t.Fatalf("valid opaque manifest rejected: %v", err)
	}

	t.Run("rejects two opaque files", func(t *testing.T) {
		m := baseOpaqueManifest()
		m.Files = append(m.Files, File{Path: "package-2.json", Kind: KindOpaque, SHA256: validSHA})
		if err := v2Engine.ValidateManifest(m); !errors.Is(err, ErrInvalidManifest) {
			t.Fatalf("err = %v, want ErrInvalidManifest", err)
		}
	})

	t.Run("rejects opaque kind from transcript-only adapter", func(t *testing.T) {
		m := baseOpaqueManifest()
		m.Agent = "fake-transcript"
		m.SessionKey = sessions.Key("fake-transcript", opaqueTestSessionID)
		if err := v2Engine.ValidateManifest(m); !errors.Is(err, ErrInvalidManifest) {
			t.Fatalf("err = %v, want ErrInvalidManifest", err)
		}
	})

	t.Run("rejects non-opaque kind from opaque adapter", func(t *testing.T) {
		m := baseOpaqueManifest()
		m.Files[0].Kind = KindTranscript
		if err := v2Engine.ValidateManifest(m); !errors.Is(err, ErrInvalidManifest) {
			t.Fatalf("err = %v, want ErrInvalidManifest", err)
		}
	})

	t.Run("rejects v2 attachment closure in opaque manifest", func(t *testing.T) {
		attachPath := AttachmentNamespace + "/" + opaqueTestSessionID + "/" + validSHA + ".png"
		m := baseOpaqueManifest()
		m.Format = ManifestFormatV2
		m.Files = append(m.Files, File{Path: attachPath, Kind: KindAttachment, SHA256: validSHA})
		m.Attachments = []Attachment{{
			Path:   attachPath,
			Kind:   "image",
			MIME:   "image/png",
			Size:   10,
			SHA256: validSHA,
		}}
		m.References = []AttachmentReference{{
			Transcript: "package.json",
			Record:     0,
			Pointer:    "/content",
			Value:      "/tmp/a.png",
			Attachment: attachPath,
		}}
		if err := v2Engine.ValidateManifest(m); !errors.Is(err, ErrInvalidManifest) {
			t.Fatalf("err = %v, want ErrInvalidManifest", err)
		}
	})

	t.Run("rejects v1 manifest with attachment declarations", func(t *testing.T) {
		m := baseOpaqueManifest()
		m.Attachments = []Attachment{{Path: "attachments/x.png", Kind: "image", MIME: "image/png", Size: 1, SHA256: validSHA}}
		if err := v2Engine.ValidateManifest(m); !errors.Is(err, ErrInvalidManifest) {
			t.Fatalf("err = %v, want ErrInvalidManifest", err)
		}
	})
}

func TestOpaqueStagePlanApplyRoundTrip(t *testing.T) {
	opaque := &fakeOpaqueAdapter{fakeBaseAdapter: newFakeBaseAdapter("fake-opaque")}
	engine := New(opaque)
	cas := newFakeCAS()

	srcCWD := t.TempDir()
	session := sessions.Session{
		ID:    opaqueTestSessionID,
		Agent: "fake-opaque",
		CWD:   srcCWD,
	}
	exported, err := engine.Export(context.Background(), session, cas.upload)
	if err != nil {
		t.Fatalf("Export failed: %v", err)
	}

	staged, err := engine.Stage(context.Background(), exported.Manifest, t.TempDir(), cas.fetch)
	if err != nil {
		t.Fatalf("Stage failed: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(staged.Root) })

	targetHome := t.TempDir()
	targetCWD := t.TempDir()
	subCWD := filepath.Join(targetCWD, "sub")
	if err := os.MkdirAll(subCWD, 0o700); err != nil {
		t.Fatal(err)
	}
	uncleanedCWD := filepath.Join(subCWD, "..")
	resolvedCWD, err := filepath.Abs(uncleanedCWD)
	if err != nil {
		t.Fatal(err)
	}
	resolvedCWD, err = filepath.EvalSymlinks(resolvedCWD)
	if err != nil {
		t.Fatal(err)
	}

	target := Target{
		Home:         targetHome,
		CWD:          uncleanedCWD,
		OS:           runtime.GOOS,
		AgentVersion: "1.2.3",
		AuthReady:    true,
	}
	plan, err := engine.PlanRestore(exported.Manifest, staged, target)
	if err != nil {
		t.Fatalf("PlanRestore failed: %v", err)
	}
	if err := engine.ApplyRestore(context.Background(), plan); err != nil {
		t.Fatalf("ApplyRestore failed: %v", err)
	}
	if opaque.restoreCalls != 1 {
		t.Fatalf("restoreCalls = %d, want 1", opaque.restoreCalls)
	}
	if opaque.lastTarget.Home != targetHome {
		t.Fatalf("RestorePackage Home = %q, want %q", opaque.lastTarget.Home, targetHome)
	}
	if opaque.lastTarget.CWD != resolvedCWD {
		t.Fatalf("RestorePackage CWD = %q, want resolved %q", opaque.lastTarget.CWD, resolvedCWD)
	}
	if !filepath.IsAbs(opaque.lastTarget.Home) || !filepath.IsAbs(opaque.lastTarget.CWD) {
		t.Fatalf("RestorePackage target paths not absolute: Home=%q CWD=%q", opaque.lastTarget.Home, opaque.lastTarget.CWD)
	}
	if opaque.lastStaged.Files["package.json"] != staged.Files["package.json"] {
		t.Fatalf("RestorePackage staged file = %q, want %q", opaque.lastStaged.Files["package.json"], staged.Files["package.json"])
	}
	entries, err := os.ReadDir(targetHome)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("engine wrote entries to targetHome: %v", entries)
	}
}

func TestOpaqueApplyRestoreRefusesTamperedStagedPayload(t *testing.T) {
	opaque := &fakeOpaqueAdapter{fakeBaseAdapter: newFakeBaseAdapter("fake-opaque")}
	engine := New(opaque)
	cas := newFakeCAS()

	session := sessions.Session{
		ID:    opaqueTestSessionID,
		Agent: "fake-opaque",
		CWD:   t.TempDir(),
	}
	exported, err := engine.Export(context.Background(), session, cas.upload)
	if err != nil {
		t.Fatalf("Export failed: %v", err)
	}
	staged, err := engine.Stage(context.Background(), exported.Manifest, t.TempDir(), cas.fetch)
	if err != nil {
		t.Fatalf("Stage failed: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(staged.Root) })

	target := Target{
		Home:         t.TempDir(),
		CWD:          t.TempDir(),
		OS:           runtime.GOOS,
		AgentVersion: "1.2.3",
		AuthReady:    true,
	}
	plan, err := engine.PlanRestore(exported.Manifest, staged, target)
	if err != nil {
		t.Fatalf("PlanRestore failed: %v", err)
	}

	// Corrupt the staged payload after PlanRestore.
	tampered := bytes.Repeat([]byte("X"), len(opaque.exportPayload))
	if err := os.WriteFile(staged.Files["package.json"], tampered, 0o600); err != nil {
		t.Fatal(err)
	}

	err = engine.ApplyRestore(context.Background(), plan)
	if err == nil {
		t.Fatal("ApplyRestore accepted tampered staged payload")
	}
	if !errors.Is(err, ErrPlanChanged) && !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("unexpected error = %v", err)
	}
	if opaque.restoreCalls != 0 {
		t.Fatalf("RestorePackage called %d times on tampered payload, want 0", opaque.restoreCalls)
	}
}

func TestOpaquePlanRestoreAllowsHomeTargetRoot(t *testing.T) {
	opaque := &fakeOpaqueAdapter{fakeBaseAdapter: newFakeBaseAdapter("fake-opaque")}
	opaque.fakeBaseAdapter.targetRoot = func(home, _ string) (string, error) { return home, nil }

	transcript := newFakeBaseAdapter("fake-transcript")
	transcript.targetRoot = func(home, _ string) (string, error) { return home, nil }

	engine := New(opaque, transcript)
	cas := newFakeCAS()

	session := sessions.Session{
		ID:    opaqueTestSessionID,
		Agent: "fake-opaque",
		CWD:   t.TempDir(),
	}
	exported, err := engine.Export(context.Background(), session, cas.upload)
	if err != nil {
		t.Fatalf("Export failed: %v", err)
	}
	staged, err := engine.Stage(context.Background(), exported.Manifest, t.TempDir(), cas.fetch)
	if err != nil {
		t.Fatalf("Stage failed: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(staged.Root) })

	target := Target{
		Home:         t.TempDir(),
		CWD:          t.TempDir(),
		OS:           runtime.GOOS,
		AgentVersion: "1.2.3",
		AuthReady:    true,
	}
	plan, err := engine.PlanRestore(exported.Manifest, staged, target)
	if err != nil {
		t.Fatalf("opaque PlanRestore with TargetRoot==Home failed: %v", err)
	}
	if plan.ProjectDir != target.Home {
		t.Fatalf("plan.ProjectDir = %q, want %q", plan.ProjectDir, target.Home)
	}

	// Transcript adapter returning target.Home must still be rejected.
	tHome := t.TempDir()
	tCWD := t.TempDir()
	tFile := filepath.Join(tHome, opaqueTestSessionID+".jsonl")
	line, _ := json.Marshal(map[string]any{"sessionId": opaqueTestSessionID, "cwd": tCWD, "version": "1.2.3"})
	if err := os.WriteFile(tFile, append(line, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	tExported, err := engine.Export(context.Background(), sessions.Session{
		ID: opaqueTestSessionID, Agent: "fake-transcript", Home: tHome, File: tFile, CWD: tCWD,
	}, cas.upload)
	if err != nil {
		t.Fatalf("transcript Export failed: %v", err)
	}
	tStaged, err := engine.Stage(context.Background(), tExported.Manifest, t.TempDir(), cas.fetch)
	if err != nil {
		t.Fatalf("transcript Stage failed: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tStaged.Root) })
	if _, err := engine.PlanRestore(tExported.Manifest, tStaged, target); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("transcript TargetRoot==Home err = %v, want ErrUnsafePath", err)
	}
}
