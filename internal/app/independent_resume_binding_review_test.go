package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/agentcatalog"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/contentfs"
)

// Both evidence labels must validate real native and code objects before restore. The production
// verifier takes the partial label and refuses a bare verified label. The evidence check takes both
// labels, so a legacy verified package is still validated byte by byte before a restore attempt.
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
	manifest, err := agentcatalog.Default().StateEngine().ReadManifest(raw)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	copy := lineage.Copy{NativeKey: manifest.SessionKey}
	evidence := func(cp lineage.Checkpoint) error {
		return verifyCheckpointEvidence(ctx, dir, agentcatalog.Default().StateEngine(), copy, cp)
	}

	if err := protocolCheckpointVerifier(dir)(ctx, copy, cp); err != nil {
		t.Fatalf("valid partial checkpoint rejected: %v", err)
	}
	cp.Recoverability = "verified"
	if err := protocolCheckpointVerifier(dir)(ctx, copy, cp); !errors.Is(err, lineage.ErrUnsupported) {
		t.Fatalf("bare verified label: %v, want ErrUnsupported", err)
	}
	if err := evidence(cp); err != nil {
		t.Fatalf("valid legacy verified checkpoint rejected: %v", err)
	}
	cp.Recoverability = "partial"

	// Each tamper is checked on a copy, so the valid package stays intact for the next case.
	bad := cp
	bad.NativeCut.Offset++
	if err := protocolCheckpointVerifier(dir)(ctx, copy, bad); err == nil {
		t.Fatal("incorrect native history boundary accepted")
	}
	code := *cp.Code
	code.ManifestSHA256 = strings.Repeat("e", 64)
	bad = cp
	bad.Code = &code
	if err := protocolCheckpointVerifier(dir)(ctx, copy, bad); err == nil {
		t.Fatal("code manifest with a missing digest accepted")
	}

	// Corrupt the code bundle object in CAS. Its digest no longer matches, so the package fails.
	bundlePath := filepath.Join(contentfs.ObjectsDir(dir), cp.Code.BundleSHA256[:2], cp.Code.BundleSHA256)
	if err := os.WriteFile(bundlePath, []byte("not a git bundle"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := protocolCheckpointVerifier(dir)(ctx, copy, cp); err == nil {
		t.Fatal("corrupted code bundle in CAS accepted")
	}
}
