package app

import (
	"context"

	"agentrepo/internal/checkpointengine"
	"agentrepo/internal/codecheckpoint"
	"agentrepo/internal/runner"
	"agentrepo/internal/runnerengine"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/gitcheckpoint"
	"agentrepo/internal/storage/gitmeta"
)

// workspaceSnapshotAdapter implements checkpointengine.WorkspaceSnapshot with
// the read-only Git probes and the hidden-ref workspace engine.
type workspaceSnapshotAdapter struct{}

func (workspaceSnapshotAdapter) Probe(ctx context.Context, deviceID, cwd string) checkpointengine.WorkspaceInfo {
	w := gitmeta.ProbeDirectory(ctx, deviceID, cwd)
	return checkpointengine.WorkspaceInfo{
		IsGit: w.IsGit, WorktreeRoot: w.WorktreeRoot, RepoKey: w.RepoKey, RemoteURL: w.RemoteURL,
	}
}

func (workspaceSnapshotAdapter) HasRepository(ctx context.Context, cwd string) bool {
	return gitmeta.HasRepository(ctx, cwd)
}

func (workspaceSnapshotAdapter) HasRemote(ctx context.Context, cwd string) bool {
	return gitcheckpoint.HasRemote(ctx, cwd)
}

func (workspaceSnapshotAdapter) Capture(ctx context.Context, cwd string, opts checkpointengine.WorkspaceOptions) (checkpointengine.WorkspaceCapture, error) {
	s, err := gitcheckpoint.CaptureWithOptions(ctx, cwd, gitcheckpoint.CaptureOptions{
		AllowLFS:     opts.AllowLFS,
		MaxBlobBytes: opts.MaxBlobBytes,
		ExcludePaths: opts.ExcludePaths,
	})
	return checkpointengine.WorkspaceCapture{Commit: s.Commit, Bytes: s.Bytes, Included: s.Included, Excluded: s.Excluded, LFSUsed: s.LFSUsed}, err
}

func (workspaceSnapshotAdapter) PushRemote(ctx context.Context, cwd string) (string, error) {
	return gitcheckpoint.PushRemote(ctx, cwd)
}

func (workspaceSnapshotAdapter) RemoteURL(ctx context.Context, cwd, name string) string {
	return gitcheckpoint.RemoteURL(ctx, cwd, name)
}

func (workspaceSnapshotAdapter) Pin(ctx context.Context, cwd, manifest, commit string) error {
	return gitcheckpoint.Pin(ctx, cwd, manifest, commit)
}

// codeBundleAdapter implements checkpointengine.CodeBundle.
type codeBundleAdapter struct{}

func (codeBundleAdapter) Capture(ctx context.Context, req codecheckpoint.CaptureRequest) (codecheckpoint.Package, error) {
	return codecheckpoint.Capture(ctx, req)
}

// checkpointRestorer implements runnerengine.CheckpointRestorer without making
// the two engines import each other.
type checkpointRestorer struct{}

func (checkpointRestorer) RestoreBound(ctx context.Context, download func(context.Context, string, string) error, scratch string, cp lineage.Checkpoint, cwd string) error {
	return checkpointengine.RestoreBound(ctx, download, scratch, cp, cwd)
}

// checkpointService implements runnerengine.Checkpoints over the concrete
// checkpoint engine.
type checkpointService struct{ engine *checkpointengine.Engine }

func (s checkpointService) Capture(ctx context.Context, r runner.ProtocolReceipt, mode string, legacy bool, gate runnerengine.Quiescence) (lineage.Checkpoint, error) {
	return s.engine.Capture(ctx, checkpointengine.CaptureRequest{Receipt: r, Mode: mode, Legacy: legacy, Quiescence: gate})
}

func (s checkpointService) Publish(ctx context.Context, token string, r runner.ProtocolReceipt) error {
	return s.engine.Publish(ctx, token, r)
}

// testCheckpointUpload replaces the blob uploader of the checkpoint Publish
// hook. Only app integration tests set it.
var testCheckpointUpload func(hash, kind string) error

func testCheckpointUploadHook(hash, kind string) (bool, error) {
	if testCheckpointUpload != nil {
		return true, testCheckpointUpload(hash, kind)
	}
	return false, nil
}
