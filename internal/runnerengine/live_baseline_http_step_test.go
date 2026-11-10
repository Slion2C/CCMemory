package runnerengine

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/runner"
	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions/lineage"
)

// Synthetic native data, real Capture/Hub HTTP/SQLite/CAS, no model or CLI.
// Raw padding grows the native package beyond one window without making a
// canonical user record itself exceed the window's indivisible request limit.
func TestBaselineScheduledHTTPSpansWindowsAndRestartsWithoutRecapture(t *testing.T) {
	f := newLiveHTTPFixture(t)
	var record map[string]any
	if err := json.Unmarshal([]byte(claudeLine(t, f.item.CWD, "user", "short baseline history")), &record); err != nil {
		t.Fatal(err)
	}
	record["native_padding_for_test"] = strings.Repeat("x", 80<<10)
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.item.File, append(raw, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	f.cfg.DeltaBytesPerHour = 32 << 10
	captures := 0
	now := time.Now()
	newWorker := func() *LiveSync {
		w := f.worker()
		w.bootstrap = true
		w.clock = func() time.Time { return now }
		capture := w.protocol.Capture
		w.protocol.Capture = func(ctx context.Context, r runner.ProtocolReceipt, mode string) (lineage.Checkpoint, error) {
			captures++
			return capture(ctx, r, mode)
		}
		return w
	}
	// A scheduled pass admits the canonical read and yields. The wait lets that CPU
	// work finish, and the next pass consumes it before the delta baseline may run.
	tick := func(w *LiveSync) {
		snap, _ := f.snapshot()
		w.Offer(f.token, snap)
		w.tick(f.ctx)
		if err := w.waitPreparations(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	worker := newWorker()
	tick(worker)
	now = now.Add(2 * time.Minute)
	tick(worker)
	for pass := 0; pass < 8; pass++ {
		if _, frozen, err := worker.loadBaselineTask(f.copy.LineageID); err != nil || frozen {
			break
		}
		now = now.Add(2 * time.Minute)
		tick(worker)
	}
	task, pending, err := worker.loadBaselineTask(f.copy.LineageID)
	if err != nil || !pending || captures != 1 {
		t.Fatalf("large baseline not durably frozen once: pending=%v captures=%d err=%v", pending, captures, err)
	}
	candidateID := task.Checkpoint.ID
	// The new worker has no in-memory task or Blob state. Only durable files
	// permit progress; fake budget windows do not advance the Hub's real TTL.
	worker = newWorker()
	complete := false
	// Each canonical read takes an admitting pass and a consuming pass, so the
	// baseline needs more passes than the old synchronous path did.
	for pass := 0; pass < 32; pass++ {
		now = now.Add(time.Hour)
		tick(worker)
		ledger, ok, err := (livesync.LedgerStore{Dir: worker.dir}).Load(f.copy.LineageID)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			if ledger.Baseline.CheckpointID != candidateID {
				t.Fatal("restart installed another capture")
			}
			complete = true
			break
		}
		current, exists, err := worker.loadBaselineTask(f.copy.LineageID)
		if err != nil || !exists || current.Checkpoint.ID != candidateID {
			t.Fatalf("frozen task replaced or lost: %v", err)
		}
	}
	if !complete || captures != 1 {
		t.Fatalf("baseline did not finish without recapture: complete=%v captures=%d", complete, captures)
	}
	_, state := f.snapshot()
	cp, ok := state.Checkpoints[candidateID]
	if !ok || cp.Archived || state.Recoverable || cp.Recoverability != "partial" {
		t.Fatalf("invalid authoritative baseline: %+v", cp)
	}
	if cp.NativeCut.Offset != int64(len(raw)+1) {
		t.Fatal("baseline cut did not cover frozen native bytes")
	}
	for _, digest := range cp.Objects {
		f.cas(digest)
	}
	f.cas(cp.Manifest)
	if worker.pendingBaselineTask(f.copy.LineageID) {
		t.Fatal("committed baseline task not cleaned")
	}
}
