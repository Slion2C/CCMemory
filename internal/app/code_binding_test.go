package app

import (
	"context"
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

// captureRealPackage makes a real codecheckpoint package for a Git worktree and stores its
// manifest and bundle in CAS. It returns the binding that names them.
func captureRealPackage(t *testing.T, dataDir, checkpointID string) (*lineage.CodeBinding, codecheckpoint.Manifest) {
	t.Helper()
	pkg, err := codecheckpoint.Capture(context.Background(), codecheckpoint.CaptureRequest{
		SourceRoot: makeGitRepo(t), OutputDir: t.TempDir(), CheckpointID: checkpointID,
	})
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	rawManifest, err := os.ReadFile(pkg.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	rawBundle, err := os.ReadFile(pkg.BundlePath)
	if err != nil {
		t.Fatal(err)
	}
	m := pkg.Manifest
	manifestSHA := writeCAS(t, dataDir, rawManifest)
	bundleSHA := writeCAS(t, dataDir, rawBundle)
	return &lineage.CodeBinding{
		SnapshotSHA: m.SnapshotSHA, TreeSHA: m.TreeSHA, ManifestSHA256: manifestSHA,
		BundleSHA256: bundleSHA, SourceHEAD: m.SourceHEAD, AdapterVersion: "test",
		ExcludeRules: m.ExcludeRules, CheckpointID: checkpointID,
	}, m
}

// A binding over a real codecheckpoint package is accepted, because codecheckpoint.Verify
// passes on the staged package. The binding alone is not promoted to a verified checkpoint:
// the production verifier still refuses verified.
func TestVerifiedCodeBindingIsRequired(t *testing.T) {
	dir := t.TempDir()
	good, _ := captureRealPackage(t, dir, "ckpt-v")
	base := lineage.Checkpoint{ID: "ckpt-v", Recoverability: "verified", Code: good}
	if err := verifyCodeBinding(dir, base); err != nil {
		t.Fatalf("a real, self-consistent package must pass Verify: %v", err)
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

// Digest consistency is not proof. A payload that is not a Git bundle, named by a manifest
// that records its digest, is refused by codecheckpoint.Verify.
func TestMalformedBundleIsRefusedByRealVerify(t *testing.T) {
	dir := t.TempDir()
	bundle := []byte("git bundle bytes")
	bundleSHA := writeCAS(t, dir, bundle)
	manifest := codecheckpoint.Manifest{CheckpointID: "ckpt-m", SnapshotSHA: "snap1", TreeSHA: "tree1",
		BundleFile: "snapshot.bundle", BundleSHA256: bundleSHA, ExcludeRules: "builtin", SourceHEAD: "head1"}
	rawManifest := mustJSON(t, manifest)
	manifestSHA := writeCAS(t, dir, rawManifest)
	bad := &lineage.CodeBinding{SnapshotSHA: "snap1", TreeSHA: "tree1", ManifestSHA256: manifestSHA,
		BundleSHA256: bundleSHA, SourceHEAD: "head1", AdapterVersion: "test", ExcludeRules: "builtin", CheckpointID: "ckpt-m"}
	if err := verifyCodeBinding(dir, lineage.Checkpoint{ID: "ckpt-m", Code: bad}); !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("a payload that is not a Git bundle must be refused by Verify: %v", err)
	}
}

// A manifest that is not JSON is refused before anything is staged.
func TestMalformedManifestIsRefused(t *testing.T) {
	dir := t.TempDir()
	manifestSHA := writeCAS(t, dir, []byte("not json"))
	bundleSHA := writeCAS(t, dir, []byte("bundle"))
	bad := &lineage.CodeBinding{SnapshotSHA: "s", TreeSHA: "t", ManifestSHA256: manifestSHA,
		BundleSHA256: bundleSHA, AdapterVersion: "test", ExcludeRules: "builtin", CheckpointID: "ckpt-n"}
	if err := verifyCodeBinding(dir, lineage.Checkpoint{ID: "ckpt-n", Code: bad}); !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("a malformed manifest must be refused: %v", err)
	}
}

// mustJSON marshals v for a CAS fixture.
func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// A sound code binding is not a trusted native resume. The production verifier still refuses
// the verified label, because the native resume evidence it would need does not exist.
func TestProductionVerifierNeverPromotesVerifiedOnBindingAlone(t *testing.T) {
	dir := t.TempDir()
	good, _ := captureRealPackage(t, dir, "ckpt-p")
	cp := lineage.Checkpoint{ID: "ckpt-p", Recoverability: "verified", CoversThrough: lineage.EmptyHead(), Code: good}
	err := protocolCheckpointVerifier(dir)(context.Background(), lineage.Copy{ID: "copy-p"}, cp)
	if !errors.Is(err, lineage.ErrUnsupported) {
		t.Fatalf("a sound binding must not promote verified without native resume evidence: %v", err)
	}
}
