package handoff_test

import (
	"reflect"
	"testing"
	"time"

	"agentrepo/internal/handoff"
)

// Every decision returns a fresh value. The caller's record must never change,
// so a rejected or replayed decision cannot corrupt an in-memory aggregate.
func TestDecideReturnsNewRecordWithoutMutatingInput(t *testing.T) {
	now := time.Date(2026, 11, 8, 16, 0, 0, 0, time.UTC)
	cut := handoff.SourceCut{CutID: "cut-1", SourceHead: "head-1", SourceAdapterVersion: "v1"}
	summary := handoff.Summary{
		SHA256:               "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		Bytes:                10,
		SkillVersion:         "skill",
		RedactionRuleVersion: "rules",
	}

	current := newRecord()
	steps := []struct {
		name   string
		decide func(handoff.Record) (handoff.Record, []handoff.Effect, error)
	}{
		{"start", func(r handoff.Record) (handoff.Record, []handoff.Effect, error) {
			return handoff.DecideStartPreflight(r, now)
		}},
		{"preflight", func(r handoff.Record) (handoff.Record, []handoff.Effect, error) {
			return handoff.DecidePreflightPassed(r, now)
		}},
		{"stopped", func(r handoff.Record) (handoff.Record, []handoff.Effect, error) {
			return handoff.DecideStopped(r, cut, now)
		}},
		{"summarized", func(r handoff.Record) (handoff.Record, []handoff.Effect, error) {
			return handoff.DecideSummarized(r, summary, now)
		}},
		{"confirmed", func(r handoff.Record) (handoff.Record, []handoff.Effect, error) {
			return handoff.DecideConfirmed(r, "lin-target", now)
		}},
		{"ready", func(r handoff.Record) (handoff.Record, []handoff.Effect, error) {
			return handoff.DecideTargetReady(r, now)
		}},
	}
	for _, step := range steps {
		before := current
		next, _, err := step.decide(current)
		if err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if !reflect.DeepEqual(current, before) {
			t.Fatalf("%s mutated input:\nbefore %+v\nafter  %+v", step.name, before, current)
		}
		if reflect.DeepEqual(next, before) {
			t.Fatalf("%s returned an unchanged record", step.name)
		}
		current = next
	}
}
