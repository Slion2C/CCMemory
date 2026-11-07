package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/transport/httpapi"
	"agentrepo/internal/transport/hubclient"
)

// nativeAttachmentHub is the read-only protocol snapshot endpoint the Runner
// consults before a v2 package crosses the wire. Tests can change the advertised
// capability to model an old Hub and a later upgrade.
type nativeAttachmentHub struct {
	server *httptest.Server
	mu     sync.Mutex
	caps   []string
	tokens []string
}

func newNativeAttachmentHub(t *testing.T, caps ...string) *nativeAttachmentHub {
	t.Helper()
	h := &nativeAttachmentHub{caps: append([]string(nil), caps...)}
	h.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/hub/protocol/snapshot" {
			http.NotFound(w, r)
			return
		}
		h.mu.Lock()
		caps := append([]string(nil), h.caps...)
		h.tokens = append(h.tokens, r.Header.Get("Authorization"))
		h.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(lineage.Snapshot{Capabilities: caps})
	}))
	t.Cleanup(h.server.Close)
	return h
}

func (h *nativeAttachmentHub) setCapabilities(caps ...string) {
	h.mu.Lock()
	h.caps = append([]string(nil), caps...)
	h.mu.Unlock()
}

// snapshotTokens returns the Authorization headers of every snapshot read.
func (h *nativeAttachmentHub) snapshotTokens() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.tokens...)
}

func (h *nativeAttachmentHub) client() *hubclient.ControlClient {
	return &hubclient.ControlClient{HubURL: h.server.URL}
}

// captureV2AttachmentCheckpoint captures the real v2 fixture and returns the
// candidate plus its private object directory. The caller owns the snapshot
// transport decision in Publish.
func captureV2AttachmentCheckpoint(t *testing.T, cfg Config, fixture attachmentFixture, transport *hubclient.ControlClient) (*runner.ProtocolRunner, runner.ProtocolReceipt, lineage.Checkpoint, Config) {
	t.Helper()
	cfg.DataDir = t.TempDir()
	evalHome, err := filepath.EvalSymlinks(fixture.session.Home)
	if err != nil {
		t.Fatal(err)
	}
	p := runnerProtocol(cfg, fixedSource{items: []sessions.Session{fixture.session}}, transport, nil,
		map[string]sessions.TranscriptAdapter{claude.Agent: claude.Transcript{}})
	r := runner.ProtocolReceipt{
		LineageID: "lineage-capability",
		Copy:      lineage.Copy{ID: "copy-capability", NativeKey: fixture.session.Key, HomeID: evalHome},
		Claim:     lineage.Claim{Runtime: lineage.Runtime{DeviceID: "dev-capability"}},
		Run:       lineage.Run{ID: "run-capability"},
	}
	cp, err := p.Capture(context.Background(), r, "live")
	if err != nil {
		t.Fatal(err)
	}
	r.Checkpoint = &cp
	return p, r, cp, cfg
}

// TestCapabilityPublishV2NeedsHubAndKeepsCandidate is the explicit/periodic
// checkpoint gate: an old Hub receives no CAS object, and a later capability
// advertisement uploads the exact frozen candidate once.
func TestCapabilityPublishV2NeedsHubAndKeepsCandidate(t *testing.T) {
	fixture := newAttachmentFixture(t)
	cfg := attachmentConfig(t, Runner, &agentstate.AttachmentPolicy{AllowedRoots: []string{fixture.root}})
	hub := newNativeAttachmentHub(t) // old Hub: no capability
	p, receipt, cp, cfg := captureV2AttachmentCheckpoint(t, cfg, fixture, hub.client())
	manifestPath := attachmentObjectPath(cfg.DataDir, cp.Manifest)
	before, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}

	previous := testCheckpointUpload
	t.Cleanup(func() { testCheckpointUpload = previous })
	uploaded := map[string]string{}
	testCheckpointUpload = func(hash, kind string) error {
		uploaded[hash] = kind
		return nil
	}

	err = p.Publish(context.Background(), "explicit-token", receipt)
	if !errors.Is(err, lineage.ErrUnsupported) {
		t.Fatalf("v2 publish to an old Hub = %v, want typed Unsupported", err)
	}
	if len(uploaded) != 0 {
		t.Fatalf("old Hub received CAS objects: %v", uploaded)
	}
	if len(hub.snapshotTokens()) != 1 || hub.snapshotTokens()[0] != "Bearer explicit-token" {
		t.Fatalf("snapshot authorization = %v, want the explicit token", hub.snapshotTokens())
	}
	if cp.ID != receipt.Checkpoint.ID || cp.Manifest != receipt.Checkpoint.Manifest {
		t.Fatal("a refused publish changed the candidate identity or manifest")
	}
	after, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatal("a refused publish rewrote the frozen manifest bytes")
	}
	if cp.Recoverability != "partial" {
		t.Fatalf("capability negotiation changed recoverability to %q", cp.Recoverability)
	}

	// The same candidate, not a recapture, is retried after the upgrade.
	hub.setCapabilities(httpapi.CapabilityNativeAttachmentsV2)
	if err = p.Publish(context.Background(), "explicit-token", receipt); err != nil {
		t.Fatal(err)
	}
	raw, err := cfg.engine.ReadManifest(before)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range raw.Files {
		if uploaded[file.SHA256] != file.Kind {
			t.Fatalf("object %s kind = %q, want %q", file.SHA256, uploaded[file.SHA256], file.Kind)
		}
	}
	if uploaded[cp.Manifest] != agentstate.KindManifest {
		t.Fatal("the upgraded publish did not upload the v2 manifest")
	}
	if uploaded[raw.Attachments[0].SHA256] != agentstate.KindAttachment {
		t.Fatal("the upgraded publish did not upload the attachment object")
	}
	afterUpgrade, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterUpgrade) != string(before) {
		t.Fatal("the upgraded retry reshaped the frozen manifest bytes")
	}
}

// TestCapabilityPublishV1NeedsNoAdvertisement keeps the legacy path byte-for-byte
// compatible: a v1 checkpoint publishes to an old Hub without a snapshot read.
func TestCapabilityPublishV1NeedsNoAdvertisement(t *testing.T) {
	cp, dataDir := captureCheckpointIn(t, Config{}, "")
	hub := newNativeAttachmentHub(t)
	p := runnerProtocol(Config{DataDir: dataDir}, fixedSource{}, hub.client(), nil,
		map[string]sessions.TranscriptAdapter{claude.Agent: claude.Transcript{}})
	r := runner.ProtocolReceipt{LineageID: "lineage-v1", Copy: lineage.Copy{ID: "copy-v1"}, Claim: lineage.Claim{Runtime: lineage.Runtime{DeviceID: "dev-v1"}}, Checkpoint: &cp}
	previous := testCheckpointUpload
	t.Cleanup(func() { testCheckpointUpload = previous })
	uploaded := 0
	testCheckpointUpload = func(string, string) error {
		uploaded++
		return nil
	}
	if err := p.Publish(context.Background(), "token", r); err != nil {
		t.Fatal(err)
	}
	if uploaded == 0 {
		t.Fatal("a v1 checkpoint must still publish")
	}
	if len(hub.snapshotTokens()) != 0 {
		t.Fatalf("v1 publish read capabilities it does not need: %v", hub.snapshotTokens())
	}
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
	cfg := attachmentConfig(t, Runner, &agentstate.AttachmentPolicy{AllowedRoots: []string{fixture.root}})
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
	live := newLiveSync(cfg, p, source, hub, map[string]sessions.TranscriptAdapter{claude.Agent: claude.Transcript{}})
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
