package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"agentrepo/internal/agents"
	"agentrepo/internal/sessions/lineage"
)

// Both evidence labels must validate real native and code objects before restore.
func TestProductionCheckpointVerifierAllowsUnprovenRestoreAndRejectsCorruption(t *testing.T) {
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
	for _, label := range []string{"partial", "verified"} {
		cp.Recoverability = label
		err = protocolCheckpointVerifier(dir)(context.Background(), lineage.Copy{NativeKey: manifest.SessionKey}, cp)
		if err != nil {
			t.Fatalf("valid %s checkpoint rejected: %v", label, err)
		}
	}
	cp.NativeCut.Offset++
	if err = protocolCheckpointVerifier(dir)(context.Background(), lineage.Copy{NativeKey: manifest.SessionKey}, cp); err == nil {
		t.Fatal("incorrect native history boundary accepted")
	}
}
