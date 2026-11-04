package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

// The live publish reaches the Hub's protocol endpoint with the device token,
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

	l := &liveSync{dir: t.TempDir(), budgetMax: 1 << 30, publisher: &hubclient.ControlClient{HubURL: server.URL}}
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
	if err := l.publishFunc("device-token")(context.Background(), q); !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("mismatched receipt must be a conflict, got %v", err)
	}
}

// Without a baseline checkpoint the projection cannot be published, and nothing is
// uploaded or sent. Live capture waits for the baseline.
func TestLiveProjectionWaitsForBaselineBeforeUpload(t *testing.T) {
	f := newPersistFixture(t, 3)
	live := f.liveFor(t)
	store := newRecordingStore()
	live.store = store
	ctx := context.Background()
	t0 := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)

	if err := live.syncLease(ctx, t0, "tok", f.hub.snapshot(), f.hub.state); err != nil {
		t.Fatal(err)
	}
	err := live.syncLease(ctx, t0.Add(2*time.Minute), "tok", f.hub.snapshot(), f.hub.state)
	if !errors.Is(err, errNeedBaseline) {
		t.Fatalf("want errNeedBaseline, got %v", err)
	}
	if len(store.objects) != 0 || len(f.hub.livePublishes) != 0 {
		t.Fatalf("nothing may be uploaded or published before a baseline: objects=%d publishes=%d", len(store.objects), len(f.hub.livePublishes))
	}
}

// Each round publishes its projection and delta with the Hub. Cursors move only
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
	live.store = newRecordingStore()
	ctx := context.Background()
	t0 := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)
	captureBaselineFor(t, ctx, live, f, t0)
	baselineOffset := mustLedger(t, live, f).Offset

	appendRecord(t, f, "question whose receipt is lost")
	f.hub.loseLiveAck = true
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
func captureBaselineFor(t *testing.T, ctx context.Context, live *liveSync, f persistFixture, t0 time.Time) {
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

func mustLedger(t *testing.T, live *liveSync, f persistFixture) livesync.Ledger {
	t.Helper()
	ledger, ok, err := livesync.LedgerStore{Dir: live.dir}.Load(f.hub.state.ID)
	if err != nil || !ok {
		t.Fatalf("ledger missing: ok=%v err=%v", ok, err)
	}
	return ledger
}
