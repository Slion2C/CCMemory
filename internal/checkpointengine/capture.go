package checkpointengine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"

	"agentrepo/internal/agentstate"
	"agentrepo/internal/content"
	"agentrepo/internal/live"
	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/platform/pathidentity"
	"agentrepo/internal/platform/safefs"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

// Quiescence is the managed-process boundary a live workspace capture needs.
// Acquire blocks until the Agent turn ended and the supervised tree is idle;
// StillIdle rechecks the same facts after both code reads.
type Quiescence interface {
	Acquire(ctx context.Context, item sessions.Session) (gateCtx context.Context, release func(), err error)
	StillIdle(item sessions.Session) bool
}

// CaptureRequest freezes one native session and, when applicable, its Git
// workspace. Legacy disables workspace capture for a checkpoint produced by the
// old handoff path.
type CaptureRequest struct {
	Receipt    runner.ProtocolReceipt
	Mode       string
	Legacy     bool
	Quiescence Quiescence
}

// Capture freezes native state and optionally the Git workspace into CAS
// objects. It never publishes. The returned checkpoint is recoverable only by
// the evidence the engine could verify.
func (e *Engine) Capture(ctx context.Context, req CaptureRequest) (lineage.Checkpoint, error) {
	r := req.Receipt
	if req.Mode != "live" && req.Mode != "quiesced" {
		return lineage.Checkpoint{}, fmt.Errorf("无效的检查点捕获模式：%s", req.Mode)
	}
	if e.opts.Source == nil {
		return lineage.Checkpoint{}, fmt.Errorf("检查点引擎缺少会话源")
	}
	items, _, err := e.opts.Source.Snapshot(ctx, r.Claim.Runtime.DeviceID)
	if err != nil {
		return lineage.Checkpoint{}, err
	}
	var item sessions.Session
	for _, v := range items {
		if v.Key == r.Copy.NativeKey && pathidentity.SameExisting(v.Home, r.Copy.HomeID) {
			item = v
			break
		}
	}
	if item.File == "" {
		return lineage.Checkpoint{}, fmt.Errorf("停止后的原生 copy 不存在")
	}
	transcript := e.opts.Adapters[item.Agent]
	if transcript == nil {
		return lineage.Checkpoint{}, fmt.Errorf("缺少 Agent 适配器：%s", item.Agent)
	}
	engine := e.opts.State
	if engine == nil {
		return lineage.Checkpoint{}, fmt.Errorf("检查点引擎缺少原生状态引擎")
	}
	stateAdapter, _ := engine.For(item.Agent)
	ws := e.opts.Workspaces
	if ws == nil {
		return lineage.Checkpoint{}, fmt.Errorf("检查点引擎缺少 Git workspace 能力")
	}
	// Capture the same Git tree on both sides of native-state export.
	w := ws.Probe(ctx, r.Claim.Runtime.DeviceID, item.CWD)
	var workspace *sessions.WorkspaceCheckpoint
	if !w.IsGit && ws.HasRepository(ctx, item.CWD) {
		return lineage.Checkpoint{}, fmt.Errorf("Git 仓库探测未完成")
	}
	// Declared supplements are excluded from the Git tree and frozen into the
	// checkpoint CAS instead. The declaration is read before the first capture
	// so an invalid one fails before any byte is copied.
	// Supplements exist to keep large assets out of a Git tree. A plain
	// directory snapshot already carries every non-excluded file, so the
	// declaration is irrelevant there.
	var plans []supplementPlan
	if w.IsGit {
		plans, err = e.planSupplements(ctx, w)
		if err != nil {
			return lineage.Checkpoint{}, err
		}
	}
	policy := e.opts.WorkspacePolicy.normalized()
	captureOpts := WorkspaceOptions{AllowLFS: policy.AllowLFS, MaxBlobBytes: policy.MaxBlobBytes, ExcludePaths: supplementPlanPaths(plans)}
	// Observers can freeze a consistent native package, but cannot certify an
	// external Agent's process tree for a published workspace checkpoint.
	observedManual := r.ManualCheckpoint && req.Mode == "live" && r.Run.ID == ""
	if w.IsGit && !req.Legacy && !observedManual && (r.WorkspaceCapture || r.Run.Origin == "hub") && ws.HasRemote(ctx, item.CWD) {
		if req.Mode == "live" {
			if req.Quiescence == nil {
				return lineage.Checkpoint{}, fmt.Errorf("等待受管空闲边界")
			}
			gateCtx, release, err := req.Quiescence.Acquire(ctx, item)
			if err != nil {
				return lineage.Checkpoint{}, err
			}
			ctx = gateCtx
			defer release()
		}
		before, err := ws.Capture(ctx, item.CWD, captureOpts)
		if err != nil {
			return lineage.Checkpoint{}, err
		}
		remote, err := ws.PushRemote(ctx, item.CWD)
		if err != nil {
			return lineage.Checkpoint{}, err
		}
		sub, err := filepath.Rel(w.WorktreeRoot, item.CWD)
		if err != nil {
			return lineage.Checkpoint{}, err
		}
		identityURL := ws.RemoteURL(ctx, item.CWD, "origin")
		if sessions.NormalizeRemoteURL(identityURL) != w.RepoKey {
			identityURL = w.RemoteURL
		}
		workspace = &sessions.WorkspaceCheckpoint{RemoteURL: ws.RemoteURL(ctx, item.CWD, remote), IdentityURL: identityURL, CodeBytes: before.Bytes, SourceLineage: r.LineageID, RepoKey: w.RepoKey, Commit: before.Commit, Remote: remote, Subdir: filepath.ToSlash(sub), Included: before.Included, Excluded: before.Excluded, LFSUsed: before.LFSUsed}
	}
	result, err := engine.Export(ctx, item, func(ctx context.Context, path, kind string) (string, error) {
		dir := filepath.Join(e.opts.DataDir, "runner", "checkpoint-objects")
		limit := content.MaxObjectSize
		if kind == agentstate.KindManifest {
			limit = maxCheckpointMetadataBytes
		}
		digest, _, err := safefs.Freeze(ctx, dir, path, limit)
		return digest, err
	})
	if err != nil {
		return lineage.Checkpoint{}, err
	}
	// Guard the original freeze against source writes; redaction changes the
	// uploaded bytes without changing the underlying native cut.
	var originalMain string
	for _, file := range result.Manifest.Files {
		if file.Kind == stateAdapter.MainKind() {
			originalMain = e.objectPath(file.SHA256)
			break
		}
	}
	if originalMain == "" {
		return lineage.Checkpoint{}, lineage.ErrCheckpointLag
	}
	// An opaque Agent package is one structured document, not a record stream.
	// It has to be rendered before the transcript chain can be scanned, so the
	// pre-redaction cut check below applies only to record streams. Redacting an
	// opaque package rewrites its bytes, and the rendered head is derived from
	// the uploaded object on both sides, so there is no width-preserving
	// reference to compare against here.
	_, renderer := transcript.(sessions.PackageTranscriptRenderer)
	opaque := renderer && stateAdapter.MainKind() == agentstate.KindOpaque
	var originalScan lineage.TranscriptStats
	if !opaque {
		// Read the pre-redaction frozen copy first. It is the reference the source
		// concurrency guard compares against, and it proves that redaction preserved
		// the canonical head the Hub derives from the original native bytes.
		originalScan, err = transcriptStatsFromFile(ctx, originalMain, transcript)
		if err != nil {
			return lineage.Checkpoint{}, err
		}
		if !originalScan.Head.Valid() || !originalScan.Complete {
			return lineage.Checkpoint{}, lineage.ErrCheckpointLag
		}
	}
	if workspace != nil {
		// Declared supplements are frozen while the same idle window still holds
		// the tree, so a large asset cannot change between capture and copy.
		frozen, err := e.freezeSupplements(ctx, plans)
		if err != nil {
			return lineage.Checkpoint{}, err
		}
		after, err := ws.Capture(ctx, item.CWD, captureOpts)
		if err != nil {
			return lineage.Checkpoint{}, err
		}
		if after.Commit != workspace.Commit || after.LFSUsed != workspace.LFSUsed || !reflect.DeepEqual(after.Included, workspace.Included) || !reflect.DeepEqual(after.Excluded, workspace.Excluded) {
			return lineage.Checkpoint{}, agentstate.ErrSourceChanged
		}
		if err := recheckSupplements(frozen); err != nil {
			return lineage.Checkpoint{}, agentstate.ErrSourceChanged
		}
		if req.Mode == "live" {
			if req.Quiescence == nil || !req.Quiescence.StillIdle(item) {
				return lineage.Checkpoint{}, agentstate.ErrSourceChanged
			}
		}
		workspace.Redactions, err = RedactFiles(&result.Manifest, e.objectPath)
		if err != nil {
			return lineage.Checkpoint{}, err
		}
		workspace.Supplements = supplementEntries(frozen)
		result.Manifest.Workspace = workspace
	}
	// A repeated capture of unchanged files must not differ only because Export
	// used a new wall-clock timestamp.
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
	if err = atomicfile.Write(e.objectPath(result.ManifestSHA256), data); err != nil {
		return lineage.Checkpoint{}, err
	}
	var scan lineage.TranscriptStats
	var renderedPath string
	objects := map[string]bool{}
	for _, file := range result.Manifest.Files {
		objects[file.SHA256] = true
		if file.Kind != stateAdapter.MainKind() {
			continue
		}
		scanFile := e.objectPath(file.SHA256)
		if opaque {
			// An opaque package is one structured document, not a record
			// stream. Render its records exactly as the adapter would, then
			// scan that; the rendered bytes stand in for the native file.
			payload, readErr := safefs.ReadBounded(ctx, scanFile, content.MaxObjectSize)
			if readErr != nil {
				return lineage.Checkpoint{}, readErr
			}
			renderedPath, readErr = sessions.RenderPackageFile(filepath.Join(e.opts.DataDir, "runner", "checkpoint-render"), transcript, payload)
			if readErr != nil {
				return lineage.Checkpoint{}, readErr
			}
			defer os.Remove(renderedPath)
			scanFile = renderedPath
		}
		scan, err = transcriptStatsFromFile(ctx, scanFile, transcript)
		if err != nil {
			return lineage.Checkpoint{}, err
		}
	}
	if !scan.Head.Valid() || !scan.Complete {
		return lineage.Checkpoint{}, fmt.Errorf("%w：采集的记录流不完整（head=%+v complete=%v）", lineage.ErrCheckpointLag, scan.Head, scan.Complete)
	}
	if workspace != nil && !opaque {
		// Redaction preserves record byte widths, so the redacted frozen copy
		// must decode to the same canonical head and the same native offsets as
		// the original freeze. The Hub canonical history comes from the original
		// native bytes, so a differing head would mean the package no longer
		// describes the history it claims to cover. An opaque package is
		// excluded: both sides render its uploaded document, and redacting the
		// structured document is not width-preserving.
		if scan.Cut.Offset != originalScan.Cut.Offset || scan.Head != originalScan.Head {
			return lineage.Checkpoint{}, fmt.Errorf("脱敏后的原生记录与冻结切点不一致")
		}
		// Check the captured native boundary again after both code reads. Both
		// sides compare original bytes, so a masking difference can never look
		// like a concurrent source rewrite.
		sourceScan, err := transcriptStatsFromFile(ctx, item.File, transcript)
		if err != nil {
			return lineage.Checkpoint{}, err
		}
		if !sourceScan.Complete || sourceScan.Cut != originalScan.Cut || sourceScan.Head != originalScan.Head {
			return lineage.Checkpoint{}, agentstate.ErrSourceChanged
		}
	}
	// NativeCut names the uploaded (possibly redacted) bytes the Hub verifier
	// re-reads; CoversThrough is the canonical platform head that must equal the
	// history head derived from the original native file.
	cp := lineage.Checkpoint{Workspace: workspace, Manifest: result.ManifestSHA256, NativeCut: scan.Cut, CoversThrough: scan.Head, CaptureMode: req.Mode, Claim: r.Claim}
	for hash := range objects {
		cp.Objects = append(cp.Objects, hash)
	}
	sort.Strings(cp.Objects)
	// Recoverability comes from the recovery rules, never a constant. The
	// default probe never runs an Agent, so "verified" needs a passed native
	// resume that this path does not have. An opaque package has no file layout
	// for the inspect pass, and only a real resume could prove it, so it stays
	// partial instead of claiming more than was checked.
	if opaque {
		cp.Recoverability = "partial"
	} else {
		files := make([]agentstate.SourceFile, 0, len(result.Manifest.Files))
		var mainFrozen string
		for _, file := range result.Manifest.Files {
			files = append(files, agentstate.SourceFile{NativePath: e.objectPath(file.SHA256), Logical: file.Path, Kind: file.Kind})
			if file.Kind == stateAdapter.MainKind() {
				mainFrozen = e.objectPath(file.SHA256)
			}
		}
		layout := agentstate.Layout{Home: item.Home, MainFile: mainFrozen, SessionID: result.Manifest.NativeSessionID}
		binding := captureBinding(result.ManifestSHA256, scan.Cut.Hash, scan.Cut.Offset)
		report, err := engine.InspectRecoveryBound(ctx, item.Agent, layout, files, e.opts.ResumeProbe, filepath.Join(e.opts.DataDir, "runner", "resume-probe"), "", binding)
		if err != nil {
			return lineage.Checkpoint{}, err
		}
		cp.Recoverability, err = checkpointRecoverability(report)
		if err != nil {
			return lineage.Checkpoint{}, err
		}
	}
	// Workspace already binds native state to a Git snapshot in the manifest.
	// Only native-only checkpoints need the standalone code bundle.
	cp.ID, err = runner.NewCheckpointID()
	if err != nil {
		return lineage.Checkpoint{}, err
	}
	if workspace == nil {
		evidenceSource := originalMain
		evidenceFile := item.File
		if opaque {
			evidenceSource, evidenceFile = renderedPath, renderedPath
		}
		prefix, _, prefixErr := livesync.PrefixDigest(ctx, evidenceSource, cp.NativeCut.Offset, MaxPrefixVerifyBytes)
		if prefixErr == nil {
			code, codeErr := CaptureEvidence(ctx, EvidenceInput{
				SourceRoot: item.CWD, CheckpointID: cp.ID, SessionKey: item.Key, NativeFile: evidenceFile,
				CutOffset: cp.NativeCut.Offset, CutPrefix: prefix,
				ObjectDir:      filepath.Join(e.opts.DataDir, "runner", "checkpoint-objects"),
				AdapterVersion: cp.NativeCut.AdapterVersion,
			}, e.opts.Bundles)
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
		if err := ws.Pin(ctx, item.CWD, cp.Manifest, cp.Workspace.Commit); err != nil {
			return lineage.Checkpoint{}, err
		}
	}
	return cp, nil
}

func (e *Engine) objectPath(digest string) string {
	return filepath.Join(e.opts.DataDir, "runner", "checkpoint-objects", digest)
}

// transcriptStatsFromFile opens one native transcript file and returns its
// chain stats without keeping the file open. The caller chooses whether the
// path is the original source or a pre-redaction frozen copy.
func transcriptStatsFromFile(ctx context.Context, path string, adapter sessions.TranscriptAdapter) (lineage.TranscriptStats, error) {
	file, err := os.Open(path)
	if err != nil {
		return lineage.TranscriptStats{}, err
	}
	stats, readErr := lineage.ReadTranscriptStats(ctx, file, adapter)
	closeErr := file.Close()
	if readErr != nil {
		return lineage.TranscriptStats{}, readErr
	}
	if closeErr != nil {
		return lineage.TranscriptStats{}, closeErr
	}
	return stats, nil
}

// checkpointRecoverability maps a recovery report to the values the Hub accepts.
func checkpointRecoverability(report agentstate.RecoveryReport) (string, error) {
	if report.Readable && report.Ready && report.HistoryComplete == agentstate.DependencyVerified && report.Resume == agentstate.ResumePassed {
		return "verified", nil
	}
	if report.Readable && report.Recoverability != agentstate.RecoverabilityUnavailable {
		return "partial", nil
	}
	return "", fmt.Errorf("检查点不可用于恢复：%s", strings.Join(report.Blockers, "；"))
}

// captureBinding ties recovery evidence to one frozen package and cut.
func captureBinding(manifestSHA, cutHash string, cutOffset int64) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s|%d", recoveryRulesVersion, manifestSHA, cutHash, cutOffset)))
	return hex.EncodeToString(sum[:])
}

const recoveryRulesVersion = "recovery-rules/v1"

// maxCheckpointMetadataBytes is the shared bound for metadata objects.
const maxCheckpointMetadataBytes = safefs.MaxMetadataBytes
