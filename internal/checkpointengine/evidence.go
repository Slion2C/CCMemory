package checkpointengine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"agentrepo/internal/codecheckpoint"
	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions/lineage"
)

// MaxPrefixVerifyBytes bounds how much of a frozen native prefix is rehashed
// while proving that a live file still matches the cut.
const MaxPrefixVerifyBytes int64 = 512 << 20

// ErrNativeChanged means the native session bytes at the cut no longer match
// the frozen copy. Code evidence for that freeze must not be published.
var ErrNativeChanged = errors.New("原生会话字节在代码采集期间发生变化")

// EvidenceInput ties one code capture to one native freeze.
type EvidenceInput struct {
	// SourceRoot is the working tree of the session. It must be a Git worktree top level.
	SourceRoot string
	// CheckpointID is the lineage checkpoint this evidence belongs to.
	CheckpointID string
	// SessionKey is the native session key, used as the codecheckpoint ref scope.
	SessionKey string
	// NativeFile is the live native session file, checked by the guard.
	NativeFile string
	// CutOffset and CutPrefix describe the frozen cut. CutPrefix is the digest of
	// the frozen main file's bytes [0, CutOffset), taken at freeze time.
	CutOffset int64
	CutPrefix string
	// ObjectDir is the CAS directory the Publish hook uploads from.
	ObjectDir string
	// AdapterVersion records the native adapter version the cut was taken with.
	AdapterVersion string
}

// CaptureEvidence captures the working tree next to a native freeze. It returns
// the binding and copies the code manifest and bundle into the CAS directory
// under their digests. Any failure returns an error. The caller records the
// reason and keeps the native checkpoint as partial. This function never returns
// a partial binding.
func CaptureEvidence(ctx context.Context, in EvidenceInput, bundles CodeBundle) (*lineage.CodeBinding, error) {
	if in.CutPrefix == "" {
		return nil, fmt.Errorf("代码证据缺少冻结前缀摘要")
	}
	if bundles == nil {
		return nil, fmt.Errorf("代码证据缺少快照能力")
	}
	// codecheckpoint rewrites a guard error into its own message, so the helper
	// records the native mismatch itself and reports the sentinel to the caller.
	nativeChanged := false
	guard := func(ctx context.Context) error {
		digest, _, err := livesync.PrefixDigest(ctx, in.NativeFile, in.CutOffset, MaxPrefixVerifyBytes)
		if err != nil {
			return err
		}
		if digest != in.CutPrefix {
			nativeChanged = true
			return ErrNativeChanged
		}
		return nil
	}
	// The staging directory is short and private, so Git's nested paths stay
	// under the Windows path limit. The lineage checkpoint ID alone is 75 chars.
	staging, err := os.MkdirTemp("", "ccp-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(staging)
	pkg, err := bundles.Capture(ctx, codecheckpoint.CaptureRequest{
		SourceRoot:   in.SourceRoot,
		OutputDir:    staging,
		CheckpointID: in.CheckpointID,
		SessionKey:   in.SessionKey,
		Guard:        guard,
	})
	if err != nil {
		if nativeChanged {
			return nil, ErrNativeChanged
		}
		return nil, err
	}
	manifestRaw, err := os.ReadFile(pkg.ManifestPath)
	if err != nil {
		return nil, err
	}
	bundleRaw, err := os.ReadFile(pkg.BundlePath)
	if err != nil {
		return nil, err
	}
	manifestSHA := SHA256Hex(manifestRaw)
	bundleSHA := SHA256Hex(bundleRaw)
	m := pkg.Manifest
	if m.BundleSHA256 != bundleSHA {
		return nil, fmt.Errorf("代码包的 bundle 摘要与清单不一致")
	}
	binding := &lineage.CodeBinding{
		SnapshotSHA: m.SnapshotSHA, TreeSHA: m.TreeSHA, ManifestSHA256: manifestSHA, BundleSHA256: bundleSHA,
		SourceHEAD: m.SourceHEAD, AdapterVersion: in.AdapterVersion, ExcludeRules: m.ExcludeRules, CheckpointID: in.CheckpointID,
	}
	if binding.SnapshotSHA == "" || binding.TreeSHA == "" || binding.ExcludeRules == "" || binding.AdapterVersion == "" {
		return nil, fmt.Errorf("代码清单缺少必要字段")
	}
	// The CAS copies are written under their digests, so the Publish hook uploads
	// them the same way it uploads native objects.
	if err := atomicfile.Write(filepath.Join(in.ObjectDir, manifestSHA), manifestRaw); err != nil {
		return nil, err
	}
	if err := atomicfile.Write(filepath.Join(in.ObjectDir, bundleSHA), bundleRaw); err != nil {
		return nil, err
	}
	return binding, nil
}

// SHA256Hex returns the hex SHA-256 digest of raw.
func SHA256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
