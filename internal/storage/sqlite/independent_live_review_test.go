package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"agentrepo/internal/sessions/lineage"
)

// Accepted live evidence must keep its manifest alive just as checkpoints do.
// Otherwise object GC can remove the bytes named by an acknowledged delta.
func TestIndependentLiveManifestHasGCBarrier(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	f.liveCheckpoint(claim, "ckpt-review", digestOf([]byte("checkpoint")))
	manifest, _ := f.projectionManifest(claim, "review-p1", 1, true, lineage.LiveCursor{}, "review message")
	q := f.liveRequest(claim, lineage.KindProjection, "review-p1", manifest, true, "ckpt-review")
	f.stage(q)
	f.apply(q)
	if _, err := f.store.write.Exec(`DELETE FROM blob_objects WHERE sha256=?`, q.Live.Object.SHA256); err == nil {
		t.Fatal("accepted live manifest was deleted: publish did not install a GC barrier")
	}
}

// A reference to a valid checkpoint is not enough: a rebase must start at the
// native cut of that exact checkpoint, rather than inventing a later offset.
func TestIndependentDeltaBaselineBindsNativeCut(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	base := digestOf([]byte("review native baseline"))
	f.liveCheckpoint(claim, "ckpt-cut-review", base) // NativeCut.Offset == 0
	f.putObject(base, 22, "a", "codex:session", "session-manifest")
	scope := []byte("{}\n")
	f.putObject(digestOf(scope), int64(len(scope)), "a", "codex:session", "event-delta-scope")
	manifest := f.deltaManifest(claim, "cut-review-d1", base, 123, 126, scope)
	var m lineage.LiveDeltaManifest
	if err := json.Unmarshal(manifest, &m); err != nil {
		t.Fatal(err)
	}
	m.BaseOffset = 123
	manifest, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	q := f.liveRequest(claim, lineage.KindDelta, "cut-review-d1", manifest, true, "ckpt-cut-review")
	f.stage(q)
	if _, err := f.svc.Apply(context.Background(), actor(f.a), q); !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("rebase at 123 must not bind checkpoint cut at 0: %v", err)
	}
}
