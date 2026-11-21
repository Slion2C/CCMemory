package runnerengine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/agents/codex"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/live"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

// recordingStore is an in-memory CAS. It keeps each digest once, as the liveHub
// does, and records the bytes of every new object so tests can inspect them.
type recordingStore struct {
	seen          map[string]bool
	objects       []storedObject
	uploadedBytes int64
}

type storedObject struct {
	kind string
	data []byte
}

func newRecordingStore() *recordingStore { return &recordingStore{seen: map[string]bool{}} }

func (s *recordingStore) PutFile(_ context.Context, kind, path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	digest, err := livesync.FileDigest(path)
	if err != nil {
		return "", err
	}
	if !s.seen[digest] {
		s.seen[digest] = true
		s.objects = append(s.objects, storedObject{kind: kind, data: data})
		s.uploadedBytes += int64(len(data))
	}
	return digest, nil
}

// growthHub accepts canonical history.batch requests and advances the head. It
// counts the record bytes that reached the liveHub, so the test can bound them.
type growthHub struct {
	state     lineage.State
	rt        lineage.Runtime
	copy      lineage.Copy
	bodyBytes int64
	receipts  map[string]lineage.State
	batchIDs  []string
	loseAck   bool
	// Opt-in fake support for the new Hub capability; legacy fixtures keep
	// their exact-head behavior unless a test explicitly enables it.
	livePrefix bool

	// live.publish state, kept apart from the canonical head.
	livePublishes []lineage.Request
	liveReceipts  map[string]lineage.LiveReceipt
	// loseLiveAcks is how many of the next live publishes apply the batch and then
	// lose the receipt. badReceipt, when set, rewrites each receipt on the way out.
	loseLiveAcks int
	// failLiveSends is how many of the next live publishes fail before the liveHub
	// applies anything, as a dropped connection would.
	failLiveSends int
	badReceipt    func(*lineage.LiveReceipt)
	// checkpoints are the checkpoint IDs stored by checkpoint.put.
	checkpoints map[string]bool
	// batchErr makes canonical history.batch fail before applying, as a transient
	// Hub rejection would. Tests clear it to observe recovery.
	batchErr error
}

// ProtocolLivePublish stands in for the liveHub's live.publish. It refuses a batch that
// carries canonical lines or moves the canonical head, and it checks the
// expected head. A batch ID that was already accepted gets its stored receipt.
// The canonical head is never changed here.
func (h *growthHub) ProtocolLivePublish(_ context.Context, _ string, q lineage.Request) (lineage.LiveReceipt, error) {
	if q.Action != "live.publish" || q.Live == nil || len(q.Lines) != 0 || q.ResultingHead != (lineage.Head{}) {
		return lineage.LiveReceipt{}, lineage.ErrConflict
	}
	h.livePublishes = append(h.livePublishes, q)
	if h.failLiveSends > 0 {
		h.failLiveSends--
		return lineage.LiveReceipt{}, errors.New("connection reset before the liveHub applied the batch")
	}
	if rec, ok := h.liveReceipts[q.Live.BatchID]; ok {
		return rec, nil
	}
	if q.ExpectedHead != h.state.HistoryHead {
		prefix := false
		if h.livePrefix && q.Live.FenceMode == lineage.LiveFenceModePrefix {
			prefix = q.ExpectedHead == lineage.EmptyHead()
			for _, acknowledged := range h.receipts {
				prefix = prefix || acknowledged.HistoryHead == q.ExpectedHead
			}
		}
		if !prefix {
			return lineage.LiveReceipt{}, lineage.ErrConflict
		}
	}
	// A delta rebase must name a checkpoint this copy stored. A projection names none.
	// A named checkpoint must be stored, as the liveHub checks.
	if q.Live.Kind == lineage.KindDelta && q.Live.Rebase && !h.checkpoints[q.Live.BaselineCheckpointID] {
		return lineage.LiveReceipt{}, lineage.ErrConflict
	}
	if q.Live.BaselineCheckpointID != "" && !h.checkpoints[q.Live.BaselineCheckpointID] {
		return lineage.LiveReceipt{}, lineage.ErrConflict
	}
	authority := lineage.AuthorityHistoryOnly
	if q.Live.Kind == lineage.KindDelta {
		authority = lineage.AuthorityPartial
	}
	rec := lineage.LiveReceipt{Kind: q.Live.Kind, BatchID: q.Live.BatchID, Authority: authority}
	if h.liveReceipts == nil {
		h.liveReceipts = map[string]lineage.LiveReceipt{}
	}
	// The batch is applied before the receipt is returned, so a lost receipt still
	// leaves it stored for the replay.
	h.liveReceipts[q.Live.BatchID] = rec
	if h.loseLiveAcks > 0 {
		h.loseLiveAcks--
		return lineage.LiveReceipt{}, errors.New("lost live.publish receipt")
	}
	if h.badReceipt != nil {
		out := rec
		h.badReceipt(&out)
		return out, nil
	}
	return rec, nil
}

// snapshot is the liveHub's current view, read by the worker for fences.
func (h *growthHub) snapshot() lineage.Snapshot {
	snap := lineage.Snapshot{Runtime: h.rt, States: []lineage.State{h.state}, Copies: []lineage.Copy{h.copy}}
	if h.livePrefix {
		snap.Capabilities = []string{lineage.CapabilityLivePrefixFence}
	}
	return snap
}

// ProtocolAction enforces the expectedHead compare-and-swap, as the liveHub does. A
// stale head is a conflict, so a flush from an old view cannot duplicate bodies.
func (h *growthHub) ProtocolAction(_ context.Context, _ string, q lineage.Request) (lineage.Result, error) {
	if q.Action == "checkpoint.put" && q.Checkpoint != nil {
		if old, ok := h.state.Checkpoints[q.Checkpoint.ID]; ok {
			if !lineage.SameCheckpointContent(old, *q.Checkpoint) {
				return lineage.Result{}, lineage.ErrConflict
			}
		} else {
			// Real HTTP storage does not retain the caller's mutable pointers.
			raw, err := json.Marshal(q.Checkpoint)
			if err != nil {
				return lineage.Result{}, err
			}
			var stored lineage.Checkpoint
			if err := json.Unmarshal(raw, &stored); err != nil {
				return lineage.Result{}, err
			}
			if h.state.Checkpoints == nil {
				h.state.Checkpoints = map[string]lineage.Checkpoint{}
			}
			h.state.Checkpoints[stored.ID] = stored
		}
		if h.checkpoints == nil {
			h.checkpoints = map[string]bool{}
		}
		h.checkpoints[q.Checkpoint.ID] = true
		if q.CheckpointRequestID != "" && h.state.CheckpointRequest != nil && h.state.CheckpointRequest.ID == q.CheckpointRequestID {
			h.state.CheckpointRequest = nil
		}
	}
	if q.Action == "history.batch" {
		if h.batchErr != nil {
			return lineage.Result{}, h.batchErr
		}
		h.batchIDs = append(h.batchIDs, q.BatchID)
		// A batch already committed under this ID returns its receipt, as the liveHub
		// does, and does not move the head or count bytes again.
		if prev, ok := h.receipts[q.BatchID]; ok {
			return lineage.Result{State: &prev}, nil
		}
		if q.ExpectedHead != h.state.HistoryHead {
			return lineage.Result{}, lineage.ErrConflict
		}
		h.state.HistoryHead = q.ResultingHead
		for _, line := range q.Lines {
			h.bodyBytes += int64(len(line))
		}
		if h.receipts == nil {
			h.receipts = map[string]lineage.State{}
		}
		h.receipts[q.BatchID] = h.state
		if h.loseAck {
			// Committed, but the response is lost on the way back.
			h.loseAck = false
			return lineage.Result{}, errors.New("lost committed response")
		}
	}
	st := h.state
	return lineage.Result{State: &st}, nil
}

func (h *growthHub) ProtocolSnapshot(context.Context, string) (lineage.Snapshot, error) {
	return h.snapshot(), nil
}

func (h *growthHub) ProtocolHistory(context.Context, string, string, int64) (lineage.HistoryPage, error) {
	return lineage.HistoryPage{}, errors.New("not used")
}

type fakeSnapshots struct{ snap lineage.Snapshot }

func (f fakeSnapshots) ProtocolSnapshot(context.Context, string) (lineage.Snapshot, error) {
	return f.snap, nil
}

// claudeLine is one Claude-shaped record with the given message content.
func claudeLine(t *testing.T, cwd, role string, content any) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"type": role, "sessionId": captureSessionID, "cwd": cwd, "version": "2.1.316",
		"message": map[string]any{"role": role, "content": content},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// The end-to-end growth check. A baseline is captured through the real Capture
// closure. Three rounds then append records. Each round must upload only its
// new bytes and must not project tool output.
func TestLiveGrowthUploadsOnlyNewBytesAcrossRounds(t *testing.T) {
	item, home := newCaptureClaude(t)
	cwd := filepath.Join(home, "work")
	var lines []string
	for i := 0; i < 200; i++ {
		lines = append(lines, claudeLine(t, cwd, "user", fmt.Sprintf("background message %03d with some padding text", i)))
	}
	if err := os.WriteFile(item.File, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	evalHome, err := filepath.EvalSymlinks(item.Home)
	if err != nil {
		t.Fatal(err)
	}
	// LiveBootstrap is explicit: the first full baseline is a visible, authorised step.
	cfg := Config{DataDir: t.TempDir(), State: agentstate.New(claude.State{}, codex.State{}), DeltaInterval: livesync.DefaultDeltaInterval, CanonicalInterval: livesync.DefaultDeltaInterval, DeltaBytesPerHour: 1 << 30, LiveBootstrap: true, LiveProjection: true}
	src := fixedSource{items: []sessions.Session{item}}
	adapters := map[string]sessions.TranscriptAdapter{claude.Agent: claude.Transcript{}}
	p := runnerProtocol(cfg, src, nil, nil, adapters)
	p.Publish = func(context.Context, string, runner.ProtocolReceipt) error { return nil }

	rt := lineage.Runtime{DeviceID: "dev-growth", ID: "rt-growth", Generation: 1}
	c := lineage.Copy{ID: "copy-growth", DeviceID: rt.DeviceID, NativeKey: item.Key, HomeID: evalHome, LineageID: "lin-growth"}
	state := lineage.State{ID: "lin-growth", HistoryHead: lineage.EmptyHead(), Lease: &lineage.Lease{
		Claim: lineage.Claim{LeaseID: "L-growth", Epoch: 1, Runtime: rt, CopyID: c.ID}, Mode: "observed", RunID: "run-growth",
	}}
	hub := &growthHub{state: state, rt: rt, copy: c}
	p.Transport = hub

	store := newRecordingStore()
	live := NewLiveSync(cfg, p, src, hub, adapters)
	live.store = store
	ctx := context.Background()
	t0 := time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)

	// Observe the file, then let the quiet periods pass. The first round captures
	// the baseline and projects the existing transcript.
	if err := live.syncLease(ctx, t0, "tok", hub.snapshot(), hub.state); err != nil {
		t.Fatal(err)
	}
	if err := live.syncLease(ctx, t0.Add(2*time.Minute), "tok", hub.snapshot(), hub.state); err != nil {
		t.Fatalf("baseline round: %v", err)
	}
	ledger, ok, err := livesync.LedgerStore{Dir: live.dir}.Load(state.ID)
	if err != nil || !ok {
		t.Fatalf("baseline must write a ledger: %v %v", ok, err)
	}
	fileSize := mustSize(t, item.File)
	t.Logf("baseline canonical=%d file=%d", hub.bodyBytes, fileSize)
	if ledger.Offset != fileSize {
		t.Fatalf("baseline cursor %d, file %d", ledger.Offset, fileSize)
	}

	now := t0.Add(2 * time.Minute)
	for round := 1; round <= 3; round++ {
		question := fmt.Sprintf("round %d question about the build", round)
		toolOutput := claudeLine(t, cwd, "user", []any{map[string]any{"type": "tool_result", "content": "TOOL-STDOUT-SECRET"}})
		appended := claudeLine(t, cwd, "user", question) + "\n" + toolOutput + "\n"
		f, err := os.OpenFile(item.File, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(appended); err != nil {
			t.Fatal(err)
		}
		f.Close()

		before := len(store.objects)
		beforeBytes := store.uploadedBytes
		now = now.Add(2 * time.Minute)
		if err := live.syncLease(ctx, now, "tok", hub.snapshot(), hub.state); err != nil { // observe the change
			t.Fatal(err)
		}
		now = now.Add(2 * time.Minute)
		if err := live.syncLease(ctx, now, "tok", hub.snapshot(), hub.state); err != nil { // quiet period passed: upload
			t.Fatalf("round %d: %v", round, err)
		}
		roundBytes := store.uploadedBytes - beforeBytes
		if roundBytes >= fileSize/4 {
			t.Fatalf("round %d uploaded %d bytes against a %d byte transcript; the whole file was resent", round, roundBytes, fileSize)
		}
		var scope, projection []byte
		for _, obj := range store.objects[before:] {
			switch obj.kind {
			case livesync.DeltaScopeKind:
				scope = obj.data
			case livesync.ProjectionKind:
				projection = obj.data
			}
		}
		if string(scope) != appended {
			t.Fatalf("round %d scope = %q, want exactly the appended records", round, scope)
		}
		if strings.Contains(string(projection), "TOOL-STDOUT-SECRET") {
			t.Fatalf("round %d projection leaked tool output", round)
		}
		if !strings.Contains(string(projection), question) {
			t.Fatalf("round %d projection must carry the user text", round)
		}
		t.Logf("round %d uploaded %d bytes (transcript %d bytes) canonical=%d", round, roundBytes, fileSize, hub.bodyBytes)
	}

	final, _, _ := livesync.LedgerStore{Dir: live.dir}.Load(state.ID)
	if final.Offset != mustSize(t, item.File) {
		t.Fatalf("cursor %d did not reach the file end %d", final.Offset, mustSize(t, item.File))
	}
	// Canonical bodies follow the same budgeted schedule. Over three rounds the
	// liveHub must receive about one transcript in total, never a full copy per round.
	if hub.bodyBytes > mustSize(t, item.File)+1024 {
		t.Fatalf("canonical bodies reached the liveHub %d bytes for a %d byte transcript: full resend", hub.bodyBytes, mustSize(t, item.File))
	}
	if pending, _ := (livesync.TaskStore{Dir: filepath.Join(live.dir, "deltas")}).Load(); len(pending) != 0 {
		t.Fatalf("committed deltas must not stay pending: %d", len(pending))
	}
}

func mustSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}
