package app

import (
	"context"
	"errors"
	"testing"

	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffengine"
)

type fakeSourceAdapter struct {
	agent     string
	calls     int
	probePass bool
	summary   handoff.Summary
	err       error
}

func (f *fakeSourceAdapter) Agent() string { return f.agent }

func (f *fakeSourceAdapter) Summarize(context.Context, handoffengine.Task) (handoff.Summary, error) {
	f.calls++
	return f.summary, f.err
}

func (f *fakeSourceAdapter) Probe(context.Context, handoffengine.Task) handoffengine.PreflightOutcome {
	if f.probePass {
		return handoffengine.PreflightOutcome{Passed: true}
	}
	return handoffengine.PreflightOutcome{Message: "源不可用"}
}

type fakeTargetAdapter struct {
	agent     string
	calls     int
	probePass bool
	creation  handoffengine.TargetCreation
	err       error
}

func (f *fakeTargetAdapter) Agent() string { return f.agent }

func (f *fakeTargetAdapter) Create(context.Context, handoffengine.Task) (handoffengine.TargetCreation, error) {
	f.calls++
	return f.creation, f.err
}

func (f *fakeTargetAdapter) Probe(context.Context, handoffengine.Task) handoffengine.PreflightOutcome {
	if f.probePass {
		return handoffengine.PreflightOutcome{Passed: true}
	}
	return handoffengine.PreflightOutcome{Message: "目标不可用"}
}

func TestHandoffAdaptersDispatchByAgent(t *testing.T) {
	claudeSummary := &fakeSourceAdapter{agent: "claude", probePass: true}
	codexSummary := &fakeSourceAdapter{agent: "codex", probePass: true}
	claudeTarget := &fakeTargetAdapter{agent: "claude", probePass: true}
	codexTarget := &fakeTargetAdapter{agent: "codex", probePass: true}
	registry := newHandoffAdapters(
		[]sourceAdapter{claudeSummary, codexSummary},
		[]targetAdapter{claudeTarget, codexTarget},
	)

	codexToClaude := handoffengine.Task{Handoff: handoff.Record{SourceAgent: "codex", TargetAgent: "claude"}}
	if _, err := registry.Summarize(context.Background(), codexToClaude); err != nil {
		t.Fatalf("summarize: %v", err)
	}
	if codexSummary.calls != 1 || claudeSummary.calls != 0 {
		t.Fatalf("source dispatch calls = codex:%d claude:%d", codexSummary.calls, claudeSummary.calls)
	}
	if _, err := registry.CreateTarget(context.Background(), codexToClaude); err != nil {
		t.Fatalf("create target: %v", err)
	}
	if claudeTarget.calls != 1 || codexTarget.calls != 0 {
		t.Fatalf("target dispatch calls = claude:%d codex:%d", claudeTarget.calls, codexTarget.calls)
	}
	if outcome := registry.ProbeSource(context.Background(), codexToClaude); !outcome.Passed {
		t.Fatalf("source probe = %+v", outcome)
	}
	if outcome := registry.ProbeTarget(context.Background(), codexToClaude); !outcome.Passed {
		t.Fatalf("target probe = %+v", outcome)
	}
}

func TestHandoffAdaptersExposeAgentCatalog(t *testing.T) {
	registry := newHandoffAgentCatalog()
	for agent, display := range map[string]string{"claude": "Claude", "codex": "Codex"} {
		if !registry.Supported(agent) || registry.Display(agent) != display {
			t.Fatalf("catalog[%s] = %t / %q", agent, registry.Supported(agent), registry.Display(agent))
		}
	}
	if registry.Supported("mystery") {
		t.Fatal("unknown Agent reported as supported")
	}
	if display := registry.Display("mystery"); display != "mystery" {
		t.Fatalf("unknown display = %q", display)
	}
}

func TestHandoffAdaptersRejectUnknownAgents(t *testing.T) {
	registry := newHandoffAdapters(
		[]sourceAdapter{&fakeSourceAdapter{agent: "claude"}},
		[]targetAdapter{&fakeTargetAdapter{agent: "codex"}},
	)
	task := handoffengine.Task{Handoff: handoff.Record{SourceAgent: "mystery", TargetAgent: "mystery"}}
	if _, err := registry.Summarize(context.Background(), task); !errors.Is(err, handoff.ErrSummaryInvalid) {
		t.Fatalf("summarize err = %v", err)
	}
	if _, err := registry.CreateTarget(context.Background(), task); !errors.Is(err, handoffengine.ErrTargetUnavailable) {
		t.Fatalf("create err = %v", err)
	}
	if outcome := registry.ProbeSource(context.Background(), task); outcome.Passed {
		t.Fatalf("unknown source probe passed: %+v", outcome)
	}
	if outcome := registry.ProbeTarget(context.Background(), task); outcome.Passed {
		t.Fatalf("unknown target probe passed: %+v", outcome)
	}
}
