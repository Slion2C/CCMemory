package app

import (
	"agentrepo/internal/agentstate"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"agentrepo/internal/agents"
	"agentrepo/internal/runner"
	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/transport/httpapi"
	"agentrepo/internal/transport/hubclient"
)

// checkpointRecoverability maps a recovery report to the values the Hub accepts.
// The Hub rejects anything except "partial" and "verified", so an unavailable
// package is an error here instead of a checkpoint that claims nothing.
func checkpointRecoverability(report agentstate.RecoveryReport) (string, error) {
	// verified needs every fact, checked here rather than trusting the label.
	if report.Readable && report.Ready && report.HistoryComplete == agentstate.DependencyVerified && report.Resume == agentstate.ResumePassed {
		return "verified", nil
	}
	if report.Readable && report.Recoverability != agentstate.RecoverabilityUnavailable {
		return "partial", nil
	}
	return "", fmt.Errorf("检查点不可用于恢复：%s", strings.Join(report.Blockers, "；"))
}

// recoveryEngine is the validated engine built by Run. A test-injected engine
// still wins, so protocol-flow tests keep their explicitly labelled fixtures.
// A Config that never went through Run falls back to the v1 engine.
func (c Config) recoveryEngine() *agentstate.Engine {
	if c.stateEngine != nil {
		return c.stateEngine
	}
	if c.engine != nil {
		return c.engine
	}
	return agents.StateEngine()
}

// buildRecoveryEngine validates the configured attachment policy and constructs
// the one engine every production path shares. Nil policy keeps the v1 engine.
// Hub and verify are read-only readers: they apply v2 manifests and CAS objects
// but never receive source roots, and Export is rejected before a source path is
// read. An invalid policy is an error, never a v1 fallback.
func (c Config) buildRecoveryEngine() (*agentstate.Engine, error) {
	if c.stateEngine != nil {
		return c.stateEngine, nil
	}
	if c.engine != nil {
		return c.engine, nil
	}
	if c.AttachmentPolicy == nil {
		return agents.StateEngine(), nil
	}
	switch c.Kind {
	case Local, Hub, Runner, Verify:
	default:
		return nil, fmt.Errorf("附件策略不支持此运行模式：%s", c.Kind)
	}
	policy := *c.AttachmentPolicy
	// Validate every declared root before a reader discards it, so an invalid
	// configuration never passes silently merely because that mode does not
	// export.
	for _, root := range policy.AllowedRoots {
		if root == "" || !filepath.IsAbs(root) {
			return nil, fmt.Errorf("附件根目录必须是绝对路径：%q", root)
		}
	}
	if c.Kind == Hub || c.Kind == Verify {
		// The Hub and verify only read a package. They never receive a source
		// root, implicit or explicit, so a source path can never be opened.
		policy.ReadOnly = true
		policy.AllowedRoots = nil
	}
	if policy.MaxFileBytes > 0 && policy.MaxTotalBytes > 0 && policy.MaxFileBytes > policy.MaxTotalBytes {
		return nil, errors.New("单文件附件上限不能超过总量上限")
	}
	return agents.StateEngineWithAttachments(policy)
}

// nativeStateCapabilities names the native-state behavior this process actually
// implements. Only a real opt-in v2 engine advertises the attachment closure; a
// v1 engine advertises nothing.
func nativeStateCapabilities(engine *agentstate.Engine) []string {
	if engine != nil && engine.AttachmentsEnabled() {
		return []string{httpapi.CapabilityNativeAttachmentsV2}
	}
	return nil
}

// recoveryRulesVersion changes whenever the recovery rules change, so probe
// evidence from older rules cannot be reused.
const recoveryRulesVersion = "recovery-rules/v1"

// captureBinding ties recovery evidence to one frozen package and cut.
func captureBinding(manifestSHA, cutHash string, cutOffset int64) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s|%d", recoveryRulesVersion, manifestSHA, cutHash, cutOffset)))
	return hex.EncodeToString(sum[:])
}

func runnerProtocol(cfg Config, source runner.WorkspaceSource, transport *hubclient.ControlClient, x *runner.Executor, adapters map[string]sessions.TranscriptAdapter) *runner.ProtocolRunner {
	p := &runner.ProtocolRunner{Dir: cfg.DataDir, Transport: transport, Source: source, Adapters: adapters, NativeReadAsync: cfg.DeltaInterval > 0}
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
		for _, item := range items {
			if item.Key != r.NativeKey {
				continue
			}
			home, homeErr := filepath.EvalSymlinks(item.Home)
			target := r.Home
			if target == "" {
				target = cfg.CodexHome
			}
			target, targetErr := filepath.EvalSymlinks(target)
			if homeErr != nil || targetErr != nil || !strings.EqualFold(home, target) {
				continue
			}
			if nativeSessionOccupied(home, item) {
				return runner.AcquiredProcess{}, &runner.AcquisitionError{
					Failure: lineage.StartFailure{Reason: "native_busy", ProcessState: "not_created", SessionAcquired: "never"},
					Err:     fmt.Errorf("会话已在另一个 Codex 客户端打开，请先关闭那个窗口再启动"),
				}
			}
		}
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
		engine := cfg.recoveryEngine()
		result, err := engine.Export(ctx, item, func(ctx context.Context, path, kind string) (string, error) {
			if kind == agentstate.KindManifest {
				return stageCheckpointObjectLimited(ctx, filepath.Join(cfg.DataDir, "runner", "checkpoint-objects"), path, maxCheckpointMetadataBytes)
			}
			return stageCheckpointObject(ctx, filepath.Join(cfg.DataDir, "runner", "checkpoint-objects"), path)
		})
		if err != nil {
			return lineage.Checkpoint{}, err
		}
		adapter, _ := engine.For(item.Agent)
		var scan lineage.TranscriptStats
		objects := map[string]bool{}
		for _, file := range result.Manifest.Files {
			objects[file.SHA256] = true
			if file.Kind == adapter.MainKind() {
				frozen, err := os.Open(objectPath(file.SHA256))
				if err != nil {
					return lineage.Checkpoint{}, err
				}
				scan, err = lineage.ReadTranscriptStats(ctx, frozen, adapters[item.Agent])
				closeErr := frozen.Close()
				if err != nil {
					return lineage.Checkpoint{}, err
				}
				if closeErr != nil {
					return lineage.Checkpoint{}, closeErr
				}
			}
		}
		if !scan.Head.Valid() || !scan.Complete {
			return lineage.Checkpoint{}, lineage.ErrCheckpointLag
		}
		cp := lineage.Checkpoint{Manifest: result.ManifestSHA256, NativeCut: scan.Cut, CoversThrough: scan.Head, CaptureMode: mode, Claim: r.Claim}
		for hash := range objects {
			cp.Objects = append(cp.Objects, hash)
		}
		sort.Strings(cp.Objects)
		// Recoverability comes from the batch A recovery rules, never a constant.
		// The default probe never runs Agent, so "verified" needs a passed native
		// resume that this path does not have.
		// The report describes the frozen objects, never the live native files.
		// Home is the source home so the probe home can be checked against it.
		files := make([]agentstate.SourceFile, 0, len(result.Manifest.Files))
		var mainFrozen string
		for _, file := range result.Manifest.Files {
			files = append(files, agentstate.SourceFile{NativePath: objectPath(file.SHA256), Logical: file.Path, Kind: file.Kind})
			if file.Kind == adapter.MainKind() {
				mainFrozen = objectPath(file.SHA256)
			}
		}
		layout := agentstate.Layout{Home: item.Home, MainFile: mainFrozen, SessionID: result.Manifest.NativeSessionID}
		binding := captureBinding(result.ManifestSHA256, scan.Cut.Hash, scan.Cut.Offset)
		report, err := engine.InspectRecoveryBound(ctx, item.Agent, layout, files, cfg.resumeProbe, filepath.Join(cfg.DataDir, "runner", "resume-probe"), "", binding)
		if err != nil {
			return lineage.Checkpoint{}, err
		}
		cp.Recoverability, err = checkpointRecoverability(report)
		if err != nil {
			return lineage.Checkpoint{}, err
		}
		// Code evidence never blocks the native checkpoint. A failure keeps it partial and
		// logs the reason. A verified claim needs a code binding, so it is downgraded when
		// the binding is missing. Create this snapshot's identity once before code
		// binding; consumers and retries must preserve it even at the same history head.
		cp.ID, err = runner.NewCheckpointID()
		if err != nil {
			return lineage.Checkpoint{}, err
		}
		cp.Code = nil
		prefix, _, prefixErr := livesync.PrefixDigest(ctx, mainFrozen, cp.NativeCut.Offset, maxPrefixVerifyBytes)
		if prefixErr == nil {
			code, codeErr := captureCodeEvidence(ctx, codeEvidenceInput{
				sourceRoot: item.CWD, checkpointID: cp.ID, sessionKey: item.Key, nativeFile: item.File,
				cutOffset: cp.NativeCut.Offset, cutPrefix: prefix,
				objectDir:      filepath.Join(cfg.DataDir, "runner", "checkpoint-objects"),
				adapterVersion: cp.NativeCut.AdapterVersion,
			})
			if codeErr != nil {
				log.Printf("代码证据未附加，检查点保持部分证据（%s）：%v", cp.ID, codeErr)
			}
			cp.Code = code
		} else {
			log.Printf("代码证据未附加，检查点保持部分证据（%s）：%v", cp.ID, prefixErr)
		}
		if cp.Code == nil && cp.Recoverability == "verified" {
			cp.Recoverability = "partial"
		}
		return cp, nil
	}
	p.CapturedHistory = func(ctx context.Context, r runner.ProtocolReceipt) (lineage.Transcript, error) {
		// Deprecated bounded compatibility callback. Production prefers the
		// stream callback above and never materializes the whole main file.
		if r.Checkpoint == nil || !lineage.ValidHash(r.Checkpoint.Manifest) {
			return lineage.Transcript{}, lineage.ErrConflict
		}
		raw, err := readCheckpointMetadataFile(ctx, objectPath(r.Checkpoint.Manifest), maxCheckpointMetadataBytes)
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
	p.Publish = func(ctx context.Context, token string, r runner.ProtocolReceipt) error {
		if r.Checkpoint == nil || !lineage.ValidHash(r.Checkpoint.Manifest) {
			return lineage.ErrConflict
		}
		raw, err := readCheckpointMetadataFile(ctx, objectPath(r.Checkpoint.Manifest), maxCheckpointMetadataBytes)
		if err != nil {
			return err
		}
		if sha256Hex(raw) != r.Checkpoint.Manifest {
			return livesync.ErrObjectDigest
		}
		manifest, err := cfg.recoveryEngine().ReadManifest(raw)
		if err != nil {
			return err
		}
		// The published bytes decide the format, never a stored label. A v2
		// closure requires the authenticated Hub snapshot to advertise the
		// capability before any object upload. v1 keeps its historical path.
		// The transport is read at call time, and the explicit token argument is
		// used, so a concurrent Step cannot swap the token under this request.
		var snapshots snapshotSource
		if p.Transport != nil {
			snapshots = p.Transport
		}
		if err = requireNativeAttachmentsV2(ctx, snapshots, token, manifest.Format); err != nil {
			return err
		}
		client := &hubclient.BlobClient{HubURL: cfg.HubURL, Token: token, LineageID: r.LineageID, CopyID: r.Copy.ID, Project: manifest.SourceCWD}
		upload := func(hash, kind string) error {
			if !lineage.ValidHash(hash) {
				return lineage.ErrConflict
			}
			if testCheckpointUpload != nil {
				return testCheckpointUpload(hash, kind)
			}
			got, err := client.Upload(ctx, objectPath(hash), hubclient.BlobMeta{Project: manifest.SourceCWD, SessionKey: "device:" + r.Claim.Runtime.DeviceID + ":" + r.Copy.NativeKey, Kind: kind})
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
		// Code objects travel with the checkpoint. The Hub pins them in the same
		// transaction as the checkpoint and checks them against the binding.
		// A code upload failure never costs the native checkpoint. The binding is dropped,
		// the checkpoint is downgraded to partial, and the reason is logged. The native
		// manifest is still uploaded, so checkpoint.put can land.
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
	return p
}

// testCheckpointUpload replaces the blob uploader of the checkpoint Publish hook. It is
// nil in production, so every upload goes to the Hub. A test that sets it must restore
// the previous value when it finishes.
var testCheckpointUpload func(hash, kind string) error
