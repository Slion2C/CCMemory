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
