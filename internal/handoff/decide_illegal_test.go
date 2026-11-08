package handoff_test

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"agentrepo/internal/handoff"
)

func recordAt(status handoff.Status) handoff.Record {
	r := newRecord()
	r.Status = status
	return r
}

func TestDecideRejectsIllegalTransitionsAndLeavesInputUnchanged(t *testing.T) {
	now := time.Date(2026, 11, 8, 11, 0, 0, 0, time.UTC)
	cut := handoff.SourceCut{CutID: "cut-1", SourceHead: "head-1", SourceAdapterVersion: "v1"}
	summary := handoff.Summary{
		SHA256:               "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		Bytes:                10,
		SkillVersion:         "skill",
		RedactionRuleVersion: "rules",
	}

	tests := []struct {
		name   string
		input  handoff.Record
		decide func(handoff.Record) (handoff.Record, []handoff.Effect, error)
	}{
		{
			name:  "start preflight from preflighting",
			input: recordAt(handoff.StatusPreflighting),
			decide: func(r handoff.Record) (handoff.Record, []handoff.Effect, error) {
				return handoff.DecideStartPreflight(r, now)
			},
		},
		{
			name:  "start preflight from ready",
			input: recordAt(handoff.StatusReady),
			decide: func(r handoff.Record) (handoff.Record, []handoff.Effect, error) {
				return handoff.DecideStartPreflight(r, now)
			},
		},
		{
			name:  "preflight passed from requested",
			input: recordAt(handoff.StatusRequested),
			decide: func(r handoff.Record) (handoff.Record, []handoff.Effect, error) {
				return handoff.DecidePreflightPassed(r, now)
			},
		},
		{
			name:  "stopped from preflighting",
			input: recordAt(handoff.StatusPreflighting),
			decide: func(r handoff.Record) (handoff.Record, []handoff.Effect, error) {
				return handoff.DecideStopped(r, cut, now)
			},
		},
		{
			name:  "stopped with incomplete cut",
			input: recordAt(handoff.StatusStopping),
			decide: func(r handoff.Record) (handoff.Record, []handoff.Effect, error) {
				return handoff.DecideStopped(r, handoff.SourceCut{}, now)
			},
		},
		{
			name:  "summarized from stopping",
			input: recordAt(handoff.StatusStopping),
			decide: func(r handoff.Record) (handoff.Record, []handoff.Effect, error) {
				return handoff.DecideSummarized(r, summary, now)
			},
		},
		{
			name:  "summary with invalid hash",
			input: recordAt(handoff.StatusSummarizing),
			decide: func(r handoff.Record) (handoff.Record, []handoff.Effect, error) {
				bad := summary
				bad.SHA256 = "not-a-hash"
				return handoff.DecideSummarized(r, bad, now)
			},
		},
		{
			name:  "confirmed from summarizing",
			input: recordAt(handoff.StatusSummarizing),
			decide: func(r handoff.Record) (handoff.Record, []handoff.Effect, error) {
				return handoff.DecideConfirmed(r, "lin-target", now)
			},
		},
		{
			name:  "confirmed without target lineage",
			input: recordAt(handoff.StatusSummaryReady),
			decide: func(r handoff.Record) (handoff.Record, []handoff.Effect, error) {
				return handoff.DecideConfirmed(r, "", now)
			},
		},
		{
			name:  "target ready from summary ready",
			input: recordAt(handoff.StatusSummaryReady),
			decide: func(r handoff.Record) (handoff.Record, []handoff.Effect, error) {
				return handoff.DecideTargetReady(r, now)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := tt.input
			got, effects, err := tt.decide(tt.input)
			if !errors.Is(err, handoff.ErrInvalidTransition) {
				t.Fatalf("err = %v, want ErrInvalidTransition", err)
			}
			if !reflect.DeepEqual(got, handoff.Record{}) {
				t.Fatalf("rejected decision returned %+v, want zero record", got)
			}
			if len(effects) != 0 {
				t.Fatalf("rejected decision returned effects %v", effects)
			}
			if !reflect.DeepEqual(tt.input, before) {
				t.Fatalf("input mutated:\nbefore %+v\nafter  %+v", before, tt.input)
			}
		})
	}
}
