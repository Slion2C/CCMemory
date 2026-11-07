package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions/lineage"
)

// codeCaptureFixture returns a capture request for sourceRoot. The native file is a separate
// temporary file that the guard reads. It does not change during the test.
func codeCaptureFixture(t *testing.T, sourceRoot, objectDir, checkpointID string) codeEvidenceInput {
	t.Helper()
	native := filepath.Join(t.TempDir(), "session.jsonl")
	original := []byte("{\"type\":\"user\"}\n")
	if err := os.WriteFile(native, original, 0o600); err != nil {
		t.Fatal(err)
	}
	cut := int64(len(original))
	prefix, _, err := livesync.PrefixDigest(context.Background(), native, cut, maxPrefixVerifyBytes)
	if err != nil {
		t.Fatal(err)
	}
	return codeEvidenceInput{
		sourceRoot: sourceRoot, checkpointID: checkpointID, sessionKey: "codex-session", nativeFile: native,
		cutOffset: cut, cutPrefix: prefix, objectDir: objectDir, adapterVersion: "test",
	}
}

// addCommittedFile writes name into the Git worktree at dir and commits it.
func addCommittedFile(t *testing.T, dir, name string, data []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", name}, {"commit", "-q", "-m", "add " + name}} {
		cmd := exec.Command("git", append([]string{"-c", "user.email=t@example.test", "-c", "user.name=t"}, args...)...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

// incompressibleBytes returns n deterministic bytes that zlib cannot shrink, so a bundle that
// carries them is at least n bytes long.
func incompressibleBytes(n int) []byte {
	out := make([]byte, 0, n+sha256.Size)
	seed := sha256.Sum256([]byte("code-capture-stream"))
	for len(out) < n {
		seed = sha256.Sum256(seed[:])
		out = append(out, seed[:]...)
	}
	return out[:n]
}

// requireNoCaptureTemp fails when dir still holds a temporary file from the staging helper.
func requireNoCaptureTemp(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".capture-") {
			t.Fatalf("temporary object %s was left in %s", e.Name(), dir)
		}
	}
}

// The bundle carries 2.5 MiB of incompressible data, so the streamed copy and hash cover more
// than one 1 MiB chunk. Each staged file must hash to its own name, and the pair must pass the
// same verifier the Hub runs.
func TestCodeCaptureStreamOutputChecksum(t *testing.T) {
	repo := makeGitRepo(t)
	addCommittedFile(t, repo, "large.bin", incompressibleBytes(5<<19)) // 2.5 MiB
	objectDir := t.TempDir()
	binding, err := captureCodeEvidence(context.Background(), codeCaptureFixture(t, repo, objectDir, "ckpt-stream"))
	if err != nil || binding == nil {
		t.Fatalf("capture: binding=%v err=%v", binding, err)
	}
	dataDir := t.TempDir()
	for _, digest := range []string{binding.ManifestSHA256, binding.BundleSHA256} {
		raw, err := os.ReadFile(filepath.Join(objectDir, digest))
		if err != nil {
			t.Fatalf("object %s was not staged: %v", digest, err)
		}
		if got := sha256Hex(raw); got != digest {
			t.Fatalf("staged object named %s hashes to %s", digest, got)
		}
		writeCAS(t, dataDir, raw)
	}
	bundle, err := os.Stat(filepath.Join(objectDir, binding.BundleSHA256))
	if err != nil {
		t.Fatal(err)
	}
	if bundle.Size() <= 1<<20 {
		t.Fatalf("bundle is %d bytes, which does not exercise more than one copy chunk", bundle.Size())
	}
	if err := verifyCodeBinding(dataDir, lineage.Checkpoint{ID: "ckpt-stream", Code: binding}); err != nil {
		t.Fatalf("streamed copies must pass the production verifier: %v", err)
	}
}

// A corrupt object already stored under the bundle digest must stop the capture. The helper
// never repairs an existing object, so the bytes stay as they were and no binding is returned.
func TestCodeCaptureRejectsCorruptPrivateCASObject(t *testing.T) {
	refDir := t.TempDir()
	ref, err := captureCodeEvidence(context.Background(), codeCaptureFixture(t, makeGitRepo(t), refDir, "ckpt-corrupt"))
	if err != nil {
		t.Fatalf("reference capture: %v", err)
	}
	good, err := os.ReadFile(filepath.Join(refDir, ref.BundleSHA256))
	if err != nil {
		t.Fatal(err)
	}
	// Flip the last byte. The size stays the same, so the helper reaches the checksum check.
	bad := append([]byte(nil), good...)
	bad[len(bad)-1] ^= 0xff
	objectDir := t.TempDir()
	target := filepath.Join(objectDir, ref.BundleSHA256)
	if err := os.WriteFile(target, bad, 0o600); err != nil {
		t.Fatal(err)
	}
	// A fresh repository with the same content yields the same snapshot bundle bytes, so the
	// corrupt object sits where this capture looks for it.
	binding, err := captureCodeEvidence(context.Background(), codeCaptureFixture(t, makeGitRepo(t), objectDir, "ckpt-corrupt"))
	if binding != nil || err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("corrupt private object must be rejected by checksum: binding=%v err=%v (the bundle digest may not be reproducible)", binding, err)
	}
	got, err := os.ReadFile(target)
	if err != nil || !bytes.Equal(got, bad) {
		t.Fatalf("corrupt CAS object was overwritten: %v", err)
	}
	requireNoCaptureTemp(t, objectDir)
}

// A context that is already cancelled stops the capture before any binding is returned or any
// object is stored.
func TestCodeCaptureCancelledReturnsNoBindingOrObjects(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	objectDir := t.TempDir()
	binding, err := captureCodeEvidence(ctx, codeCaptureFixture(t, makeGitRepo(t), objectDir, "ckpt-cancel"))
	if binding != nil || err == nil {
		t.Fatalf("cancelled capture: binding=%+v err=%v", binding, err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled capture must report context.Canceled: %v", err)
	}
	entries, err := os.ReadDir(objectDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("cancelled capture stored %d entries: %v", len(entries), err)
	}
	requireNoCaptureTemp(t, objectDir)
}

// On success the object directory holds exactly the two digest-named copies. The private
// staging directory is created under the temp root, so the test points that root at its own
// directory and checks that nothing is left there.
func TestCodeCaptureLeavesNoTempObjectOrStagingDir(t *testing.T) {
	repo := makeGitRepo(t)
	objectDir := t.TempDir()
	fixture := codeCaptureFixture(t, repo, objectDir, "ckpt-clean")
	tmpRoot := t.TempDir()
	t.Setenv("TMP", tmpRoot)
	t.Setenv("TEMP", tmpRoot)
	t.Setenv("TMPDIR", tmpRoot)
	binding, err := captureCodeEvidence(context.Background(), fixture)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(objectDir)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{binding.ManifestSHA256: true, binding.BundleSHA256: true}
	if len(entries) != len(want) {
		t.Fatalf("object dir holds %d entries, want exactly the two digests", len(entries))
	}
	for _, e := range entries {
		if !want[e.Name()] {
			t.Fatalf("unexpected object %q in the object dir", e.Name())
		}
	}
	leftovers, err := os.ReadDir(tmpRoot)
	if err != nil || len(leftovers) != 0 {
		t.Fatalf("staging left %d entries under the temp root: %v", len(leftovers), err)
	}
}

// The manifest reader accepts a file at its limit, refuses one over it, and stops when the
// context is done.
func TestReadCodeManifestEnforcesLimitAndContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(path, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readCodeManifest(context.Background(), path, 10)
	if err != nil || string(got) != "0123456789" {
		t.Fatalf("a file at the limit must read whole: %q %v", got, err)
	}
	if _, err := readCodeManifest(context.Background(), path, 9); err == nil {
		t.Fatal("a file over the limit was read")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := readCodeManifest(ctx, path, 10); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled manifest read must report context.Canceled: %v", err)
	}
}
