package handoffadapter_test

import (
	"context"
	"testing"

	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffadapter"
	"agentrepo/internal/handoffengine"
)

type fakeSource struct{ agent string }

func (f *fakeSource) Agent() string { return f.agent }
func (f *fakeSource) Probe(context.Context, handoffengine.Task) handoffengine.PreflightOutcome {
	return handoffengine.PreflightOutcome{Passed: true}
}
func (f *fakeSource) Summarize(context.Context, handoffengine.Task) (handoff.Summary, error) {
	return handoff.Summary{SHA256: "summary"}, nil
}

type fakeTarget struct{ agent string }

func (f *fakeTarget) Agent() string { return f.agent }
func (f *fakeTarget) Probe(context.Context, handoffengine.Task) handoffengine.PreflightOutcome {
	return handoffengine.PreflightOutcome{Passed: true}
}
func (f *fakeTarget) CreateTarget(context.Context, handoffengine.Task) (handoffengine.TargetCreation, error) {
	return handoffengine.TargetCreation{Lines: []string{"line"}}, nil
}

func TestRegistryDispatchesByAgentAndKeepsCatalog(t *testing.T) {
	agents := []handoffadapter.AgentInfo{
		{Name: "claude", Display: "Claude"},
		{Name: "codex", Display: "Codex"},
	}
	registry := handoffadapter.NewRegistry(
		[]handoffadapter.SourceRole{&fakeSource{agent: "claude"}},
		[]handoffadapter.TargetRole{&fakeTarget{agent: "codex"}},
		agents,
	)
	if !registry.Supported("claude") || !registry.Supported("codex") || registry.Supported("other") {
		t.Fatal("supported catalogue drifted")
	}
	if registry.Display("claude") != "Claude" || registry.Display("other") != "other" {
		t.Fatal("display fallback drifted")
	}
	task := handoffengine.Task{Handoff: handoff.Record{SourceAgent: "claude", TargetAgent: "codex"}}
	if summary, err := registry.Summarize(context.Background(), task); err != nil || summary.SHA256 != "summary" {
		t.Fatalf("summarize = %+v %v", summary, err)
	}
	if creation, err := registry.CreateTarget(context.Background(), task); err != nil || len(creation.Lines) != 1 {
		t.Fatalf("create = %+v %v", creation, err)
	}
	if _, err := registry.Summarize(context.Background(), handoffengine.Task{Handoff: handoff.Record{SourceAgent: "codex"}}); err == nil {
		t.Fatal("unsupported source dispatched")
	}
	if _, err := registry.CreateTarget(context.Background(), handoffengine.Task{Handoff: handoff.Record{TargetAgent: "claude"}}); err == nil {
		t.Fatal("unsupported target dispatched")
	}
	if outcome := registry.ProbeSource(context.Background(), handoffengine.Task{Handoff: handoff.Record{SourceAgent: "other"}}); outcome.Passed {
		t.Fatal("unsupported source probed")
	}
}

func TestCatalogSupportsAgentsWithoutDeviceAdapters(t *testing.T) {
	registry := handoffadapter.NewCatalog([]handoffadapter.AgentInfo{{Name: "claude", Display: "Claude"}})
	if !registry.Supported("claude") || registry.Display("claude") != "Claude" {
		t.Fatal("catalog lost agent")
	}
	if _, err := registry.Summarize(context.Background(), handoffengine.Task{Handoff: handoff.Record{SourceAgent: "claude"}}); err == nil {
		t.Fatal("catalog dispatched without an adapter")
	}
}
