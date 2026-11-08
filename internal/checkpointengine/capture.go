package checkpointengine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"

	"agentrepo/internal/agents"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/content"
	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/runner"
	"agentrepo/internal/runner/livesync"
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
		home, _ := filepath.EvalSymlinks(v.Home)
		if v.Key == r.Copy.NativeKey && home == r.Copy.HomeID {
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
		engine = agents.StateEngine()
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
		before, err := ws.Capture(ctx, item.CWD)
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
		workspace = &sessions.WorkspaceCheckpoint{RemoteURL: ws.RemoteURL(ctx, item.CWD, remote), IdentityURL: identityURL, CodeBytes: before.Bytes, SourceLineage: r.LineageID, RepoKey: w.RepoKey, Commit: before.Commit, Remote: remote, Subdir: filepath.ToSlash(sub), Included: before.Included, Excluded: before.Excluded}
	}
	result, err := engine.Export(ctx, item, func(ctx context.Context, path, kind string) (string, error) {
		if kind == agentstate.KindManifest {
			return stageCheckpointObjectLimited(ctx, filepath.Join(e.opts.DataDir, "runner", "checkpoint-objects"), path, maxCheckpointMetadataBytes)
		}
		return stageCheckpointObject(ctx, filepath.Join(e.opts.DataDir, "runner", "checkpoint-objects"), path)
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
	if workspace != nil {
		after, err := ws.Capture(ctx, item.CWD)
		if err != nil {
			return lineage.Checkpoint{}, err
		}
		if after.Commit != workspace.Commit || !reflect.DeepEqual(after.Included, workspace.Included) || !reflect.DeepEqual(after.Excluded, workspace.Excluded) {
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
	objects := map[string]bool{}
	for _, file := range result.Manifest.Files {
		objects[file.SHA256] = true
		if file.Kind == stateAdapter.MainKind() {
			frozen, err := os.Open(e.objectPath(file.SHA256))
			if err != nil {
				return lineage.Checkpoint{}, err
			}
			scan, err = lineage.ReadTranscriptStats(ctx, frozen, transcript)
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
		sourceScan, err := lineage.ReadTranscriptStats(ctx, file, transcript)
		file.Close()
		if err != nil {
			return lineage.Checkpoint{}, err
		}
		if !sourceScan.Complete || sourceScan.Cut.Offset != scan.Cut.Offset || sourceScan.Head != scan.Head {
			return lineage.Checkpoint{}, agentstate.ErrSourceChanged
		}
	}
	cp := lineage.Checkpoint{Workspace: workspace, Manifest: result.ManifestSHA256, NativeCut: scan.Cut, CoversThrough: scan.Head, CaptureMode: req.Mode, Claim: r.Claim}
	for hash := range objects {
		cp.Objects = append(cp.Objects, hash)
	}
	sort.Strings(cp.Objects)
	// Recoverability comes from the recovery rules, never a constant. The
	// default probe never runs an Agent, so "verified" needs a passed native
	// resume that this path does not have.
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
	// Workspace already binds native state to a Git snapshot in the manifest.
	// Only native-only checkpoints need the standalone code bundle.
	cp.ID, err = runner.NewCheckpointID()
	if err != nil {
		return lineage.Checkpoint{}, err
	}
	if workspace == nil {
		prefix, _, prefixErr := livesync.PrefixDigest(ctx, originalMain, cp.NativeCut.Offset, MaxPrefixVerifyBytes)
		if prefixErr == nil {
			code, codeErr := CaptureEvidence(ctx, EvidenceInput{
				SourceRoot: item.CWD, CheckpointID: cp.ID, SessionKey: item.Key, NativeFile: item.File,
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

// maxCheckpointMetadataBytes bounds every metadata object the runner reads
// whole: the manifest, never a native main file or a code bundle.
const maxCheckpointMetadataBytes int64 = 16 << 20

// sha256Hex returns the lowercase hex SHA-256 of raw.
func sha256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// readCheckpointMetadataFile is only for bounded manifests, never native main
// files or bundles. Stat admission occurs before allocating the result buffer.
func readCheckpointMetadataFile(ctx context.Context, path string, limit int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entry, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !entry.Mode().IsRegular() {
		return nil, errors.New("checkpoint metadata is not regular")
	}
	if limit < 0 || limit > content.MaxObjectSize || entry.Size() > limit {
		return nil, errCheckpointObjectTooLarge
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
	if !os.SameFile(entry, info) || info.Size() > limit {
		return nil, errSourceChanged
	}
	raw, err := io.ReadAll(io.LimitReader(canonicalContextReader{ctx: ctx, src: f}, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, errCheckpointObjectTooLarge
	}
	if err := checkpointObjectUnchanged(f, path, info); err != nil {
		return nil, err
	}
	return raw, nil
}

// stageCheckpointObject freezes one export object without reading the entire
// native file or code bundle into memory. Only a complete fsynced copy receives
// a digest pathname; an existing mismatched object is never silently repaired.
var errCheckpointObjectTooLarge = errors.New("checkpoint object exceeds its admission limit")

func stageCheckpointObject(ctx context.Context, dir, path string) (string, error) {
	return stageCheckpointObjectLimited(ctx, dir, path, content.MaxObjectSize)
}

func stageCheckpointObjectLimited(ctx context.Context, dir, path string, limit int64) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	src, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer src.Close()
	info, err := src.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("checkpoint export object is not regular")
	}
	if limit < 0 || info.Size() > limit {
		return "", fmt.Errorf("%w: %d > %d", errCheckpointObjectTooLarge, info.Size(), limit)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, ".capture-*")
	if err != nil {
		return "", err
	}
	name := tmp.Name()
	defer os.Remove(name)
	h := sha256.New()
	n, copyErr := io.CopyBuffer(io.MultiWriter(tmp, h), canonicalContextReader{ctx: ctx, src: src}, make([]byte, 1<<20))
	if copyErr != nil {
		_ = tmp.Close()
		return "", copyErr
	}
	if n != info.Size() {
		_ = tmp.Close()
		return "", errSourceChanged
	}
	after, err := src.Stat()
	atPath, pathErr := os.Stat(path)
	if err != nil || pathErr != nil || !os.SameFile(info, after) || !os.SameFile(after, atPath) || after.Size() != info.Size() || after.ModTime() != info.ModTime() {
		_ = tmp.Close()
		return "", errSourceChanged
	}
	if err := ctx.Err(); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	digest := hex.EncodeToString(h.Sum(nil))
	target := filepath.Join(dir, digest)
	if existing, err := os.Lstat(target); err == nil {
		if !existing.Mode().IsRegular() || existing.Size() != n {
			return "", fmt.Errorf("private checkpoint object is inconsistent")
		}
		got, size, err := hashBaselineFile(ctx, target)
		if err != nil {
			return "", err
		}
		if got != digest || size != n {
			return "", fmt.Errorf("private checkpoint object checksum mismatch")
		}
		return digest, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := atomicfile.Replace(name, target); err != nil {
		return "", err
	}
	return digest, nil
}

var errSourceChanged = errors.New("native source changed during a transcript read")

// checkpointObjectUnchanged rechecks that the open handle still names the same
// file at the path with the same size and modification time.
func checkpointObjectUnchanged(f *os.File, path string, before os.FileInfo) error {
	after, err := f.Stat()
	if err != nil {
		return err
	}
	atPath, err := os.Stat(path)
	if err != nil {
		return errSourceChanged
	}
	if !os.SameFile(before, after) || !os.SameFile(after, atPath) || after.Size() != before.Size() || after.ModTime() != before.ModTime() {
		return errSourceChanged
	}
	return nil
}

// canonicalContextReader stops a streamed copy as soon as ctx is done.
type canonicalContextReader struct {
	ctx context.Context
	src io.Reader
}

func (r canonicalContextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.src.Read(p)
}

func hashBaselineFile(ctx context.Context, path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 1<<20)
	var n int64
	for {
		if err := ctx.Err(); err != nil {
			return "", n, err
		}
		m, rerr := f.Read(buf)
		h.Write(buf[:m])
		n += int64(m)
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return "", n, rerr
		}
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}
