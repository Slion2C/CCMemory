package runnerengine

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"agentrepo/internal/agentstate"
	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions/lineage"
)

// testScheduledUnitsMax bounds every scheduled loop, so a stuck baseline fails
// instead of hanging the test.
const testScheduledUnitsMax = 64

// runScheduledBaseline runs one scheduled unit of captureBaseline. A unit that queued
// a preparation returns errUnitYield without waiting for it.
func runScheduledBaseline(ctx context.Context, live *LiveSync, f persistFixture) error {
	live.unitLimit, live.unitSpent = liveMaxUnitBytes, 0
	live.sched.active, live.sched.requests = true, 0
	defer func() { live.unitLimit, live.sched.active, live.sched.requests = 0, false, 0 }()
	return live.captureBaseline(ctx, "tok", f.hub.state, f.copy, f.item)
}

// stepScheduledBaseline runs one scheduled unit. When the unit yields, it waits for
// the preparations the unit queued, as the next tick would find them finished. Any
// other error is returned unchanged.
func stepScheduledBaseline(t *testing.T, live *LiveSync, f persistFixture) error {
	t.Helper()
	ctx := context.Background()
	err := runScheduledBaseline(ctx, live, f)
	if errors.Is(err, errUnitYield) {
		if werr := live.waitPreparations(ctx); werr != nil {
			t.Fatal(werr)
		}
	}
	return err
}

// untilPutAnswered runs scheduled units until the checkpoint.put has been sent. The
// unit that sends it queues the ledger preparation and yields, so the preparation
// has finished when this returns.
func untilPutAnswered(t *testing.T, live *LiveSync, f persistFixture, hub *baselineHub) {
	t.Helper()
	for i := 0; len(hub.puts) == 0; i++ {
		if i == testScheduledUnitsMax {
			t.Fatal("the put was never sent")
		}
		if err := stepScheduledBaseline(t, live, f); !errors.Is(err, errUnitYield) {
			t.Fatalf("a unit before the put must yield: %v", err)
		}
	}
}

// baselineBundleIsNext reports whether every object before the code bundle is
// acknowledged, so the next verification is the bundle's.
func baselineBundleIsNext(task baselineTask) bool {
	for _, o := range task.Objects {
		if o.Kind == baselineKindCodeBundle || o.Kind == agentstate.KindManifest {
			continue
		}
		if !o.Acked {
			return false
		}
	}
	return true
}

// Scheduled verification yields before any upload. Units that only queue work end
// with zero uploads. The unit that consumes a finished check uploads exactly one
// packet and then yields.
func TestBaselineScheduledVerifyYieldsBeforeAnyUpload(t *testing.T) {
	f := newPersistFixture(t, 3)
	hub := &baselineHub{growthHub: f.hub}
	store := &baselineStore{t: t, inner: newRecordingStore()}
	live := baselineLive(t, f, hub, store, new(int))
	baselineFlush(t, live, f)
	for i := 0; ; i++ {
		if i == testScheduledUnitsMax {
			t.Fatal("no object was uploaded")
		}
		err := stepScheduledBaseline(t, live, f)
		if !errors.Is(err, errUnitYield) {
			t.Fatalf("a scheduled unit before completion must yield: %v", err)
		}
		if len(store.kinds) == 0 {
			if len(hub.puts) != 0 {
				t.Fatalf("a put was sent before any upload: puts=%d", len(hub.puts))
			}
			continue
		}
		break
	}
	if len(store.kinds) != 1 || len(hub.puts) != 0 {
		t.Fatalf("kinds=%v puts=%d: the consuming unit must upload exactly one packet", store.kinds, len(hub.puts))
	}
	acked, verified := 0, 0
	for _, o := range mustBaselineTask(t, live, f).Objects {
		if o.Acked {
			acked++
		}
		if o.Verified {
			verified++
		}
	}
	if acked != 1 || verified != 1 {
		t.Fatalf("acked=%d verified=%d, want only the uploaded object", acked, verified)
	}
}

// A pending ledger preparation saves no stored package and no ledger. The put is not
// sent again while it is pending. Only the unit that consumes the finished result
// writes the ledger.
func TestBaselineLedgerPreparationYieldsWithoutLedgerOrResend(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 3)
	hub := &baselineHub{growthHub: f.hub}
	captures := new(int)
	live := baselineLive(t, f, hub, newRecordingStore(), captures)
	baselineFlush(t, live, f)
	pendingAfterPut := 0
	for i := 0; ; i++ {
		if i == testScheduledUnitsMax {
			t.Fatal("the scheduled baseline did not commit")
		}
		err := runScheduledBaseline(ctx, live, f)
		if err == nil {
			break
		}
		if !errors.Is(err, errUnitYield) {
			t.Fatal(err)
		}
		if len(hub.puts) == 1 {
			pendingAfterPut++
			task := mustBaselineTask(t, live, f)
			if task.State != baselinePutFrozen || task.Stored != nil || task.Ledger != nil || baselineHasLedger(t, live, f) {
				t.Fatalf("a pending ledger preparation saved state=%s", task.State)
			}
		}
		if err := live.waitPreparations(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if pendingAfterPut == 0 {
		t.Fatal("the ledger preparation never yielded after the put")
	}
	if len(hub.puts) != 1 || *captures != 1 || !baselineHasLedger(t, live, f) {
		t.Fatalf("puts=%d captures=%d: want one put, one capture and a committed ledger", len(hub.puts), *captures)
	}
}

// A lease change after the put retires the task, even though the ledger preparation
// finished under the old claim. Nothing is committed under the old claim.
func TestBaselineReplacedClaimCannotCommitPreparedLedger(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 3)
	hub := &baselineHub{growthHub: f.hub}
	live := baselineLive(t, f, hub, newRecordingStore(), new(int))
	baselineFlush(t, live, f)
	untilPutAnswered(t, live, f, hub)
	f.hub.state.Epoch = 2
	f.hub.state.Lease = &lineage.Lease{Claim: lineage.Claim{LeaseID: "L-next", Epoch: 2, Runtime: f.rt, CopyID: f.copy.ID}, Mode: "observed", RunID: "run-next"}
	if err := runScheduledBaseline(ctx, live, f); !errors.Is(err, errBaselineRetired) {
		t.Fatalf("a replaced claim must retire the prepared ledger: %v", err)
	}
	if baselineHasLedger(t, live, f) || live.pendingBaselineTask(f.hub.state.ID) || len(hub.puts) != 1 {
		t.Fatalf("retirement wrote a ledger or kept the task: puts=%d", len(hub.puts))
	}
}

// A cursor that another record changed blocks the prepared commit. The finished
// ledger never overwrites the current one.
func TestBaselineCurrentLedgerChangeBlocksPreparedCommit(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 3)
	hub := &baselineHub{growthHub: f.hub}
	live := baselineLive(t, f, hub, newRecordingStore(), new(int))
	baselineFlush(t, live, f)
	untilPutAnswered(t, live, f, hub)
	unrelated := livesync.Ledger{Baseline: livesync.Baseline{CheckpointID: "checkpoint-unrelated", ManifestSHA256: strings.Repeat("f", 64)}, Offset: 1, PrefixSHA256: strings.Repeat("a", 64)}
	if err := (livesync.LedgerStore{Dir: live.dir}).Save(f.hub.state.ID, unrelated); err != nil {
		t.Fatal(err)
	}
	if err := runScheduledBaseline(ctx, live, f); !errors.Is(err, errBaselineBlocked) {
		t.Fatalf("a changed cursor must block the prepared commit: %v", err)
	}
	if got := mustLedger(t, live, f); got.Baseline.CheckpointID != "checkpoint-unrelated" || len(hub.puts) != 1 {
		t.Fatalf("the prepared ledger overwrote the current cursor: checkpoint=%s puts=%d", got.Baseline.CheckpointID, len(hub.puts))
	}
}

// A budget refusal on the code bundle comes from the upload, after verification. It
// holds the candidate with its code evidence and sends nothing. The released retry
// then sends the candidate with the code binding.
func TestBaselineScheduledCodeBudgetHoldKeepsCode(t *testing.T) {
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
	var capErr *livesync.BudgetCapacityError
	for i := 0; ; i++ {
		if i == testScheduledUnitsMax {
			t.Fatal("the budget hold never surfaced")
		}
		err := stepScheduledBaseline(t, live, f)
		if errors.As(err, &capErr) {
			break
		}
		if !errors.Is(err, errUnitYield) {
			t.Fatalf("unexpected unit error: %v", err)
		}
	}
	if task := mustBaselineTask(t, live, f); task.Checkpoint.Code == nil || task.Downgrade != "" || len(hub.puts) != 0 {
		t.Fatal("a budget hold must keep the code evidence and send nothing")
	}
	store.fail = nil
	for i := 0; ; i++ {
		if i == testScheduledUnitsMax {
			t.Fatal("the released baseline did not commit")
		}
		err := stepScheduledBaseline(t, live, f)
		if err == nil {
			break
		}
		if !errors.Is(err, errUnitYield) {
			t.Fatal(err)
		}
	}
	if len(hub.puts) != 1 || hub.puts[0].Checkpoint.Code == nil {
		t.Fatal("the released put must carry the code binding")
	}
}

// A missing code bundle is found by its preparation, but only the consuming unit drops
// the code. The task still holds the code after the preparation has finished.
func TestBaselineScheduledMissingCodeDropsOnlyAtConsumption(t *testing.T) {
	f := newPersistFixture(t, 3)
	hub := &baselineHub{growthHub: f.hub}
	live := baselineLive(t, f, hub, newRecordingStore(), new(int))
	withFakeCode(live)
	baselineFlush(t, live, f)
	removed, checked := false, false
	hub.beforeSnapshot = func() {
		if removed {
			return
		}
		task, ok, err := live.loadBaselineTask(f.hub.state.ID)
		if err != nil || !ok || !baselineBundleIsNext(task) {
			return
		}
		for _, o := range task.Objects {
			if o.Kind == baselineKindCodeBundle && !o.Verified {
				if err := os.Remove(o.Path); err != nil {
					t.Fatal(err)
				}
				removed = true
				return
			}
		}
	}
	for i := 0; ; i++ {
		if i == testScheduledUnitsMax {
			t.Fatal("the scheduled baseline did not commit")
		}
		err := stepScheduledBaseline(t, live, f)
		if removed && !checked {
			checked = true
			if task := mustBaselineTask(t, live, f); task.Downgrade != "" || task.Checkpoint.Code == nil {
				t.Fatal("the preparation changed the task before its consumer ran")
			}
		}
		if err == nil {
			break
		}
		if !errors.Is(err, errUnitYield) {
			t.Fatal(err)
		}
	}
	if !checked {
		t.Fatal("the missing bundle was never reached")
	}
	if len(hub.puts) != 1 || hub.puts[0].Checkpoint.Code != nil || hub.puts[0].Checkpoint.Recoverability != "partial" {
		t.Fatal("the missing code must be dropped once, with partial recoverability")
	}
}

// A canceled verification returns the cancellation and acknowledges nothing.
func TestBaselineCanceledVerificationNeverAcknowledges(t *testing.T) {
	f := newPersistFixture(t, 3)
	hub := &baselineHub{growthHub: f.hub}
	store := &baselineStore{t: t, inner: newRecordingStore()}
	live := baselineLive(t, f, hub, store, new(int))
	baselineFlush(t, live, f)
	task, err := live.freezeBaseline(context.Background(), f.hub.state, f.copy, f.item)
	if err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := live.ackBaselineObjects(canceled, "tok", &task); !errors.Is(err, context.Canceled) {
		t.Fatalf("a canceled verification must return the cancellation: %v", err)
	}
	if len(store.kinds) != 0 || task.Objects[0].Verified || task.Objects[0].Acked {
		t.Fatal("a canceled verification must not verify, upload or acknowledge")
	}
}

// The manifest read refuses an oversized private object by its size before it
// allocates a buffer.
func TestBaselineManifestReadRejectsOversizeObject(t *testing.T) {
	f := newPersistFixture(t, 1)
	live := f.liveFor(t)
	digest := strings.Repeat("a", 64)
	if err := os.MkdirAll(live.objectDir, 0o700); err != nil {
		t.Fatal(err)
	}
	file, err := os.Create(live.objectPath(digest))
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(maxCheckpointMetadataBytes + 1); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := live.readBaselineManifest(context.Background(), digest); !errors.Is(err, errCheckpointObjectTooLarge) {
		t.Fatalf("an oversized manifest must be refused by size: %v", err)
	}
}
