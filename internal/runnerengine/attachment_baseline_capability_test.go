package runnerengine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"agentrepo/internal/agentcatalog"
	"agentrepo/internal/agents/claude"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/transport/httpapi"
)

const attachmentSessionID = "33333333-3333-4333-8333-333333333333"

// attachmentFixture is one Claude session whose main transcript references a
// real local image. The image lives under an explicit allowed root.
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

// attachmentConfig builds Options whose validated engine is the engine the
// process would use after Run.
func attachmentConfig(t *testing.T, policy *agentstate.AttachmentPolicy) Config {
	t.Helper()
	engine, err := agentcatalog.Default().StateEngineWithAttachments(*policy)
	if err != nil {
		t.Fatal(err)
	}
	return Config{State: engine}
}

func attachmentObjectPath(dataDir, digest string) string {
	return filepath.Join(dataDir, "runner", "checkpoint-objects", digest)
}

// attachmentBaselineHub advertises a mutable capability list and records puts.
type attachmentBaselineHub struct {
	*growthHub
	mu         sync.Mutex
	caps       []string
	puts       []lineage.Request
	snapshots  int
	protocolIn []string
}

func (h *attachmentBaselineHub) setCapabilities(caps ...string) {
	h.mu.Lock()
	h.caps = append([]string(nil), caps...)
	h.mu.Unlock()
}

func (h *attachmentBaselineHub) ProtocolSnapshot(context.Context, string) (lineage.Snapshot, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.snapshots++
	return lineage.Snapshot{
		Runtime: h.rt, States: []lineage.State{h.state}, Copies: []lineage.Copy{h.copy},
		Capabilities: append([]string(nil), h.caps...),
	}, nil
}

func (h *attachmentBaselineHub) ProtocolAction(ctx context.Context, token string, q lineage.Request) (lineage.Result, error) {
	if q.Action == "checkpoint.put" {
		h.mu.Lock()
		h.puts = append(h.puts, q)
		h.mu.Unlock()
	}
	return h.growthHub.ProtocolAction(ctx, token, q)
}

func (h *attachmentBaselineHub) putCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.puts)
}

func (h *attachmentBaselineHub) firstPut() lineage.Request {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.puts) == 0 {
		return lineage.Request{}
	}
	return h.puts[0]
}

// TestCapabilityBaselineV2HeldUntilHubAndReusesCandidate proves the automatic
// baseline may freeze locally but cannot upload until the Hub advertises v2. The
// retry preserves the same checkpoint ID and manifest bytes.
func TestCapabilityBaselineV2HeldUntilHubAndReusesCandidate(t *testing.T) {
	fixture := newAttachmentFixture(t)
	cfg := attachmentConfig(t, &agentstate.AttachmentPolicy{AllowedRoots: []string{fixture.root}})
	cfg.DataDir = t.TempDir()
	cfg.DeltaInterval = 60 * 1e9
	cfg.DeltaBytesPerHour = 1 << 30
	evalHome, err := filepath.EvalSymlinks(fixture.session.Home)
	if err != nil {
		t.Fatal(err)
	}
	rt := lineage.Runtime{DeviceID: "dev-cap", ID: "rt-cap", Generation: 1}
	copy := lineage.Copy{ID: "copy-cap", DeviceID: rt.DeviceID, NativeKey: fixture.session.Key, HomeID: evalHome, LineageID: "lin-cap"}
	state := lineage.State{ID: "lin-cap", HistoryHead: lineage.EmptyHead(), Lease: &lineage.Lease{
		Claim: lineage.Claim{LeaseID: "L-cap", Epoch: 1, Runtime: rt, CopyID: copy.ID}, Mode: "observed", RunID: "run-cap",
	}}
	hub := &attachmentBaselineHub{growthHub: &growthHub{state: state, rt: rt, copy: copy}}
	source := fixedSource{items: []sessions.Session{fixture.session}}
	p := runnerProtocol(cfg, source, nil, nil, map[string]sessions.TranscriptAdapter{claude.Agent: claude.Transcript{}})
	p.Transport = hub
	p.Publish = func(context.Context, string, runner.ProtocolReceipt) error {
		t.Fatal("the baseline must not use the generic Publish path")
		return nil
	}
	captures := 0
	capture := p.Capture
	p.Capture = func(ctx context.Context, r runner.ProtocolReceipt, mode string) (lineage.Checkpoint, error) {
		captures++
		return capture(ctx, r, mode)
	}
	live := NewLiveSync(cfg, p, source, hub, map[string]sessions.TranscriptAdapter{claude.Agent: claude.Transcript{}})
	t.Cleanup(func() { closeTestPreparations(t, live) })
	store := &baselineStore{t: t, inner: newRecordingStore()}
	live.store = store

	// The v2 baseline still belongs to canonical history: publish the tail before
	// freezing the candidate, exactly as the worker does in production.
	if err = live.flushCanonical(context.Background(), "tok", rt, hub.state, copy, fixture.session, 0); err != nil {
		t.Fatal(err)
	}
	state = hub.state

	err = live.captureBaseline(context.Background(), "tok", state, copy, fixture.session)
	if !errors.Is(err, lineage.ErrUnsupported) {
		t.Fatalf("v2 baseline on old Hub = %v, want typed Unsupported", err)
	}
	if captures != 1 {
		t.Fatalf("captures = %d, want exactly the one local freeze", captures)
	}
	task, ok, err := live.loadBaselineTask(state.ID)
	if err != nil || !ok {
		t.Fatalf("held baseline task missing: ok=%v err=%v", ok, err)
	}
	if task.State != baselineFrozen || task.Checkpoint.ID == "" {
		t.Fatalf("held task state = %q, checkpoint = %q", task.State, task.Checkpoint.ID)
	}
	if len(store.kinds) != 0 || hub.putCount() != 0 {
		t.Fatalf("old Hub received objects %v / puts %d", store.kinds, hub.putCount())
	}
	if baselineHasLedger(t, live, persistFixture{hub: hub.growthHub}) {
		t.Fatal("a held baseline must not write the ledger")
	}
	frozenID, frozenManifest := task.Checkpoint.ID, task.Checkpoint.Manifest
	manifestPath := attachmentObjectPath(cfg.DataDir, frozenManifest)
	frozenBytes, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}

	hub.setCapabilities(httpapi.CapabilityNativeAttachmentsV2)
	if err = live.captureBaseline(context.Background(), "tok", state, copy, fixture.session); err != nil {
		t.Fatal(err)
	}
	if captures != 1 {
		t.Fatalf("the upgrade recaptured the candidate: captures = %d", captures)
	}
	if hub.putCount() != 1 || len(store.kinds) == 0 {
		t.Fatalf("capable Hub puts = %d, uploaded kinds = %v", hub.putCount(), store.kinds)
	}
	put := hub.firstPut()
	if put.Checkpoint == nil || put.Checkpoint.ID != frozenID || put.Checkpoint.Manifest != frozenManifest {
		t.Fatalf("the retry changed the candidate identity: put=%+v frozen=%s/%s", put.Checkpoint, frozenID, frozenManifest)
	}
	if put.Checkpoint.Recoverability != "partial" {
		t.Fatalf("capability negotiation granted recovery readiness: %q", put.Checkpoint.Recoverability)
	}
	after, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(frozenBytes) {
		t.Fatal("the retry reshaped the immutable manifest bytes")
	}
	if frozenID == "" || frozenManifest == "" {
		t.Fatal("the held candidate lost its identity")
	}
	if !baselineHasLedger(t, live, persistFixture{hub: hub.growthHub}) {
		t.Fatal("the committed baseline must write its ledger")
	}
}

// TestCapabilityBaselineV1StillPublishesToOldHub keeps the historical v1 path
// free of an extra capability requirement.
func TestCapabilityBaselineV1StillPublishesToOldHub(t *testing.T) {
	f := newPersistFixture(t, 2)
	hub := &baselineHub{growthHub: f.hub}
	live := baselineLive(t, f, hub, newRecordingStore(), new(int))
	baselineFlush(t, live, f)
	if err := live.captureBaseline(context.Background(), "tok", f.hub.state, f.copy, f.item); err != nil {
		t.Fatal(err)
	}
	if len(hub.puts) != 1 || !baselineHasLedger(t, live, f) {
		t.Fatalf("v1 baseline on an old Hub: puts=%d ledger=%v", len(hub.puts), baselineHasLedger(t, live, f))
	}
}
