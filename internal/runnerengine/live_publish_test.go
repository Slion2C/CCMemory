package runnerengine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/transport/hubclient"
)

// The live publish reaches the liveHub's protocol endpoint with the device token,
// and its receipt is required to match the batch.
func TestLivePublishWiresClientToHubEndpoint(t *testing.T) {
	var got lineage.Request
	var auth string
	receiptBatch := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/hub/protocol/actions" {
			http.Error(w, "wrong route", http.StatusNotFound)
			return
		}
		auth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		batch := got.Live.BatchID
		if receiptBatch != "" {
			batch = receiptBatch
		}
		_ = json.NewEncoder(w).Encode(lineage.Result{Live: &lineage.LiveReceipt{
			Kind: got.Live.Kind, BatchID: batch, Authority: lineage.AuthorityHistoryOnly,
		}})
	}))
	defer server.Close()

	l := &LiveSync{dir: t.TempDir(), budgetMax: 1 << 30, publisher: &hubclient.ControlClient{HubURL: server.URL}}
	q := lineage.Request{
		Version: lineage.Version, Action: "live.publish", RequestID: "req-http", LineageID: "lin-http",
		Live: lineage.NewLivePublish(lineage.KindProjection, "batch-http", []byte(`{"schema":"history-projection/v1"}`), false, ""),
	}
	if err := l.publishFunc("device-token")(context.Background(), q); err != nil {
		t.Fatalf("publish over HTTP: %v", err)
	}
	if auth != "Bearer device-token" {
		t.Fatalf("Authorization = %q", auth)
	}
	if got.Action != "live.publish" || got.RequestID != "req-http" || got.Live.BatchID != "batch-http" || got.Live.Kind != lineage.KindProjection {
		t.Fatalf("request on the wire = %+v", got)
	}
	if !bytes.Equal(got.Live.Manifest, q.Live.Manifest) {
		t.Fatalf("manifest bytes changed on the wire: %q", got.Live.Manifest)
	}

	// A receipt for another batch is not an acknowledgement of this one.
	receiptBatch = "some-other-batch"
	if err := l.publishFunc("device-token")(context.Background(), q); !errors.Is(err, lineage.ErrLiveReceipt) {
		t.Fatalf("mismatched receipt must be a receipt mismatch, got %v", err)
	}
}

// Without a baseline checkpoint the projection cannot be published, and nothing is
// The projection is an independent history-only channel. Its first envelope is
// published with no native checkpoint and no bootstrap, so text reaches the liveHub
// within the projection window. Only projection objects are uploaded. The native
// JSONL is never uploaded by the projection.
func TestLiveProjectionStartsWithoutNativeBaseline(t *testing.T) {
	f := newPersistFixture(t, 3)
	live := f.liveFor(t)
	store := newRecordingStore()
	live.store = store
	ctx := context.Background()
	t0 := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)

	if err := live.syncLease(ctx, t0, "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatal(err)
	}
	// The delta step still needs a baseline and reports it, but the projection runs.
	err := live.syncLease(ctx, t0.Add(2*time.Minute), "tok", f.hub.snapshot(), f.hub.state)
	if !errors.Is(err, ErrNeedBaseline) {
		t.Fatalf("delta should still report the missing baseline, got %v", err)
	}
	proj, err := livesync.ProjectionStore{Dir: live.dir}.LoadState(f.hub.state.ID)
	if err != nil || proj.Offset != mustSize(t, f.file) {
		t.Fatalf("projection did not start without a baseline: offset %d err %v file %d", proj.Offset, err, mustSize(t, f.file))
	}
	if len(f.hub.livePublishes) == 0 {
		t.Fatal("projection must publish without a baseline")
	}
	for _, q := range f.hub.livePublishes {
		if q.Live.Kind != lineage.KindProjection || q.Live.BaselineCheckpointID != "" {
			t.Fatalf("only a baseline-free projection may be published: %+v", q.Live)
		}
	}
	if len(f.hub.checkpoints) != 0 {
		t.Fatal("projection must not create a native checkpoint")
	}
	for _, obj := range store.objects {
		if obj.kind != livesync.ProjectionKind {
			t.Fatalf("projection uploaded a %s object; native bytes must not travel", obj.kind)
		}
	}
}

// Each round publishes its projection and delta with the liveHub. Cursors move only
// after the receipt, and the publish carries no canonical lines or head move.
func TestLivePublishAdvancesCursorsOnlyAfterReceipt(t *testing.T) {
	f := newPersistFixture(t, 3)
	f.cfg.LiveBootstrap = true
	live := f.liveFor(t)
	live.store = newRecordingStore()
	ctx := context.Background()
	t0 := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)
	captureBaselineFor(t, ctx, live, f, t0)

	appendRecord(t, f, "round one question about the build")
	now := t0.Add(4 * time.Minute)
	if err := live.syncLease(ctx, now, "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatal(err)
	}
	if err := live.syncLease(ctx, now.Add(2*time.Minute), "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatalf("round publish: %v", err)
	}

	fileSize := mustSize(t, f.file)
	ledger, ok, err := livesync.LedgerStore{Dir: live.dir}.Load(f.hub.state.ID)
	if err != nil || !ok || ledger.Offset != fileSize {
		t.Fatalf("delta cursor %d (ok=%v err=%v), file %d", ledger.Offset, ok, err, fileSize)
	}
	proj, err := livesync.ProjectionStore{Dir: live.dir}.LoadState(f.hub.state.ID)
	if err != nil || proj.Offset != fileSize {
		t.Fatalf("projection cursor %d (err=%v), file %d", proj.Offset, err, fileSize)
	}
	if len(f.hub.livePublishes) == 0 {
		t.Fatal("cursors moved without any live.publish")
	}
	for _, q := range f.hub.livePublishes {
		if len(q.Lines) != 0 || q.ResultingHead != (lineage.Head{}) {
			t.Fatalf("live publish must not carry canonical lines or move the head: %+v", q)
		}
		var m struct {
			Canonical bool `json:"canonical"`
		}
		if err := json.Unmarshal(q.Live.Manifest, &m); err != nil || m.Canonical {
			t.Fatalf("live manifest must not claim canonical history: %v", err)
		}
	}
	if pending, _ := (livesync.TaskStore{Dir: filepath.Join(live.dir, "deltas")}).Load(); len(pending) != 0 {
		t.Fatalf("published deltas must not stay pending: %d", len(pending))
	}
}

// A lost receipt leaves the delta cursor where it was. The next tick replays the
// same persisted request, with the same batch ID and bytes, and then commits.
func TestLivePublishLostReceiptReplaysSameBatch(t *testing.T) {
	f := newPersistFixture(t, 3)
	f.cfg.LiveBootstrap = true
	live := f.liveFor(t)
	// Receipt handling is under test here, not the projection timing: pin the
	// batching policy so this case stays independent of the production default.
	live.projDB = livesync.NewDebounce(livesync.DefaultProjectionQuiet)
	live.store = newRecordingStore()
	ctx := context.Background()
	t0 := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)
	captureBaselineFor(t, ctx, live, f, t0)
	baselineOffset := mustLedger(t, live, f).Offset

	appendRecord(t, f, "question whose receipt is lost")
	f.hub.loseLiveAcks = 1
	now := t0.Add(4 * time.Minute)
	if err := live.syncLease(ctx, now, "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatal(err)
	}
	if err := live.syncLease(ctx, now.Add(2*time.Minute), "tok", f.hub.snapshot(), f.hub.state); err == nil {
		t.Fatal("a lost receipt must surface as an error")
	}
	if got := mustLedger(t, live, f).Offset; got != baselineOffset {
		t.Fatalf("delta cursor moved to %d without a receipt (was %d)", got, baselineOffset)
	}

	if err := live.syncLease(ctx, now.Add(6*time.Minute), "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatalf("replay tick: %v", err)
	}
	if got := mustLedger(t, live, f).Offset; got != mustSize(t, f.file) {
		t.Fatalf("delta cursor %d after replay, file %d", got, mustSize(t, f.file))
	}

	byBatch := map[string][]lineage.Request{}
	for _, q := range f.hub.livePublishes {
		byBatch[q.Live.BatchID] = append(byBatch[q.Live.BatchID], q)
	}
	replayed := false
	for batch, reqs := range byBatch {
		if len(reqs) < 2 {
			continue
		}
		replayed = true
		first, second := reqs[0], reqs[1]
		if !bytes.Equal(first.Live.Manifest, second.Live.Manifest) || first.RequestID != second.RequestID {
			t.Fatalf("replay of %s must resend identical bytes and request", batch)
		}
	}
	if !replayed {
		t.Fatal("the lost delta receipt must be replayed under the same batch ID")
	}
}

// captureBaselineFor observes the transcript, then lets the quiet period pass so
// the baseline is captured and the first projection is published.
func captureBaselineFor(t *testing.T, ctx context.Context, live *LiveSync, f persistFixture, t0 time.Time) {
	t.Helper()
	if err := live.syncLease(ctx, t0, "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatal(err)
	}
	if err := live.syncLease(ctx, t0.Add(2*time.Minute), "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatalf("baseline round: %v", err)
	}
}

// appendRecord adds one user record to the native transcript.
func appendRecord(t *testing.T, f persistFixture, text string) {
	t.Helper()
	cwd := filepath.Join(f.item.Home, "work")
	line := claudeLine(t, cwd, "user", text) + "\n"
	fh, err := os.OpenFile(f.file, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	if _, err := fh.WriteString(line); err != nil {
		t.Fatal(err)
	}
}

// A pending delta whose replay fails must not stop projection. The replay error is
// returned, and the new delta plan waits, because it would start at the same cursor.
func TestReplayFailureDoesNotBlockProjection(t *testing.T) {
	f := newPersistFixture(t, 3)
	f.cfg.LiveBootstrap = true
	live := f.liveFor(t)
	// Receipt handling is under test here, not the projection timing: pin the
	// batching policy so this case stays independent of the production default.
	live.projDB = livesync.NewDebounce(livesync.DefaultProjectionQuiet)
	live.store = newRecordingStore()
	ctx := context.Background()
	t0 := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)
	captureBaselineFor(t, ctx, live, f, t0)
	baselineOffset := mustLedger(t, live, f).Offset

	// Round one: the delta publish loses its receipt, so the delta stays pending.
	appendRecord(t, f, "round one")
	f.hub.loseLiveAcks = 1
	if err := live.syncLease(ctx, t0.Add(4*time.Minute), "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatal(err)
	}
	if err := live.syncLease(ctx, t0.Add(6*time.Minute), "tok", f.hub.snapshot(), f.hub.state); err == nil {
		t.Fatal("the lost delta receipt must be reported")
	}

	// Round two: the replay of the pending delta fails on the observe tick and again
	// on the due tick, before the liveHub applies it. The projection publish on the due
	// tick succeeds, because the failures are used up.
	appendRecord(t, f, "round two")
	f.hub.failLiveSends = 2
	if err := live.syncLease(ctx, t0.Add(8*time.Minute), "tok", f.hub.snapshot(), f.hub.state); err == nil {
		t.Fatal("the failed replay must be reported on the observe tick")
	}
	if err := live.syncLease(ctx, t0.Add(10*time.Minute), "tok", f.hub.snapshot(), f.hub.state); err == nil {
		t.Fatal("the failed replay must be reported on the due tick")
	}

	proj, err := livesync.ProjectionStore{Dir: live.dir}.LoadState(f.hub.state.ID)
	if err != nil || proj.Offset != mustSize(t, f.file) {
		t.Fatalf("projection blocked by the delta replay: offset %d (err %v), file %d", proj.Offset, err, mustSize(t, f.file))
	}
	if got := mustLedger(t, live, f).Offset; got != baselineOffset {
		t.Fatalf("delta cursor moved to %d while its replay was failing", got)
	}
	if pending, _ := (livesync.TaskStore{Dir: filepath.Join(live.dir, "deltas")}).Load(); len(pending) == 0 {
		t.Fatal("the unacknowledged delta must stay pending")
	}
}

// A receipt that names the wrong authority or claims canonical history is
// transient. The projection stays pending with its request, and the next tick
// replays the same RequestID, batch ID and bytes.
func TestLiveReceiptMismatchKeepsPendingAndReplays(t *testing.T) {
	f := newPersistFixture(t, 3)
	f.cfg.LiveBootstrap = true
	live := f.liveFor(t)
	// Receipt handling is under test here, not the projection timing: pin the
	// batching policy so this case stays independent of the production default.
	live.projDB = livesync.NewDebounce(livesync.DefaultProjectionQuiet)
	live.store = newRecordingStore()
	ctx := context.Background()
	t0 := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)
	captureBaselineFor(t, ctx, live, f, t0)
	ps := livesync.ProjectionStore{Dir: live.dir}
	before, _ := ps.LoadState(f.hub.state.ID)

	appendRecord(t, f, "question with a bad receipt")
	f.hub.badReceipt = func(r *lineage.LiveReceipt) {
		if r.Kind == lineage.KindProjection {
			r.Authority = lineage.AuthorityPartial
		} else {
			r.Canonical = true
		}
	}
	err := live.syncLease(ctx, t0.Add(4*time.Minute), "tok", f.hub.snapshot(), f.hub.state)
	if err != nil {
		t.Fatal(err)
	}
	err = live.syncLease(ctx, t0.Add(6*time.Minute), "tok", f.hub.snapshot(), f.hub.state)
	if !errors.Is(err, lineage.ErrLiveReceipt) {
		t.Fatalf("bad receipts must be reported as receipt mismatches, got %v", err)
	}
	if errors.Is(err, lineage.ErrConflict) || errors.Is(err, lineage.ErrFenced) {
		t.Fatal("a receipt mismatch must not look like a liveHub refusal")
	}
	after, _ := ps.LoadState(f.hub.state.ID)
	if after.Offset != before.Offset {
		t.Fatalf("projection cursor moved on a bad receipt: %d -> %d", before.Offset, after.Offset)
	}
	if _, _, ok, _ := ps.LoadPending(f.hub.state.ID); !ok {
		t.Fatal("a bad receipt must keep the pending envelope")
	}
	if pending, _ := (livesync.TaskStore{Dir: filepath.Join(live.dir, "deltas")}).Load(); len(pending) != 1 {
		t.Fatalf("a bad receipt must keep the delta task: %d", len(pending))
	}

	f.hub.badReceipt = nil
	if err := live.syncLease(ctx, t0.Add(8*time.Minute), "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatalf("replay with a correct receipt: %v", err)
	}
	if err := live.syncLease(ctx, t0.Add(10*time.Minute), "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatalf("second tick: %v", err)
	}
	if got, _ := ps.LoadState(f.hub.state.ID); got.Offset != mustSize(t, f.file) {
		t.Fatalf("projection offset %d after replay, file %d", got.Offset, mustSize(t, f.file))
	}

	sends := map[string][]lineage.Request{}
	for _, q := range f.hub.livePublishes {
		if q.Live.Kind == lineage.KindProjection {
			sends[q.Live.BatchID] = append(sends[q.Live.BatchID], q)
		}
	}
	replayed := false
	for batch, reqs := range sends {
		if len(reqs) < 2 {
			continue
		}
		replayed = true
		first, second := reqs[0], reqs[len(reqs)-1]
		if first.RequestID != second.RequestID || !bytes.Equal(first.Live.Manifest, second.Live.Manifest) {
			t.Fatalf("replay of %s must reuse the same RequestID and manifest bytes", batch)
		}
	}
	if !replayed {
		t.Fatal("the projection batch with the bad receipt must be sent again")
	}
}

// A delta task written before live.publish was persisted has no request. It is
// discarded, the cursor stays where it was, and the next plan publishes the delta.
// The lineage must not stay blocked by it.
func TestLegacyDeltaTaskWithoutPublishIsDiscarded(t *testing.T) {
	f := newPersistFixture(t, 3)
	f.cfg.LiveBootstrap = true
	live := f.liveFor(t)
	// Receipt handling is under test here, not the projection timing: pin the
	// batching policy so this case stays independent of the production default.
	live.projDB = livesync.NewDebounce(livesync.DefaultProjectionQuiet)
	live.store = newRecordingStore()
	ctx := context.Background()
	t0 := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)
	captureBaselineFor(t, ctx, live, f, t0)

	appendRecord(t, f, "record behind a legacy task")
	f.hub.loseLiveAcks = 1
	if err := live.syncLease(ctx, t0.Add(4*time.Minute), "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatal(err)
	}
	_ = live.syncLease(ctx, t0.Add(6*time.Minute), "tok", f.hub.snapshot(), f.hub.state)

	ts := livesync.TaskStore{Dir: filepath.Join(live.dir, "deltas")}
	tasks, err := ts.Load()
	if err != nil || len(tasks) != 1 {
		t.Fatalf("want one pending delta: %d %v", len(tasks), err)
	}
	legacy := tasks[0]
	// A task written before this change: no publish request, no local version and
	// no dependency-object cursor. Keep every other byte as the old format had it.
	legacy.Publish = nil
	legacy.LocalVersion = 0
	legacy.DependencyObjects = nil
	if err := ts.Save(legacy); err != nil {
		t.Fatal(err)
	}

	for _, minutes := range []int{8, 10} {
		if err := live.syncLease(ctx, t0.Add(time.Duration(minutes)*time.Minute), "tok", f.hub.snapshot(), f.hub.state); err != nil {
			t.Fatalf("tick at +%dm must not stay blocked: %v", minutes, err)
		}
	}
	if got := mustLedger(t, live, f).Offset; got != mustSize(t, f.file) {
		t.Fatalf("delta cursor %d, file %d: the legacy task blocked the lineage", got, mustSize(t, f.file))
	}
	if pending, _ := ts.Load(); len(pending) != 0 {
		t.Fatalf("no task may stay pending: %d", len(pending))
	}
}

// An HTTP 200 without a live receipt is transient. It must not be reported as the
// liveHub's protocol_conflict, because that would discard the batch.
func TestMissingReceiptIsNotAHubRefusal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()
	l := &LiveSync{dir: t.TempDir(), budgetMax: 1 << 30, publisher: &hubclient.ControlClient{HubURL: server.URL}}
	q := lineage.Request{Version: lineage.Version, Action: "live.publish", RequestID: "req-none", LineageID: "lin",
		Live: lineage.NewLivePublish(lineage.KindDelta, "batch-none", []byte(`{"x":1}`), false, "")}
	err := l.publishFunc("tok")(context.Background(), q)
	if !errors.Is(err, lineage.ErrLiveReceipt) || refused(err) {
		t.Fatalf("a missing receipt must be transient, got %v (refused=%v)", err, refused(err))
	}
}

// Only the liveHub's own refusals and fence failures discard a batch. Transport
// failures, receipt mismatches and budget refusals keep it for a replay.
func TestRefusedClassification(t *testing.T) {
	keep := []error{
		lineage.ErrLiveReceipt,
		fmt.Errorf("%w：权限不符", lineage.ErrLiveReceipt),
		ErrLiveBudget,
		errUnitYield,
		fmt.Errorf("upload paused: %w", errUnitYield),
		errors.New("connection reset"),
	}
	for _, err := range keep {
		if refused(err) {
			t.Fatalf("%v must keep the pending batch", err)
		}
	}
	discard := []error{lineage.ErrConflict, lineage.ErrFenced, livesync.ErrFenceChanged, livesync.ErrHeadRegressed}
	for _, err := range discard {
		if !refused(err) {
			t.Fatalf("%v must discard the pending batch", err)
		}
	}
}

// The receipt must carry the authority the Runner sent, and it may not claim
// canonical history or recoverability, for either kind.
func TestCheckReceiptRequiresHistoryOnlyOrPartial(t *testing.T) {
	proj := lineage.NewLivePublish(lineage.KindProjection, "b1", []byte(`{}`), false, "")
	delta := lineage.NewLivePublish(lineage.KindDelta, "b2", []byte(`{}`), false, "")
	cases := []struct {
		name string
		l    *lineage.LivePublish
		rec  lineage.LiveReceipt
		ok   bool
	}{
		{"projection ok", proj, lineage.LiveReceipt{Kind: "projection", BatchID: "b1", Authority: lineage.AuthorityHistoryOnly}, true},
		{"projection with partial authority", proj, lineage.LiveReceipt{Kind: "projection", BatchID: "b1", Authority: lineage.AuthorityPartial}, false},
		{"projection claims canonical", proj, lineage.LiveReceipt{Kind: "projection", BatchID: "b1", Authority: lineage.AuthorityHistoryOnly, Canonical: true}, false},
		{"projection claims recoverable", proj, lineage.LiveReceipt{Kind: "projection", BatchID: "b1", Authority: lineage.AuthorityHistoryOnly, Recoverable: true}, false},
		{"projection empty receipt", proj, lineage.LiveReceipt{}, false},
		{"delta ok", delta, lineage.LiveReceipt{Kind: "delta", BatchID: "b2", Authority: lineage.AuthorityPartial}, true},
		{"delta with history-only authority", delta, lineage.LiveReceipt{Kind: "delta", BatchID: "b2", Authority: lineage.AuthorityHistoryOnly}, false},
		{"delta claims canonical", delta, lineage.LiveReceipt{Kind: "delta", BatchID: "b2", Authority: lineage.AuthorityPartial, Canonical: true}, false},
		{"other batch", delta, lineage.LiveReceipt{Kind: "delta", BatchID: "other", Authority: lineage.AuthorityPartial}, false},
	}
	for _, c := range cases {
		err := checkReceipt(c.l, c.rec)
		if (err == nil) != c.ok {
			t.Fatalf("%s: err = %v, want ok=%v", c.name, err, c.ok)
		}
		if err != nil && !errors.Is(err, lineage.ErrLiveReceipt) {
			t.Fatalf("%s: a receipt mismatch must wrap ErrLiveReceipt: %v", c.name, err)
		}
	}
}

func mustLedger(t *testing.T, live *LiveSync, f persistFixture) livesync.Ledger {
	t.Helper()
	ledger, ok, err := livesync.LedgerStore{Dir: live.dir}.Load(f.hub.state.ID)
	if err != nil || !ok {
		t.Fatalf("ledger missing: ok=%v err=%v", ok, err)
	}
	return ledger
}
