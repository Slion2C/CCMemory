package runnerengine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"os"
	"sort"

	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

func (l *LiveSync) adoptCheckpointPrepared(ctx context.Context, s lineage.State, c lineage.Copy, item sessions.Session, excluded []string) (bool, error) {
	var candidates []lineage.Checkpoint
	for _, cp := range s.Checkpoints {
		skip := false
		for _, id := range excluded {
			skip = skip || cp.ID == id
		}
		if !skip && !cp.Archived && cp.Claim.CopyID == c.ID && cp.Claim.Runtime.DeviceID == c.DeviceID && cp.NativeCut.Offset > 0 {
			candidates = append(candidates, cloneBaselineCheckpoint(cp))
		}
	}
	if len(candidates) == 0 {
		return false, nil
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].NativeCut.Offset != candidates[j].NativeCut.Offset {
			return candidates[i].NativeCut.Offset > candidates[j].NativeCut.Offset
		}
		return candidates[i].ID < candidates[j].ID
	})
	expected, err := l.baselineLedgerState(s.ID)
	if err != nil {
		return false, err
	}
	info, err := os.Stat(item.File)
	if err != nil {
		return false, err
	}
	claim := lineage.Claim{}
	if s.Lease != nil {
		claim = s.Lease.Claim
	}
	raw, _ := json.Marshal(struct {
		Candidates     []lineage.Checkpoint
		Expected, Path string
		Claim          lineage.Claim
		Size, Modified int64
	}{candidates, expected, item.File, claim, info.Size(), info.ModTime().UnixNano()})
	sum := sha256.Sum256(raw)
	value, err := l.prepare(ctx, "adopt/"+s.ID, hex.EncodeToString(sum[:]), func(job context.Context) (any, error) { return l.findAdoptionCandidate(job, s.ID, candidates, item) })
	if err != nil {
		return false, err
	}
	candidate, ok := value.(*livesync.Ledger)
	if !ok {
		return false, errors.New("invalid adoption preparation result")
	}
	if candidate == nil {
		return false, nil
	}
	have, err := l.baselineLedgerState(s.ID)
	if err != nil {
		return false, err
	}
	wanted, err := ledgerDigest(*candidate)
	if err != nil {
		return false, err
	}
	if have == wanted {
		return true, nil
	}
	if have != expected {
		return false, errUnitYield
	}
	if err := (livesync.LedgerStore{Dir: l.dir}).Save(s.ID, *candidate); err != nil {
		return false, err
	}
	log.Printf("实时增量从已验证的检查点建立基线：%s（%s）", s.ID, candidate.Baseline.CheckpointID)
	return true, nil
}

// No cursor, track, task or network writes occur in the I/O worker.
func (l *LiveSync) findAdoptionCandidate(ctx context.Context, id string, candidates []lineage.Checkpoint, item sessions.Session) (*livesync.Ledger, error) {
	for _, cp := range candidates {
		manifest, ok, err := l.verifyCheckpoint(ctx, cp, item)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		ledger, err := l.baselineLedger(ctx, id, cp, manifest, item)
		if err != nil {
			return nil, err
		}
		input, err := l.deltaInput(ctx, item, ledger)
		if err != nil {
			return nil, err
		}
		_, missing, err := l.closureChangesContext(ctx, item, ledger)
		if err != nil {
			return nil, err
		}
		input.MissingDependencies = missing
		decision := livesync.PlanDelta(ledger, input)
		if decision.Kind == livesync.DecisionBaseline || decision.Kind == livesync.DecisionBlocked {
			continue
		}
		return &ledger, nil
	}
	return (*livesync.Ledger)(nil), nil
}
