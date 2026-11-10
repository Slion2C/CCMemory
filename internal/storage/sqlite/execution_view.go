package sqlite

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"

	"agentrepo/internal/execution/projection"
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
	return projection.View(s, journal, copyFor)
}
