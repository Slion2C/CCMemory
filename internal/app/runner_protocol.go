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
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"agentrepo/internal/agents"
	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/runner"
	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/gitcheckpoint"
	"agentrepo/internal/storage/gitmeta"
	"agentrepo/internal/terminal"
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
	p.SessionPolicy = cfg.SessionPolicy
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
			f := lineage.StartFailure{Reason: "unknown", ProcessState: "created_alive_or_unknown", SessionAcquired: "unknown"}
			if errors.As(err, &safe) {
				if safe.NotCreated {
					f.ProcessState, f.SessionAcquired = "not_created", "never"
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
		_, legacy := legacyTransfers.Load(r.Run.ID)
		if mode == "quiesced" {
			legacyTransfers.Delete(r.Run.ID)
		}
		// Observers can freeze a consistent native package, but cannot certify an
		// external Agent's process tree for a published workspace checkpoint.
		observedManual := r.ManualCheckpoint && mode == "live" && r.Run.ID == ""
		if w.IsGit && !legacy && !observedManual && (r.WorkspaceCapture || r.Run.Origin == "hub") && gitcheckpoint.HasRemote(ctx, item.CWD) {
			if mode == "live" {
				process, _ := r.CaptureProcess.(*runnerProcess)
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
		// Guard the original freeze against source writes; redaction changes the
		// uploaded bytes without changing the underlying native cut.
		var originalMain string
		for _, file := range result.Manifest.Files {
			if file.Kind == adapter.MainKind() {
				originalMain = objectPath(file.SHA256)
				break
			}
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
				process, _ := r.CaptureProcess.(*runnerProcess)
				if process == nil || !process.idleTree() || !turnEnded(item) {
					return lineage.Checkpoint{}, agentstate.ErrSourceChanged
				}
			}
			workspace.Redactions, err = redactCheckpointFiles(&result.Manifest, objectPath)
			if err != nil {
				return lineage.Checkpoint{}, err
			}
			result.Manifest.Workspace = workspace
		}
		// A repeated capture of unchanged files must not differ only because
		// Export used a new wall-clock timestamp. Apply this to native-only
		// observer captures as well as supervised workspace captures.
		info, err := os.Stat(item.File)
		if err != nil {
			return lineage.Checkpoint{}, err
		}
		result.Manifest.CreatedAt = info.ModTime().UTC()
		data, err := engine.MarshalManifest(result.Manifest)
		if err != nil {
			return lineage.Checkpoint{}, err
		}
		sum := sha256.Sum256(data)
		result.ManifestSHA256 = hex.EncodeToString(sum[:])
		if err = atomicfile.Write(objectPath(result.ManifestSHA256), data); err != nil {
			return lineage.Checkpoint{}, err
		}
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
		if workspace != nil {
			// Check the captured native boundary again after both code reads.
			file, err := os.Open(item.File)
			if err != nil {
				return lineage.Checkpoint{}, err
			}
			sourceScan, err := lineage.ReadTranscriptStats(ctx, file, adapters[item.Agent])
			file.Close()
			if err != nil {
				return lineage.Checkpoint{}, err
			}
			if !sourceScan.Complete || sourceScan.Cut.Offset != scan.Cut.Offset || sourceScan.Head != scan.Head {
				return lineage.Checkpoint{}, agentstate.ErrSourceChanged
			}
		}
		cp := lineage.Checkpoint{Workspace: workspace, Manifest: result.ManifestSHA256, NativeCut: scan.Cut, CoversThrough: scan.Head, CaptureMode: mode, Claim: r.Claim}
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
		// Workspace already binds native state to a Git snapshot in the manifest.
		// Only native-only checkpoints need the standalone code bundle. Capturing
		// both would introduce conflicting newline, attribute and exclusion rules.
		cp.ID, err = runner.NewCheckpointID()
		if err != nil {
			return lineage.Checkpoint{}, err
		}
		if workspace == nil {
			prefix, _, prefixErr := livesync.PrefixDigest(ctx, originalMain, cp.NativeCut.Offset, maxPrefixVerifyBytes)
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
			if cp.Recoverability == "verified" && cp.Code == nil {
				cp.Recoverability = "partial"
			}
		}
		if cp.Workspace != nil {
			if err := gitcheckpoint.Pin(ctx, item.CWD, cp.Manifest, cp.Workspace.Commit); err != nil {
				return lineage.Checkpoint{}, err
			}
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
		if w := manifest.Workspace; w != nil {
			ref := workspaceRef(r.LineageID, r.Checkpoint.ID)
			if err := gitcheckpoint.Publish(ctx, manifest.SourceCWD, w.Remote, ref, w.Commit); err != nil {
				return err
			}
		}
		client := &hubclient.BlobClient{HubURL: cfg.HubURL, Token: token, LineageID: r.LineageID, CopyID: r.Copy.ID, Project: manifest.SourceCWD}
		upload := func(hash, kind string) error {
			if !lineage.ValidHash(hash) {
				return lineage.ErrConflict
			}
			if manifest.Workspace != nil {
				kind = lineage.WorkspaceBlobKind(r.Checkpoint.ID)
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
