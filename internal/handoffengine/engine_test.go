package handoffengine_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffengine"
)

var testNow = time.Date(2026, 11, 8, 15, 0, 0, 0, time.UTC)

const testHead = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

type fakeTasks struct {
	tasks []handoffengine.Task
	err   error
}

func (f *fakeTasks) Assigned(context.Context) ([]handoffengine.Task, error) {
	return f.tasks, f.err
}

type fakePreflight struct {
	source, target handoffengine.PreflightOutcome
	sourceErr      error
	targetErr      error
	sourceCalls    int
	targetCalls    int
}

func (f *fakePreflight) PreflightSource(context.Context, handoffengine.Task) (handoffengine.PreflightOutcome, error) {
	f.sourceCalls++
	return f.source, f.sourceErr
}

func (f *fakePreflight) PreflightTarget(context.Context, handoffengine.Task) (handoffengine.PreflightOutcome, error) {
	f.targetCalls++
	return f.target, f.targetErr
}

type fakeStopper struct {
	result handoffengine.StopResult
	err    error
	calls  int
}

func (f *fakeStopper) Stop(context.Context, handoffengine.Task) (handoffengine.StopResult, error) {
	f.calls++
	return f.result, f.err
}

type fakeSnapshot struct {
	cut   handoff.SourceCut
	err   error
	calls int
}

func (f *fakeSnapshot) Snapshot(_ context.Context, _ handoffengine.Task, _ handoffengine.StopResult) (handoff.SourceCut, error) {
	f.calls++
	return f.cut, f.err
}

type fakeReporter struct {
	preflightRecords []handoff.Record
	preflightErr     error
	stopRecord       handoff.Record
	stopErr          error
	preflights       []handoff.PreflightReport
	stops            []handoff.StopReport
}

func (f *fakeReporter) ReportPreflight(_ context.Context, _ handoffengine.Task, report handoff.PreflightReport) (handoff.Record, error) {
	f.preflights = append(f.preflights, report)
	if f.preflightErr != nil {
		return handoff.Record{}, f.preflightErr
	}
	if len(f.preflightRecords) == 0 {
		return handoff.Record{}, errors.New("no scripted preflight record")
	}
	next := f.preflightRecords[0]
	f.preflightRecords = f.preflightRecords[1:]
	return next, nil
}

func (f *fakeReporter) ReportStop(_ context.Context, _ handoffengine.Task, report handoff.StopReport) (handoff.Record, error) {
	f.stops = append(f.stops, report)
	if f.stopErr != nil {
		return handoff.Record{}, f.stopErr
	}
	return f.stopRecord, nil
}

func baseRecord(status handoff.Status) handoff.Record {
	return handoff.Record{
		ID:              "ho-1",
		Status:          status,
		SourceLineageID: "lin-source",
		SourceAgent:     "claude",
		SourceDeviceID:  "dev-source",
		SourceCWD:       "/work/repo",
		TargetAgent:     "codex",
		TargetDeviceID:  "dev-target",
		TargetCwd:       "/work/repo",
		CreatedAt:       testNow,
		UpdatedAt:       testNow,
	}
}

func bothRoles() []handoff.Role { return []handoff.Role{handoff.RoleSource, handoff.RoleTarget} }

func validStop() handoffengine.StopResult {
	return handoffengine.StopResult{
		Evidence: handoff.StopEvidence{
			Supervisor:       "windows-job",
			InputClosed:      true,
			ActiveProcesses:  0,
			FinalHistoryHead: testHead,
		},
		Session: handoffengine.SourceSession{
			Agent:     "claude",
			NativeKey: "claude:abc",
			CWD:       "/work/repo",
			Home:      "/home/agent",
			File:      "/home/agent/projects/p/session.jsonl",
		},
	}
}

func newEngine(t *testing.T, tasks *fakeTasks, pre *fakePreflight, stopper *fakeStopper, snap *fakeSnapshot, report *fakeReporter) *handoffengine.Engine {
	t.Helper()
	return handoffengine.New(handoffengine.Options{
		Tasks:     tasks,
		Preflight: pre,
		Stop:      stopper,
		Snapshot:  snap,
		Report:    report,
	})
}

func TestBothPreflightsPassThenStopAndCut(t *testing.T) {
	record := baseRecord(handoff.StatusRequested)
	tasks := &fakeTasks{tasks: []handoffengine.Task{{Handoff: record, Roles: bothRoles()}}}
	pre := &fakePreflight{
		source: handoffengine.PreflightOutcome{Passed: true, RepoKey: "git:repo", Commit: "abc123"},
		target: handoffengine.PreflightOutcome{Passed: true},
	}
	stopper := &fakeStopper{result: validStop()}
	snap := &fakeSnapshot{cut: handoff.SourceCut{CutID: "cut-1", SourceHead: testHead, SourceAdapterVersion: "claude-2.1"}}
	report := &fakeReporter{
		preflightRecords: []handoff.Record{
			{Status: handoff.StatusPreflighting, SourcePreflight: handoff.PreflightPassed, SourceRepoKey: "git:repo", SourceCommit: "abc123"},
			{Status: handoff.StatusStopping, SourcePreflight: handoff.PreflightPassed, TargetPreflight: handoff.PreflightPassed},
		},
		stopRecord: handoff.Record{Status: handoff.StatusSummarizing, CutID: "cut-1", SourceHead: testHead},
	}
	engine := newEngine(t, tasks, pre, stopper, snap, report)

	if err := engine.Poll(context.Background()); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if pre.sourceCalls != 1 || pre.targetCalls != 1 {
		t.Fatalf("preflight calls = %d/%d, want 1/1", pre.sourceCalls, pre.targetCalls)
	}
	if stopper.calls != 1 || snap.calls != 1 {
		t.Fatalf("stop/snapshot calls = %d/%d, want 1/1", stopper.calls, snap.calls)
	}
	if len(report.preflights) != 2 {
		t.Fatalf("preflight reports = %d, want 2", len(report.preflights))
	}
	if report.preflights[0].Role != handoff.RoleSource || !report.preflights[0].Passed ||
		report.preflights[0].RepoKey != "git:repo" || report.preflights[0].Commit != "abc123" {
		t.Fatalf("source report = %+v", report.preflights[0])
	}
	if report.preflights[1].Role != handoff.RoleTarget || !report.preflights[1].Passed {
		t.Fatalf("target report = %+v", report.preflights[1])
	}
	if len(report.stops) != 1 {
		t.Fatalf("stop reports = %d, want 1", len(report.stops))
	}
	stop := report.stops[0]
	if !stop.Passed || stop.Cut.CutID != "cut-1" || stop.Cut.SourceHead != testHead ||
		stop.Cut.SourceAdapterVersion != "claude-2.1" {
		t.Fatalf("stop report = %+v", stop)
	}
	if stop.Evidence.FinalHistoryHead != testHead || stop.Evidence.ActiveProcesses != 0 {
		t.Fatalf("stop evidence = %+v", stop.Evidence)
	}
}

func TestSourcePreflightFailureDoesNotStop(t *testing.T) {
	record := baseRecord(handoff.StatusRequested)
	tasks := &fakeTasks{tasks: []handoffengine.Task{{Handoff: record, Roles: bothRoles()}}}
	pre := &fakePreflight{source: handoffengine.PreflightOutcome{Passed: false, Message: "源工作区有未提交修改"}}
	stopper := &fakeStopper{result: validStop()}
	snap := &fakeSnapshot{cut: handoff.SourceCut{CutID: "cut-1", SourceHead: testHead, SourceAdapterVersion: "v1"}}
	report := &fakeReporter{
		preflightRecords: []handoff.Record{
			{Status: handoff.StatusFailed, FailureCode: handoff.FailurePreflightFailed},
		},
	}
	engine := newEngine(t, tasks, pre, stopper, snap, report)

	if err := engine.Poll(context.Background()); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if pre.targetCalls != 0 {
		t.Fatalf("target preflight ran after source failed: %d", pre.targetCalls)
	}
	if stopper.calls != 0 || snap.calls != 0 {
		t.Fatalf("source stopped after failed preflight: stop=%d snapshot=%d", stopper.calls, snap.calls)
	}
	if len(report.stops) != 0 {
		t.Fatalf("stop reported after failed preflight: %+v", report.stops)
	}
	if len(report.preflights) != 1 || report.preflights[0].Passed || report.preflights[0].Message != "源工作区有未提交修改" {
		t.Fatalf("source preflight report = %+v", report.preflights)
	}
}

func TestTargetPreflightFailureDoesNotStop(t *testing.T) {
	record := baseRecord(handoff.StatusPreflighting)
	record.SourcePreflight = handoff.PreflightPassed
	record.SourceRepoKey = "git:repo"
	record.SourceCommit = "abc123"
	tasks := &fakeTasks{tasks: []handoffengine.Task{{Handoff: record, Roles: bothRoles()}}}
	pre := &fakePreflight{target: handoffengine.PreflightOutcome{Passed: false, Message: "目标工作区脏"}}
	stopper := &fakeStopper{result: validStop()}
	snap := &fakeSnapshot{cut: handoff.SourceCut{CutID: "cut-1", SourceHead: testHead, SourceAdapterVersion: "v1"}}
	report := &fakeReporter{
		preflightRecords: []handoff.Record{
			{Status: handoff.StatusFailed, FailureCode: handoff.FailurePreflightFailed},
		},
	}
	engine := newEngine(t, tasks, pre, stopper, snap, report)

	if err := engine.Poll(context.Background()); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if pre.sourceCalls != 0 {
		t.Fatalf("source preflight re-ran after it passed: %d", pre.sourceCalls)
	}
	if stopper.calls != 0 || snap.calls != 0 {
		t.Fatalf("source stopped after target failure: stop=%d snapshot=%d", stopper.calls, snap.calls)
	}
	if len(report.preflights) != 1 || report.preflights[0].Role != handoff.RoleTarget || report.preflights[0].Passed {
		t.Fatalf("target preflight report = %+v", report.preflights)
	}
}

func TestStopWithoutEvidenceReportsStopFailed(t *testing.T) {
	record := baseRecord(handoff.StatusStopping)
	tasks := &fakeTasks{tasks: []handoffengine.Task{{Handoff: record, Roles: []handoff.Role{handoff.RoleSource}}}}
	stopper := &fakeStopper{result: handoffengine.StopResult{Evidence: handoff.StopEvidence{InputClosed: true, ActiveProcesses: 2}}}
	snap := &fakeSnapshot{cut: handoff.SourceCut{CutID: "cut-1", SourceHead: testHead, SourceAdapterVersion: "v1"}}
	report := &fakeReporter{stopRecord: handoff.Record{Status: handoff.StatusFailed, FailureCode: handoff.FailureStopFailed}}
	engine := newEngine(t, tasks, &fakePreflight{}, stopper, snap, report)

	if err := engine.Poll(context.Background()); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if snap.calls != 0 {
		t.Fatalf("snapshot ran without stop evidence: %d", snap.calls)
	}
	if len(report.stops) != 1 || report.stops[0].Passed {
		t.Fatalf("stop report = %+v", report.stops)
	}
	if !strings.Contains(report.stops[0].Message, "停止证明") {
		t.Fatalf("stop failure message = %q", report.stops[0].Message)
	}
}

func TestStopErrorReportsStopFailedAndKeepsSource(t *testing.T) {
	record := baseRecord(handoff.StatusStopping)
	tasks := &fakeTasks{tasks: []handoffengine.Task{{Handoff: record, Roles: []handoff.Role{handoff.RoleSource}}}}
	stopper := &fakeStopper{err: errors.New("源会话不在本机受管")}
	snap := &fakeSnapshot{cut: handoff.SourceCut{CutID: "cut-1", SourceHead: testHead, SourceAdapterVersion: "v1"}}
	report := &fakeReporter{stopRecord: handoff.Record{Status: handoff.StatusFailed, FailureCode: handoff.FailureStopFailed}}
	engine := newEngine(t, tasks, &fakePreflight{}, stopper, snap, report)

	if err := engine.Poll(context.Background()); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if snap.calls != 0 {
		t.Fatalf("snapshot ran after stop error: %d", snap.calls)
	}
	if len(report.stops) != 1 || report.stops[0].Passed || !strings.Contains(report.stops[0].Message, "源会话不在本机受管") {
		t.Fatalf("stop report = %+v", report.stops)
	}
}

func TestStopNotReadyIsRetriedWithoutFailing(t *testing.T) {
	record := baseRecord(handoff.StatusStopping)
	tasks := &fakeTasks{tasks: []handoffengine.Task{{Handoff: record, Roles: []handoff.Role{handoff.RoleSource}}}}
	stopper := &fakeStopper{err: handoffengine.ErrNotReady}
	snap := &fakeSnapshot{}
	report := &fakeReporter{}
	engine := newEngine(t, tasks, &fakePreflight{}, stopper, snap, report)

	if err := engine.Poll(context.Background()); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if len(report.stops) != 0 || snap.calls != 0 {
		t.Fatalf("not-ready stop reported: %+v", report.stops)
	}
}

func TestSnapshotFailureReportsStopFailed(t *testing.T) {
	record := baseRecord(handoff.StatusStopping)
	tasks := &fakeTasks{tasks: []handoffengine.Task{{Handoff: record, Roles: []handoff.Role{handoff.RoleSource}}}}
	stopper := &fakeStopper{result: validStop()}
	snap := &fakeSnapshot{err: errors.New("原生链文件复制失败")}
	report := &fakeReporter{stopRecord: handoff.Record{Status: handoff.StatusFailed, FailureCode: handoff.FailureStopFailed}}
	engine := newEngine(t, tasks, &fakePreflight{}, stopper, snap, report)

	if err := engine.Poll(context.Background()); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if len(report.stops) != 1 || report.stops[0].Passed || !strings.Contains(report.stops[0].Message, "原生链文件复制失败") {
		t.Fatalf("stop report = %+v", report.stops)
	}
}

func TestSnapshotCutIsMetadataOnly(t *testing.T) {
	record := baseRecord(handoff.StatusStopping)
	tasks := &fakeTasks{tasks: []handoffengine.Task{{Handoff: record, Roles: []handoff.Role{handoff.RoleSource}}}}
	stopper := &fakeStopper{result: validStop()}
	snap := &fakeSnapshot{cut: handoff.SourceCut{CutID: "cut-local", SourceHead: testHead, SourceAdapterVersion: "v1", SourceCopyID: "copy-1"}}
	report := &fakeReporter{stopRecord: handoff.Record{Status: handoff.StatusSummarizing}}
	engine := newEngine(t, tasks, &fakePreflight{}, stopper, snap, report)

	if err := engine.Poll(context.Background()); err != nil {
		t.Fatalf("poll: %v", err)
	}
	stop := report.stops[0]
	if stop.Cut.CutID != "cut-local" || stop.Cut.SourceCopyID != "copy-1" {
		t.Fatalf("cut = %+v", stop.Cut)
	}
	// The stop report carries only cut metadata, so the local snapshot can
	// never be uploaded by this engine.
	if stop.Cut.SourceAdapterVersion != "v1" {
		t.Fatalf("adapter version = %q", stop.Cut.SourceAdapterVersion)
	}
}

func TestTerminalTaskIsNotReprocessed(t *testing.T) {
	for _, status := range []handoff.Status{handoff.StatusSummarizing, handoff.StatusFailed, handoff.StatusCancelled, handoff.StatusReady} {
		record := baseRecord(status)
		record.FailureCode = ""
		if status == handoff.StatusFailed {
			record.FailureCode = handoff.FailureStopFailed
		}
		tasks := &fakeTasks{tasks: []handoffengine.Task{{Handoff: record, Roles: bothRoles()}}}
		pre := &fakePreflight{source: handoffengine.PreflightOutcome{Passed: true}, target: handoffengine.PreflightOutcome{Passed: true}}
		stopper := &fakeStopper{result: validStop()}
		snap := &fakeSnapshot{cut: handoff.SourceCut{CutID: "cut-1", SourceHead: testHead, SourceAdapterVersion: "v1"}}
		report := &fakeReporter{}
		engine := newEngine(t, tasks, pre, stopper, snap, report)

		if err := engine.Poll(context.Background()); err != nil {
			t.Fatalf("poll %s: %v", status, err)
		}
		if pre.sourceCalls+pre.targetCalls+stopper.calls+snap.calls != 0 {
			t.Fatalf("terminal status %s triggered work", status)
		}
		if len(report.preflights)+len(report.stops) != 0 {
			t.Fatalf("terminal status %s reported", status)
		}
	}
}

func TestTaskSourceErrorIsReturned(t *testing.T) {
	tasks := &fakeTasks{err: errors.New("hub unavailable")}
	engine := newEngine(t, tasks, &fakePreflight{}, &fakeStopper{}, &fakeSnapshot{}, &fakeReporter{})
	if err := engine.Poll(context.Background()); err == nil || !strings.Contains(err.Error(), "hub unavailable") {
		t.Fatalf("poll error = %v", err)
	}
}

func TestPreflightReportErrorLeavesSourceRunning(t *testing.T) {
	record := baseRecord(handoff.StatusRequested)
	tasks := &fakeTasks{tasks: []handoffengine.Task{{Handoff: record, Roles: bothRoles()}}}
	pre := &fakePreflight{source: handoffengine.PreflightOutcome{Passed: true}}
	stopper := &fakeStopper{result: validStop()}
	snap := &fakeSnapshot{cut: handoff.SourceCut{CutID: "cut-1", SourceHead: testHead, SourceAdapterVersion: "v1"}}
	report := &fakeReporter{preflightErr: errors.New("report rejected")}
	engine := newEngine(t, tasks, pre, stopper, snap, report)

	if err := engine.Poll(context.Background()); err == nil || !strings.Contains(err.Error(), "report rejected") {
		t.Fatalf("poll error = %v", err)
	}
	if stopper.calls != 0 {
		t.Fatalf("source stopped after a failed preflight report")
	}
}

func TestRunStopsOnContextCancellation(t *testing.T) {
	tasks := &fakeTasks{}
	engine := handoffengine.New(handoffengine.Options{
		Tasks: tasks, Preflight: &fakePreflight{}, Stop: &fakeStopper{}, Snapshot: &fakeSnapshot{}, Report: &fakeReporter{},
		Interval: time.Hour,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- engine.Run(ctx) }()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Run did not stop on cancellation")
	}
}
