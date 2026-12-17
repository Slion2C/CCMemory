package checkpointengine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"agentrepo/internal/codecheckpoint"
	"agentrepo/internal/content"
	"agentrepo/internal/live"
	"agentrepo/internal/platform/safefs"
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
	m := pkg.Manifest
	// The manifest is metadata. It is read whole, but only after its size is
	// checked against maxCheckpointMetadataBytes, and the read stops at that
	// limit even if the file grows after the check.
	manifestRaw, err := readCodeManifest(ctx, pkg.ManifestPath, maxCheckpointMetadataBytes)
	if err != nil {
		return nil, err
	}
	manifestSHA := safefs.SHA256Hex(manifestRaw)
	if m.SnapshotSHA == "" || m.TreeSHA == "" || m.ExcludeRules == "" || in.AdapterVersion == "" {
		return nil, fmt.Errorf("代码清单缺少必要字段")
	}
	// The bundle is never read whole. The helper streams it into the CAS
	// directory under its own digest. The digest must match the manifest before
	// any binding is returned.
	bundleSHA, _, err := safefs.Freeze(ctx, in.ObjectDir, pkg.BundlePath, content.MaxObjectSize)
	if err != nil {
		return nil, err
	}
	if bundleSHA != m.BundleSHA256 {
		return nil, fmt.Errorf("代码包的 bundle 摘要与清单不一致")
	}
	// The manifest copy must be the same bytes that were hashed above. A file
	// that changed between the two reads gives a different digest and is refused.
	stagedManifest, _, err := safefs.Freeze(ctx, in.ObjectDir, pkg.ManifestPath, maxCheckpointMetadataBytes)
	if err != nil {
		return nil, err
	}
	if stagedManifest != manifestSHA {
		return nil, fmt.Errorf("代码清单在暂存时发生变化")
	}
	return &lineage.CodeBinding{
		SnapshotSHA: m.SnapshotSHA, TreeSHA: m.TreeSHA, Kind: m.Kind,
		ManifestSHA256: manifestSHA, BundleSHA256: bundleSHA,
		SourceHEAD: m.SourceHEAD, AdapterVersion: in.AdapterVersion, ExcludeRules: m.ExcludeRules, CheckpointID: in.CheckpointID,
	}, nil
}

// readCodeManifest reads the code manifest whole and never more than limit bytes.
// The size is checked with a stat before any buffer is allocated. The read stops
// at limit+1 bytes and stops when ctx is done, so a file that grows after the
// stat still cannot exceed limit.
func readCodeManifest(ctx context.Context, path string, limit int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("代码清单不是常规文件")
	}
	if info.Size() > limit {
		return nil, fmt.Errorf("代码清单为 %d 字节，超过上限 %d", info.Size(), limit)
	}
	raw, err := io.ReadAll(io.LimitReader(safefs.NewContextReader(ctx, f), limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("代码清单超过上限 %d 字节", limit)
	}
	return raw, nil
}

// SHA256Hex returns the hex SHA-256 digest of raw.
func SHA256Hex(raw []byte) string { return safefs.SHA256Hex(raw) }
