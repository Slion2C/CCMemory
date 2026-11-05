package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"agentrepo/internal/agents"
	"agentrepo/internal/sessions/lineage"
)

// A valid code snapshot proves code consistency, not a successful native resume.
// Exercise the whole production verifier, not just verifyCodeBinding.
func TestIndependentCodeBindingDoesNotProveNativeResume(t *testing.T) {
	cp, dir := captureCheckpointIn(t, Config{}, makeGitRepo(t))
	if cp.Recoverability != "partial" || cp.Code == nil {
		t.Fatalf("fixture needs partial native evidence and a real code package: %+v", cp)
	}
	digests := append([]string{cp.Manifest, cp.Code.ManifestSHA256, cp.Code.BundleSHA256}, cp.Objects...)
	for _, digest := range digests {
		raw, err := os.ReadFile(filepath.Join(dir, "runner", "checkpoint-objects", digest))
		if err != nil {
			t.Fatal(err)
		}
		if got := writeCAS(t, dir, raw); got != digest {
			t.Fatal("fixture CAS hash mismatch")
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, "runner", "checkpoint-objects", cp.Manifest))
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := agents.StateEngine().ReadManifest(raw)
	if err != nil {
		t.Fatal(err)
	}
	cp.Recoverability = "verified"
	err = protocolCheckpointVerifier(dir)(context.Background(), lineage.Copy{NativeKey: manifest.SessionKey}, cp)
	if err == nil {
		t.Fatal("production verifier accepted caller-claimed verified with valid code but no trusted native resume evidence")
	}
}
