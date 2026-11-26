package runnerengine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"agentrepo/internal/agentstate"
	"agentrepo/internal/live"
	"agentrepo/internal/platform/safefs"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/gitcheckpoint"
	"agentrepo/internal/terminal"
	"agentrepo/internal/transport/hubclient"
)

// recoveryEngine is the production engine unless a test injected one.
func (c Options) recoveryEngine() *agentstate.Engine {
	if c.State != nil {
		return c.State
	}
	if c.Agents != nil {
		return c.Agents.StateEngine()
	}
	return nil
}

func NewProtocolRunner(cfg Options, source runner.WorkspaceSource, transport *hubclient.ControlClient, x *runner.Executor, adapters map[string]sessions.TranscriptAdapter) *runner.ProtocolRunner {
	p := &runner.ProtocolRunner{Dir: cfg.DataDir, Transport: transport, Source: source, Adapters: adapters, NativeReadAsync: cfg.DeltaInterval > 0, HeartbeatInterval: runner.DefaultHeartbeatInterval, SessionPolicy: cfg.SessionPolicy}
	// One prefix-digest cache instance is shared with LiveSync (NewLiveSync reads
	// it back from this runner), so protocol observation, canonical flush and
	// delta planning do not each rehash the same acknowledged native prefix.
	p.PrefixDigests = cfg.PrefixDigests
	if p.PrefixDigests == nil {
		p.PrefixDigests = livesync.NewPrefixDigestCache()
	}
	p.Active = x.MaintainManaged
	p.StoppedHistoryStream = stoppedCheckpointStream(cfg, source, adapters)
	p.CapturedHistoryStream = capturedCheckpointStream(cfg, adapters)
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
				info, err := f.Stat()
				if err != nil {
					return lineage.Transcript{}, err
				}
				if info.Size() > maxLegacyTranscriptBytes {
					return lineage.Transcript{}, livesync.ErrPrefixTooLarge
				}
				return lineage.ReadTranscript(ctx, f, adapters[item.Agent])
			}
		}
		return lineage.Transcript{}, fmt.Errorf("停止后的原生会话文件不可用")
	}

	var legacyTransfers sync.Map
	p.BeforeStop = func(ctx context.Context, token string, r runner.ProtocolReceipt) error {
		all, err := x.Transport.Executions(ctx, token)
		if err != nil {
			return err
		}
		for _, e := range all {
			if e.Key == r.LineageID && e.Transfer != nil && e.Transfer.Phase == "stopping" && x.BeforeStop != nil {
				legacyTransfers.Store(r.Run.ID, true)
				if err = x.BeforeStop(ctx, e); err != nil {
					_, updateErr := x.Transport.UpdateExecution(ctx, token, e.Key, sessions.ExecutionRequest{Action: "stop_blocked", Claim: e.Runs[e.CurrentRun].Claim(e.Key), Report: &sessions.TransferReport{Error: err.Error()}})
					return errors.Join(err, updateErr)
				}
			}
		}
		return nil
	}
	p.Acquire = func(ctx context.Context, r sessions.RunView) (runner.AcquiredProcess, error) {
		// The same machine can run Local mode and this Runner over one native
		// home. Only the shared fence knows about the other instance, so every
		// start probes it before creating a process.
		busy := func(nativeID, agent, cwd, home string) error {
			if cfg.SharedLockDir == "" {
				return nil
			}
			key := terminal.SharedLockKeyFor(agent, nativeID, cwd, home)
			owner, held := terminal.ProbeSharedLock(cfg.SharedLockDir, key)
			if !held {
				return nil
			}
			message := terminal.SharedLockMessageFor(owner)
			return &runner.AcquisitionError{
				Failure: lineage.StartFailure{Reason: "native_busy", ProcessState: "not_created", SessionAcquired: "never", Message: message},
				Err:     fmt.Errorf("%s", message),
			}
		}
		// NativeKey is a catalog digest. Resolve it only within the already discovered
		// source and the run's target home before probing the real native session ID.
		var items []sessions.Session
		if source != nil && r.NativeKey != "" {
			var err error
			items, _, err = source.Snapshot(ctx, r.DeviceID)
			if err != nil {
				return runner.AcquiredProcess{}, &runner.AcquisitionError{Failure: lineage.StartFailure{Reason: "unknown", ProcessState: "not_created", SessionAcquired: "never"}, Err: err}
			}
		}
		matched := false
		for _, item := range items {
			if item.Key != r.NativeKey {
				continue
			}
			home, homeErr := filepath.EvalSymlinks(item.Home)
			target := r.Home
			if target == "" && cfg.Agents != nil {
				target = cfg.Agents.Home(item.Agent)
			}
			target, targetErr := filepath.EvalSymlinks(target)
			if homeErr != nil || targetErr != nil || !strings.EqualFold(home, target) {
				continue
			}
			matched = true
			if err := busy(item.ID, item.Agent, item.CWD, home); err != nil {
				return runner.AcquiredProcess{}, err
			}
			if cfg.Agents != nil && cfg.Agents.Occupied(home, item) {
				return runner.AcquiredProcess{}, &runner.AcquisitionError{
					Failure: lineage.StartFailure{Reason: "native_busy", ProcessState: "not_created", SessionAcquired: "never", Message: "会话已在另一个 Codex 客户端打开，请先关闭那个窗口再启动"},
					Err:     fmt.Errorf("会话已在另一个 Codex 客户端打开，请先关闭那个窗口再启动"),
				}
			}
		}
		if !matched {
			// A brand-new session has no native ID yet; its fence key is derived
			// from the Agent and directory exactly like the launch registry's.
			if err := busy("", r.Agent, r.CWD, r.Home); err != nil {
				return runner.AcquiredProcess{}, err
			}
		}
		process, err := x.Start(ctx, r)
		if err != nil {
			var safe *runner.SafeStartError
			f := lineage.StartFailure{Reason: "unknown", ProcessState: "created_alive_or_unknown", SessionAcquired: "unknown"}
			if errors.As(err, &safe) {
				if safe.NotCreated {
					f.ProcessState, f.SessionAcquired = "not_created", "never"
					// A refused launch keeps its own reason: a shared-fence or
					// native-lock conflict is native_busy, not an unknown fault.
					if reason := terminal.FailureReason(err); reason == "native_busy" {
						f.Reason = "native_busy"
					}
					if message, ok := terminal.UserMessage(err); ok {
						f.Message = message
					} else {
						f.Message = "无法准备本地会话，请检查原生副本及 Runner 的启动日志。"
					}
				} else {
					f.ProcessState = "created_exited_tree_zero"
					f.Reason = "process_exited"
					f.Message = agentstate.SanitizeProbeText(err.Error())
				}
			}
			return runner.AcquiredProcess{}, &runner.AcquisitionError{Failure: f, Err: err}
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
		_, legacy := legacyTransfers.Load(r.Run.ID)
		if mode == "quiesced" {
			legacyTransfers.Delete(r.Run.ID)
		}
		if cfg.Checkpoints == nil {
			return lineage.Checkpoint{}, fmt.Errorf("Runner 缺少检查点能力")
		}
		var gate Quiescence
		if cfg.Quiescence != nil {
			gate = cfg.Quiescence(r)
		}
		return cfg.Checkpoints.Capture(ctx, r, mode, legacy, gate)
	}
	p.CapturedHistory = func(ctx context.Context, r runner.ProtocolReceipt) (lineage.Transcript, error) {
		// Deprecated bounded compatibility callback. Production prefers the
		// stream callback above and never materializes the whole main file.
		if r.Checkpoint == nil || !lineage.ValidHash(r.Checkpoint.Manifest) {
			return lineage.Transcript{}, lineage.ErrConflict
		}
		raw, err := safefs.ReadBounded(ctx, objectPath(r.Checkpoint.Manifest), maxCheckpointMetadataBytes)
		if err != nil {
			return lineage.Transcript{}, err
		}
		if sha256Hex(raw) != r.Checkpoint.Manifest {
			return lineage.Transcript{}, livesync.ErrObjectDigest
		}
		engine := cfg.recoveryEngine()
		manifest, err := engine.ReadManifest(raw)
		if err != nil {
			return lineage.Transcript{}, err
		}
		adapter, ok := engine.For(manifest.Agent)
		if !ok {
			return lineage.Transcript{}, lineage.ErrUnsupported
		}
		for _, file := range manifest.Files {
			if file.Kind != adapter.MainKind() {
				continue
			}
			if !lineage.ValidHash(file.SHA256) {
				return lineage.Transcript{}, lineage.ErrConflict
			}
			frozen, err := os.Open(objectPath(file.SHA256))
			if err != nil {
				return lineage.Transcript{}, err
			}
			defer frozen.Close()
			info, err := frozen.Stat()
			if err != nil {
				return lineage.Transcript{}, err
			}
			if info.Size() > maxLegacyTranscriptBytes {
				return lineage.Transcript{}, livesync.ErrPrefixTooLarge
			}
			return lineage.ReadTranscript(ctx, frozen, adapters[manifest.Agent])
		}
		return lineage.Transcript{}, lineage.ErrCheckpointLag
	}
	p.ReleaseCheckpointPin = func(ctx context.Context, r runner.ProtocolReceipt) error {
		raw, err := os.ReadFile(objectPath(r.Checkpoint.Manifest))
		if err != nil {
			return err
		}
		engine := cfg.recoveryEngine()
		if engine == nil {
			return errors.New("Runner 缺少原生状态引擎")
		}
		m, err := engine.ReadManifest(raw)
		if err != nil {
			return err
		}
		return gitcheckpoint.ReleasePin(ctx, m.SourceCWD, r.Checkpoint.Manifest, r.Checkpoint.Workspace.Commit)
	}
	if cfg.Checkpoints != nil {
		p.Publish = cfg.Checkpoints.Publish
	}
	return p
}
