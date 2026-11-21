package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"agentrepo/internal/agentcatalog"
	"agentrepo/internal/agents/claude"
	"agentrepo/internal/agents/codex"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

// Every value below is synthetic. The fixture uses a real temporary CAS and a
// real Git worktree captured by codecheckpoint. No Agent CLI, model, credential,
// device key, network call or reproduction of a private session is involved.

const (
	recoveryTestSessionID  = "b3d6a1f2-6f2e-4c7a-9d1b-5f0e8c2a4b61"
	recoveryTestCWD        = "/srv/recovery-project"
	recoveryTestCheckpoint = "ckpt-recovery-text-only"
)

// recoveryTranscriptLine builds one synthetic Claude transcript record.
func recoveryTranscriptLine(t *testing.T, role string, content any) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"type":      role,
		"sessionId": recoveryTestSessionID,
		"cwd":       recoveryTestCWD,
		"version":   "2.1.316",
		"message":   map[string]any{"role": role, "content": content},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// recoveryTextTranscript is a plain two-turn conversation. The assistant text
// contains path-looking prose, which the scope must not inspect or reject.
func recoveryTextTranscript(t *testing.T) string {
	t.Helper()
	return strings.Join([]string{
		recoveryTranscriptLine(t, "user", "hello from the text-only fixture"),
		recoveryTranscriptLine(t, "assistant", `paths like E:\图片\a.png and /home/用户/a.png are only prose`),
	}, "\n") + "\n"
}

// recoveryContentTranscript puts content in an assistant message.
func recoveryContentTranscript(t *testing.T, content any) string {
	t.Helper()
	return strings.Join([]string{
		recoveryTranscriptLine(t, "user", "before"),
		recoveryTranscriptLine(t, "assistant", content),
	}, "\n") + "\n"
}

type recoveryPackageFixture struct {
	dataDir     string
	state       lineage.State
	copy        lineage.Copy
	cp          lineage.Checkpoint
	manifest    agentstate.Manifest
	manifestRaw []byte
	mainSHA     string
	sourcePath  string
	source      []byte
}

var (
	recoverySharedOnce     sync.Once
	recoverySharedCode     lineage.CodeBinding
	recoverySharedManifest []byte
	recoverySharedBundle   []byte
)

// recoverySharedCodePackage captures one real Git worktree and reuses its
// immutable manifest and bundle bytes. Every fixture publishes those bytes into
// its own temporary CAS under the same digests, so the code evidence is real
// Git evidence without paying for a new repository per case.
func recoverySharedCodePackage(t *testing.T) lineage.CodeBinding {
	t.Helper()
	recoverySharedOnce.Do(func() {
		dir := t.TempDir()
		binding, _ := captureRealPackage(t, dir, recoveryTestCheckpoint)
		manifestRaw, err := os.ReadFile(casPath(dir, binding.ManifestSHA256))
		if err != nil {
			t.Fatal(err)
		}
		bundleRaw, err := os.ReadFile(casPath(dir, binding.BundleSHA256))
		if err != nil {
			t.Fatal(err)
		}
		recoverySharedManifest, recoverySharedBundle = manifestRaw, bundleRaw
		recoverySharedCode = *binding
	})
	return recoverySharedCode
}

// newRecoveryPackageFixture writes transcript to a real file, publishes that
// file and a real Git code package into the temporary CAS, and builds the
// manifest and checkpoint the Hub would store.
func newRecoveryPackageFixture(t *testing.T, transcript string) *recoveryPackageFixture {
	t.Helper()
	dataDir := t.TempDir()
	sourcePath := filepath.Join(t.TempDir(), recoveryTestSessionID+".jsonl")
	if err := os.WriteFile(sourcePath, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}
	mainSHA, _ := putFileCAS(t, dataDir, sourcePath)

	projectDir := claude.EncodeProjectDir(recoveryTestCWD)
	m := agentstate.Manifest{
		Format:           agentstate.ManifestFormat,
		Agent:            claude.Agent,
		CLIVersion:       "2.1.316",
		NativeSessionID:  recoveryTestSessionID,
		SessionKey:       sessions.Key(claude.Agent, recoveryTestSessionID),
		SourceOS:         "linux",
		SourceCWD:        recoveryTestCWD,
		SourceProjectDir: projectDir,
		Files: []agentstate.File{{
			Path:   "projects/" + projectDir + "/" + recoveryTestSessionID + ".jsonl",
			Kind:   agentstate.KindTranscript,
			SHA256: mainSHA,
		}},
		CreatedAt: time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC),
	}
	rawManifest, err := agentcatalog.Default().StateEngine().MarshalManifest(m)
	if err != nil {
		t.Fatal(err)
	}
	manifestSHA := writeCAS(t, dataDir, rawManifest)

	tr, err := lineage.ReadTranscript(context.Background(), strings.NewReader(transcript), claude.Transcript{})
	if err != nil {
		t.Fatalf("fixture transcript does not parse: %v", err)
	}
	if !tr.Complete || len(tr.Heads) < 2 {
		t.Fatalf("fixture transcript is incomplete: complete=%v heads=%d", tr.Complete, len(tr.Heads))
	}
	code := recoverySharedCodePackage(t)
	if got := writeCAS(t, dataDir, recoverySharedManifest); got != code.ManifestSHA256 {
		t.Fatalf("shared code manifest digest changed: got %s want %s", got, code.ManifestSHA256)
	}
	if got := writeCAS(t, dataDir, recoverySharedBundle); got != code.BundleSHA256 {
		t.Fatalf("shared code bundle digest changed: got %s want %s", got, code.BundleSHA256)
	}

	cp := lineage.Checkpoint{
		ID:             recoveryTestCheckpoint,
		NativeCut:      tr.Cut,
		CoversThrough:  tr.Heads[len(tr.Heads)-1],
		Manifest:       manifestSHA,
		Objects:        []string{mainSHA},
		Recoverability: "partial",
		CaptureMode:    "live",
		Code:           &code,
		Claim:          lineage.Claim{CopyID: "copy-recovery"},
	}
	c := lineage.Copy{ID: "copy-recovery", NativeKey: m.SessionKey}
	state := lineage.State{
		ID:          "lineage-recovery",
		RepoKey:     "git:host/org/recovery",
		Agent:       claude.Agent,
		HistoryHead: cp.CoversThrough,
		Checkpoints: map[string]lineage.Checkpoint{cp.ID: cp},
	}
	return &recoveryPackageFixture{
		dataDir: dataDir, state: state, copy: c, cp: cp,
		manifest: m, manifestRaw: rawManifest, mainSHA: mainSHA,
		sourcePath: sourcePath, source: []byte(transcript),
	}
}

// TestTextOnlyRecoveryPackageReturnsServerDerivedFacts accepts the narrow
// fixture and checks every reported fact against the server-side package.
func TestTextOnlyRecoveryPackageReturnsServerDerivedFacts(t *testing.T) {
	f := newRecoveryPackageFixture(t, recoveryTextTranscript(t))
	beforeCAS := casSnapshot(t, f.dataDir)

	pkg, err := recoveryPackageVerifier(f.dataDir, agentcatalog.Default())(context.Background(), f.state, f.copy, f.cp)
	if err != nil {
		t.Fatalf("valid text-only package rejected: %v", err)
	}
	want := lineage.RecoveryPackage{
		OriginalSessionID:    recoveryTestSessionID,
		Agent:                claude.Agent,
		SourceAdapterVersion: f.cp.NativeCut.AdapterVersion,
		SessionScope:         RecoverySessionScopeTextOnly,
	}
	if pkg != want {
		t.Fatalf("package = %+v, want %+v", pkg, want)
	}
	if pkg.SourceAdapterVersion == f.manifest.CLIVersion {
		t.Fatal("adapter version was derived from the CLI version")
	}
	if after, err := os.ReadFile(f.sourcePath); err != nil || !bytes.Equal(after, f.source) {
		t.Fatalf("source transcript changed: err=%v", err)
	}
	if after := casSnapshot(t, f.dataDir); !reflect.DeepEqual(after, beforeCAS) {
		t.Fatal("verification wrote to the CAS")
	}
}

const recoveryCodexPath = "sessions/2026/11/06/rollout-2026-11-06T00-00-00-" + recoveryTestSessionID + ".jsonl"

// recoveryCodexAgentData is a one-node Codex dependency package. The node
// declares a turn_context cwd that differs from the session cwd, so the rewrite
// gate needs the expected data, not the package envelope.
func recoveryCodexAgentData() string {
	return `{"format":"codex-history/1","main":"` + recoveryCodexPath + `","nodes":[{"path":"` + recoveryCodexPath +
		`","rolloutId":"` + recoveryTestSessionID + `","sessionId":"` + recoveryTestSessionID +
		`","cwd":"/srv/codex","recordedCwds":["/srv/codex/sub"],"version":"0.166.0"}]}`
}

func recoveryCodexTranscript() string {
	meta := `{"timestamp":"2026-11-06T00:00:00Z","type":"session_meta","payload":{"id":"` + recoveryTestSessionID +
		`","cwd":"/srv/codex","cli_version":"0.166.0","originator":"codex_cli_rs","source":"cli"}}`
	turn := `{"timestamp":"2026-11-06T00:00:01Z","type":"turn_context","payload":{"cwd":"/srv/codex/sub"}}`
	message := `{"timestamp":"2026-11-06T00:00:02Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"hello /srv/codex/a.txt"}]}}`
	return strings.Join([]string{meta, turn, message}, "\n") + "\n"
}

// A single-file Codex text-only package is accepted when the rewrite gates
// receive the main node's expected cwds. This is the adapter-owned expected
// data path, not a general profile-completeness claim.
func TestTextOnlyRecoveryPackageAcceptsCodexMainTranscript(t *testing.T) {
	transcript := recoveryCodexTranscript()
	dataDir := t.TempDir()
	sourcePath := filepath.Join(t.TempDir(), recoveryTestSessionID+".jsonl")
	if err := os.WriteFile(sourcePath, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}
	mainSHA, _ := putFileCAS(t, dataDir, sourcePath)
	m := agentstate.Manifest{
		Format:          agentstate.ManifestFormat,
		Agent:           codex.CodexAgent,
		CLIVersion:      "0.166.0",
		NativeSessionID: recoveryTestSessionID,
		SessionKey:      sessions.Key(codex.CodexAgent, recoveryTestSessionID),
		SourceOS:        "linux",
		SourceCWD:       "/srv/codex",
		AgentData:       json.RawMessage(recoveryCodexAgentData()),
		Files: []agentstate.File{{
			Path: recoveryCodexPath, Kind: agentstate.KindTranscript, SHA256: mainSHA,
		}},
		CreatedAt: time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC),
	}
	rawManifest, err := agentcatalog.Default().StateEngine().MarshalManifest(m)
	if err != nil {
		t.Fatal(err)
	}
	manifestSHA := writeCAS(t, dataDir, rawManifest)
	tr, err := lineage.ReadTranscript(context.Background(), strings.NewReader(transcript), codex.Transcript{})
	if err != nil {
		t.Fatalf("codex transcript does not parse: %v", err)
	}
	if !tr.Complete || len(tr.Heads) < 2 {
		t.Fatalf("codex transcript is incomplete: complete=%v heads=%d", tr.Complete, len(tr.Heads))
	}
	code := recoverySharedCodePackage(t)
	if got := writeCAS(t, dataDir, recoverySharedManifest); got != code.ManifestSHA256 {
		t.Fatalf("shared code manifest digest changed: got %s want %s", got, code.ManifestSHA256)
	}
	if got := writeCAS(t, dataDir, recoverySharedBundle); got != code.BundleSHA256 {
		t.Fatalf("shared code bundle digest changed: got %s want %s", got, code.BundleSHA256)
	}
	cp := lineage.Checkpoint{
		ID:             recoveryTestCheckpoint,
		NativeCut:      tr.Cut,
		CoversThrough:  tr.Heads[len(tr.Heads)-1],
		Manifest:       manifestSHA,
		Objects:        []string{mainSHA},
		Recoverability: "partial",
		CaptureMode:    "live",
		Code:           &code,
	}
	c := lineage.Copy{ID: "copy-recovery", NativeKey: m.SessionKey}
	state := lineage.State{
		ID: "lineage-recovery", RepoKey: "git:host/org/recovery", Agent: codex.CodexAgent,
		HistoryHead: cp.CoversThrough, Checkpoints: map[string]lineage.Checkpoint{cp.ID: cp},
	}
	pkg, err := recoveryPackageVerifier(dataDir, agentcatalog.Default())(context.Background(), state, c, cp)
	if err != nil {
		t.Fatalf("valid Codex text-only package rejected: %v", err)
	}
	if pkg.OriginalSessionID != recoveryTestSessionID || pkg.Agent != codex.CodexAgent ||
		pkg.SourceAdapterVersion != cp.NativeCut.AdapterVersion || pkg.SessionScope != RecoverySessionScopeTextOnly {
		t.Fatalf("Codex package facts = %+v", pkg)
	}
}

// The callback has no request argument. Lineage, copy, runtime and checkpoint
// claim identifiers cannot change the reported native identity or adapter.
func TestTextOnlyRecoveryPackageFactsAreNotClientControlled(t *testing.T) {
	f := newRecoveryPackageFixture(t, recoveryTextTranscript(t))
	c := f.copy
	c.ID, c.DeviceID, c.HomeID, c.LineageID = "attacker-copy", "attacker-device", "attacker-home", "attacker-lineage"
	state := f.state
	state.ID, state.RepoKey = "attacker-lineage", "git:attacker/repo"
	state.Recoverable = true
	state.RecoverableCheckpoint = f.cp.ID
	state.Checkpoints = map[string]lineage.Checkpoint{f.cp.ID: f.cp}

	pkg, err := recoveryPackageVerifier(f.dataDir, agentcatalog.Default())(context.Background(), state, c, f.cp)
	if err != nil {
		t.Fatalf("valid package rejected after unrelated claim changes: %v", err)
	}
	if pkg.OriginalSessionID != f.manifest.NativeSessionID || pkg.Agent != f.manifest.Agent ||
		pkg.SourceAdapterVersion != f.cp.NativeCut.AdapterVersion || pkg.SessionScope != RecoverySessionScopeTextOnly {
		t.Fatalf("package facts followed request-controlled fields: %+v", pkg)
	}
}

func TestTextOnlyRecoveryPackageRejectsMissingCodeEvidence(t *testing.T) {
	f := newRecoveryPackageFixture(t, recoveryTextTranscript(t))
	cp := f.cp
	cp.Code = nil
	_, err := recoveryPackageVerifier(f.dataDir, agentcatalog.Default())(context.Background(), f.state, f.copy, cp)
	if !errors.Is(err, lineage.ErrUnsupported) {
		t.Fatalf("missing code evidence: %v, want ErrUnsupported", err)
	}
}

func TestTextOnlyRecoveryPackageRejectsTamperedNativeObject(t *testing.T) {
	f := newRecoveryPackageFixture(t, recoveryTextTranscript(t))
	flipCASByte(t, f.dataDir, f.mainSHA, 0, 'X')
	_, err := recoveryPackageVerifier(f.dataDir, agentcatalog.Default())(context.Background(), f.state, f.copy, f.cp)
	if err == nil {
		t.Fatal("tampered native object was accepted")
	}
}

func TestTextOnlyRecoveryPackageRejectsNativeIdentityMismatch(t *testing.T) {
	f := newRecoveryPackageFixture(t, recoveryTextTranscript(t))
	copy := f.copy
	copy.NativeKey = sessions.Key(claude.Agent, "00000000-0000-4000-8000-000000000000")
	_, err := recoveryPackageVerifier(f.dataDir, agentcatalog.Default())(context.Background(), f.state, copy, f.cp)
	if !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("native identity mismatch: %v, want ErrConflict", err)
	}
}

// Every extra file kind is outside the one-main-file scope: companion,
// subagent transcript, subagent metadata and tool result.
func TestTextOnlyRecoveryPackageRejectsEveryCompanionKind(t *testing.T) {
	projectDir := claude.EncodeProjectDir(recoveryTestCWD)
	for _, kind := range []string{
		agentstate.KindCompanion,
		agentstate.KindSubagentTranscript,
		agentstate.KindSubagentMeta,
		agentstate.KindToolResult,
	} {
		t.Run(kind, func(t *testing.T) {
			f := newRecoveryPackageFixture(t, recoveryTextTranscript(t))
			companionSHA := writeCAS(t, f.dataDir, []byte(`{"type":"meta"}`+"\n"))
			m := f.manifest
			m.Files = append(m.Files, agentstate.File{
				Path:   "projects/" + projectDir + "/" + recoveryTestSessionID + "/" + kind + ".json",
				Kind:   kind,
				SHA256: companionSHA,
			})
			raw, err := agentcatalog.Default().StateEngine().MarshalManifest(m)
			if err != nil {
				t.Fatal(err)
			}
			cp := f.cp
			cp.Manifest = writeCAS(t, f.dataDir, raw)
			cp.Objects = append(append([]string(nil), f.cp.Objects...), companionSHA)
			_, err = recoveryPackageVerifier(f.dataDir, agentcatalog.Default())(context.Background(), f.state, f.copy, cp)
			if !errors.Is(err, lineage.ErrUnsupported) {
				t.Fatalf("%s: %v, want ErrUnsupported", kind, err)
			}
		})
	}
}

func TestTextOnlyRecoveryPackageRejectsUnknownManifestFormat(t *testing.T) {
	f := newRecoveryPackageFixture(t, recoveryTextTranscript(t))
	bad := bytes.Replace(f.manifestRaw, []byte(agentstate.ManifestFormat), []byte("agentrepo.native-state/0"), 1)
	if bytes.Equal(bad, f.manifestRaw) {
		t.Fatal("test did not replace the manifest format")
	}
	cp := f.cp
	cp.Manifest = writeCAS(t, f.dataDir, bad)
	_, err := recoveryPackageVerifier(f.dataDir, agentcatalog.Default())(context.Background(), f.state, f.copy, cp)
	if !errors.Is(err, lineage.ErrUnsupported) {
		t.Fatalf("unknown manifest format: %v, want ErrUnsupported", err)
	}
}

// The text-only scope stays on manifest v1. A v2 attachment-closure manifest
// must not reach any proof path, even when the engine factory can construct a
// v2 engine elsewhere.
func TestTextOnlyRecoveryScopeStaysOnManifestV1(t *testing.T) {
	engine := agentcatalog.Default().StateEngine()
	_, err := textOnlyAdapter(engine, agentstate.Manifest{
		Format: agentstate.ManifestFormatV2,
		Agent:  claude.Agent,
		Files:  []agentstate.File{{Path: "projects/x/s.jsonl", Kind: agentstate.KindTranscript}},
	})
	if !errors.Is(err, lineage.ErrUnsupported) {
		t.Fatalf("v2 manifest: %v, want ErrUnsupported", err)
	}
}

// The scope refuses every structured content shape, including a remote http
// source. Ordinary text that merely names a path is allowed.
func TestTextOnlyRecoveryPackageRejectsTypedContent(t *testing.T) {
	blocked := map[string]any{
		"tool use": []any{map[string]any{
			"type": "tool_use", "id": "tool-1", "name": "Read", "input": map[string]any{"file_path": "/private/a"},
		}},
		"tool result": []any{map[string]any{
			"type": "tool_result", "tool_use_id": "tool-1", "content": "ok",
		}},
		"attachment type": []any{map[string]any{
			"type": "attachment", "path": "/private/a",
		}},
		"local image": []any{map[string]any{
			"type": "local_image", "path": "/private/a.png",
		}},
		"file image": []any{map[string]any{
			"type": "image", "source": map[string]any{"type": "file", "path": "/private/a.png"},
		}},
		"remote image": []any{map[string]any{
			"type": "image", "source": map[string]any{"type": "url", "url": "https://example.com/a.png"},
		}},
		"input image remote": []any{map[string]any{
			"type": "input_image", "image_url": "https://example.com/a.png",
		}},
		"audio": []any{map[string]any{
			"type": "audio", "source": map[string]any{"type": "base64", "data": "UklGRg=="},
		}},
		"document": []any{map[string]any{
			"type": "document", "source": map[string]any{"type": "text", "data": "x"},
		}},
	}
	for name, content := range blocked {
		t.Run(name, func(t *testing.T) {
			f := newRecoveryPackageFixture(t, recoveryContentTranscript(t, content))
			_, err := recoveryPackageVerifier(f.dataDir, agentcatalog.Default())(context.Background(), f.state, f.copy, f.cp)
			if !errors.Is(err, lineage.ErrUnsupported) {
				t.Fatalf("%s: %v, want ErrUnsupported", name, err)
			}
		})
	}

	t.Run("prose path allowed", func(t *testing.T) {
		content := []any{map[string]any{"type": "text", "text": `open E:\图片\a.png and /home/用户/a.png`}}
		f := newRecoveryPackageFixture(t, recoveryContentTranscript(t, content))
		if _, err := recoveryPackageVerifier(f.dataDir, agentcatalog.Default())(context.Background(), f.state, f.copy, f.cp); err != nil {
			t.Fatalf("prose path was blocked: %v", err)
		}
	})
}

// A bare stored "verified" label is not proof. The normal checkpoint path keeps
// refusing it, while the partial view the recovery callback uses is accepted.
func TestProductionCheckpointVerifierStillRejectsBareVerifiedClaim(t *testing.T) {
	f := newRecoveryPackageFixture(t, recoveryTextTranscript(t))
	verified := f.cp
	verified.Recoverability = "verified"
	if err := protocolCheckpointVerifier(f.dataDir)(context.Background(), f.copy, verified); !errors.Is(err, lineage.ErrUnsupported) {
		t.Fatalf("bare verified claim: %v, want ErrUnsupported", err)
	}
	if err := protocolCheckpointVerifier(f.dataDir)(context.Background(), f.copy, f.cp); err != nil {
		t.Fatalf("partial view rejected: %v", err)
	}
}

func TestTextOnlyAuditRejectsMalformedAndUnknownShapes(t *testing.T) {
	catalog := agentcatalog.Default()
	blocked := map[string]string{
		"malformed json":          `{"type":"user","message":`,
		"not an object":           `[]`,
		"missing record type":     `{"message":{"content":"x"}}`,
		"non-string record type":  `{"type":3,"message":{"content":"x"}}`,
		"content element not map": `{"type":"assistant","message":{"content":["plain"]}}`,
		"content block no type":   `{"type":"assistant","message":{"content":[{"text":"x"}]}}`,
		"unknown content block":   `{"type":"assistant","message":{"content":[{"type":"future_block","text":"x"}]}}`,
		"content object":          `{"type":"assistant","message":{"content":{"type":"text","text":"x"}}}`,
		"typed source":            `{"type":"assistant","message":{"content":[{"type":"text","source":{"type":"url","url":"https://example.com"}}]}}`,
		"codex input image":       `{"type":"response_item","payload":{"type":"message","content":[{"type":"input_image","image_url":"https://example.com/a.png"}]}}`,
		"codex local image":       `{"type":"response_item","payload":{"type":"message","content":[{"type":"local_image","path":"/x.png"}]}}`,
		"trailing value":          `{"type":"user"} {"type":"user"}`,
	}
	for name, record := range blocked {
		t.Run(name, func(t *testing.T) {
			agent := claude.Agent
			if strings.HasPrefix(name, "codex ") {
				agent = codex.CodexAgent
			}
			if err := auditTextOnlyRecord([]byte(record), agent, catalog); !errors.Is(err, lineage.ErrUnsupported) {
				t.Fatalf("%s: %v, want ErrUnsupported", name, err)
			}
		})
	}

	allowed := map[string]struct {
		agent  string
		record string
	}{
		"plain text content":            {claude.Agent, `{"type":"assistant","message":{"content":"open /home/用户/a.png"}}`},
		"text block":                    {claude.Agent, `{"type":"assistant","message":{"content":[{"type":"text","text":"open /x.png"}]}}`},
		"codex source metadata":         {codex.CodexAgent, `{"type":"session_meta","payload":{"source":"cli","cwd":"/srv/x"}}`},
		"path member on a plain object": {codex.CodexAgent, `{"type":"event_msg","payload":{"path":"/srv/x","message":"prose"}}`},
	}
	for name, tc := range allowed {
		t.Run(name, func(t *testing.T) {
			if err := auditTextOnlyRecord([]byte(tc.record), tc.agent, catalog); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		})
	}

	// Unknown agent fails closed.
	if err := auditTextOnlyRecord([]byte(`{"type":"user","message":{"content":"ok"}}`), "", catalog); !errors.Is(err, lineage.ErrUnsupported) {
		t.Fatalf("unknown agent: %v, want ErrUnsupported", err)
	}

	// A Claude record type outside the adapter's known set is an unknown shape.
	if err := auditTextOnlyRecord([]byte(`{"type":"future-claude-record","payload":{}}`), claude.Agent, catalog); !errors.Is(err, lineage.ErrUnsupported) {
		t.Fatalf("unknown Claude record type: %v, want ErrUnsupported", err)
	}
	if err := auditTextOnlyRecord([]byte(`{"type":"user","message":{"content":"ok"}}`), claude.Agent, catalog); err != nil {
		t.Fatalf("known Claude record type rejected: %v", err)
	}
}

// The service switch is fixed at construction. A structurally valid package
// still cannot be issued while it is false, and enabling it does not rewrite the
// stored checkpoint label.
func TestRecoveryIssueRequiresEnabledFlag(t *testing.T) {
	f, store, req := newRecoveryIssueWorld(t, recoveryTextTranscript(t))
	callback := recoveryPackageVerifier(f.dataDir, agentcatalog.Default())
	if _, err := callback(context.Background(), f.state, f.copy, f.cp); err != nil {
		t.Fatalf("fixture package is not structurally valid: %v", err)
	}

	disabled := lineage.NewRecoveryService(store, lineage.RecoveryOptions{Enabled: false, VerifyPackage: callback})
	if _, err := disabled.IssueChallenge(context.Background(), recoveryAdmin, req); !errors.Is(err, lineage.ErrUnsupported) {
		t.Fatalf("disabled service: %v, want ErrUnsupported", err)
	}
	if len(store.tasks) != 0 {
		t.Fatalf("disabled service wrote %d tasks", len(store.tasks))
	}

	enabled := lineage.NewRecoveryService(store, lineage.RecoveryOptions{
		Enabled:       true,
		Now:           func() time.Time { return time.Unix(1000, 0).UTC() },
		Random:        bytes.NewReader(bytes.Repeat([]byte{9}, 48)),
		VerifyPackage: callback,
	})
	task, err := enabled.IssueChallenge(context.Background(), recoveryAdmin, req)
	if err != nil {
		t.Fatalf("enabled service refused a valid package: %v", err)
	}
	if task.State != lineage.RecoveryTaskIssued {
		t.Fatalf("task state = %q", task.State)
	}
	if got := store.state.Checkpoints[f.cp.ID].Recoverability; got != "verified" {
		t.Fatalf("accepted checkpoint label changed to %q", got)
	}
	if task.Challenge.Binding.OriginalSessionID != f.manifest.NativeSessionID ||
		task.Challenge.Binding.Agent.Name != claude.Agent ||
		task.Challenge.Binding.NativeCut.AdapterVersion != lineage.RecordFormat {
		t.Fatalf("challenge did not bind the server-derived package: %+v", task.Challenge.Binding)
	}
}

// recoveryAdmin is a synthetic administrator principal. No credential is read.
var recoveryAdmin = lineage.Caller{Principal: "admin-recovery", Admin: true}

// newRecoveryIssueWorld seeds a small in-memory protocol store with the fixture
// package. It implements only the reads IssueChallenge performs; the embedded
// nil Transaction makes every other method unreachable, so a future change that
// needs more storage fails loudly instead of silently inventing state.
func newRecoveryIssueWorld(t *testing.T, transcript string) (*recoveryPackageFixture, *recoveryTestStore, lineage.RecoveryIssueRequest) {
	t.Helper()
	f := newRecoveryPackageFixture(t, transcript)
	runtime := lineage.Runtime{DeviceID: "device-recovery", ID: "runtime-recovery", MachineID: "machine-recovery", Generation: 1}
	c := f.copy
	c.ID = "copy-recovery"
	c.DeviceID = runtime.DeviceID
	c.LineageID = "lineage-recovery"
	c.NativeKey = f.manifest.SessionKey
	cp := f.cp
	cp.Claim = lineage.Claim{CopyID: c.ID}
	// The stored label claims verified without a trusted native proof. The
	// callback must only ever see the demoted partial view.
	cp.Recoverability = "verified"
	state := lineage.State{
		ID:          "lineage-recovery",
		RepoKey:     "git:host/org/recovery",
		Agent:       claude.Agent,
		HistoryHead: cp.CoversThrough,
		Checkpoints: map[string]lineage.Checkpoint{cp.ID: cp},
	}
	key := lineage.RecoveryTrustKey{
		ID: "key-recovery", VerifierID: "verifier-recovery",
		PublicKey:       bytes.Repeat([]byte{1}, 32),
		RepoKeys:        []string{state.RepoKey},
		TargetDeviceIDs: []string{runtime.DeviceID},
		CreatedAt:       time.Unix(1, 0).UTC(),
	}
	profile := lineage.RecoveryProfile{
		ID: "profile-recovery", Version: "v1", RulesVersion: "rules-v1",
		Agent: claude.Agent, AgentVersion: "2.1.316",
		AgentBinarySHA256:     strings.Repeat("a", 64),
		TargetOS:              "linux",
		SessionScope:          RecoverySessionScopeTextOnly,
		SourceAdapterVersions: []string{cp.NativeCut.AdapterVersion},
		Enabled:               true,
		CreatedAt:             time.Unix(1, 0).UTC(),
	}
	owned := map[string]bool{}
	for _, sha := range append([]string{cp.Manifest}, cp.Objects...) {
		owned[sha] = true
	}
	if cp.Code != nil {
		owned[cp.Code.ManifestSHA256] = true
		owned[cp.Code.BundleSHA256] = true
	}
	store := &recoveryTestStore{
		state: state, copy: c, key: key, profile: profile, runtime: runtime,
		owned: owned, tasks: map[string]lineage.RecoveryTask{},
	}
	req := lineage.RecoveryIssueRequest{
		LineageID: state.ID, CheckpointID: cp.ID, KeyID: key.ID,
		ProfileID: profile.ID, ProfileVersion: profile.Version,
		Target:    lineage.TargetRuntime{Runtime: runtime, Copy: c, OS: profile.TargetOS},
		TargetCut: cp.NativeCut,
	}
	return f, store, req
}

type recoveryTestStore struct {
	state   lineage.State
	copy    lineage.Copy
	key     lineage.RecoveryTrustKey
	profile lineage.RecoveryProfile
	runtime lineage.Runtime
	owned   map[string]bool
	tasks   map[string]lineage.RecoveryTask
}

func (s *recoveryTestStore) ProtocolTransaction(ctx context.Context, fn func(lineage.Transaction) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return fn(&recoveryTestTx{store: s})
}

func (s *recoveryTestStore) RecoveryTransaction(ctx context.Context, fn func(lineage.RecoveryTransaction) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return fn(&recoveryTestTx{store: s})
}

type recoveryTestTx struct {
	// RecoveryTransaction promotes the full protocol and recovery method set so
	// the test transaction satisfies s.transaction's type assertion. Any method
	// this test does not override dispatches through the nil interface and
	// panics, which keeps a new production dependency visible.
	lineage.RecoveryTransaction
	store *recoveryTestStore
}

func (t *recoveryTestTx) RecoveryState(id string) (lineage.State, error) {
	if id != t.store.state.ID {
		return lineage.State{}, lineage.ErrMissing
	}
	return t.store.state, nil
}

func (t *recoveryTestTx) Copy(id string) (lineage.Copy, error) {
	if id != t.store.copy.ID {
		return lineage.Copy{}, lineage.ErrMissing
	}
	return t.store.copy, nil
}

func (t *recoveryTestTx) RecoveryTrustKey(id string) (lineage.RecoveryTrustKey, error) {
	if id != t.store.key.ID {
		return lineage.RecoveryTrustKey{}, lineage.ErrMissing
	}
	return t.store.key, nil
}

func (t *recoveryTestTx) RecoveryProfile(id, version string) (lineage.RecoveryProfile, error) {
	if id != t.store.profile.ID || version != t.store.profile.Version {
		return lineage.RecoveryProfile{}, lineage.ErrMissing
	}
	return t.store.profile, nil
}

func (t *recoveryTestTx) Runtime(device string) (lineage.Runtime, error) {
	if device != t.store.runtime.DeviceID {
		return lineage.Runtime{}, lineage.ErrMissing
	}
	return t.store.runtime, nil
}

func (t *recoveryTestTx) ObjectOwned(_ lineage.State, _ lineage.Copy, sha string, _ int64, _ string) (bool, error) {
	return t.store.owned[sha], nil
}

func (t *recoveryTestTx) PutRecoveryTask(task lineage.RecoveryTask) error {
	t.store.tasks[task.ID] = task
	return nil
}

type recoveryOpaqueStateAdapter struct {
	agentstate.Adapter
	name string
}

func (a recoveryOpaqueStateAdapter) Name() string { return a.name }
func (a recoveryOpaqueStateAdapter) VersionRange() (agentstate.Version, agentstate.Version) {
	return agentstate.Version{Major: 1}, agentstate.Version{Major: 2}
}
func (a recoveryOpaqueStateAdapter) FileKinds() map[string]bool {
	return map[string]bool{agentstate.KindOpaque: true}
}
func (a recoveryOpaqueStateAdapter) ValidateManifest(agentstate.Manifest) error { return nil }
func (a recoveryOpaqueStateAdapter) ValidateData(json.RawMessage) error         { return nil }
func (a recoveryOpaqueStateAdapter) ValidateFile(agentstate.Manifest, agentstate.File) error {
	return nil
}
func (a recoveryOpaqueStateAdapter) ExportPackage(context.Context, sessions.Session, agentstate.UploadFunc) (agentstate.ExportResult, error) {
	return agentstate.ExportResult{}, nil
}
func (a recoveryOpaqueStateAdapter) RestorePackage(context.Context, agentstate.Staged, agentstate.Target) error {
	return nil
}

type recoveryOpaqueCatalogAgent struct {
	agentcatalog.Agent
	state agentstate.Adapter
}

func (a recoveryOpaqueCatalogAgent) Name() string              { return a.state.Name() }
func (a recoveryOpaqueCatalogAgent) State() agentstate.Adapter { return a.state }

func TestTextOnlyRecoveryPackageRejectsOpaqueManifest(t *testing.T) {
	dataDir := t.TempDir()
	payloadSHA := writeCAS(t, dataDir, []byte(`{"info":{"id":"`+recoveryTestSessionID+`"},"messages":[]}`))
	adapter := recoveryOpaqueStateAdapter{Adapter: claude.State{}, name: "fake-opaque"}
	catalog := agentcatalog.New(agentcatalog.NewConfig(), []agentcatalog.Agent{
		recoveryOpaqueCatalogAgent{Agent: agentcatalog.Default().Agents()[0], state: adapter},
	})
	m := agentstate.Manifest{
		Format:          agentstate.ManifestFormat,
		Agent:           adapter.Name(),
		CLIVersion:      "1.2.3",
		NativeSessionID: recoveryTestSessionID,
		SessionKey:      sessions.Key(adapter.Name(), recoveryTestSessionID),
		SourceOS:        "linux",
		SourceCWD:       recoveryTestCWD,
		Files: []agentstate.File{{
			Path:   "package.json",
			Kind:   agentstate.KindOpaque,
			SHA256: payloadSHA,
		}},
		CreatedAt: time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC),
	}
	rawManifest, err := catalog.StateEngine().MarshalManifest(m)
	if err != nil {
		t.Fatalf("MarshalManifest failed: %v", err)
	}
	manifestSHA := writeCAS(t, dataDir, rawManifest)

	cp := lineage.Checkpoint{
		ID:             recoveryTestCheckpoint,
		Manifest:       manifestSHA,
		Objects:        []string{payloadSHA},
		Recoverability: "partial",
		CaptureMode:    "live",
	}
	c := lineage.Copy{ID: "copy-recovery", NativeKey: m.SessionKey}
	state := lineage.State{
		ID:          "lineage-recovery",
		RepoKey:     "git:host/org/recovery",
		Agent:       adapter.Name(),
		Checkpoints: map[string]lineage.Checkpoint{cp.ID: cp},
	}

	_, err = recoveryPackageVerifier(dataDir, catalog)(context.Background(), state, c, cp)
	if !errors.Is(err, lineage.ErrUnsupported) {
		t.Fatalf("opaque manifest err = %v, want ErrUnsupported", err)
	}
	if !strings.Contains(err.Error(), "opaque package verification is not supported") {
		t.Fatalf("opaque manifest err = %v, want opaque package verification message", err)
	}
}
