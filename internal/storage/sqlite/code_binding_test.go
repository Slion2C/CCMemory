package sqlite

import (
	"context"
	"testing"

	"agentrepo/internal/sessions/lineage"
)

// A checkpoint's code evidence is pinned in the same transaction as the checkpoint.
// The code manifest and the code bundle cannot be deleted while it exists.
func TestCheckpointCodeBindingPinsCodeObjects(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	manifestSHA := digestOf([]byte("code manifest"))
	bundleSHA := digestOf([]byte("code bundle"))
	f.putObject(manifestSHA, 13, "a", "codex:session", "code-manifest")
	f.putObject(bundleSHA, 11, "a", "codex:session", "code-bundle")
	cp := lineage.Checkpoint{
		ID: "ckpt-code", Claim: claim, CoversThrough: lineage.EmptyHead(), Manifest: digestOf([]byte("native manifest")),
		Recoverability: "partial", CaptureMode: "live", NativeCut: lineage.NativeCut{AdapterVersion: "test", Hash: digestOf(nil)},
		Code: &lineage.CodeBinding{SnapshotSHA: digestOf([]byte("snap")), TreeSHA: digestOf([]byte("tree")),
			ManifestSHA256: manifestSHA, BundleSHA256: bundleSHA, AdapterVersion: "test", ExcludeRules: "builtin", CheckpointID: "ckpt-code"},
	}
	f.putObject(cp.Manifest, 15, "a", "codex:session", "checkpoint-manifest")
	state := f.state()
	if err := f.store.ProtocolTransaction(context.Background(), func(tx lineage.Transaction) error {
		return tx.Pin(state, f.ca, cp)
	}); err != nil {
		t.Fatal(err)
	}
	for _, sha := range []string{manifestSHA, bundleSHA} {
		if _, err := f.store.write.ExecContext(context.Background(), `DELETE FROM blob_objects WHERE sha256=?`, sha); err == nil {
			t.Fatalf("code object %s was deleted while its checkpoint is pinned", sha)
		}
	}
}
