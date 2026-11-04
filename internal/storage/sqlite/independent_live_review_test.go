package sqlite

import (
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
