package statetest

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/agents/codex"
	agentstate "agentrepo/internal/agentstate"
)

// recordingProbe stands in for a real isolated-home resume. It counts calls so
// tests can prove the probe was or was not reached.
type recordingProbe struct {
	calls  int
	result agentstate.ResumeResult
	err    error
	last   agentstate.ResumeRequest
}

func (p *recordingProbe) Resume(_ context.Context, req agentstate.ResumeRequest) (agentstate.ResumeResult, error) {
	p.calls++
	p.last = req
	return p.result, p.err
}

func claudeCollected(t *testing.T) (agentstate.Layout, []agentstate.SourceFile) {
	t.Helper()
	f := newClaudeFixture(t)
	layout, err := claude.State{}.Layout(f.session)
	if err != nil {
		t.Fatal(err)
	}
	files, _, err := claude.State{}.Collect(layout)
	if err != nil {
		t.Fatal(err)
	}
	return layout, files
}

func codexCollected(t *testing.T) (agentstate.Layout, []agentstate.SourceFile) {
	t.Helper()
	f := newCodexChainFixture(t)
	layout, err := codex.State{}.Layout(f.session)
	if err != nil {
		t.Fatal(err)
	}
	files, _, err := codex.State{}.Collect(layout)
	if err != nil {
		t.Fatal(err)
	}
	return layout, files
}

func TestRecoveryClaudeNeverReadyWithoutPartialDependencyProof(t *testing.T) {
	layout, files := claudeCollected(t)
	probe := &recordingProbe{result: agentstate.ResumeResult{Outcome: agentstate.ResumePassed, Detail: "ok"}}
	report, err := testStateEngine().InspectRecovery(context.Background(), claude.Agent, layout, files, probe, t.TempDir(), testCWD)
	if err != nil {
		t.Fatal(err)
	}
	if probe.calls != 1 {
		t.Fatalf("probe calls = %d, want 1 for a readable package", probe.calls)
	}
	if !report.Readable || report.Resume != agentstate.ResumePassed {
		t.Fatalf("readable=%v resume=%s", report.Readable, report.Resume)
	}
	// Companions and the outside-project home are unproven, so a passing resume
	// still cannot make the package ready.
	if report.Ready || report.Recoverability == agentstate.RecoverabilityVerified {
		t.Fatalf("claude package must not be ready: %+v", report)
	}
	if report.HistoryComplete != agentstate.DependencyPartial {
		t.Fatalf("history = %s, want partial", report.HistoryComplete)
	}
}

func TestRecoveryCodexNativeIndexKeepsReportPartial(t *testing.T) {
	layout, files := codexCollected(t)
	probe := &recordingProbe{result: agentstate.ResumeResult{Outcome: agentstate.ResumePassed}}
	report, err := testStateEngine().InspectRecovery(context.Background(), codex.CodexAgent, layout, files, probe, t.TempDir(), testCWD)
	if err != nil {
		t.Fatal(err)
	}
	if report.Ready || report.Recoverability != agentstate.RecoverabilityPartial {
		t.Fatalf("codex with unproven native index must stay partial: %+v", report)
	}
	joined := strings.Join(report.Blockers, "\n")
	if !strings.Contains(joined, "native-index") {
		t.Fatalf("blockers must name the native index: %v", report.Blockers)
	}
}

func TestRecoveryDefaultProbeNeverClaimsResume(t *testing.T) {
	layout, files := claudeCollected(t)
	report, err := testStateEngine().InspectRecovery(context.Background(), claude.Agent, layout, files, nil, t.TempDir(), testCWD)
	if err != nil {
		t.Fatal(err)
	}
	if report.Resume != agentstate.ResumeUnproven || report.Ready {
		t.Fatalf("default probe must leave resume unproven: %+v", report)
	}
}

func TestRecoveryProbeErrorIsUnprovenNotFailed(t *testing.T) {
	layout, files := claudeCollected(t)
	probe := &recordingProbe{err: errors.New("probe could not start")}
	report, err := testStateEngine().InspectRecovery(context.Background(), claude.Agent, layout, files, probe, t.TempDir(), testCWD)
	if err != nil {
		t.Fatal(err)
	}
	if report.Resume != agentstate.ResumeUnproven || report.Recoverability == agentstate.RecoverabilityUnavailable {
		t.Fatalf("an infrastructure error must not be reported as a failed resume: %+v", report)
	}
}

func TestRecoveryRejectsProbeHomeThatIsSourceHome(t *testing.T) {
	layout, files := claudeCollected(t)
	probe := &recordingProbe{result: agentstate.ResumeResult{Outcome: agentstate.ResumePassed}}
	_, err := testStateEngine().InspectRecovery(context.Background(), claude.Agent, layout, files, probe, layout.Home, testCWD)
	if !errors.Is(err, agentstate.ErrProbeHomeIsSource) {
		t.Fatalf("err = %v, want ErrProbeHomeIsSource", err)
	}
	inside := layout.Home + string(os.PathSeparator) + "projects"
	if _, err := testStateEngine().InspectRecovery(context.Background(), claude.Agent, layout, files, probe, inside, testCWD); !errors.Is(err, agentstate.ErrProbeHomeIsSource) {
		t.Fatalf("probe home inside source must be rejected, got %v", err)
	}
	if probe.calls != 0 {
		t.Fatalf("probe ran against the source home %d times", probe.calls)
	}
}

func TestRecoveryUnreadableFileIsUnavailableAndSkipsProbe(t *testing.T) {
	layout, files := claudeCollected(t)
	if err := os.Remove(layout.MainFile); err != nil {
		t.Fatal(err)
	}
	probe := &recordingProbe{result: agentstate.ResumeResult{Outcome: agentstate.ResumePassed}}
	report, err := testStateEngine().InspectRecovery(context.Background(), claude.Agent, layout, files, probe, t.TempDir(), testCWD)
	if err != nil {
		t.Fatal(err)
	}
	if report.Readable || report.Recoverability != agentstate.RecoverabilityUnavailable {
		t.Fatalf("missing main transcript must be unavailable: %+v", report)
	}
	if probe.calls != 0 {
		t.Fatal("probe must not run on an unreadable package")
	}
}
