package runnerengine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/agentstate"
	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/runner"
	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions/lineage"
)

var errBaselineNetwork = errors.New("network down before the Hub answered")

// baselineHub wraps the growth fake with the checkpoint.put checks the real Hub makes:
// the claim must be current, and the cut must be in history with the same head. The
// fields inject lost answers and refusals.
type baselineHub struct {
	*growthHub
	puts            []lineage.Request
	putRaw          [][]byte
	loseACKs        int
	loseBeforeStore int
	refuse          error
	mutateResult    func(*lineage.Result)
	onPut           func(lineage.Request)
	beforeSnapshot  func()
}

// ProtocolSnapshot runs beforeSnapshot first. The baseline reads the lease before it
// verifies each object, so a test can change a file at that exact point.
func (h *baselineHub) ProtocolSnapshot(ctx context.Context, token string) (lineage.Snapshot, error) {
	if h.beforeSnapshot != nil {
		h.beforeSnapshot()
	}
	return h.growthHub.ProtocolSnapshot(ctx, token)
}

func (h *baselineHub) ProtocolAction(ctx context.Context, token string, q lineage.Request) (lineage.Result, error) {
	if q.Action != "checkpoint.put" {
		return h.growthHub.ProtocolAction(ctx, token, q)
	}
	raw, err := json.Marshal(q)
	if err != nil {
		return lineage.Result{}, err
	}
	h.puts = append(h.puts, q)
	h.putRaw = append(h.putRaw, raw)
	if h.onPut != nil {
		h.onPut(q)
	}
	if h.loseBeforeStore > 0 {
		h.loseBeforeStore--
		return lineage.Result{}, errBaselineNetwork
	}
	if h.refuse != nil {
		return lineage.Result{}, h.refuse
	}
	if q.Checkpoint == nil || h.state.Lease == nil || h.state.Lease.Claim != q.Claim {
		return lineage.Result{}, lineage.ErrFenced
	}
	cut := q.Checkpoint.CoversThrough
	if cut.Records > h.state.HistoryHead.Records || (cut.Records == h.state.HistoryHead.Records && cut != h.state.HistoryHead) {
		return lineage.Result{}, lineage.ErrConflict
	}
	res, err := h.growthHub.ProtocolAction(ctx, token, q)
	if err != nil {
		return res, err
	}
	if h.loseACKs > 0 {
		h.loseACKs--
		return lineage.Result{}, errBaselineNetwork
	}
	if h.mutateResult != nil {
		h.mutateResult(&res)
	}
	return res, nil
}

// baselineStore records every upload kind. It also checks that the task is saved
// before the first upload, and it can fail chosen kinds.
type baselineStore struct {
	t        *testing.T
	inner    livesync.ObjectStore
	taskPath string
	kinds    []string
	fail     func(kind string) error
}

func (s *baselineStore) PutFile(ctx context.Context, kind, path string) (string, error) {
	if s.taskPath != "" {
		if _, err := os.Stat(s.taskPath); err != nil {
			s.t.Fatalf("the task must be saved before any upload: %v", err)
		}
	}
	s.kinds = append(s.kinds, kind)
	if s.fail != nil {
		if err := s.fail(kind); err != nil {
			return "", err
		}
	}
	return s.inner.PutFile(ctx, kind, path)
}

func failKind(kind string, err error) func(string) error {
	return func(k string) error {
		if k == kind {
			return err
		}
		return nil
	}
}

// baselineLive builds a worker over the fixture with the baseline fake Hub. The
// generic Publish must never run, and captures counts every Capture call.
func baselineLive(t *testing.T, f persistFixture, hub *baselineHub, store livesync.ObjectStore, captures *int) *LiveSync {
	t.Helper()
	live := f.liveFor(t)
	live.protocol.Transport = hub
	live.snapshots = hub
	live.publisher = hub
	live.store = store
	live.protocol.Publish = func(context.Context, string, runner.ProtocolReceipt) error {
		t.Fatal("the baseline must not use the generic Publish path")
		return nil
	}
	capture := live.protocol.Capture
	live.protocol.Capture = func(ctx context.Context, r runner.ProtocolReceipt, mode string) (lineage.Checkpoint, error) {
		*captures++
		return capture(ctx, r, mode)
	}
	return live
}

// withFakeCode makes each capture carry code objects, so the code paths run without
// git. The objects are written under their digests, as the real capture does.
func withFakeCode(live *LiveSync) {
	capture := live.protocol.Capture
	live.protocol.Capture = func(ctx context.Context, r runner.ProtocolReceipt, mode string) (lineage.Checkpoint, error) {
		cp, err := capture(ctx, r, mode)
		if err != nil {
			return cp, err
		}
		manifestRaw := []byte("fake code manifest " + cp.ID)
		bundleRaw := []byte("fake code bundle " + cp.ID)
		m, b := sha256Hex(manifestRaw), sha256Hex(bundleRaw)
		if err := atomicfile.Write(filepath.Join(live.objectDir, m), manifestRaw); err != nil {
			return cp, err
		}
		if err := atomicfile.Write(filepath.Join(live.objectDir, b), bundleRaw); err != nil {
			return cp, err
		}
		cp.Code = &lineage.CodeBinding{SnapshotSHA: "snap", TreeSHA: "tree", ManifestSHA256: m, BundleSHA256: b,
			AdapterVersion: cp.NativeCut.AdapterVersion, ExcludeRules: "rules", CheckpointID: cp.ID}
		cp.Recoverability = "verified"
		return cp, nil
	}
}

func baselineFlush(t *testing.T, live *LiveSync, f persistFixture) {
	t.Helper()
	if err := live.flushCanonical(context.Background(), "tok", f.rt, f.hub.state, f.copy, f.item, 0); err != nil {
		t.Fatal(err)
	}
}

func mustBaselineTask(t *testing.T, live *LiveSync, f persistFixture) baselineTask {
	t.Helper()
	task, ok, err := live.loadBaselineTask(f.hub.state.ID)
	if err != nil || !ok {
		t.Fatalf("baseline task missing: ok=%v err=%v", ok, err)
	}
	return task
}

func baselineHasLedger(t *testing.T, live *LiveSync, f persistFixture) bool {
	t.Helper()
	_, ok, err := livesync.LedgerStore{Dir: live.dir}.Load(f.hub.state.ID)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

func TestBaselineFreezeCapturesOnceAcrossFailureAndRestart(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 3)
	hub := &baselineHub{growthHub: f.hub}
	captures := new(int)
	store := &baselineStore{t: t, inner: newRecordingStore(), fail: func(string) error { return errBaselineNetwork }}
	live := baselineLive(t, f, hub, store, captures)
	store.taskPath = live.baselineTaskPath(f.hub.state.ID)
	baselineFlush(t, live, f)

	if err := live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item); !errors.Is(err, errBaselineNetwork) {
		t.Fatalf("first attempt must fail on the upload: %v", err)
	}
	if *captures != 1 || len(hub.puts) != 0 || baselineHasLedger(t, live, f) {
		t.Fatalf("captures=%d puts=%d: a failed upload must not recapture or publish", *captures, len(hub.puts))
	}

	okStore := &baselineStore{t: t, inner: newRecordingStore()}
	restarted := baselineLive(t, f, hub, okStore, captures)
	okStore.taskPath = restarted.baselineTaskPath(f.hub.state.ID)
	if err := restarted.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item); err != nil {
		t.Fatalf("restart must resume the frozen candidate: %v", err)
	}
	if *captures != 1 {
		t.Fatalf("Capture ran %d times across restart; want once", *captures)
	}
	if len(hub.puts) != 1 || !baselineHasLedger(t, restarted, f) {
		t.Fatalf("puts=%d ledger=%v after resume", len(hub.puts), baselineHasLedger(t, restarted, f))
	}
	if _, ok, _ := restarted.loadBaselineTask(f.hub.state.ID); ok {
		t.Fatal("a committed task must be removed")
	}
}

func TestBaselineObjectACKSavedAndSkippedAfterRestart(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 3)
	hub := &baselineHub{growthHub: f.hub}
	captures := new(int)
	store := &baselineStore{t: t, inner: newRecordingStore(), fail: failKind(agentstate.KindManifest, errBaselineNetwork)}
	live := baselineLive(t, f, hub, store, captures)
	store.taskPath = live.baselineTaskPath(f.hub.state.ID)
	baselineFlush(t, live, f)
	if err := live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item); err == nil {
		t.Fatal("the manifest upload must fail")
	}
	acked := 0
	for _, o := range mustBaselineTask(t, live, f).Objects {
		if o.Acked {
			acked++
		}
	}
	if acked == 0 {
		t.Fatal("the native object must be acknowledged and saved before the manifest fails")
	}

	okStore := &baselineStore{t: t, inner: newRecordingStore()}
	restarted := baselineLive(t, f, hub, okStore, captures)
	okStore.taskPath = restarted.baselineTaskPath(f.hub.state.ID)
	if err := restarted.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item); err != nil {
		t.Fatal(err)
	}
	for _, kind := range okStore.kinds {
		if kind != agentstate.KindManifest {
			t.Fatalf("an acknowledged object was uploaded again after restart: kinds=%v", okStore.kinds)
		}
	}
}

func TestBaselinePutLostACKConfirmsFromStoredPackageWithoutResend(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 3)
	hub := &baselineHub{growthHub: f.hub, loseACKs: 1}
	captures := new(int)
	live := baselineLive(t, f, hub, newRecordingStore(), captures)
	baselineFlush(t, live, f)
	hub.onPut = func(q lineage.Request) {
		task := mustBaselineTask(t, live, f)
		raw, err := json.Marshal(q)
		if err != nil || task.Put == nil || !bytes.Equal(raw, task.Put) {
			t.Fatal("the exact put must be saved before its first send")
		}
	}
	if err := live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item); err == nil {
		t.Fatal("a lost put answer must surface as an error")
	}
	if err := live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item); err != nil {
		t.Fatalf("the stored package must confirm: %v", err)
	}
	if len(hub.puts) != 1 || !baselineHasLedger(t, live, f) || *captures != 1 {
		t.Fatalf("puts=%d captures=%d: the stored package must be confirmed without resending", len(hub.puts), *captures)
	}
}

func TestBaselinePutLostBeforeStoreReplaysExactBytes(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 3)
	hub := &baselineHub{growthHub: f.hub, loseBeforeStore: 1}
	captures := new(int)
	live := baselineLive(t, f, hub, newRecordingStore(), captures)
	baselineFlush(t, live, f)
	if err := live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item); err == nil {
		t.Fatal("a lost put must surface as an error")
	}
	if err := live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item); err != nil {
		t.Fatal(err)
	}
	if len(hub.putRaw) != 2 || !bytes.Equal(hub.putRaw[0], hub.putRaw[1]) || hub.puts[0].RequestID != hub.puts[1].RequestID {
		t.Fatal("the replay must send the same bytes and RequestID")
	}
	if *captures != 1 {
		t.Fatalf("captures=%d: a lost put must not recapture", *captures)
	}
}

func TestBaselineReceiptMismatchKeepsTaskWithoutLedger(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 3)
	hub := &baselineHub{growthHub: f.hub}
	live := baselineLive(t, f, hub, newRecordingStore(), new(int))
	baselineFlush(t, live, f)
	hub.mutateResult = func(res *lineage.Result) {
		if res.State == nil {
			return
		}
		state := *res.State
		state.Checkpoints = map[string]lineage.Checkpoint{}
		for id, cp := range res.State.Checkpoints {
			cp.Manifest = strings.Repeat("e", 64)
			state.Checkpoints[id] = cp
		}
		res.State = &state
	}
	if err := live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item); !errors.Is(err, lineage.ErrCheckpointReceipt) {
		t.Fatalf("a mismatched receipt must fail closed: %v", err)
	}
	if _, ok, _ := live.loadBaselineTask(f.hub.state.ID); !ok || baselineHasLedger(t, live, f) {
		t.Fatal("a receipt mismatch must keep the task and write no ledger")
	}
	hub.mutateResult = nil
	if err := live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item); err != nil {
		t.Fatalf("the stored package must confirm on retry: %v", err)
	}
}

func TestBaselineCodeBudgetHoldKeepsCodeAndNeverPublishes(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 3)
	hub := &baselineHub{growthHub: f.hub}
	store := &baselineStore{t: t, inner: newRecordingStore(), fail: func(kind string) error {
		if kind == baselineKindCodeBundle {
			return &livesync.BudgetCapacityError{Requested: 10, Limit: 1}
		}
		return nil
	}}
	live := baselineLive(t, f, hub, store, new(int))
	withFakeCode(live)
	baselineFlush(t, live, f)
	err := live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item)
	var capErr *livesync.BudgetCapacityError
	if !errors.As(err, &capErr) {
		t.Fatalf("a budget refusal must surface as a hold: %v", err)
	}
	task := mustBaselineTask(t, live, f)
	if task.Checkpoint.Code == nil || task.Downgrade != "" || len(hub.puts) != 0 {
		t.Fatal("a budget hold must keep the code evidence and send nothing")
	}
	store.fail = nil
	if err := live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item); err != nil {
		t.Fatal(err)
	}
	if len(hub.puts) != 1 || hub.puts[0].Checkpoint.Code == nil {
		t.Fatal("the released put must carry the code binding")
	}
}

func TestBaselineMissingCodeDropsOnceBeforePut(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 3)
	hub := &baselineHub{growthHub: f.hub}
	store := &baselineStore{t: t, inner: newRecordingStore(), fail: func(string) error { return errBaselineNetwork }}
	live := baselineLive(t, f, hub, store, new(int))
	withFakeCode(live)
	baselineFlush(t, live, f)
	_ = live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item)
	bundle := ""
	for _, o := range mustBaselineTask(t, live, f).Objects {
		if o.Kind == baselineKindCodeBundle {
			bundle = o.Path
		}
	}
	if err := os.Remove(bundle); err != nil {
		t.Fatal(err)
	}
	hub.onPut = func(lineage.Request) {
		if task := mustBaselineTask(t, live, f); task.Downgrade == "" {
			t.Fatal("the downgrade must be recorded before the put is sent")
		}
	}
	okStore := &baselineStore{t: t, inner: newRecordingStore()}
	restarted := baselineLive(t, f, hub, okStore, new(int))
	withFakeCode(restarted)
	if err := restarted.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item); err != nil {
		t.Fatal(err)
	}
	if len(hub.puts) != 1 || hub.puts[0].Checkpoint.Code != nil || hub.puts[0].Checkpoint.Recoverability != "partial" {
		t.Fatalf("the missing code must be dropped once, with partial recoverability: %+v", hub.puts[0].Checkpoint)
	}
}

func TestBaselineLeaseChangeRetiresWithoutOldClaim(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 3)
	hub := &baselineHub{growthHub: f.hub}
	captures := new(int)
	store := &baselineStore{t: t, inner: newRecordingStore(), fail: failKind(agentstate.KindManifest, errBaselineNetwork)}
	live := baselineLive(t, f, hub, store, captures)
	baselineFlush(t, live, f)
	if err := live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item); err == nil {
		t.Fatal("the manifest upload must fail")
	}
	f.hub.state.Epoch = 2
	f.hub.state.Lease = &lineage.Lease{Claim: lineage.Claim{LeaseID: "L-next", Epoch: 2, Runtime: f.rt, CopyID: f.copy.ID}, Mode: "observed", RunID: "run-next"}
	if err := live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item); !errors.Is(err, errBaselineRetired) {
		t.Fatalf("a changed lease must retire the task: %v", err)
	}
	if _, ok, _ := live.loadBaselineTask(f.hub.state.ID); ok || len(hub.puts) != 0 || baselineHasLedger(t, live, f) {
		t.Fatal("retirement must remove the task, send nothing and write no ledger")
	}
	fresh := baselineLive(t, f, hub, newRecordingStore(), captures)
	if err := fresh.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item); err != nil {
		t.Fatalf("the new lease starts one new capture: %v", err)
	}
	if *captures != 2 || len(hub.puts) != 1 || hub.puts[0].Claim.LeaseID != "L-next" {
		t.Fatalf("captures=%d puts=%d: the new capture must use only the new claim", *captures, len(hub.puts))
	}
}

func TestBaselineLedgerCrashAfterSaveCleansWithoutRecapture(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 3)
	hub := &baselineHub{growthHub: f.hub}
	captures := new(int)
	live := baselineLive(t, f, hub, newRecordingStore(), captures)
	baselineFlush(t, live, f)
	errCrash := errors.New("crash after ledger save")
	baselineHook = func(stage string) error {
		if stage == "ledger-saved" {
			return errCrash
		}
		return nil
	}
	err := live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item)
	baselineHook = nil
	if !errors.Is(err, errCrash) || !baselineHasLedger(t, live, f) {
		t.Fatalf("the crash point must leave the ledger saved: %v", err)
	}
	restarted := baselineLive(t, f, hub, newRecordingStore(), captures)
	if err := restarted.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item); err != nil {
		t.Fatalf("an exact committed ledger must clean up: %v", err)
	}
	if *captures != 1 || len(hub.puts) != 1 {
		t.Fatalf("captures=%d puts=%d: cleanup must not recapture or resend", *captures, len(hub.puts))
	}
	if _, ok, _ := restarted.loadBaselineTask(f.hub.state.ID); ok {
		t.Fatal("cleanup must remove the task")
	}
}

func TestBaselineUnrelatedLedgerBlocksWithoutOverwrite(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 3)
	hub := &baselineHub{growthHub: f.hub}
	store := &baselineStore{t: t, inner: newRecordingStore(), fail: failKind(agentstate.KindManifest, errBaselineNetwork)}
	live := baselineLive(t, f, hub, store, new(int))
	baselineFlush(t, live, f)
	_ = live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item)
	unrelated := livesync.Ledger{Baseline: livesync.Baseline{CheckpointID: "checkpoint-unrelated", ManifestSHA256: strings.Repeat("f", 64)}, Offset: 1, PrefixSHA256: strings.Repeat("a", 64)}
	if err := (livesync.LedgerStore{Dir: live.dir}).Save(f.hub.state.ID, unrelated); err != nil {
		t.Fatal(err)
	}
	restarted := baselineLive(t, f, hub, newRecordingStore(), new(int))
	if err := restarted.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item); !errors.Is(err, errBaselineBlocked) {
		t.Fatalf("an unrelated ledger must block: %v", err)
	}
	ledger := mustLedger(t, restarted, f)
	if ledger.Baseline.CheckpointID != "checkpoint-unrelated" || len(hub.puts) != 0 {
		t.Fatal("an unrelated ledger must not be replaced or receive a put")
	}
	if _, ok, _ := restarted.loadBaselineTask(f.hub.state.ID); !ok {
		t.Fatal("a blocked task must stay")
	}
}

func TestBaselineHubBehindWaitsForCanonicalWithoutPut(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 3)
	hub := &baselineHub{growthHub: f.hub}
	live := baselineLive(t, f, hub, newRecordingStore(), new(int))
	baselineFlush(t, live, f)
	appendRecord(t, f, "fourth record not yet in the Hub")
	err := live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item)
	if !errors.Is(err, lineage.ErrCheckpointLag) || len(hub.puts) != 0 || !live.trackOf(f.hub.state.ID).canonMore {
		t.Fatalf("a cut ahead of the Hub must wait without a put: %v puts=%d", err, len(hub.puts))
	}
	baselineFlush(t, live, f)
	if err := live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item); err != nil {
		t.Fatalf("after canonical catch-up the baseline must commit: %v", err)
	}
	if len(hub.puts) != 1 {
		t.Fatalf("puts=%d, want exactly one after catch-up", len(hub.puts))
	}
}

func TestBaselineOlderMatchingHeadAccepted(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 3)
	hub := &baselineHub{growthHub: f.hub}
	store := &baselineStore{t: t, inner: newRecordingStore(), fail: failKind(agentstate.KindManifest, errBaselineNetwork)}
	live := baselineLive(t, f, hub, store, new(int))
	baselineFlush(t, live, f)
	_ = live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item)
	cut := mustBaselineTask(t, live, f).Checkpoint.CoversThrough
	appendRecord(t, f, "record that moved the Hub head past the cut")
	baselineFlush(t, live, f)
	if f.hub.state.HistoryHead.Records <= cut.Records {
		t.Fatal("fixture must advance the Hub head past the frozen cut")
	}
	restarted := baselineLive(t, f, hub, newRecordingStore(), new(int))
	if err := restarted.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item); err != nil {
		t.Fatalf("a matching older prefix must be accepted: %v", err)
	}
	if got := mustLedger(t, restarted, f).Baseline.CheckpointID; got == "" || len(hub.puts) != 1 {
		t.Fatalf("ledger must name the stored package, puts=%d", len(hub.puts))
	}
}

func TestBaselineRefusedHeldWithoutResend(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 3)
	hub := &baselineHub{growthHub: f.hub, refuse: lineage.ErrConflict}
	live := baselineLive(t, f, hub, newRecordingStore(), new(int))
	baselineFlush(t, live, f)
	if err := live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item); !errors.Is(err, errBaselineRefused) {
		t.Fatalf("a content refusal must hold the task: %v", err)
	}
	if err := live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item); !errors.Is(err, errBaselineRefused) {
		t.Fatalf("a refused task must stay held: %v", err)
	}
	if len(hub.puts) != 1 || baselineHasLedger(t, live, f) || !live.pendingBaselineTask(f.hub.state.ID) {
		t.Fatalf("puts=%d: a refused candidate must not be resent and must keep the lineage pending", len(hub.puts))
	}
}

func TestBaselineUnknownVersionFailsClosed(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 3)
	hub := &baselineHub{growthHub: f.hub}
	captures := new(int)
	live := baselineLive(t, f, hub, newRecordingStore(), captures)
	baselineFlush(t, live, f)
	path := live.baselineTaskPath(f.hub.state.ID)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"version":99,"lineageId":"` + f.hub.state.ID + `"}`)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if !live.pendingBaselineTask(f.hub.state.ID) {
		t.Fatal("an unknown-version task must count as backlog")
	}
	if err := live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item); err == nil {
		t.Fatal("an unknown-version task must fail closed")
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, raw) || *captures != 0 || len(hub.puts) != 0 {
		t.Fatal("an unknown-version task must not be overwritten, recaptured or sent")
	}
}

func TestBaselineSendDeltaResumesPendingTaskWithoutRecapture(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 3)
	hub := &baselineHub{growthHub: f.hub}
	captures := new(int)
	store := &baselineStore{t: t, inner: newRecordingStore(), fail: failKind(agentstate.KindManifest, errBaselineNetwork)}
	live := baselineLive(t, f, hub, store, captures)
	baselineFlush(t, live, f)
	_ = live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item)
	restarted := baselineLive(t, f, hub, newRecordingStore(), captures)
	if err := restarted.sendDelta(ctx, "tok", restarted.store, f.hub.state, f.copy, f.item); err != nil {
		t.Fatalf("sendDelta must resume the pending baseline: %v", err)
	}
	if *captures != 1 || len(hub.puts) != 1 || !baselineHasLedger(t, restarted, f) {
		t.Fatalf("captures=%d puts=%d: the pending task must finish before any delta planning", *captures, len(hub.puts))
	}
}

// A native object corrupted before its first verification is held, and nothing is
// uploaded for it.
func TestBaselineCorruptNativeObjectHoldsWithoutUpload(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 3)
	hub := &baselineHub{growthHub: f.hub}
	store := &baselineStore{t: t, inner: newRecordingStore()}
	live := baselineLive(t, f, hub, store, new(int))
	baselineFlush(t, live, f)
	corrupted := false
	hub.beforeSnapshot = func() {
		if corrupted {
			return
		}
		task, ok, err := live.loadBaselineTask(f.hub.state.ID)
		if err != nil || !ok {
			return
		}
		for _, o := range task.Objects {
			if o.Kind != agentstate.KindManifest && !isBaselineCodeKind(o.Kind) && !o.Verified {
				if err := os.WriteFile(o.Path, []byte("corrupt"), 0o600); err != nil {
					t.Fatal(err)
				}
				corrupted = true
				return
			}
		}
	}
	if err := live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item); !errors.Is(err, errBaselineHeld) {
		t.Fatalf("a native object corrupt before verification must hold: %v", err)
	}
	if !corrupted || len(store.kinds) != 0 || len(hub.puts) != 0 || !live.pendingBaselineTask(f.hub.state.ID) {
		t.Fatalf("a held native object must not be uploaded or put: corrupted=%v kinds=%v puts=%d", corrupted, store.kinds, len(hub.puts))
	}
}

// A native object that verified, then changed before its upload is caught by the
// digest the store returns. The task holds, and no put is sent.
func TestBaselinePostVerifyCorruptionFailsDigestCheck(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 3)
	hub := &baselineHub{growthHub: f.hub}
	store := &baselineStore{t: t, inner: newRecordingStore(), fail: func(string) error { return errBaselineNetwork }}
	live := baselineLive(t, f, hub, store, new(int))
	baselineFlush(t, live, f)
	_ = live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item)
	native := ""
	for _, o := range mustBaselineTask(t, live, f).Objects {
		if o.Kind != agentstate.KindManifest && !isBaselineCodeKind(o.Kind) {
			native = o.Path
			break
		}
	}
	if err := os.WriteFile(native, []byte("corrupt after verification"), 0o600); err != nil {
		t.Fatal(err)
	}
	okStore := &baselineStore{t: t, inner: newRecordingStore()}
	restarted := baselineLive(t, f, hub, okStore, new(int))
	if err := restarted.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item); !errors.Is(err, livesync.ErrObjectDigest) {
		t.Fatalf("a changed object must fail the returned digest check: %v", err)
	}
	if len(hub.puts) != 0 || !restarted.pendingBaselineTask(f.hub.state.ID) {
		t.Fatal("a digest mismatch must hold the task without a put")
	}
}
