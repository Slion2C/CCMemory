package app

import (
	"encoding/json"
	"testing"

	"agentrepo/internal/sessions/lineage"
)

func TestRecoveryHintsArePlanningOnlyAndTargetScoped(t *testing.T) {
	fixture := func() (lineage.State, lineage.Checkpoint, lineage.Runtime) {
		rt := lineage.Runtime{DeviceID: "target", ID: "runtime", MachineID: "machine", Generation: 1}
		cp := lineage.Checkpoint{ID: "snapshot", Recoverability: "partial", CoversThrough: lineage.EmptyHead(), Code: &lineage.CodeBinding{CheckpointID: "snapshot"}}
		copy := lineage.Copy{ID: "target-copy", DeviceID: rt.DeviceID, LineageID: "lineage"}
		state := lineage.State{ID: "lineage", HistoryHead: lineage.EmptyHead(), Recoverable: true, RecoverableCheckpoint: cp.ID, Checkpoints: map[string]lineage.Checkpoint{cp.ID: cp}, Recovery: map[string]lineage.RecoveryStatus{cp.ID: {EffectiveRecoverability: "verified", EvidenceIDs: []string{"evidence"}, Targets: []lineage.RecoveryTarget{{Runtime: rt, Copy: copy, EvidenceIDs: []string{"evidence"}}}}}}
		return state, cp, rt
	}
	state, cp, rt := fixture()
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	var decoded lineage.State
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if !recoveryPreparationHint(decoded, cp, rt) {
		t.Fatal("authenticated target hint should permit preparation")
	}
	if decoded.CanRecover(cp) || decoded.CanRecoverTarget(cp, rt, decoded.Recovery[cp.ID].Targets[0].Copy) {
		t.Fatal("JSON hints reconstructed server execution authority")
	}
	cases := []struct {
		name   string
		change func(*lineage.State, *lineage.Checkpoint, *lineage.Runtime)
	}{
		{"raw-label-only", func(s *lineage.State, c *lineage.Checkpoint, _ *lineage.Runtime) {
			s.Recovery = nil
			c.Recoverability = "verified"
		}},
		{"wrong-runtime", func(_ *lineage.State, _ *lineage.Checkpoint, r *lineage.Runtime) { r.Generation++ }},
		{"wrong-selected-checkpoint", func(s *lineage.State, _ *lineage.Checkpoint, _ *lineage.Runtime) { s.RecoverableCheckpoint = "other" }},
		{"no-code", func(_ *lineage.State, c *lineage.Checkpoint, _ *lineage.Runtime) { c.Code = nil }},
		{"archived", func(_ *lineage.State, c *lineage.Checkpoint, _ *lineage.Runtime) { c.Archived = true }},
		{"hint-no-evidence", func(s *lineage.State, c *lineage.Checkpoint, _ *lineage.Runtime) {
			status := s.Recovery[c.ID]
			status.EvidenceIDs = nil
			s.Recovery[c.ID] = status
		}},
		{"wrong-lineage", func(s *lineage.State, c *lineage.Checkpoint, _ *lineage.Runtime) {
			status := s.Recovery[c.ID]
			status.Targets[0].Copy.LineageID = "other"
			s.Recovery[c.ID] = status
		}},
		{"partial-status", func(s *lineage.State, c *lineage.Checkpoint, _ *lineage.Runtime) {
			status := s.Recovery[c.ID]
			status.EffectiveRecoverability = "partial"
			s.Recovery[c.ID] = status
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, c, r := fixture()
			tc.change(&s, &c, &r)
			if recoveryPreparationHint(s, c, r) {
				t.Fatal("invalid preparation hint accepted")
			}
		})
	}
}
