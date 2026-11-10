package runnerengine

import (
	"context"
	"encoding/json"
	"errors"

	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

// Baseline preparations are private-file work on the preparation queue. A
// preparation returns one immutable typed value. It never saves a task, drops code,
// uploads, moves a cursor or sends a request. The network worker consumes the value
// after it rechecks the lease and the saved task. A canceled or panicking
// preparation returns an error, and nothing is acknowledged or committed.

// baselineVerdict is the outcome of one object check. An empty Reason means the
// private file matches its descriptor. Any other Reason names the defect.
type baselineVerdict struct {
	Reason string
}

// verifyBaselineObjectPrepared returns the reason a private object fails its
// descriptor, or "" when it matches. While the check is queued or running it returns
// errUnitYield, so the unit ends before any upload.
func (l *LiveSync) verifyBaselineObjectPrepared(ctx context.Context, t *baselineTask, o baselineObject) (string, error) {
	// The version names the candidate and the exact descriptor. A new candidate or a
	// changed descriptor replaces the old result instead of reusing it.
	version, err := baselineVersion(struct {
		Candidate, Kind, SHA256, Path string
		Size                          int64
	}{t.Checkpoint.ID, o.Kind, o.SHA256, o.Path, o.Size})
	if err != nil {
		return "", err
	}
	key := "baseline-object/" + t.LineageID + "/" + o.Kind + "/" + o.SHA256
	// The closure captures the descriptor by value, never the task's slice element.
	value, err := l.prepare(ctx, key, version, func(job context.Context) (any, error) {
		reason, err := verifyBaselineObject(job, o)
		if err != nil {
			return nil, err
		}
		return baselineVerdict{Reason: reason}, nil
	})
	if err != nil {
		return "", err
	}
	verdict, ok := value.(baselineVerdict)
	if !ok {
		return "", errors.New("基线对象校验结果无效")
	}
	return verdict.Reason, nil
}

// preparedBaselineLedger returns the live ledger that a stored candidate starts
// from. The preparation reads the private manifest and the frozen main session. It
// reads neither the saved task nor the cursor. The caller has already confirmed the
// stored package against the candidate.
func (l *LiveSync) preparedBaselineLedger(ctx context.Context, t *baselineTask, stored lineage.Checkpoint, item sessions.Session) (livesync.Ledger, error) {
	// Clones keep the worker and the saved task from sharing any slice.
	stored = cloneBaselineCheckpoint(stored)
	candidate := cloneBaselineCheckpoint(t.Checkpoint)
	// The version holds only inputs that cannot change for this candidate and claim.
	// The live native size is excluded, because a growing session must not replace
	// its own preparation while it waits.
	version, err := baselineVersion(struct {
		Candidate, Stored lineage.Checkpoint
		Claim             lineage.Claim
		File, Agent       string
	}{candidate, stored, t.Claim, item.File, item.Agent})
	if err != nil {
		return livesync.Ledger{}, err
	}
	lineageID := t.LineageID
	value, err := l.prepare(ctx, "baseline-ledger/"+lineageID, version, func(job context.Context) (any, error) {
		manifest, err := l.readBaselineManifest(job, candidate.Manifest)
		if err != nil {
			return nil, err
		}
		ledger, err := l.baselineLedger(job, lineageID, stored, manifest, item)
		if err != nil {
			return nil, err
		}
		return ledger, nil
	})
	if err != nil {
		return livesync.Ledger{}, err
	}
	ledger, ok := value.(livesync.Ledger)
	if !ok {
		return livesync.Ledger{}, errors.New("基线游标准备结果无效")
	}
	return cloneBaselineLedger(ledger), nil
}

// baselineVersion fingerprints the immutable inputs of one preparation.
func baselineVersion(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return sha256Hex(raw), nil
}

// cloneBaselineLedger copies the ledger slices, keeping nil slices nil so the
// serialized form is unchanged.
func cloneBaselineLedger(ledger livesync.Ledger) livesync.Ledger {
	if ledger.Hasher != nil {
		ledger.Hasher = append([]byte{}, ledger.Hasher...)
	}
	if ledger.Baseline.Dependencies != nil {
		ledger.Baseline.Dependencies = append([]livesync.DependencyRef{}, ledger.Baseline.Dependencies...)
	}
	return ledger
}
