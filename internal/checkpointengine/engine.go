package checkpointengine

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"agentrepo/internal/agentstate"
	"agentrepo/internal/live"
	"agentrepo/internal/platform/safefs"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/transport/httpapi"
	"agentrepo/internal/transport/hubclient"
)

// ProtocolTransport carries the progress frames a publish emits. The engine
// never opens the Hub connection itself.
type ProtocolTransport interface {
	ProtocolAction(context.Context, string, lineage.Request) (lineage.Result, error)
}

// SnapshotSource is the authenticated Hub read the publish path uses to check
// that a v2 attachment closure is supported before any object is uploaded.
type SnapshotSource interface {
	ProtocolSnapshot(context.Context, string) (lineage.Snapshot, error)
}

// Options are the explicit capabilities the checkpoint engine needs. DataDir is
// the only location it writes to.
type Options struct {
	DataDir          string
	HubURL           string
	State            *agentstate.Engine
	TurnEnded        func(agent string, raw []byte) bool
	Source           runner.WorkspaceSource
	Adapters         map[string]sessions.TranscriptAdapter
	Workspaces       WorkspaceSnapshot
	Bundles          CodeBundle
	ResumeProbe      agentstate.ResumeProbe
	Transport        ProtocolTransport
	Snapshots        SnapshotSource
	WorkspaceRef     func(lineageID, checkpointID string) string
	PublishWorkspace func(ctx context.Context, cwd, remote, ref, commit string) error
	// PublishLFS sends the Git LFS objects a snapshot's pointers name. It is
	// required only when WorkspacePolicy.AllowLFS is set.
	PublishLFS func(ctx context.Context, cwd, remote, commit string) error
	// WorkspacePolicy bounds the code-side capture.
	WorkspacePolicy WorkspacePolicy
	// TestUpload replaces the blob uploader. handled=true means the callback
	// consumed the upload; it exists only for app integration tests.
	TestUpload func(hash, kind string) (handled bool, err error)
}

// Engine owns the device-side checkpoint lifecycle. The code-lifecycle
// operations are package functions today; Publish is the first method that
// needs the engine's ports.
type Engine struct {
	opts Options
}

func New(opts Options) *Engine { return &Engine{opts: opts} }

// Publish uploads one frozen checkpoint and its Git workspace reference. A code
// upload failure downgrades the checkpoint instead of losing the native
// package.
func (e *Engine) Publish(ctx context.Context, token string, r runner.ProtocolReceipt) error {
	if r.Checkpoint == nil || !lineage.ValidHash(r.Checkpoint.Manifest) {
		return lineage.ErrConflict
	}
	objectPath := func(digest string) string {
		return filepath.Join(e.opts.DataDir, "runner", "checkpoint-objects", digest)
	}
	raw, err := safefs.ReadBounded(ctx, objectPath(r.Checkpoint.Manifest), maxCheckpointMetadataBytes)
	if err != nil {
		return err
	}
	if safefs.SHA256Hex(raw) != r.Checkpoint.Manifest {
		return livesync.ErrObjectDigest
	}
	engine := e.opts.State
	if engine == nil {
		return fmt.Errorf("检查点引擎缺少原生状态引擎")
	}
	manifest, err := engine.ReadManifest(raw)
	if err != nil {
		return err
	}
	// The published bytes decide the format, never a stored label. A v2
	// closure requires the authenticated Hub snapshot to advertise the
	// capability before any object upload. v1 keeps its historical path.
	if err = requireNativeAttachmentsV2(ctx, e.opts.Snapshots, token, manifest.Format); err != nil {
		return err
	}
	if w := manifest.Workspace; w != nil {
		if e.opts.PublishWorkspace == nil || e.opts.WorkspaceRef == nil {
			return fmt.Errorf("检查点引擎缺少 Git workspace 发布能力")
		}
		ref := e.opts.WorkspaceRef(r.LineageID, r.Checkpoint.ID)
		// LFS objects travel before the ref, so a fetched checkpoint ref never
		// names an object the remote does not hold.
		if w.LFSUsed {
			if e.opts.PublishLFS == nil {
				return fmt.Errorf("检查点引擎缺少 Git LFS 发布能力")
			}
			if err := e.opts.PublishLFS(ctx, manifest.SourceCWD, w.Remote, w.Commit); err != nil {
				return err
			}
		}
		if err := e.opts.PublishWorkspace(ctx, manifest.SourceCWD, w.Remote, ref, w.Commit); err != nil {
			return err
		}
	}

	client := &hubclient.BlobClient{HubURL: e.opts.HubURL, Token: token, LineageID: r.LineageID, CopyID: r.Copy.ID, Project: manifest.SourceCWD}
	upload := func(hash, kind string) error {
		if !lineage.ValidHash(hash) {
			return lineage.ErrConflict
		}
		if manifest.Workspace != nil {
			kind = lineage.WorkspaceBlobKind(r.Checkpoint.ID)
		}
		if e.opts.TestUpload != nil {
			if handled, err := e.opts.TestUpload(hash, kind); handled {
				return err
			}
		}
		got, err := client.Upload(ctx, objectPath(hash), hubclient.BlobMeta{Project: manifest.SourceCWD, SessionKey: "device:" + r.Claim.Runtime.DeviceID + ":" + r.Copy.NativeKey, Kind: kind})
		if err == nil && got != hash {
			return fmt.Errorf("checkpoint upload hash changed")
		}
		return err
	}
	lastReport := time.Now()
	for i, file := range manifest.Files {
		if manifest.Workspace != nil && (i == 0 || time.Since(lastReport) >= time.Second) {
			lastReport = time.Now()
			if e.opts.Transport != nil {
				_, _ = e.opts.Transport.ProtocolAction(ctx, token, lineage.Request{Version: lineage.Version, Action: "checkpoint.progress", LineageID: r.LineageID, Runtime: r.Claim.Runtime, Copy: r.Copy, Claim: r.Claim, CheckpointID: r.Checkpoint.ID, CheckpointRequestID: r.CheckpointRequestID, Stage: "UPLOADING", Detail: fmt.Sprintf("已确认 %d/%d 个会话文件，Git 引用已校验", i, len(manifest.Files)), RequestID: fmt.Sprintf("progress-%d", lastReport.UnixNano())})
			}
		}
		if err = upload(file.SHA256, file.Kind); err != nil {
			return err
		}
	}
	// Declared workspace supplements are Hub objects, not Git blobs. They travel
	// with the checkpoint so the Hub can verify and pin them in the same
	// transaction; the Git commit deliberately does not contain them.
	if w := manifest.Workspace; w != nil && len(w.Supplements) > 0 {
		if err := requireWorkspaceSupplementsV1(ctx, e.opts.Snapshots, token); err != nil {
			return err
		}
		for i, item := range w.Supplements {
			info, statErr := os.Stat(objectPath(item.SHA256))
			if statErr != nil || info.Size() != item.Size {
				return fmt.Errorf("工作区补充包对象缺失或大小不符：%s", item.Path)
			}
			if err = upload(item.SHA256, "supplement"); err != nil {
				return err
			}
			if e.opts.Transport != nil && (i == 0 || time.Since(lastReport) >= time.Second) {
				lastReport = time.Now()
				_, _ = e.opts.Transport.ProtocolAction(ctx, token, lineage.Request{Version: lineage.Version, Action: "checkpoint.progress", LineageID: r.LineageID, Runtime: r.Claim.Runtime, Copy: r.Copy, Claim: r.Claim, CheckpointID: r.Checkpoint.ID, CheckpointRequestID: r.CheckpointRequestID, Stage: "UPLOADING", Detail: fmt.Sprintf("已上传 %d/%d 个工作区补充文件", i+1, len(w.Supplements)), RequestID: fmt.Sprintf("supplement-%d", lastReport.UnixNano())})
			}
		}
	}
	// Code objects travel with the checkpoint. The Hub pins them in the same
	// transaction as the checkpoint and checks them against the binding. A code
	// upload failure never costs the native checkpoint.
	if code := r.Checkpoint.Code; code != nil {
		codeErr := upload(code.ManifestSHA256, "code-manifest")
		if codeErr == nil {
			codeErr = upload(code.BundleSHA256, "code-bundle")
		}
		if codeErr != nil {
			log.Printf("代码对象上传失败，检查点降级为部分证据（%s）：%v", r.Checkpoint.ID, codeErr)
			r.Checkpoint.Code = nil
			if r.Checkpoint.Recoverability == "verified" {
				r.Checkpoint.Recoverability = "partial"
			}
		}
	}
	return upload(r.Checkpoint.Manifest, agentstate.KindManifest)
}

// workspaceSupplementsV1Capability is the wire name of the Hub workspace
// supplement support. It aliases the HTTP constant instead of defining a second
// spelling, so the Hub handler, the Runner and the baseline gate agree.
const workspaceSupplementsV1Capability = httpapi.CapabilityWorkspaceSupplementsV1

// requireWorkspaceSupplementsV1 checks the authenticated Hub snapshot before a
// checkpoint that names supplements may cross the network. A missing capability
// is the typed lineage.ErrUnsupported, so a caller can distinguish an old Hub
// from a storage or transport failure, and it never uploads an unverified asset.
func requireWorkspaceSupplementsV1(ctx context.Context, source SnapshotSource, token string) error {
	if source == nil {
		return fmt.Errorf("%w：没有可用的 Hub 认证快照，无法确认 %s", lineage.ErrUnsupported, workspaceSupplementsV1Capability)
	}
	snap, err := source.ProtocolSnapshot(ctx, token)
	if err != nil {
		return err
	}
	for _, capability := range snap.Capabilities {
		if capability == workspaceSupplementsV1Capability {
			return nil
		}
	}
	return fmt.Errorf("%w：Hub 未声明 %s", lineage.ErrUnsupported, workspaceSupplementsV1Capability)
}

// nativeAttachmentsV2Capability is the wire name of the native-state v2
// attachment closure. It aliases the HTTP constant instead of defining a second
// spelling, so the Hub handler, the Runner and the baseline gate agree.
const nativeAttachmentsV2Capability = httpapi.CapabilityNativeAttachmentsV2

// requireNativeAttachmentsV2 checks the authenticated Hub snapshot before a v2
// package may cross the network. A v1 package keeps its historical behavior and
// needs no extra capability. A missing capability is the typed
// lineage.ErrUnsupported, so a caller can distinguish an old Hub from a storage
// or transport failure; it is never a reason to strip the attachment closure or
// to treat stored metadata as proof.
func requireNativeAttachmentsV2(ctx context.Context, source SnapshotSource, token, format string) error {
	if format != agentstate.ManifestFormatV2 {
		return nil
	}
	if source == nil {
		return fmt.Errorf("%w：没有可用的 Hub 认证快照，无法确认 %s", lineage.ErrUnsupported, nativeAttachmentsV2Capability)
	}
	snap, err := source.ProtocolSnapshot(ctx, token)
	if err != nil {
		return err
	}
	for _, capability := range snap.Capabilities {
		if capability == nativeAttachmentsV2Capability {
			return nil
		}
	}
	// No source path, manifest digest or object list is echoed here: the value
	// may be logged by the Runner and must stay free of private locations.
	return fmt.Errorf("%w：Hub 未声明 %s", lineage.ErrUnsupported, nativeAttachmentsV2Capability)
}
