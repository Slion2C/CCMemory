package runnerengine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"

	"agentrepo/internal/agentstate"
	"agentrepo/internal/runner"
	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

// Blob kinds of the code objects. They match the kinds the checkpoint Publish path
// uses, so the Hub files them the same way.
const (
	baselineKindCodeManifest = "code-manifest"
	baselineKindCodeBundle   = "code-bundle"
)

// freezeBaseline captures the lineage once and saves the candidate before any Hub
// write. It returns the saved task.
func (l *LiveSync) freezeBaseline(ctx context.Context, s lineage.State, c lineage.Copy, item sessions.Session) (baselineTask, error) {
	t, err := l.prepareBaselineCandidate(ctx, s, c, item)
	if err != nil {
		return baselineTask{}, err
	}
	if err := l.saveBaselineTask(&t); err != nil {
		return baselineTask{}, err
	}
	log.Printf("基线检查点已冻结（%s）：%s", s.ID, t.Checkpoint.ID)
	return t, nil
}

// Local-only capture planning. No task or ledger is committed by an I/O job.
func (l *LiveSync) prepareBaselineCandidate(ctx context.Context, s lineage.State, c lineage.Copy, item sessions.Session) (baselineTask, error) {
	if s.Lease == nil {
		return baselineTask{}, errors.New("基线需要当前租约")
	}
	// Read the expected cursor before capturing, so an unreadable ledger never leaves
	// a capture behind.
	expected, err := l.baselineLedgerState(s.ID)
	if err != nil {
		return baselineTask{}, err
	}
	r := runner.ProtocolReceipt{LineageID: s.ID, Copy: c, Claim: s.Lease.Claim, Run: lineage.Run{ID: s.Lease.RunID, Runtime: s.Lease.Runtime, CopyID: c.ID}}
	cp, err := l.protocol.Capture(ctx, r, "live")
	if err != nil {
		return baselineTask{}, err
	}
	if cp.ID == "" {
		if cp.ID, err = runner.NewCheckpointID(); err != nil {
			return baselineTask{}, err
		}
	}
	if cp.Claim != r.Claim {
		return baselineTask{}, errors.New("检查点认领与租约不一致")
	}
	cp = cloneBaselineCheckpoint(cp)
	if !lineage.ValidHash(cp.Manifest) {
		return baselineTask{}, lineage.ErrConflict
	}
	raw, err := readCheckpointMetadataFile(ctx, l.objectPath(cp.Manifest), maxCheckpointMetadataBytes)
	if err != nil {
		return baselineTask{}, err
	}
	if sha256Hex(raw) != cp.Manifest {
		return baselineTask{}, errors.New("基线清单摘要不一致")
	}
	manifest, err := l.engine.ReadManifest(raw)
	if err != nil {
		return baselineTask{}, err
	}
	adapter, ok := l.engine.For(manifest.Agent)
	if !ok {
		return baselineTask{}, fmt.Errorf("缺少 %s 适配器", manifest.Agent)
	}
	objects, err := l.baselineObjects(manifest, adapter.MainKind(), cp, int64(len(raw)))
	if err != nil {
		return baselineTask{}, err
	}
	t := &baselineTask{
		Version: baselineTaskVersion, LineageID: s.ID, State: baselineFrozen,
		Claim: r.Claim, Copy: c, RunID: s.Lease.RunID, Fence: fenceOf(s),
		Project: manifest.SourceCWD, Checkpoint: cp, Objects: objects, ExpectedLedger: expected,
	}
	if err := ctx.Err(); err != nil {
		return baselineTask{}, err
	}
	return *t, nil
}

// baselineObjects lists the descriptors in upload order: native files, code
// objects, then the checkpoint manifest last.
func (l *LiveSync) baselineObjects(manifest agentstate.Manifest, mainKind string, cp lineage.Checkpoint, manifestSize int64) ([]baselineObject, error) {
	var out []baselineObject
	hasMain := false
	for _, f := range manifest.Files {
		hasMain = hasMain || f.Kind == mainKind
		out = append(out, l.newBaselineObject(f.Kind, f.SHA256))
	}
	if !hasMain {
		return nil, errors.New("基线缺少主会话文件")
	}
	if cp.Code != nil {
		out = append(out,
			l.newBaselineObject(baselineKindCodeManifest, cp.Code.ManifestSHA256),
			l.newBaselineObject(baselineKindCodeBundle, cp.Code.BundleSHA256))
	}
	out = append(out, baselineObject{Kind: agentstate.KindManifest, Path: l.objectPath(cp.Manifest), SHA256: cp.Manifest, Size: manifestSize})
	return out, nil
}

// newBaselineObject records the size of a private object. A missing object gets
// size -1, and verification reports it before any upload.
func (l *LiveSync) newBaselineObject(kind, digest string) baselineObject {
	o := baselineObject{Kind: kind, Path: l.objectPath(digest), SHA256: digest, Size: -1}
	if info, err := os.Stat(o.Path); err == nil {
		o.Size = info.Size()
	}
	return o
}

// cloneBaselineCheckpoint copies the mutable parts of a checkpoint, so the saved
// candidate never shares memory with the capture result.
func cloneBaselineCheckpoint(cp lineage.Checkpoint) lineage.Checkpoint {
	cp.Objects = append([]string(nil), cp.Objects...)
	if cp.Code != nil {
		code := *cp.Code
		cp.Code = &code
	}
	return cp
}

func (t *baselineTask) nextUnacked() int {
	for i := range t.Objects {
		if !t.Objects[i].Acked {
			return i
		}
	}
	return -1
}

// ackBaselineObjects uploads every unacknowledged object through the live store.
// A scheduled unit stops after one completed object, so each unit makes at most one
// request. An unverified object is checked once before its first upload, and its
// returned digest must match.
func (l *LiveSync) ackBaselineObjects(ctx context.Context, token string, t *baselineTask) error {
	scheduled := l.unitLimit > 0
	// A v2 closure may be frozen locally as a backup even when the Hub cannot
	// read it. Check the authenticated snapshot before the first object leaves;
	// a miss keeps this exact candidate held, never recaptured or downgraded.
	if err := l.ensureBaselineNativeAttachmentsV2(ctx, token, t); err != nil {
		return err
	}
	progressed := false
	for {
		i := t.nextUnacked()
		if i < 0 {
			break
		}
		if _, err := l.baselineFence(ctx, token, t); err != nil {
			return l.baselineAuthorityLost(ctx, token, t, err)
		}
		o := &t.Objects[i]
		if !o.Verified {
			reason, err := l.verifyBaselineObjectPrepared(ctx, t, *o)
			if err != nil {
				return err
			}
			if reason != "" {
				if !isBaselineCodeKind(o.Kind) || t.Put != nil {
					return l.holdBaseline(t, fmt.Errorf("%w：%s %s", errBaselineHeld, o.Kind, reason))
				}
				// Missing or corrupt local code evidence is dropped once, before the put is
				// frozen. Transient failures never reach this branch.
				dropBaselineCode(t, o.Kind+" "+reason)
				if err := l.saveBaselineTask(t); err != nil {
					return err
				}
				log.Printf("基线代码证据已降级（%s）：%s", t.LineageID, t.Downgrade)
				continue
			}
			o.Verified = true
			if err := l.saveBaselineTask(t); err != nil {
				return err
			}
		}
		store := l.objectStore(token, t.Copy, t.Claim.Runtime.DeviceID, t.Project, t.LineageID)
		got, err := store.PutFile(ctx, o.Kind, o.Path)
		if err != nil {
			return err
		}
		if got != o.SHA256 {
			return l.holdBaseline(t, fmt.Errorf("%w：%s", livesync.ErrObjectDigest, o.Kind))
		}
		o.Acked = true
		if err := l.saveBaselineTask(t); err != nil {
			return err
		}
		progressed = true
		if scheduled {
			break
		}
	}
	if t.nextUnacked() < 0 && t.State == baselineFrozen {
		t.State = baselineObjectsAcked
		if err := l.saveBaselineTask(t); err != nil {
			return err
		}
	}
	if progressed && scheduled {
		return errUnitYield
	}
	return nil
}

func isBaselineCodeKind(kind string) bool {
	return kind == baselineKindCodeManifest || kind == baselineKindCodeBundle
}

// dropBaselineCode removes the code evidence from the candidate. Recoverability
// falls back to partial, as the capture path does without code.
func dropBaselineCode(t *baselineTask, reason string) {
	kept := make([]baselineObject, 0, len(t.Objects))
	for _, o := range t.Objects {
		if !isBaselineCodeKind(o.Kind) {
			kept = append(kept, o)
		}
	}
	t.Objects = kept
	t.Checkpoint.Code = nil
	if t.Checkpoint.Recoverability == "verified" {
		t.Checkpoint.Recoverability = "partial"
	}
	t.Downgrade = reason
	t.Note = ""
}

// verifyBaselineObject checks size and SHA-256 of one private object. The reason is
// set only for a confirmed missing or corrupt file. Any other failure is returned as
// an error, which never justifies a downgrade.
func verifyBaselineObject(ctx context.Context, o baselineObject) (string, error) {
	info, err := os.Stat(o.Path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "missing", nil
	case err != nil:
		return "", err
	case !info.Mode().IsRegular():
		return "not a regular file", nil
	case info.Size() != o.Size:
		return fmt.Sprintf("size %d, want %d", info.Size(), o.Size), nil
	}
	digest, n, err := hashBaselineFile(ctx, o.Path)
	if err != nil {
		return "", err
	}
	if n != o.Size {
		return "size changed while hashing", nil
	}
	if digest != o.SHA256 {
		return "digest mismatch", nil
	}
	return "", nil
}

// hashBaselineFile streams a file through SHA-256 and checks ctx between chunks.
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
