package sqlite

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"

	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

func legacyCopyID(device, native string) string {
	sum := sha256.Sum256([]byte(device + "\x00" + native))
	return "imported-" + hex.EncodeToString(sum[:])
}

// normalizeExecution is an adapter for old presentation data. The protocol
// State contains only primitive facts. Workflow progress stays in the external
// operation journal; neither Handoff nor Transfer is a protocol entity.
func normalizeExecution(e sessions.ExecutionView, previous lineage.State) (lineage.State, []lineage.Copy, []byte, error) {
	s := previous
	s.Runs = maps.Clone(previous.Runs)
	s.Checkpoints = maps.Clone(previous.Checkpoints)
	s.IssuedClaims = maps.Clone(previous.IssuedClaims)
	s.ID, s.Epoch, s.CurrentRun = e.Key, e.OwnerVersion, e.CurrentRun
	if !s.HistoryHead.Valid() {
		s.HistoryHead = lineage.EmptyHead()
	}
	if s.Runs == nil {
		s.Runs = map[string]lineage.Run{}
	}
	if s.Checkpoints == nil {
		s.Checkpoints = map[string]lineage.Checkpoint{}
	}
	if s.IssuedClaims == nil {
		s.IssuedClaims = map[string]lineage.Claim{}
	}
	s.Inputs, s.InputVersion, s.InputHolder = e.Inputs, e.InputVersion, e.InputHolder
	bindings := map[string]lineage.Copy{}
	imported := map[string]bool{}
	put := func(v sessions.RunView, authoritative bool) error {
		// A protocol Run may legitimately have no physical Copy yet: pending and
		// initializing Runs before preparation, and Runs whose preparation failed.
		// Keep the protocol facts and only refresh the presentation state.
		if old, ok := previous.Runs[v.ID]; ok && old.CopyID == "" && v.CopyID == "" {
			if old.Runtime.DeviceID != v.DeviceID || old.Runtime.ID != v.RuntimeID || old.Epoch != v.OwnerVersion {
				return lineage.ErrFenced
			}
			old.State = v.State
			s.Runs[v.ID] = old
			return nil
		}
		if v.ID == "" || v.DeviceID == "" || v.RuntimeID == "" || v.NativeKey == "" {
			return fmt.Errorf("%w: invalid imported run", lineage.ErrConflict)
		}
		if imported[v.ID] && !authoritative {
			return nil
		}
		imported[v.ID] = true
		r := s.Runs[v.ID]
		if r.Runtime.ID != v.RuntimeID || r.Runtime.DeviceID != v.DeviceID {
			r.Runtime = lineage.Runtime{DeviceID: v.DeviceID, ID: v.RuntimeID}
		}
		if r.CopyID == "" || (r.State == "pending" && v.CopyID != "") {
			r.CopyID = v.CopyID
			if r.CopyID == "" {
				r.CopyID = legacyCopyID(v.DeviceID, v.NativeKey)
			}
		}
		r.ID, r.State, r.Epoch = v.ID, v.State, v.OwnerVersion
		if r.SessionAcquired == "" {
			r.SessionAcquired = "unknown"
		}
		s.Runs[r.ID] = r
		bindings[r.CopyID] = lineage.Copy{ID: r.CopyID, DeviceID: v.DeviceID, NativeKey: v.NativeKey, LineageID: e.Key}
		return nil
	}
	for _, v := range e.Runs {
		if err := put(v, true); err != nil {
			return s, nil, nil, err
		}
	}
	// The journal retains only view references, never authoritative Run copies.
	refs := map[string]sessions.HandoffView{}
	for id, v := range e.Handoffs {
		if err := put(v.Target, false); err != nil {
			return s, nil, nil, err
		}
		if v.Evidence != nil {
			r, ok := s.Runs[v.SourceRun]
			if !ok {
				return s, nil, nil, lineage.ErrConflict
			}
			p := v.Evidence
			if r.Evidence == nil {
				checkpoint := "imported-checkpoint-" + r.ID
				r.Evidence = &lineage.Evidence{ID: "imported-stop-" + r.ID, RunID: r.ID, EpochAtStop: r.Epoch, Supervisor: p.Supervisor, InputClosed: p.InputClosed, ActiveProcesses: p.ActiveProcesses, CheckpointID: checkpoint, LegacyCursor: &sessions.HistoryCursor{Offset: p.HistoryOffset, FileHeadHash: p.HistoryHead}}
				s.Runs[r.ID] = r
				s.Checkpoints[checkpoint] = lineage.Checkpoint{ID: checkpoint, Manifest: p.ManifestSHA256, Recoverability: "partial", CaptureMode: "quiesced"}
			}
		}
		v.Target = sessions.RunView{ID: v.Target.ID}
		v.Evidence = nil
		refs[id] = v
	}
	var transfer *sessions.TransferView
	if t := e.Transfer; t != nil {
		if err := put(t.Source, false); err != nil {
			return s, nil, nil, err
		}
		if err := put(t.Target, false); err != nil {
			return s, nil, nil, err
		}
		v := *t
		v.Source = sessions.RunView{ID: t.Source.ID}
		v.Target = sessions.RunView{ID: t.Target.ID}
		transfer = &v
		if s.RepoKey == "" {
			s.RepoKey = t.SourceWorkspace.RepoKey
		}
	}
	journal, err := json.Marshal(map[string]any{"handoffs": refs, "activeHandoff": e.ActiveHandoff, "transfer": transfer})
	copies := make([]lineage.Copy, 0, len(bindings))
	for _, c := range bindings {
		copies = append(copies, c)
	}
	return s, copies, journal, err
}

func executionView(s lineage.State, journal []byte, copyFor func(string) (lineage.Copy, error)) (sessions.ExecutionView, error) {
	e := sessions.ExecutionView{}
	if len(journal) > 0 {
		if err := json.Unmarshal(journal, &e); err != nil {
			return e, err
		}
	}
	e.Key, e.OwnerVersion, e.CurrentRun = s.ID, s.Epoch, s.CurrentRun
	e.Inputs, e.InputVersion, e.InputHolder = s.Inputs, s.InputVersion, s.InputHolder
	e.Runs = map[string]sessions.RunView{}
	if e.Handoffs == nil {
		e.Handoffs = map[string]sessions.HandoffView{}
	}
	views := map[string]sessions.RunView{}
	for id, r := range s.Runs {
		c := lineage.Copy{}
		var err error
		if r.CopyID != "" {
			c, err = copyFor(r.CopyID)
		}
		if err != nil {
			return e, err
		}
		views[id] = sessions.RunView{RuntimeGeneration: r.Runtime.Generation, ID: r.ID, DeviceID: r.Runtime.DeviceID, RuntimeID: r.Runtime.ID, NativeKey: c.NativeKey, OwnerVersion: r.Epoch, State: r.State, CopyID: c.ID, Home: c.HomeID}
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
			v.Evidence = &sessions.StopBundleView{Supervisor: p.Supervisor, InputClosed: p.InputClosed, ActiveProcesses: p.ActiveProcesses, ManifestSHA256: s.Checkpoints[p.CheckpointID].Manifest}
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
				if copyErr == nil && handoffReady(s, v.SourceRun, targetRun, targetCopy) {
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
func handoffReady(state lineage.State, sourceRun string, target lineage.Run, targetCopy lineage.Copy) bool {
	source, ok := state.Runs[sourceRun]
	if !ok || source.State != "stopped" || source.Evidence == nil {
		return false
	}
	p := source.Evidence
	if p.LegacyCursor != nil || !p.InputClosed || p.ActiveProcesses == nil || *p.ActiveProcesses != 0 || !sessions.ValidStopSupervisor(p.Supervisor) {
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
