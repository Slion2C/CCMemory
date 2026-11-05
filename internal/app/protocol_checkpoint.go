package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"

	"agentrepo/internal/agents"
	"agentrepo/internal/codecheckpoint"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/contentfs"
)

func protocolCheckpointVerifier(dataDir string) lineage.CheckpointVerifier {
	return func(ctx context.Context, copy lineage.Copy, cp lineage.Checkpoint) error {
		// A "verified" label is not proof. Proving it needs a trusted native resume and
		// a package-bound code identity, and neither exists yet. The production verifier
		// therefore refuses every verified checkpoint, and never accepts the label from
		// the request body, a model, or an echoed binding. Partial checkpoints are still
		// checked below. A test may inject a clearly synthetic verifier, but production
		// has no fallback.
		if cp.Recoverability == "verified" {
			if err := verifyCodeBinding(dataDir, cp); err != nil {
				return err
			}
			// The code evidence is sound, and it still does not prove a native resume. Trusted
			// native resume evidence is not implemented, so verified stays refused.
			return lineage.ErrUnsupported
		}
		// "live" is accepted because Export re-reads the entire closure after
		// upload and refuses a mixed snapshot. The mode records that no process
		// stop was proven; the package itself is still byte-consistent.
		if cp.CaptureMode != "live" && cp.CaptureMode != "quiesced" {
			return lineage.ErrUnsupported
		}
		read := func(digest string) ([]byte, error) {
			if !lineage.ValidHash(digest) {
				return nil, lineage.ErrConflict
			}
			raw, err := os.ReadFile(filepath.Join(contentfs.ObjectsDir(dataDir), digest[:2], digest))
			if err != nil {
				return nil, err
			}
			sum := sha256.Sum256(raw)
			if hex.EncodeToString(sum[:]) != digest {
				return nil, fmt.Errorf("checkpoint object checksum mismatch")
			}
			return raw, nil
		}
		raw, err := read(cp.Manifest)
		if err != nil {
			return err
		}
		engine := agents.StateEngine()
		manifest, err := engine.ReadManifest(raw)
		if err != nil {
			return err
		}
		if manifest.SessionKey != copy.NativeKey || !reflect.DeepEqual(manifest.Workspace, cp.Workspace) {
			return lineage.ErrConflict
		}
		adapter, ok := engine.For(manifest.Agent)
		if !ok {
			return lineage.ErrUnsupported
		}
		expected := map[string]bool{}
		for _, digest := range cp.Objects {
			expected[digest] = true
		}
		closure := map[string]bool{}
		for _, file := range manifest.Files {
			if err := ctx.Err(); err != nil {
				return err
			}
			closure[file.SHA256] = true
			if !expected[file.SHA256] {
				return lineage.ErrConflict
			}
			raw, err := read(file.SHA256)
			if err != nil {
				return err
			}
			if file.Kind != adapter.MainKind() {
				continue
			}
			for _, transcript := range agents.Transcripts() {
				if transcript.Name() != manifest.Agent {
					continue
				}
				scan, err := lineage.ReadTranscript(ctx, bytes.NewReader(raw), transcript)
				if err != nil {
					return err
				}
				if !scan.Complete || scan.Cut != cp.NativeCut || scan.Heads[len(scan.Heads)-1] != cp.CoversThrough {
					return lineage.ErrCheckpointLag
				}
			}
		}
		if len(expected) != len(closure) {
			return lineage.ErrConflict
		}
		return nil
	}
}

// testVerifierFactory is the single hook a protocol-flow test may set to replace the
// checkpoint verifier. Production never sets it, so the Hub always gets the production
// verifier, which refuses "verified". A test that sets it must label its verifier as
// synthetic, and must restore the previous value when it finishes.
var testVerifierFactory func(dataDir string) lineage.CheckpointVerifier

// hubCheckpointVerifier returns the verifier the Hub uses. It is the production
// verifier unless a test has installed a synthetic one.
func hubCheckpointVerifier(dataDir string) lineage.CheckpointVerifier {
	if testVerifierFactory != nil {
		return testVerifierFactory(dataDir)
	}
	return protocolCheckpointVerifier(dataDir)
}

// casRead returns the CAS object for digest and checks that its bytes hash to it.
func casRead(dataDir, digest string) ([]byte, error) {
	if !lineage.ValidHash(digest) {
		return nil, lineage.ErrConflict
	}
	raw, err := os.ReadFile(filepath.Join(contentfs.ObjectsDir(dataDir), digest[:2], digest))
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != digest {
		return nil, fmt.Errorf("checkpoint object checksum mismatch")
	}
	return raw, nil
}

// verifyCodeBinding checks a checkpoint's code evidence with the real codecheckpoint.Verify.
// The binding must name this checkpoint and agree with its code manifest. The manifest and
// the bundle are read from CAS, and checked by their digests. They are then staged under
// the names the manifest records, and Verify confirms that the manifest matches its file,
// that the bundle matches its digest, and that the bundle holds the snapshot the manifest
// describes. Digest equality alone is not accepted: a byte string that is not a Git bundle
// fails here. This check proves the code evidence only. It does not prove a native resume.
func verifyCodeBinding(dataDir string, cp lineage.Checkpoint) error {
	c := cp.Code
	if c == nil {
		return lineage.ErrUnsupported
	}
	if c.CheckpointID != cp.ID || c.SnapshotSHA == "" || c.TreeSHA == "" || c.AdapterVersion == "" || c.ExcludeRules == "" {
		return lineage.ErrConflict
	}
	rawManifest, err := casRead(dataDir, c.ManifestSHA256)
	if err != nil {
		return err
	}
	var m codecheckpoint.Manifest
	if err := json.Unmarshal(rawManifest, &m); err != nil {
		return lineage.ErrConflict
	}
	if m.CheckpointID != cp.ID || m.SnapshotSHA != c.SnapshotSHA || m.TreeSHA != c.TreeSHA ||
		m.BundleSHA256 != c.BundleSHA256 || m.SourceHEAD != c.SourceHEAD || m.ExcludeRules != c.ExcludeRules {
		return lineage.ErrConflict
	}
	rawBundle, err := casRead(dataDir, c.BundleSHA256)
	if err != nil {
		return err
	}
	if m.BundleFile == "" || filepath.Base(m.BundleFile) != m.BundleFile {
		return lineage.ErrConflict
	}
	dir, err := os.MkdirTemp("", "ccverify-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	manifestPath := filepath.Join(dir, "manifest.json")
	bundlePath := filepath.Join(dir, m.BundleFile)
	if err := os.WriteFile(manifestPath, rawManifest, 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(bundlePath, rawBundle, 0o600); err != nil {
		return err
	}
	if err := codecheckpoint.Verify(context.Background(), codecheckpoint.Package{
		Manifest: m, BundlePath: bundlePath, ManifestPath: manifestPath,
	}); err != nil {
		return fmt.Errorf("%w: 代码证据校验失败：%v", lineage.ErrConflict, err)
	}
	return nil
}
