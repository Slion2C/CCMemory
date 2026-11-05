package sqlite

import (
	"context"
	"testing"

	"agentrepo/internal/sessions/lineage"
)

// A projection rebase is history-only text. It needs no native checkpoint, so the
// first projection of a source is accepted before any baseline exists.
func TestProjectionRebaseNeedsNoNativeCheckpoint(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	before := f.state().HistoryHead
	m, _ := f.projectionManifest(claim, "p-first", 1, true, lineage.LiveCursor{}, "hello")
	q := f.liveRequest(claim, lineage.KindProjection, "p-first", m, true, "")
	f.stage(q)
	r := f.apply(q).Live
	if r == nil || r.Authority != lineage.AuthorityHistoryOnly || r.Canonical || r.Recoverable || r.Records != 1 {
		t.Fatalf("projection rebase without checkpoint: %+v", r)
	}
	if f.state().HistoryHead != before {
		t.Fatal("projection rebase moved canonical head")
	}
}

// A delta is a native byte range. A rebase of a delta must name the checkpoint it
// starts from, and a rebase without one is refused.
func TestDeltaRebaseWithoutCheckpointIsRefused(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	base := digestOf([]byte("baseline manifest"))
	f.putObject(base, 17, "a", "codex:session", "checkpoint-manifest")
	scope := []byte("{\"n\":1}\n")
	m := f.deltaManifest(claim, "d-norebase", base, 0, int64(len(scope)), scope)
	q := f.liveRequest(claim, lineage.KindDelta, "d-norebase", m, true, "")
	f.stage(q)
	f.putObject(digestOf(scope), int64(len(scope)), "a", "codex:session", "event-delta-scope")
	f.reject(q, lineage.ErrConflict)
}

// Objects named by an accepted delta (its manifest and its scope) are pinned. The
// database refuses to delete them while the batch exists.
func TestAcceptedDeltaObjectsCannotBeDeleted(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	base := digestOf([]byte("baseline manifest"))
	f.liveCheckpoint(claim, "ckpt-pin", base)
	f.putObject(base, 17, "a", "codex:session", "checkpoint-manifest")
	scope := []byte("{\"n\":1}\n")
	m := f.deltaManifest(claim, "d-pin", base, 0, int64(len(scope)), scope)
	q := f.liveRequest(claim, lineage.KindDelta, "d-pin", m, true, "ckpt-pin")
	f.stage(q)
	f.putObject(digestOf(scope), int64(len(scope)), "a", "codex:session", "event-delta-scope")
	f.apply(q)

	for _, sha := range []string{digestOf(scope), q.Live.Object.SHA256} {
		if _, err := f.store.write.ExecContext(context.Background(), `DELETE FROM blob_objects WHERE sha256=?`, sha); err == nil {
			t.Fatalf("accepted delta object %s was deleted", sha)
		}
	}
}

// Deleting the lineage releases its live pins, so its objects are no longer kept.
func TestLineageDeleteReleasesLivePins(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	m, _ := f.projectionManifest(claim, "p-gc", 1, true, lineage.LiveCursor{}, "kept until delete")
	q := f.liveRequest(claim, lineage.KindProjection, "p-gc", m, true, "")
	f.stage(q)
	f.apply(q)
	var before int
	if err := f.store.write.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM protocol_live_pins WHERE lineage_id='x0'`).Scan(&before); err != nil || before == 0 {
		t.Fatalf("accepted projection left no pin: %d %v", before, err)
	}
	if err := f.store.ProtocolTransaction(context.Background(), func(tx lineage.Transaction) error {
		return tx.DeleteState("x0")
	}); err != nil {
		t.Fatal(err)
	}
	var after int
	if err := f.store.write.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM protocol_live_pins WHERE lineage_id='x0'`).Scan(&after); err != nil || after != 0 {
		t.Fatalf("pins survived lineage delete: %d %v", after, err)
	}
}
