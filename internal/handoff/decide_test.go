package handoff_test

import (
	"testing"
	"time"

	"agentrepo/internal/handoff"
)

func newRecord() handoff.Record {
	return handoff.Record{
		ID:              "ho-1",
		Status:          handoff.StatusRequested,
		SourceLineageID: "lin-source",
		SourceAgent:     "claude",
		SourceDeviceID:  "dev-source",
		TargetAgent:     "codex",
		TargetDeviceID:  "dev-target",
		TargetCwd:       "/work/repo",
		CreatedAt:       time.Date(2026, 11, 8, 9, 0, 0, 0, time.UTC),
		UpdatedAt:       time.Date(2026, 11, 8, 9, 0, 0, 0, time.UTC),
	}
}

func mustStatus(t *testing.T, got handoff.Record, want handoff.Status) {
	t.Helper()
	if got.Status != want {
		t.Fatalf("status = %q, want %q", got.Status, want)
	}
}

func mustEffects(t *testing.T, got []handoff.Effect, want ...handoff.EffectKind) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("effects = %v, want %d effects %v", got, len(want), want)
	}
	for i := range want {
		if got[i].Kind != want[i] {
			t.Fatalf("effect[%d] = %q, want %q", i, got[i].Kind, want[i])
		}
	}
}

func TestDecideHappyPath(t *testing.T) {
	now := time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC)
	rec := newRecord()

	rec, effects, err := handoff.DecideStartPreflight(rec, now)
	if err != nil {
		t.Fatalf("start preflight: %v", err)
	}
	mustStatus(t, rec, handoff.StatusPreflighting)
	mustEffects(t, effects, handoff.EffectPreflight)

	rec, effects, err = handoff.DecidePreflightPassed(rec, now)
	if err != nil {
		t.Fatalf("preflight passed: %v", err)
	}
	mustStatus(t, rec, handoff.StatusStopping)
	mustEffects(t, effects, handoff.EffectStopSource)

	cut := handoff.SourceCut{
		CutID:                "cut-1",
		SourceHead:           "head-1",
		SourceAdapterVersion: "claude-v1",
		SourceCopyID:         "copy-1",
		SourceDeviceID:       "dev-source",
	}
	rec, effects, err = handoff.DecideStopped(rec, cut, now)
	if err != nil {
		t.Fatalf("stopped: %v", err)
	}
	mustStatus(t, rec, handoff.StatusSummarizing)
	mustEffects(t, effects, handoff.EffectSummarize)
	if rec.CutID != cut.CutID || rec.SourceHead != cut.SourceHead || rec.SourceAdapterVersion != cut.SourceAdapterVersion {
		t.Fatalf("source cut not recorded: %+v", rec)
	}

	summary := handoff.Summary{
		SHA256:               "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		Bytes:                4096,
		TokensEstimated:      1024,
		SkillVersion:         "skill-hash",
		RedactionRuleVersion: "redact-v3",
		RedactionCount:       7,
	}
	rec, effects, err = handoff.DecideSummarized(rec, summary, now)
	if err != nil {
		t.Fatalf("summarized: %v", err)
	}
	mustStatus(t, rec, handoff.StatusSummaryReady)
	mustEffects(t, effects, handoff.EffectAwaitConfirmation)
	if rec.SummarySHA256 != summary.SHA256 || rec.SummaryBytes != summary.Bytes || rec.SummaryTokensEstimated != summary.TokensEstimated {
		t.Fatalf("summary not recorded: %+v", rec)
	}
	if rec.SkillVersion != summary.SkillVersion || rec.RedactionRuleVersion != summary.RedactionRuleVersion || rec.RedactionCount != summary.RedactionCount {
		t.Fatalf("summary provenance not recorded: %+v", rec)
	}

	rec, effects, err = handoff.DecideConfirmed(rec, "lin-target", now)
	if err != nil {
		t.Fatalf("confirmed: %v", err)
	}
	mustStatus(t, rec, handoff.StatusTargetCreating)
	mustEffects(t, effects, handoff.EffectCreateTarget)
	if rec.TargetLineageID != "lin-target" {
		t.Fatalf("target lineage = %q", rec.TargetLineageID)
	}

	rec, effects, err = handoff.DecideTargetReady(rec, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("target ready: %v", err)
	}
	mustStatus(t, rec, handoff.StatusReady)
	if len(effects) != 0 {
		t.Fatalf("ready effects = %v, want none", effects)
	}
	if !rec.ReadyAt.Equal(now.Add(time.Minute)) {
		t.Fatalf("readyAt = %v", rec.ReadyAt)
	}
	if !rec.UpdatedAt.Equal(now.Add(time.Minute)) {
		t.Fatalf("updatedAt = %v", rec.UpdatedAt)
	}
}
