package projection

import (
	"encoding/json"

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
		}
		if p := s.Runs[v.SourceRun].Evidence; p != nil && p.LegacyCursor == nil {
			cp := s.Checkpoints[p.CheckpointID]
			if lineage.RecoveryAuthorized(cp) && cp.CoversThrough == s.HistoryHead && v.State == "stopping" {
				v.State = "ready"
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
