package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"agentrepo/internal/agentcatalog"
	"agentrepo/internal/agents/claude"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/platform/safefs"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/transport/httpapi"
	"agentrepo/internal/transport/hubclient"
)

const attachmentSessionID = "33333333-3333-4333-8333-333333333333"

// attachmentFixture is one Claude session whose main transcript references a
// real local image. The image lives under an explicit allowed root, never under
// the Claude home.
type attachmentFixture struct {
	session    sessions.Session
	home       string
	root       string
	attachment string
}

func newAttachmentFixture(t *testing.T) attachmentFixture {
	t.Helper()
	home := t.TempDir()
	root := t.TempDir()
	cwd := filepath.Join(home, "work")
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	projectDir := filepath.Join(home, "projects", claude.EncodeProjectDir(cwd))
	if err := os.MkdirAll(projectDir, 0o700); err != nil {
		t.Fatal(err)
	}
	attachment := filepath.Join(root, "pixel.png")
	if err := os.WriteFile(attachment, []byte("fake-png-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	main := filepath.Join(projectDir, attachmentSessionID+".jsonl")
	lines := []string{
		attachmentJSON(t, map[string]any{
			"type": "user", "sessionId": attachmentSessionID, "cwd": cwd, "version": "2.1.316",
			"message": map[string]any{
				"role": "user",
				"content": []any{map[string]any{
					"type":   "image",
					"source": map[string]any{"type": "file", "path": attachment},
				}},
			},
		}),
		attachmentJSON(t, map[string]any{
			"type": "assistant", "sessionId": attachmentSessionID, "cwd": cwd, "version": "2.1.316",
			"message": map[string]any{"role": "assistant", "content": "hello"},
		}),
	}
	if err := os.WriteFile(main, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return attachmentFixture{
		session:    sessions.Session{Key: sessions.Key(claude.Agent, attachmentSessionID), ID: attachmentSessionID, Agent: claude.Agent, CWD: cwd, File: main, Home: home},
		home:       home,
		root:       root,
		attachment: attachment,
	}
}

func attachmentJSON(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// attachmentConfig builds a Config whose one validated engine is the engine the
// process would use after Run. Tests skip Run because it starts the server.
func attachmentConfig(t *testing.T, kind Kind, policy *agentstate.AttachmentPolicy) Config {
	t.Helper()
	cfg := Config{Kind: kind, AttachmentPolicy: policy}
	engine, err := cfg.buildRecoveryEngine()
	if err != nil {
		t.Fatal(err)
	}
	cfg.engine = engine
	return cfg
}

func attachmentObjectPath(dataDir, digest string) string {
	return filepath.Join(dataDir, "runner", "checkpoint-objects", digest)
}

func captureAttachmentCheckpoint(t *testing.T, cfg Config, item sessions.Session) (lineage.Checkpoint, string, error) {
	t.Helper()
	if cfg.DataDir == "" {
		cfg.DataDir = t.TempDir()
	}
	evalHome, err := filepath.EvalSymlinks(item.Home)
	if err != nil {
		t.Fatal(err)
	}
	p := runnerProtocol(cfg, fixedSource{items: []sessions.Session{item}}, nil, nil, map[string]sessions.TranscriptAdapter{claude.Agent: claude.Transcript{}})
	r := runner.ProtocolReceipt{
		LineageID: "lineage-attachment",
		Copy:      lineage.Copy{ID: "copy-attachment", NativeKey: item.Key, HomeID: evalHome},
		Claim:     lineage.Claim{Runtime: lineage.Runtime{DeviceID: "dev-attachment"}},
		Run:       lineage.Run{ID: "run-attachment"},
	}
	cp, err := p.Capture(context.Background(), r, "live")
	return cp, cfg.DataDir, err
}

// The default engine keeps the v1 manifest bytes a v1 reader already accepts:
// no attachment fields are added and re-marshalling the read manifest is
// byte-identical.
func TestAttachmentDefaultManifestStaysV1(t *testing.T) {
	cp, dataDir := captureCheckpointIn(t, Config{}, "")
	raw, err := os.ReadFile(attachmentObjectPath(dataDir, cp.Manifest))
	if err != nil {
		t.Fatal(err)
	}
	engine := agentcatalog.Default().StateEngine()
	manifest, err := engine.ReadManifest(raw)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Format != agentstate.ManifestFormat {
		t.Fatalf("format = %q, want v1", manifest.Format)
	}
	if len(manifest.Attachments) != 0 || len(manifest.References) != 0 {
		t.Fatalf("v1 manifest gained a closure: %d/%d", len(manifest.Attachments), len(manifest.References))
	}
	if strings.Contains(string(raw), `"attachments"`) || strings.Contains(string(raw), `"references"`) {
		t.Fatal("v1 manifest bytes gained v2 fields")
	}
	replayed, err := engine.MarshalManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if string(replayed) != string(raw) {
		t.Fatal("v1 manifest bytes are not stable across a read/marshal replay")
	}
}

// The default engine keeps the v1 byte behavior: a structured local reference
// blocks the whole export before anything is uploaded.
func TestAttachmentDefaultEngineBlocksLocalReference(t *testing.T) {
	fixture := newAttachmentFixture(t)
	cfg := attachmentConfig(t, Runner, nil)
	if cfg.engine.AttachmentsEnabled() {
		t.Fatal("nil policy must build the v1 engine")
	}
	_, _, err := captureAttachmentCheckpoint(t, cfg, fixture.session)
	if !errors.Is(err, claude.ErrClaudeDependency) {
		t.Fatalf("capture error = %v, want the default-deny dependency block", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.DataDir, "runner", "checkpoint-objects")); err == nil {
		t.Fatal("a blocked v1 export must not stage checkpoint objects")
	}
}

// With an explicit policy, capture declares every attachment object in the v2
// manifest, publishes exactly the snapshot bytes and never writes the source.
func TestAttachmentCaptureClosureAndSourceUntouched(t *testing.T) {
	fixture := newAttachmentFixture(t)
	sourceBefore, err := os.ReadFile(fixture.attachment)
	if err != nil {
		t.Fatal(err)
	}
	transcriptBefore, err := os.ReadFile(fixture.session.File)
	if err != nil {
		t.Fatal(err)
	}
	beforeInfo, err := os.Stat(fixture.attachment)
	if err != nil {
		t.Fatal(err)
	}
	policy := &agentstate.AttachmentPolicy{AllowedRoots: []string{fixture.root}}
	cfg := attachmentConfig(t, Runner, policy)
	cp, dataDir, err := captureAttachmentCheckpoint(t, cfg, fixture.session)
	if err != nil {
		t.Fatal(err)
	}
	if cp.Recoverability != "partial" {
		t.Fatalf("v2 checkpoint recoverability = %q, want partial: a rich closure is not ready", cp.Recoverability)
	}

	raw, err := os.ReadFile(attachmentObjectPath(dataDir, cp.Manifest))
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := cfg.engine.ReadManifest(raw)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Format != agentstate.ManifestFormatV2 {
		t.Fatalf("format = %q, want v2", manifest.Format)
	}
	if len(manifest.Attachments) != 1 || len(manifest.References) != 1 {
		t.Fatalf("closure = %d attachments / %d references, want 1/1", len(manifest.Attachments), len(manifest.References))
	}
	declared := manifest.Attachments[0]
	if declared.Kind != "image" || declared.MIME != "image/png" || declared.Size != int64(len(sourceBefore)) {
		t.Fatalf("attachment declaration = %+v", declared)
	}
	ref := manifest.References[0]
	if ref.Value != fixture.attachment || ref.Attachment != declared.Path || ref.Pointer == "" {
		t.Fatalf("reference = %+v", ref)
	}
	attachmentFiles := 0
	for _, file := range manifest.Files {
		if file.Kind == agentstate.KindAttachment {
			attachmentFiles++
			if file.Path != declared.Path || file.SHA256 != declared.SHA256 {
				t.Fatalf("attachment file entry = %+v", file)
			}
		}
	}
	if attachmentFiles != 1 {
		t.Fatalf("manifest file closure has %d attachment entries, want 1", attachmentFiles)
	}
	if len(cp.Objects) != len(manifest.Files) {
		t.Fatalf("checkpoint objects = %d, closure = %d", len(cp.Objects), len(manifest.Files))
	}
	for _, digest := range cp.Objects {
		if _, err := os.Stat(attachmentObjectPath(dataDir, digest)); err != nil {
			t.Fatalf("checkpoint object %s is missing: %v", digest, err)
		}
	}

	after, err := os.ReadFile(fixture.attachment)
	if err != nil {
		t.Fatal(err)
	}
	afterInfo, err := os.Stat(fixture.attachment)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(sourceBefore) || !afterInfo.ModTime().Equal(beforeInfo.ModTime()) {
		t.Fatal("capture wrote or changed the source attachment")
	}
	transcriptAfter, err := os.ReadFile(fixture.session.File)
	if err != nil {
		t.Fatal(err)
	}
	if string(transcriptAfter) != string(transcriptBefore) {
		t.Fatal("capture wrote or changed the source transcript")
	}
	entries, err := os.ReadDir(fixture.root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(fixture.attachment) {
		t.Fatalf("capture left files in the allowed root: %v", entries)
	}
}

func TestAttachmentHubEngineIsReadOnlyWithoutSourceRoots(t *testing.T) {
	for _, kind := range []Kind{Hub, Verify} {
		root := t.TempDir()
		cfg := attachmentConfig(t, kind, &agentstate.AttachmentPolicy{AllowedRoots: []string{root}})
		if !cfg.engine.AttachmentsEnabled() || !cfg.engine.AttachmentsReadOnly() {
			t.Fatalf("%s engine = enabled %v readOnly %v", kind, cfg.engine.AttachmentsEnabled(), cfg.engine.AttachmentsReadOnly())
		}
		if snapshot := cfg.engine.AttachmentPolicySnapshot(); len(snapshot.AllowedRoots) != 0 {
			t.Fatalf("%s engine kept a source root: %v", kind, snapshot.AllowedRoots)
		}
		uploaded := false
		// Neither the home nor the transcript file exists. A read-only engine
		// must reject Export before Layout or any source path is read.
		_, err := cfg.engine.Export(context.Background(), sessions.Session{
			Agent: claude.Agent, ID: attachmentSessionID, Home: filepath.Join(t.TempDir(), "missing"), File: filepath.Join(t.TempDir(), "missing.jsonl"),
		}, func(context.Context, string, string) (string, error) {
			uploaded = true
			return "", errors.New("unexpected upload")
		})
		if !errors.Is(err, agentstate.ErrAttachmentReadOnly) {
			t.Fatalf("%s Export error = %v, want ErrAttachmentReadOnly", kind, err)
		}
		if uploaded {
			t.Fatalf("%s read-only engine uploaded a source", kind)
		}
	}
}

func TestAttachmentHubVerifierValidatesFullV2Closure(t *testing.T) {
	fixture := newAttachmentFixture(t)
	runnerCfg := attachmentConfig(t, Runner, &agentstate.AttachmentPolicy{AllowedRoots: []string{fixture.root}})
	cp, dataDir, err := captureAttachmentCheckpoint(t, runnerCfg, fixture.session)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(attachmentObjectPath(dataDir, cp.Manifest))
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := runnerCfg.engine.ReadManifest(raw)
	if err != nil {
		t.Fatal(err)
	}
	copy := lineage.Copy{ID: "copy-verify", NativeKey: manifest.SessionKey}

	// A real Publish uploads the checkpoint objects into the Hub CAS. Mirror
	// that here so the verifier reads the same layout a Hub would.
	if got := writeCAS(t, dataDir, raw); got != cp.Manifest {
		t.Fatalf("manifest digest = %s, want %s", got, cp.Manifest)
	}
	for _, digest := range cp.Objects {
		rawObject, err := os.ReadFile(attachmentObjectPath(dataDir, digest))
		if err != nil {
			t.Fatal(err)
		}
		writeCAS(t, dataDir, rawObject)
	}

	hubCfg := attachmentConfig(t, Hub, &agentstate.AttachmentPolicy{AllowedRoots: []string{fixture.root}})
	verify := protocolCheckpointVerifierWithEngine(dataDir, hubCfg.engine)
	if err := verify(context.Background(), copy, cp); err != nil {
		t.Fatalf("read-only hub verifier rejected a valid v2 closure: %v", err)
	}

	// A v1 engine rejects the v2 manifest explicitly; it never ignores the
	// attachment fields or downgrades the package.
	v1Err := protocolCheckpointVerifier(dataDir)(context.Background(), copy, cp)
	if !errors.Is(v1Err, agentstate.ErrUnsupportedManifestFormat) {
		t.Fatalf("v1 verifier error = %v, want ErrUnsupportedManifestFormat", v1Err)
	}

	// The verifier must cover every declared attachment object, not only the
	// main transcript.
	short := cp
	short.Objects = nil
	for _, digest := range cp.Objects {
		if digest == manifest.Attachments[0].SHA256 {
			continue
		}
		short.Objects = append(short.Objects, digest)
	}
	if err := verify(context.Background(), copy, short); !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("verifier accepted a checkpoint without the attachment object: %v", err)
	}

	// Removing the object bytes fails the full-closure check.
	attachmentObject := casPath(dataDir, manifest.Attachments[0].SHA256)
	if err := os.Remove(attachmentObject); err != nil {
		t.Fatal(err)
	}
	if err := verify(context.Background(), copy, cp); err == nil {
		t.Fatal("verifier accepted a missing attachment object")
	}
}

func TestAttachmentPublishUploadsEveryClosureObject(t *testing.T) {
	fixture := newAttachmentFixture(t)
	cfg := attachmentConfig(t, Runner, &agentstate.AttachmentPolicy{AllowedRoots: []string{fixture.root}})
	cfg.DataDir = t.TempDir()
	evalHome, err := filepath.EvalSymlinks(fixture.session.Home)
	if err != nil {
		t.Fatal(err)
	}
	// A v2 closure may publish only after the authenticated Hub snapshot
	// advertises the capability. This fixture serves that one protocol read;
	// testCheckpointUpload below intercepts the CAS writes.
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/hub/protocol/snapshot" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(lineage.Snapshot{Capabilities: []string{httpapi.CapabilityNativeAttachmentsV2}})
	}))
	defer hub.Close()
	p := runnerProtocol(cfg, fixedSource{items: []sessions.Session{fixture.session}}, &hubclient.ControlClient{HubURL: hub.URL}, nil, map[string]sessions.TranscriptAdapter{claude.Agent: claude.Transcript{}})
	r := runner.ProtocolReceipt{
		LineageID: "lineage-publish",
		Copy:      lineage.Copy{ID: "copy-publish", NativeKey: fixture.session.Key, HomeID: evalHome},
		Claim:     lineage.Claim{Runtime: lineage.Runtime{DeviceID: "dev-publish"}},
		Run:       lineage.Run{ID: "run-publish"},
	}
	cp, err := p.Capture(context.Background(), r, "live")
	if err != nil {
		t.Fatal(err)
	}
	r.Checkpoint = &cp

	previous := testCheckpointUpload
	defer func() { testCheckpointUpload = previous }()
	uploaded := map[string]string{}
	testCheckpointUpload = func(hash, kind string) error {
		uploaded[hash] = kind
		return nil
	}
	if err := p.Publish(context.Background(), "token", r); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(attachmentObjectPath(cfg.DataDir, cp.Manifest))
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := cfg.engine.ReadManifest(raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range manifest.Files {
		if uploaded[file.SHA256] != file.Kind {
			t.Fatalf("object %s kind = %q, want %q (all closure objects must publish)", file.SHA256, uploaded[file.SHA256], file.Kind)
		}
	}
	if uploaded[manifest.Attachments[0].SHA256] != agentstate.KindAttachment {
		t.Fatal("Publish did not upload the attachment object")
	}
	if uploaded[cp.Manifest] != agentstate.KindManifest {
		t.Fatal("Publish did not upload the v2 manifest")
	}
}

// Stage/Plan/Apply keeps the dependency order (attachments before the main
// transcript) and rewrites both the cwd and the declared attachment reference to
// the target.
func TestAttachmentRestoreOrdersDependenciesAndRewritesTarget(t *testing.T) {
	fixture := newAttachmentFixture(t)
	cfg := attachmentConfig(t, Runner, &agentstate.AttachmentPolicy{AllowedRoots: []string{fixture.root}})
	cp, dataDir, err := captureAttachmentCheckpoint(t, cfg, fixture.session)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(attachmentObjectPath(dataDir, cp.Manifest))
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := cfg.engine.ReadManifest(raw)
	if err != nil {
		t.Fatal(err)
	}
	fetch := func(ctx context.Context, digest, dest string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		src, err := os.Open(attachmentObjectPath(dataDir, digest))
		if err != nil {
			return err
		}
		defer src.Close()
		dst, err := os.Create(dest)
		if err != nil {
			return err
		}
		if _, err := io.Copy(dst, src); err != nil {
			_ = dst.Close()
			return err
		}
		return dst.Close()
	}
	staged, err := cfg.engine.Stage(context.Background(), manifest, t.TempDir(), fetch)
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(staged.Root)

	targetHome := t.TempDir()
	targetCWD := t.TempDir()
	target := agentstate.Target{OS: runtime.GOOS, Home: targetHome, CWD: targetCWD, AgentVersion: "2.1.316", AuthReady: true}
	plan, err := cfg.engine.PlanRestore(manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Files) != 2 {
		t.Fatalf("plan files = %d, want attachment + main", len(plan.Files))
	}
	if plan.Files[0].Kind != agentstate.KindAttachment {
		t.Fatalf("first planned file = %q, want the attachment dependency", plan.Files[0].Kind)
	}
	if plan.Files[len(plan.Files)-1].Kind != agentstate.KindTranscript {
		t.Fatalf("last planned file = %q, want the main transcript", plan.Files[len(plan.Files)-1].Kind)
	}
	attachmentPlan := plan.Files[0]
	if !safefs.WithinOrEqual(targetHome, attachmentPlan.Dst) {
		t.Fatalf("attachment destination %s escaped the target home", attachmentPlan.Dst)
	}
	if err := cfg.engine.ApplyRestore(context.Background(), plan); err != nil {
		t.Fatal(err)
	}

	targetAttachment, err := os.ReadFile(attachmentPlan.Dst)
	if err != nil {
		t.Fatal(err)
	}
	sourceAttachment, err := os.ReadFile(fixture.attachment)
	if err != nil {
		t.Fatal(err)
	}
	if string(targetAttachment) != string(sourceAttachment) {
		t.Fatal("restored attachment bytes differ from the declared object")
	}

	mainPlan := plan.Files[len(plan.Files)-1]
	written, err := os.ReadFile(mainPlan.Dst)
	if err != nil {
		t.Fatal(err)
	}
	quotedTarget, _ := json.Marshal(attachmentPlan.Dst)
	quotedSource, _ := json.Marshal(fixture.attachment)
	if !strings.Contains(string(written), string(quotedTarget[1:len(quotedTarget)-1])) {
		t.Fatalf("main transcript does not reference the target attachment %s", attachmentPlan.Dst)
	}
	if strings.Contains(string(written), string(quotedSource[1:len(quotedSource)-1])) {
		t.Fatal("main transcript still references the source attachment path")
	}
	var first map[string]any
	line, _, _ := strings.Cut(string(written), "\n")
	if err := json.Unmarshal([]byte(line), &first); err != nil {
		t.Fatal(err)
	}
	if cwd, _ := first["cwd"].(string); !strings.EqualFold(filepath.Clean(cwd), filepath.Clean(plan.Target.CWD)) {
		t.Fatalf("restored cwd = %q, want %q", cwd, plan.Target.CWD)
	}
}

func TestAttachmentCapabilitiesComeFromTheBuiltEngine(t *testing.T) {
	if got := nativeStateCapabilities(agentcatalog.Default().StateEngine()); len(got) != 0 {
		t.Fatalf("v1 engine advertised %v", got)
	}
	v2, err := agentcatalog.Default().StateEngineWithAttachments(agentstate.AttachmentPolicy{AllowedRoots: []string{t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	got := nativeStateCapabilities(v2)
	if len(got) != 1 || got[0] != httpapi.CapabilityNativeAttachmentsV2 {
		t.Fatalf("v2 capabilities = %v", got)
	}
}

func TestBuildRecoveryEngineValidatesPolicyBeforeUse(t *testing.T) {
	if _, err := (Config{Kind: Runner}).buildRecoveryEngine(); err != nil {
		t.Fatalf("nil policy must keep v1: %v", err)
	}
	if _, err := (Config{Kind: Runner, AttachmentPolicy: &agentstate.AttachmentPolicy{}}).buildRecoveryEngine(); !errors.Is(err, agentstate.ErrAttachmentPolicy) {
		t.Fatalf("policy without roots = %v, want ErrAttachmentPolicy", err)
	}
	if _, err := (Config{Kind: Runner, AttachmentPolicy: &agentstate.AttachmentPolicy{AllowedRoots: []string{"relative"}}}).buildRecoveryEngine(); err == nil {
		t.Fatal("relative root must fail validation")
	}
	if _, err := (Config{Kind: Backup, AttachmentPolicy: &agentstate.AttachmentPolicy{AllowedRoots: []string{t.TempDir()}}}).buildRecoveryEngine(); err == nil {
		t.Fatal("an unsupported mode must not accept an attachment policy")
	}
	// A test-injected engine keeps its semantics even when a policy is present.
	injected := agentcatalog.Default().StateEngine()
	cfg := Config{Kind: Runner, AttachmentPolicy: &agentstate.AttachmentPolicy{}, RunnerConfig: RunnerConfig{stateEngine: injected}}
	got, err := cfg.buildRecoveryEngine()
	if err != nil || got != injected {
		t.Fatalf("test engine override = %v %v", got, err)
	}
}

// Run must reject an invalid policy before it touches a data directory.
func TestRunRejectsInvalidAttachmentPolicyBeforeIO(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "not-created")
	err := Run(context.Background(), Config{
		Kind:             Hub,
		DataDir:          dataDir,
		AttachmentPolicy: &agentstate.AttachmentPolicy{AllowedRoots: []string{"relative"}},
	})
	if err == nil {
		t.Fatal("Run accepted an invalid attachment policy")
	}
	if _, statErr := os.Stat(dataDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("Run touched the data directory before policy validation: %v", statErr)
	}
}
