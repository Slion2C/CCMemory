package runnerengine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"

	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

type deltaSourcePreparation struct {
	Input        livesync.DeltaInput
	Updates      []depCandidate
	Decision     livesync.DeltaDecision
	Raw          []byte
	Dependencies []preparedDeltaDependency
	More         bool
}

// Full acknowledged-prefix and companion hashes are read-only preparation.
// Only the caller, after consuming this value, may fit/persist/send a task or
// advance the ledger. Dependency fingerprints are invalidation hints only.
func (l *LiveSync) prepareDeltaSource(ctx context.Context, source string, item sessions.Session, ledger livesync.Ledger, claim lineage.Claim, dependencies string) (deltaSourcePreparation, error) {
	expected, err := ledgerDigest(ledger)
	if err != nil {
		return deltaSourcePreparation{}, err
	}
	info, err := os.Stat(item.File)
	if err != nil {
		return deltaSourcePreparation{}, err
	}
	raw, _ := json.Marshal(struct {
		Ledger, Path, Dependencies string
		Claim                      lineage.Claim
		Size, Modified             int64
	}{expected, item.File, dependencies, claim, info.Size(), info.ModTime().UnixNano()})
	h := sha256.Sum256(raw)
	// The loaded ledger owns its slices; no other channel mutates this value.
	value, err := l.prepare(ctx, "delta/source/"+source, hex.EncodeToString(h[:]), func(job context.Context) (any, error) {
		input, err := l.deltaInput(job, item, ledger)
		if err != nil {
			return nil, err
		}
		updates, missing, err := l.closureChangesContext(job, item, ledger)
		if err != nil {
			return nil, err
		}
		input.MissingDependencies = missing
		prepared := deltaSourcePreparation{Input: input, Updates: updates, Decision: livesync.PlanDelta(ledger, input)}
		if prepared.Decision.Kind == livesync.DecisionBaseline || prepared.Decision.Kind == livesync.DecisionBlocked {
			return prepared, nil
		}
		decision := prepared.Decision
		if decision.Kind == livesync.DecisionDelta {
			prepared.Raw, decision.To, err = livesync.ReadScope(job, item.File, decision.From, livesync.MaxScopeBytes)
			if err != nil {
				return nil, err
			}
			if stat, err := os.Stat(item.File); err == nil && decision.To < stat.Size() {
				prepared.More = true
			}
		} else {
			decision.To = decision.From
		}
		if len(prepared.Raw) == 0 {
			decision.Kind = livesync.DecisionNone
		}
		if len(prepared.Raw) == 0 && len(updates) == 0 {
			prepared.Decision = decision
			return prepared, nil
		}
		dependencies, more, err := l.prepareDeltaDependencies(job, updates, livesync.MaxPreparedRawBytes-int64(len(prepared.Raw)), livesync.MaxPreparedSanitizedBytes-int64(len(livesync.SanitizeScope(prepared.Raw))))
		if errors.Is(err, errDeltaNeedsDependencyOnly) && len(prepared.Raw) > 0 {
			prepared.Raw = nil
			decision = livesync.DeltaDecision{Kind: livesync.DecisionNone, From: ledger.Offset, To: ledger.Offset}
			prepared.More = true
			dependencies, more, err = l.prepareDeltaDependencies(job, updates, livesync.MaxPreparedRawBytes, livesync.MaxPreparedSanitizedBytes)
		}
		if err != nil {
			return nil, err
		}
		prepared.Decision, prepared.Dependencies = decision, dependencies
		prepared.More = prepared.More || more
		return prepared, nil
	})
	if err != nil {
		return deltaSourcePreparation{}, err
	}
	prepared, ok := value.(deltaSourcePreparation)
	if !ok {
		return deltaSourcePreparation{}, errors.New("invalid delta source preparation result")
	}
	have, err := l.baselineLedgerState(source)
	if err != nil {
		return deltaSourcePreparation{}, err
	}
	if have != expected {
		return deltaSourcePreparation{}, errUnitYield
	}
	return prepared, nil
}
