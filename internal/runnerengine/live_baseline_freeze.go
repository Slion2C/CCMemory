package runnerengine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"

	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

func (l *LiveSync) freezeBaselinePrepared(ctx context.Context, token string, s lineage.State, c lineage.Copy, item sessions.Session) (baselineTask, error) {
	if s.Lease == nil {
		return baselineTask{}, lineage.ErrFenced
	}
	expected, err := l.baselineLedgerState(s.ID)
	if err != nil {
		return baselineTask{}, err
	}
	// Do not cancel a Capture merely because our canonical head advances.
	// Export performs its own byte-consistency checks; only the intent/claim
	// and previous ledger identify this local freeze job.
	lease := *s.Lease
	input := lineage.State{ID: s.ID, HistoryHead: s.HistoryHead, Lease: &lease}
	raw, _ := json.Marshal(struct {
		Claim          lineage.Claim
		Copy           lineage.Copy
		Expected, Path string
	}{lease.Claim, c, expected, item.File})
	h := sha256.Sum256(raw)
	value, err := l.prepare(ctx, "baseline/freeze/"+s.ID, hex.EncodeToString(h[:]), func(job context.Context) (any, error) { return l.prepareBaselineCandidate(job, input, c, item) })
	if err != nil {
		return baselineTask{}, err
	}
	candidate, ok := value.(baselineTask)
	if !ok {
		return baselineTask{}, errors.New("invalid baseline freeze preparation result")
	}
	// A background capture never writes this task path. The network owner
	// commits it only after re-reading authority; an obsolete job cannot
	// overwrite a newer lease's task when it eventually returns.
	if existing, present, err := l.loadBaselineTask(s.ID); err != nil {
		return baselineTask{}, err
	} else if present {
		return existing, nil
	}
	if _, err := l.baselineFence(ctx, token, &candidate); err != nil {
		return baselineTask{}, err
	}
	if err := l.saveBaselineTask(&candidate); err != nil {
		return baselineTask{}, err
	}
	log.Printf("基线检查点已冻结（%s）：%s", s.ID, candidate.Checkpoint.ID)
	return candidate, nil
}
