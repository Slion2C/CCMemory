package app

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/checkpointengine"
	"agentrepo/internal/runner/livesync"
)

// makeGitRepo creates a Git worktree with one committed file and returns its top level.
func makeGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.email=t@example.test", "-c", "user.name=t"}, args...)...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("code\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("add", "a.txt")
	run("commit", "-q", "-m", "init")
	return dir
}

// The positive path. A Git-backed session produces a code binding, the checkpoint is
// verified, and the production verifier accepts the binding once its objects are in CAS.
func TestCodeEvidenceAttachedAndAcceptedByVerifier(t *testing.T) {
	cp, dataDir := captureCheckpointIn(t, Config{RunnerConfig: RunnerConfig{stateEngine: testVerifiedEngine(), resumeProbe: testVerifier{}}}, makeGitRepo(t))
	if cp.Recoverability != "verified" || cp.Code == nil {
		t.Fatalf("want verified with a code binding: recoverability=%q code=%v", cp.Recoverability, cp.Code)
	}
	if cp.Code.CheckpointID != cp.ID {
		t.Fatalf("binding names %q, checkpoint is %q", cp.Code.CheckpointID, cp.ID)
	}
	// The Publish hook uploads these objects. Copy them the same way into the hub CAS.
	for _, digest := range []string{cp.Code.ManifestSHA256, cp.Code.BundleSHA256} {
		raw, err := os.ReadFile(filepath.Join(dataDir, "runner", "checkpoint-objects", digest))
		if err != nil {
			t.Fatalf("code object %s was not staged: %v", digest, err)
		}
		writeCAS(t, dataDir, raw)
	}
	if err := verifyCodeBinding(dataDir, cp); err != nil {
		t.Fatalf("the production verifier must accept a self-consistent binding: %v", err)
	}
}

// The guard runs in the middle of capture. Native bytes that change after the freeze
// abort the whole capture, so no code object reaches the staging directory.
func TestNativeChangeAbortsCodeCaptureWithoutCodeObjects(t *testing.T) {
	native := filepath.Join(t.TempDir(), "session.jsonl")
	original := []byte("{\"type\":\"user\"}\n{\"type\":\"assistant\"}\n")
	if err := os.WriteFile(native, original, 0o600); err != nil {
		t.Fatal(err)
	}
	cut := int64(len(original))
	prefix, _, err := livesync.PrefixDigest(context.Background(), native, cut, checkpointengine.MaxPrefixVerifyBytes)
	if err != nil {
		t.Fatal(err)
	}
	// The native file changes after the freeze digest was taken.
	changed := strings.Replace(string(original), "user", "usEr", 1)
	if err := os.WriteFile(native, []byte(changed), 0o600); err != nil {
		t.Fatal(err)
	}
	objectDir := t.TempDir()
	binding, err := checkpointengine.CaptureEvidence(context.Background(), checkpointengine.EvidenceInput{
		SourceRoot: makeGitRepo(t), CheckpointID: "ckpt-abort", SessionKey: "codex-session", NativeFile: native,
		CutOffset: cut, CutPrefix: prefix,
		ObjectDir: objectDir, AdapterVersion: "test",
	}, codeBundleAdapter{})
	if !errors.Is(err, checkpointengine.ErrNativeChanged) || binding != nil {
		t.Fatalf("a native change must abort code capture: binding=%v err=%v", binding, err)
	}
	entries, _ := os.ReadDir(objectDir)
	if len(entries) != 0 {
		t.Fatalf("an aborted capture published %d code objects", len(entries))
	}
}

// A working tree that is not a Git repository cannot be captured. The checkpoint stays
// partial, carries no code binding, and the reason is recorded in the log.
func TestNonGitWorkingTreeDowngradesToPartial(t *testing.T) {
	cp, _ := captureCheckpointIn(t, Config{RunnerConfig: RunnerConfig{stateEngine: testVerifiedEngine(), resumeProbe: testVerifier{}}}, t.TempDir())
	if cp.Recoverability != "partial" {
		t.Fatalf("recoverability = %q, want partial when code cannot be captured", cp.Recoverability)
	}
	if cp.Code != nil {
		t.Fatalf("a checkpoint without code evidence must carry no binding: %+v", cp.Code)
	}
}
