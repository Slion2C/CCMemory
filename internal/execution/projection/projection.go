package projection

import (
	"encoding/json"
	"errors"

	"agentrepo/internal/execution"
	"agentrepo/internal/sessions/lineage"
)

// View builds the compatibility presentation from lineage facts plus the
// durable operation journal. It never writes.
func View(s lineage.State, journal []byte, copyFor func(string) (lineage.Copy, error)) (execution.ExecutionView, error) {
	e := execution.ExecutionView{}
	if len(journal) > 0 {
		if err := json.Unmarshal(journal, &e); err != nil {
			return e, err
		}
	}
	e.Key, e.OwnerVersion, e.CurrentRun = s.ID, s.Epoch, s.CurrentRun
	e.Inputs, e.InputVersion, e.InputHolder = s.Inputs, s.InputVersion, s.InputHolder
	e.Runs = map[string]execution.RunView{}
	if e.Handoffs == nil {
		e.Handoffs = map[string]execution.HandoffView{}
	}
	views := map[string]execution.RunView{}
	for id, r := range s.Runs {
		c := lineage.Copy{}
		var err error
		if r.CopyID != "" {
			c, err = copyFor(r.CopyID)
		}
		if err != nil {
			return e, err
		}
		views[id] = execution.RunView{RuntimeGeneration: r.Runtime.Generation, ID: r.ID, DeviceID: r.Runtime.DeviceID, RuntimeID: r.Runtime.ID, NativeKey: c.NativeKey, OwnerVersion: r.Epoch, State: r.State, CopyID: c.ID, Home: c.HomeID}
		if r.Failure != nil {
			v := views[id]
			v.FailureReason = r.Failure.Reason
			views[id] = v
		}
		if r.State != "pending" || id == s.CurrentRun {
			e.Runs[id] = views[id]
		}
	}
	for id, v := range e.Handoffs {
		target, ok := views[v.Target.ID]
		if !ok {
			return e, lineage.ErrConflict
		}
		v.Target = target
		if p := s.Runs[v.SourceRun].Evidence; p != nil {
			v.Evidence = &execution.StopBundleView{Supervisor: p.Supervisor, InputClosed: p.InputClosed, ActiveProcesses: p.ActiveProcesses, ManifestSHA256: s.Checkpoints[p.CheckpointID].Manifest}
			if p.LegacyCursor != nil {
				v.Evidence.HistoryOffset, v.Evidence.HistoryHead = p.LegacyCursor.Offset, p.LegacyCursor.FileHeadHash
			} else {
				v.Evidence.HistoryOffset, v.Evidence.HistoryHead = p.FinalHistory.Offset, p.FinalHistory.Hash
			}
			if v.State == "stopping" {
				// Readiness is not the same as "a snapshot exists at this head". The source Run
				// must have stopped with non-legacy evidence for the chosen checkpoint, and
				// accepted evidence must back that exact checkpoint on the handoff target.
				targetRun := s.Runs[v.Target.ID]
				targetCopy, copyErr := copyFor(targetRun.CopyID)
				if copyErr != nil && !errors.Is(copyErr, lineage.ErrMissing) {
					return e, copyErr
				}
				if copyErr == nil && HandoffReady(s, v.SourceRun, targetRun, targetCopy) {
					v.State = "ready"
				}
			}
		}
		e.Handoffs[id] = v
	}
	if t := e.Transfer; t != nil {
		t.Source = views[t.Source.ID]
		t.Target = views[t.Target.ID]
		if t.Phase == "stopping" && e.Handoffs[t.ID].State == "ready" {
			t.Phase = "importing"
		}
		if t.Phase == "starting" {
			switch t.Target.State {
			case "running":
				t.Phase = "complete"
			case "failed", "not_started":
				t.Phase = "failed"
				t.Error = "原生会话获取未确认，目标未取得 managed lease"
			}
		}
	}
	return e, nil
}

// handoffReady reports whether a handoff may be shown as ready. It is stricter than "a snapshot
// exists at this head": the source Run must have stopped with non-legacy evidence for the chosen
// checkpoint, that checkpoint must cover the current canonical head exactly, and accepted evidence
// must back that exact checkpoint on the handoff target's runtime and copy. A manual snapshot of
// the same head is not automatically the latest stopped source/code package.
// HandoffReady reports whether a handoff may be shown as ready.
func HandoffReady(state lineage.State, sourceRun string, target lineage.Run, targetCopy lineage.Copy) bool {
	source, ok := state.Runs[sourceRun]
	if !ok || source.State != "stopped" || source.Evidence == nil {
		return false
	}
	p := source.Evidence
	if p.LegacyCursor != nil || !p.InputClosed || p.ActiveProcesses == nil || *p.ActiveProcesses != 0 || !execution.ValidStopSupervisor(p.Supervisor) {
		return false
	}
	if p.RunID != source.ID || p.EpochAtStop != source.Epoch || p.CheckpointID == "" {
		return false
	}
	cp, ok := state.Checkpoints[p.CheckpointID]
	if !ok || cp.ID != p.CheckpointID || cp.Archived || cp.CoversThrough != state.HistoryHead || p.FinalHistory != cp.CoversThrough {
		return false
	}
	if target.ID == "" || target.CopyID == "" || targetCopy.ID != target.CopyID {
		return false
	}
	return state.CanRecoverTarget(cp, target.Runtime, targetCopy)
}
