package app

import (
	"agentrepo/internal/agentstate"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"agentrepo/internal/agents"
	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/gitmeta"
	"agentrepo/internal/storage/sessionfs"
	"agentrepo/internal/transport/hubclient"
)

// Each restored copy gets a native home. Discovery scans homes separately so
// equal native IDs in two homes do not collapse into one physical copy.
type runnerSource struct {
	roots []sessions.Root
	dir   string
	all   bool
	fast  bool
}

func (s runnerSource) Snapshot(ctx context.Context, device string) ([]sessions.Session, []sessions.RepoWorkspace, error) {
	roots := append([]sessions.Root{}, s.roots...)
	paths, err := filepath.Glob(filepath.Join(s.dir, "runner", "homes", "*", "*"))
	if err != nil {
		return nil, nil, err
	}
	for _, path := range paths {
		agent := filepath.Base(path)
		if agent == "codex" || agent == "claude" {
			roots = append(roots, sessions.Root{Agent: agent, Home: path})
		}
	}
	var all []sessions.Session
	index := map[string]int{}
	for _, root := range roots {
		items, _ := sessionfs.New([]sessions.Root{root}, agents.Transcripts()...).Refresh()
		for _, item := range items {
			if at, ok := index[item.Key]; ok && !s.all {
				all[at] = item
			} else {
				index[item.Key] = len(all)
				all = append(all, item)
			}
		}
	}
	if s.fast {
		workspaces := []sessions.RepoWorkspace{}
		for i := range all {
			w := sessions.ScopeWorkspace(device, sessions.RepoWorkspace{CWD: all[i].CWD})
			all[i].RepoKey = w.RepoKey
			all[i].RepoName = w.RepoName
			all[i].DeviceID = device
			workspaces = append(workspaces, w)
		}
		return all, workspaces, nil
	}
	items, workspaces := gitmeta.Enrich(ctx, device, all)
	return items, workspaces, nil
}

func runnerProtocol(cfg Config, source runner.WorkspaceSource, transport *hubclient.ControlClient, x *runner.Executor, adapters map[string]sessions.TranscriptAdapter) *runner.ProtocolRunner {
	p := &runner.ProtocolRunner{Dir: cfg.DataDir, Transport: transport, Source: source, Adapters: adapters}
	p.Active = x.MaintainManaged
	p.StoppedHistory = func(ctx context.Context, r runner.ProtocolReceipt) (lineage.Transcript, error) {
		items, _ := sessionfs.New([]sessions.Root{{Agent: r.Agent, Home: r.Copy.HomeID}}, agents.Transcripts()...).Refresh()
		if r.Agent == "" {
			for _, adapter := range agents.Transcripts() {
				found, _ := sessionfs.New([]sessions.Root{{Agent: adapter.Name(), Home: r.Copy.HomeID}}, adapter).Refresh()
				items = append(items, found...)
			}
		}
		for _, item := range items {
			if item.Key == r.Copy.NativeKey {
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

	p.BeforeStop = func(ctx context.Context, token string, r runner.ProtocolReceipt) error {
		all, err := x.Transport.Executions(ctx, token)
		if err != nil {
			return err
		}
		for _, e := range all {
			if e.Key == r.LineageID && e.Transfer != nil && e.Transfer.Phase == "stopping" && x.BeforeStop != nil {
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
	p.Capture = func(ctx context.Context, r runner.ProtocolReceipt) (lineage.Checkpoint, error) {
		items, _, err := source.Snapshot(ctx, r.Run.Runtime.DeviceID)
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
		cp := lineage.Checkpoint{ID: "checkpoint-" + r.Run.ID, Manifest: result.ManifestSHA256, NativeCut: scan.Cut, CoversThrough: scan.Heads[len(scan.Heads)-1], Recoverability: "verified", CaptureMode: "quiesced", Claim: r.Claim}
		for hash := range objects {
			cp.Objects = append(cp.Objects, hash)
		}
		sort.Strings(cp.Objects)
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
	p.Publish = func(ctx context.Context, token string, r runner.ProtocolReceipt) error {
		raw, err := os.ReadFile(objectPath(r.Checkpoint.Manifest))
		if err != nil {
			return err
		}
		manifest, err := agents.StateEngine().ReadManifest(raw)
		if err != nil {
			return err
		}
		client := &hubclient.BlobClient{HubURL: cfg.HubURL, Token: token, LineageID: r.LineageID, CopyID: r.Copy.ID, Project: manifest.SourceCWD}
		upload := func(hash, kind string) error {
			got, err := client.Upload(ctx, objectPath(hash), hubclient.BlobMeta{Project: manifest.SourceCWD, SessionKey: "device:" + r.Run.Runtime.DeviceID + ":" + r.Copy.NativeKey, Kind: kind})
			if err == nil && got != hash {
				return fmt.Errorf("checkpoint upload hash changed")
			}
			return err
		}
		for _, file := range manifest.Files {
			if err = upload(file.SHA256, file.Kind); err != nil {
				return err
			}
		}
		return upload(r.Checkpoint.Manifest, agentstate.KindManifest)
	}
	return p
}
