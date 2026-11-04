package app

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"agentrepo/internal/codecheckpoint"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/contentfs"
)

// writeCAS stores bytes at their digest in the same CAS layout the verifier reads.
func writeCAS(t *testing.T, dir string, raw []byte) string {
	t.Helper()
	sum := sha256Hex(raw)
	path := filepath.Join(contentfs.ObjectsDir(dir), sum[:2], sum)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return sum
}

func sha256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// A verified checkpoint needs a code binding that its manifest confirms, with the
// bundle readable in CAS. Anything less is refused.
func TestVerifiedCodeBindingIsRequired(t *testing.T) {
	dir := t.TempDir()
	bundle := []byte("git bundle bytes")
	bundleSHA := writeCAS(t, dir, bundle)
	manifest := codecheckpoint.Manifest{CheckpointID: "ckpt-v", SnapshotSHA: "snap1", TreeSHA: "tree1",
		BundleSHA256: bundleSHA, ExcludeRules: "builtin", SourceHEAD: "head1"}
	rawManifest, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	manifestSHA := writeCAS(t, dir, rawManifest)
	good := &lineage.CodeBinding{SnapshotSHA: "snap1", TreeSHA: "tree1", ManifestSHA256: manifestSHA,
		BundleSHA256: bundleSHA, SourceHEAD: "head1", AdapterVersion: "test", ExcludeRules: "builtin", CheckpointID: "ckpt-v"}
	base := lineage.Checkpoint{ID: "ckpt-v", Recoverability: "verified", Code: good}

	if err := verifyCodeBinding(dir, base); err != nil {
		t.Fatalf("a self-consistent binding must pass: %v", err)
	}

	noCode := base
	noCode.Code = nil
	if err := verifyCodeBinding(dir, noCode); !errors.Is(err, lineage.ErrUnsupported) {
		t.Fatalf("missing code binding must be refused: %v", err)
	}

	wrongTree := *good
	wrongTree.TreeSHA = "other-tree"
	if err := verifyCodeBinding(dir, lineage.Checkpoint{ID: "ckpt-v", Code: &wrongTree}); !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("a binding the manifest does not confirm must be refused: %v", err)
	}

	otherID := *good
	otherID.CheckpointID = "ckpt-other"
	if err := verifyCodeBinding(dir, lineage.Checkpoint{ID: "ckpt-v", Code: &otherID}); !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("a binding that names another checkpoint must be refused: %v", err)
	}

	unreadable := *good
	unreadable.BundleSHA256 = sha256Hex([]byte("bundle never stored"))
	if err := verifyCodeBinding(dir, lineage.Checkpoint{ID: "ckpt-v", Code: &unreadable}); err == nil {
		t.Fatal("an unreadable bundle must be refused")
	}
}
