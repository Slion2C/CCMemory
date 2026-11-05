package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"time"

	"agentrepo/internal/agents"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/gitcheckpoint"
	"agentrepo/internal/storage/gitmeta"
	"agentrepo/internal/transport/hubclient"
)

func runnerProtocol(cfg Config, source runner.WorkspaceSource, transport *hubclient.ControlClient, x *runner.Executor, adapters map[string]sessions.TranscriptAdapter) *runner.ProtocolRunner {
	p := &runner.ProtocolRunner{Dir: cfg.DataDir, Transport: transport, Source: source, Adapters: adapters}
	p.Active = x.MaintainManaged
	p.StoppedHistory = func(ctx context.Context, r runner.ProtocolReceipt) (lineage.Transcript, error) {
		items, _, err := source.Snapshot(ctx, r.Run.Runtime.DeviceID)
		if err != nil {
			return lineage.Transcript{}, err
		}
		for _, item := range items {
			home, _ := filepath.EvalSymlinks(item.Home)
			if item.Key == r.Copy.NativeKey && home == r.Copy.HomeID {
				f, err := os.Open(item.File)
				if err != nil {
					return lineage.Transcript{}, err
				}
				defer f.Close()
				return lineage.ReadTranscript(ctx, f, adapters[item.Agent])
			}
		}
		return lineage.Transcript{}, fmt.Errorf("停止后的原生会话文件不可用")
	}

	legacyTransfers := map[string]bool{}
	p.BeforeStop = func(ctx context.Context, token string, r runner.ProtocolReceipt) error {
		all, err := x.Transport.Executions(ctx, token)
		if err != nil {
			return err
		}
		for _, e := range all {
			if e.Key == r.LineageID && e.Transfer != nil && e.Transfer.Phase == "stopping" && x.BeforeStop != nil {
				legacyTransfers[r.Run.ID] = true
				if err = x.BeforeStop(ctx, e); err != nil {
					_, updateErr := x.Transport.UpdateExecution(ctx, token, e.Key, sessions.ExecutionRequest{Action: "stop_blocked", Claim: e.Runs[e.CurrentRun].Claim(e.Key), Report: &sessions.TransferReport{Error: err.Error()}})
					return errors.Join(err, updateErr)
				}
			}
		}
		return nil
	}
	p.Acquire = func(ctx context.Context, r sessions.RunView) (runner.AcquiredProcess, error) {
		process, err := x.Start(ctx, r)
		if err != nil {
			var safe *runner.SafeStartError
			state := "created_alive_or_unknown"
			if errors.As(err, &safe) {
				state = "created_exited_tree_zero"
			}
			return runner.AcquiredProcess{}, &runner.AcquisitionError{Failure: lineage.StartFailure{Reason: "unknown", ProcessState: state, SessionAcquired: "unknown"}, Err: err}
		}
		if cfg.SessionAcquisition == nil {
			// Temporary default authorized by the user: worker readiness is
			// sufficient to proceed until native acquisition adapters are wired.
			// Keep the assumption explicit in the durable process handle.
			return runner.AcquiredProcess{Process: process, Handle: "assumed-native-" + r.ID}, nil
		}
		handle, err := cfg.SessionAcquisition(ctx, r, process)
		if err != nil || handle == "" {
			if err == nil {
				err = fmt.Errorf("缺少原生会话占用证明")
			}
			stopCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			stopErr := errors.Join(process.Pause(stopCtx), process.Stop(stopCtx))
			cancel()
			state := "created_alive_or_unknown"
			if stopErr == nil {
				state = "created_exited_tree_zero"
				_ = process.Close()
			}
			return runner.AcquiredProcess{}, &runner.AcquisitionError{Failure: lineage.StartFailure{Reason: "unknown", ProcessState: state, SessionAcquired: "unknown"}, Err: errors.Join(err, stopErr)}
		}
		return runner.AcquiredProcess{Process: process, Handle: handle}, nil
	}
	objectPath := func(digest string) string { return filepath.Join(cfg.DataDir, "runner", "checkpoint-objects", digest) }
	p.Capture = func(ctx context.Context, r runner.ProtocolReceipt, mode string) (lineage.Checkpoint, error) {
		if mode != "live" && mode != "quiesced" {
			return lineage.Checkpoint{}, fmt.Errorf("无效的检查点捕获模式：%s", mode)
		}
		items, _, err := source.Snapshot(ctx, r.Claim.Runtime.DeviceID)
		if err != nil {
			return lineage.Checkpoint{}, err
		}
		var item sessions.Session
		for _, v := range items {
			home, _ := filepath.EvalSymlinks(v.Home)
			if v.Key == r.Copy.NativeKey && home == r.Copy.HomeID {
				item = v
				break
			}
		}
		if item.File == "" {
			return lineage.Checkpoint{}, fmt.Errorf("停止后的原生 copy 不存在")
		}
		// Capture the same Git tree on both sides of native-state export.
		w := gitmeta.ProbeDirectory(ctx, r.Claim.Runtime.DeviceID, item.CWD)
		var workspace *sessions.WorkspaceCheckpoint
		if !w.IsGit && gitmeta.HasRepository(ctx, item.CWD) {
			return lineage.Checkpoint{}, fmt.Errorf("Git 仓库探测未完成")
		}
		legacy := legacyTransfers[r.Run.ID]
		if mode == "quiesced" {
			delete(legacyTransfers, r.Run.ID)
		}
		if w.IsGit && !legacy && (mode == "live" || r.ManualCheckpoint || r.Run.Origin == "hub") {
			if mode == "live" {
				process, _ := p.ManagedProcess(r.Run.ID).(*runnerProcess)
				if process == nil {
					return lineage.Checkpoint{}, fmt.Errorf("等待受管空闲边界")
				}
				if !process.idleTree() || !turnEnded(item) {
					return lineage.Checkpoint{}, fmt.Errorf("等待 Agent 回合结束及子进程静止")
				}
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
				release, err := process.checkpointGate(ctx)
				if err != nil {
					return lineage.Checkpoint{}, err
				}
				defer release()
			}
			before, err := gitcheckpoint.Capture(ctx, item.CWD)
			if err != nil {
				return lineage.Checkpoint{}, err
			}
			remote, err := gitcheckpoint.PushRemote(ctx, item.CWD)
			if err != nil {
				return lineage.Checkpoint{}, err
			}
			sub, err := filepath.Rel(w.WorktreeRoot, item.CWD)
			if err != nil {
				return lineage.Checkpoint{}, err
			}
			identityURL := gitcheckpoint.RemoteURL(ctx, item.CWD, "origin")
			if sessions.NormalizeRemoteURL(identityURL) != w.RepoKey {
				identityURL = w.RemoteURL
			}
			workspace = &sessions.WorkspaceCheckpoint{RemoteURL: gitcheckpoint.RemoteURL(ctx, item.CWD, remote), IdentityURL: identityURL, CodeBytes: before.Bytes, SourceLineage: r.LineageID, RepoKey: w.RepoKey, Commit: before.Commit, Remote: remote, Subdir: filepath.ToSlash(sub), Included: before.Included, Excluded: before.Excluded}
		}
		engine := agents.StateEngine()
		result, err := engine.Export(ctx, item, func(ctx context.Context, path, kind string) (string, error) {
			raw, err := os.ReadFile(path)
			if err != nil {
				return "", err
			}
			sum := sha256.Sum256(raw)
			digest := hex.EncodeToString(sum[:])
			target := objectPath(digest)
			if err = os.MkdirAll(filepath.Dir(target), 0700); err != nil {
				return "", err
			}
			return digest, atomicfile.Write(target, raw)
		})
		if err != nil {
			return lineage.Checkpoint{}, err
		}
		if workspace != nil {
			after, err := gitcheckpoint.Capture(ctx, item.CWD)
			if err != nil {
				return lineage.Checkpoint{}, err
			}
			if after.Commit != workspace.Commit || !reflect.DeepEqual(after.Included, workspace.Included) || !reflect.DeepEqual(after.Excluded, workspace.Excluded) {
				return lineage.Checkpoint{}, agentstate.ErrSourceChanged
			}
			if mode == "live" {
				process, _ := p.ManagedProcess(r.Run.ID).(*runnerProcess)
				if process == nil || !process.idleTree() || !turnEnded(item) {
					return lineage.Checkpoint{}, agentstate.ErrSourceChanged
				}
			}
			workspace.Redactions, err = redactCheckpointFiles(&result.Manifest, objectPath)
			if err != nil {
				return lineage.Checkpoint{}, err
			}
			info, err := os.Stat(item.File)
			if err != nil {
				return lineage.Checkpoint{}, err
			}
			result.Manifest.CreatedAt = info.ModTime().UTC()
			result.Manifest.Workspace = workspace
			data, err := engine.MarshalManifest(result.Manifest)
			if err != nil {
				return lineage.Checkpoint{}, err
			}
			sum := sha256.Sum256(data)
			result.ManifestSHA256 = hex.EncodeToString(sum[:])
			if err = atomicfile.Write(objectPath(result.ManifestSHA256), data); err != nil {
				return lineage.Checkpoint{}, err
			}
		}
		adapter, _ := engine.For(item.Agent)
		var scan lineage.Transcript
		objects := map[string]bool{}
		for _, file := range result.Manifest.Files {
			objects[file.SHA256] = true
			if file.Kind == adapter.MainKind() {
				raw, err := os.ReadFile(objectPath(file.SHA256))
				if err != nil {
					return lineage.Checkpoint{}, err
				}
				scan, err = lineage.ReadTranscript(ctx, bytes.NewReader(raw), adapters[item.Agent])
				if err != nil {
					return lineage.Checkpoint{}, err
				}
			}
		}
		if len(scan.Heads) == 0 || !scan.Complete {
			return lineage.Checkpoint{}, lineage.ErrCheckpointLag
		}
		if workspace != nil {
			// Check the captured native boundary again after both code reads.
			file, err := os.Open(item.File)
			if err != nil {
				return lineage.Checkpoint{}, err
			}
			sourceScan, err := lineage.ReadTranscript(ctx, file, adapters[item.Agent])
			file.Close()
			if err != nil {
				return lineage.Checkpoint{}, err
			}
			if !sourceScan.Complete || sourceScan.Cut.Offset != scan.Cut.Offset || sourceScan.Heads[len(sourceScan.Heads)-1] != scan.Heads[len(scan.Heads)-1] {
				return lineage.Checkpoint{}, agentstate.ErrSourceChanged
			}
		}
		cp := lineage.Checkpoint{Workspace: workspace, Manifest: result.ManifestSHA256, NativeCut: scan.Cut, CoversThrough: scan.Heads[len(scan.Heads)-1], Recoverability: "verified", CaptureMode: mode, Claim: r.Claim}
		for hash := range objects {
			cp.Objects = append(cp.Objects, hash)
		}
		sort.Strings(cp.Objects)
		if cp.Workspace != nil {
			if err := gitcheckpoint.Pin(ctx, item.CWD, cp.Manifest, cp.Workspace.Commit); err != nil {
				return lineage.Checkpoint{}, err
			}
		}
		return cp, nil
	}
	p.CapturedHistory = func(ctx context.Context, r runner.ProtocolReceipt) (lineage.Transcript, error) {
		raw, err := os.ReadFile(objectPath(r.Checkpoint.Manifest))
		if err != nil {
			return lineage.Transcript{}, err
		}
		engine := agents.StateEngine()
		manifest, err := engine.ReadManifest(raw)
		if err != nil {
			return lineage.Transcript{}, err
		}
		adapter, _ := engine.For(manifest.Agent)
		for _, file := range manifest.Files {
			if file.Kind == adapter.MainKind() {
				raw, err = os.ReadFile(objectPath(file.SHA256))
				if err != nil {
					return lineage.Transcript{}, err
				}
				return lineage.ReadTranscript(ctx, bytes.NewReader(raw), adapters[manifest.Agent])
			}
		}
		return lineage.Transcript{}, lineage.ErrCheckpointLag
	}
	p.ReleaseCheckpointPin = func(ctx context.Context, r runner.ProtocolReceipt) error {
		raw, err := os.ReadFile(objectPath(r.Checkpoint.Manifest))
		if err != nil {
			return err
		}
		m, err := agents.StateEngine().ReadManifest(raw)
		if err != nil {
			return err
		}
		return gitcheckpoint.ReleasePin(ctx, m.SourceCWD, r.Checkpoint.Manifest, r.Checkpoint.Workspace.Commit)
	}
	p.Publish = func(ctx context.Context, token string, r runner.ProtocolReceipt) error {
		raw, err := os.ReadFile(objectPath(r.Checkpoint.Manifest))
		if err != nil {
			return err
		}
		manifest, err := agents.StateEngine().ReadManifest(raw)
		if err != nil {
			return err
		}
		if w := manifest.Workspace; w != nil {
			ref := workspaceRef(r.LineageID, r.Checkpoint.ID)
			if err := gitcheckpoint.Publish(ctx, manifest.SourceCWD, w.Remote, ref, w.Commit); err != nil {
				return err
			}
		}

		client := &hubclient.BlobClient{HubURL: cfg.HubURL, Token: token, LineageID: r.LineageID, CopyID: r.Copy.ID, Project: manifest.SourceCWD}
		upload := func(hash, kind string) error {
			if manifest.Workspace != nil {
				kind = lineage.WorkspaceBlobKind(r.Checkpoint.ID)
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
				_, _ = transport.ProtocolAction(ctx, token, lineage.Request{Version: lineage.Version, Action: "checkpoint.progress", LineageID: r.LineageID, Runtime: r.Claim.Runtime, Copy: r.Copy, Claim: r.Claim, CheckpointID: r.Checkpoint.ID, CheckpointRequestID: r.CheckpointRequestID, Stage: "UPLOADING", Detail: fmt.Sprintf("已确认 %d/%d 个会话文件，Git 引用已校验", i, len(manifest.Files)), RequestID: fmt.Sprintf("progress-%d", lastReport.UnixNano())})
			}
			if err = upload(file.SHA256, file.Kind); err != nil {
				return err
			}
		}
		return upload(r.Checkpoint.Manifest, agentstate.KindManifest)
	}
	return p
}
