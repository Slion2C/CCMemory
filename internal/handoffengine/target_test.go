package handoffengine_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffengine"
)

type fakeTargetCreator struct {
	creation handoffengine.TargetCreation
	err      error
	calls    int
	last     handoffengine.Task
}

func (f *fakeTargetCreator) CreateTarget(_ context.Context, task handoffengine.Task) (handoffengine.TargetCreation, error) {
	f.calls++
	f.last = task
	return f.creation, f.err
}

func validTargetCreation(t *testing.T) handoffengine.TargetCreation {
	t.Helper()
	lines := []string{
		"{\"messages\":[{\"role\":\"user\",\"text\":\"注入消息\"}]}\n",
		"{\"messages\":[{\"role\":\"assistant\",\"text\":\"已收到\"}]}\n",
	}
	head, err := handoff.HeadFromLines(lines)
	if err != nil {
		t.Fatal(err)
	}
	return handoffengine.TargetCreation{
		TargetIdentity: handoff.TargetIdentity{
			ThreadID:       "thread-1",
			NativeKey:      "native-1",
			NativePath:     "/home/codex/sessions/thread-1.jsonl",
			HomeID:         "/home/codex",
			FileInstanceID: "instance-1",
			CWD:            "/work/repo",
		},
		InjectedMessage:    "注入消息",
		Lines:              lines,
		Head:               head,
		FirstTurnCompleted: true,
		TurnStatus:         "completed",
		Recovered:          true,
	}
}

func targetCreatingRecord() handoff.Record {
	record := baseRecord(handoff.StatusTargetCreating)
	record.TargetLineageID = "lin-target"
	record.SourceHead = testHead
	record.CutID = "cut-1"
	record.SourceTitle = "实现交接"
	record.SkillVersion = strings.Repeat("a", 64)
	return record
}

func newTargetEngine(tasks *fakeTasks, creator *fakeTargetCreator, report *fakeReporter) *handoffengine.Engine {
	return handoffengine.New(handoffengine.Options{
		Tasks:  tasks,
		Target: creator,
		Report: report,
	})
}

func TestTargetCreatingCreatesAndReportsTargetSession(t *testing.T) {
	record := targetCreatingRecord()
	tasks := &fakeTasks{tasks: []handoffengine.Task{{Handoff: record, Roles: []handoff.Role{handoff.RoleTarget}}}}
	creator := &fakeTargetCreator{creation: validTargetCreation(t)}
	report := &fakeReporter{targetRecord: handoff.Record{Status: handoff.StatusReady}}
	engine := newTargetEngine(tasks, creator, report)

	if err := engine.Poll(context.Background()); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if creator.calls != 1 || creator.last.Handoff.TargetLineageID != "lin-target" {
		t.Fatalf("creator calls = %d, task = %+v", creator.calls, creator.last)
	}
	if len(report.targets) != 1 {
		t.Fatalf("target reports = %+v", report.targets)
	}
	got := report.targets[0]
	if !got.Passed || got.Role != handoff.RoleTarget || got.ThreadID != "thread-1" ||
		got.NativeKey != "native-1" || got.InjectedMessage != "注入消息" ||
		len(got.Lines) != 2 || got.Head != creator.creation.Head || !got.Recovered {
		t.Fatalf("target report = %+v", got)
	}
}

func TestTargetCreationFailureMapsToFixedCodes(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want handoff.FailureCode
	}{
		{"create", errors.New("app-server 创建失败"), handoff.FailureTargetCreateFailed},
		{"unavailable", handoffengine.ErrTargetUnavailable, handoff.FailureTargetUnavailable},
		{"bind", &handoffengine.TargetCreateError{
			Proof:          handoff.TargetCreateProofThreadExists,
			TargetIdentity: handoff.TargetIdentity{ThreadID: "thread-1"},
			Err:            fmt.Errorf("%w：历史无法解析", handoffengine.ErrTargetBindFailed),
		}, handoff.FailureTargetBindFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tasks := &fakeTasks{tasks: []handoffengine.Task{{Handoff: targetCreatingRecord(), Roles: []handoff.Role{handoff.RoleTarget}}}}
			creator := &fakeTargetCreator{err: tc.err}
			report := &fakeReporter{targetRecord: handoff.Record{Status: handoff.StatusFailed, FailureCode: tc.want}}
			engine := newTargetEngine(tasks, creator, report)
			if err := engine.Poll(context.Background()); err != nil {
				t.Fatalf("poll: %v", err)
			}
			if len(report.targets) != 1 || report.targets[0].Passed ||
				report.targets[0].FailureCode != tc.want {
				t.Fatalf("target reports = %+v", report.targets)
			}
		})
	}
}

func TestTargetCreationFailureReportsProofAndIdentity(t *testing.T) {
	cases := []struct {
		name      string
		err       error
		wantCode  handoff.FailureCode
		wantProof handoff.TargetCreateProof
		wantID    string
	}{
		{
			name: "thread exists",
			err: &handoffengine.TargetCreateError{
				Proof:          handoff.TargetCreateProofThreadExists,
				TargetIdentity: handoff.TargetIdentity{ThreadID: "thread-1", NativePath: "/home/codex/sessions/thread-1.jsonl"},
				Err:            errors.New("恢复验证失败"),
			},
			wantCode: handoff.FailureTargetCreateFailed, wantProof: handoff.TargetCreateProofThreadExists,
			wantID: "thread-1",
		},
		{
			name: "proven not started",
			err: &handoffengine.TargetCreateError{
				Proof: handoff.TargetCreateProofNotStarted, Err: errors.New("app-server 启动失败"),
			},
			wantCode: handoff.FailureTargetCreateFailed, wantProof: handoff.TargetCreateProofNotStarted,
		},
		{
			name: "no evidence",
			err: &handoffengine.TargetCreateError{
				Proof: handoff.TargetCreateProofUnknown, Err: errors.New("thread/start 未返回线程 ID"),
			},
			wantCode: handoff.FailureTargetCreateFailed, wantProof: handoff.TargetCreateProofUnknown,
		},
		{
			name: "bind failed with identity",
			err: &handoffengine.TargetCreateError{
				Proof:          handoff.TargetCreateProofThreadExists,
				TargetIdentity: handoff.TargetIdentity{ThreadID: "thread-1", NativePath: "/home/codex/sessions/thread-1.jsonl"},
				Err:            fmt.Errorf("%w：历史无法解析", handoffengine.ErrTargetBindFailed),
			},
			wantCode: handoff.FailureTargetBindFailed, wantProof: handoff.TargetCreateProofThreadExists,
			wantID: "thread-1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tasks := &fakeTasks{tasks: []handoffengine.Task{{Handoff: targetCreatingRecord(), Roles: []handoff.Role{handoff.RoleTarget}}}}
			report := &fakeReporter{targetRecord: handoff.Record{Status: handoff.StatusFailed, FailureCode: tc.wantCode}}
			engine := newTargetEngine(tasks, &fakeTargetCreator{err: tc.err}, report)
			if err := engine.Poll(context.Background()); err != nil {
				t.Fatalf("poll: %v", err)
			}
			if len(report.targets) != 1 {
				t.Fatalf("target reports = %+v", report.targets)
			}
			got := report.targets[0]
			if got.Passed || got.FailureCode != tc.wantCode || got.CreateProof != tc.wantProof ||
				got.ThreadID != tc.wantID {
				t.Fatalf("report = %+v", got)
			}
		})
	}
}

func TestTargetNotReadyIsRetriedWithoutReport(t *testing.T) {
	tasks := &fakeTasks{tasks: []handoffengine.Task{{Handoff: targetCreatingRecord(), Roles: []handoff.Role{handoff.RoleTarget}}}}
	report := &fakeReporter{}
	engine := newTargetEngine(tasks, &fakeTargetCreator{err: handoffengine.ErrNotReady}, report)
	if err := engine.Poll(context.Background()); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if len(report.targets) != 0 {
		t.Fatalf("not-ready reported: %+v", report.targets)
	}
}

func TestSourceWaitsAtTargetCreating(t *testing.T) {
	tasks := &fakeTasks{tasks: []handoffengine.Task{{Handoff: targetCreatingRecord(), Roles: []handoff.Role{handoff.RoleSource}}}}
	creator := &fakeTargetCreator{creation: validTargetCreation(t)}
	report := &fakeReporter{}
	engine := newTargetEngine(tasks, creator, report)
	if err := engine.Poll(context.Background()); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if creator.calls != 0 || len(report.targets) != 0 {
		t.Fatalf("source acted at target_creating: calls=%d reports=%d", creator.calls, len(report.targets))
	}
}

func TestInvalidTargetCreationIsReportedAsCreateFailure(t *testing.T) {
	creator := &fakeTargetCreator{creation: handoffengine.TargetCreation{}}
	tasks := &fakeTasks{tasks: []handoffengine.Task{{Handoff: targetCreatingRecord(), Roles: []handoff.Role{handoff.RoleTarget}}}}
	report := &fakeReporter{}
	engine := newTargetEngine(tasks, creator, report)
	if err := engine.Poll(context.Background()); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if len(report.targets) != 1 || report.targets[0].FailureCode != handoff.FailureTargetCreateFailed {
		t.Fatalf("target reports = %+v", report.targets)
	}
}

func TestTargetReportErrorIsReturnedForRetry(t *testing.T) {
	tasks := &fakeTasks{tasks: []handoffengine.Task{{Handoff: targetCreatingRecord(), Roles: []handoff.Role{handoff.RoleTarget}}}}
	report := &fakeReporter{targetErr: errors.New("Hub 拒绝了绑定")}
	engine := newTargetEngine(tasks, &fakeTargetCreator{creation: validTargetCreation(t)}, report)
	if err := engine.Poll(context.Background()); err == nil || !strings.Contains(err.Error(), "Hub 拒绝了绑定") {
		t.Fatalf("poll error = %v", err)
	}
}
