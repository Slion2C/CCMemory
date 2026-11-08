package handoffhub_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffhub"
)

const testHead = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

type fakeDeviceRepo struct {
	records map[string]handoff.Record
	events  []handoff.Event
}

func newFakeDeviceRepo(records ...handoff.Record) *fakeDeviceRepo {
	repo := &fakeDeviceRepo{records: map[string]handoff.Record{}}
	for _, record := range records {
		repo.records[record.ID] = record
	}
	return repo
}

func (f *fakeDeviceRepo) Handoff(_ context.Context, id string) (handoff.Record, error) {
	record, ok := f.records[id]
	if !ok {
		return handoff.Record{}, handoff.ErrNotFound
	}
	return record, nil
}

func (f *fakeDeviceRepo) UpdateHandoffWithEvent(_ context.Context, record handoff.Record, expected handoff.Status, event handoff.Event) error {
	current, ok := f.records[record.ID]
	if !ok {
		return handoff.ErrNotFound
	}
	if current.Status != expected {
		return handoff.ErrConflict
	}
	f.records[record.ID] = record
	f.events = append(f.events, event)
	return nil
}

func (f *fakeDeviceRepo) AssignedHandoffs(_ context.Context, deviceID string) ([]handoff.Record, error) {
	out := []handoff.Record{}
	for _, record := range f.records {
		if !record.Status.Active() {
			continue
		}
		if record.SourceDeviceID == deviceID || record.TargetDeviceID == deviceID {
			out = append(out, record)
		}
	}
	return out, nil
}

func deviceRecord(status handoff.Status) handoff.Record {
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

func newDeviceService(repo *fakeDeviceRepo) *handoffhub.DeviceService {
	return handoffhub.NewDevice(repo, handoffhub.Options{Now: func() time.Time { return testNow }})
}

func TestAssignedListsOnlyMatchingDeviceRoles(t *testing.T) {
	source := deviceRecord(handoff.StatusPreflighting)
	source.TargetDeviceID = "dev-other"
	target := deviceRecord(handoff.StatusRequested)
	target.ID = "ho-2"
	target.SourceDeviceID = "dev-other"
	done := deviceRecord(handoff.StatusReady)
	done.ID = "ho-3"
	repo := newFakeDeviceRepo(source, target, done)
	service := newDeviceService(repo)

	got, err := service.Assigned(context.Background(), "dev-source")
	if err != nil {
		t.Fatalf("assigned: %v", err)
	}
	if len(got) != 1 || got[0].Handoff.ID != "ho-1" {
		t.Fatalf("assignments = %+v", got)
	}
	if !handoff.HasRole(got[0].Roles, handoff.RoleSource) || handoff.HasRole(got[0].Roles, handoff.RoleTarget) {
		t.Fatalf("source roles = %+v", got[0].Roles)
	}

	got, err = service.Assigned(context.Background(), "dev-target")
	if err != nil {
		t.Fatalf("assigned target: %v", err)
	}
	if len(got) != 1 || got[0].Handoff.ID != "ho-2" || !handoff.HasRole(got[0].Roles, handoff.RoleTarget) {
		t.Fatalf("target assignments = %+v", got)
	}
}

func TestAssignedReturnsBothRolesWhenDeviceIsBothSides(t *testing.T) {
	record := deviceRecord(handoff.StatusRequested)
	record.TargetDeviceID = record.SourceDeviceID
	service := newDeviceService(newFakeDeviceRepo(record))

	got, err := service.Assigned(context.Background(), record.SourceDeviceID)
	if err != nil {
		t.Fatalf("assigned: %v", err)
	}
	if len(got) != 1 || !handoff.HasRole(got[0].Roles, handoff.RoleSource) || !handoff.HasRole(got[0].Roles, handoff.RoleTarget) {
		t.Fatalf("roles = %+v", got[0].Roles)
	}
}

func TestSourcePreflightStartsAndRecords(t *testing.T) {
	repo := newFakeDeviceRepo(deviceRecord(handoff.StatusRequested))
	service := newDeviceService(repo)

	got, err := service.ReportPreflight(context.Background(), "dev-source", "ho-1", handoff.PreflightReport{
		Role: handoff.RoleSource, Passed: true, RepoKey: "git:repo", Commit: "abc123",
	})
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if got.Status != handoff.StatusPreflighting || got.SourcePreflight != handoff.PreflightPassed ||
		got.SourceRepoKey != "git:repo" || got.SourceCommit != "abc123" {
		t.Fatalf("record = %+v", got)
	}
	if len(repo.events) != 1 || repo.events[0].Action != handoff.EventPreflightReport ||
		repo.events[0].FromStatus != handoff.StatusRequested || repo.events[0].ToStatus != handoff.StatusPreflighting {
		t.Fatalf("events = %+v", repo.events)
	}
}

func TestBothPreflightsPassMovesToStopping(t *testing.T) {
	record := deviceRecord(handoff.StatusPreflighting)
	record.SourcePreflight = handoff.PreflightPassed
	record.SourceRepoKey = "git:repo"
	record.SourceCommit = "abc123"
	repo := newFakeDeviceRepo(record)
	service := newDeviceService(repo)

	got, err := service.ReportPreflight(context.Background(), "dev-target", "ho-1", handoff.PreflightReport{
		Role: handoff.RoleTarget, Passed: true,
	})
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if got.Status != handoff.StatusStopping || got.TargetPreflight != handoff.PreflightPassed {
		t.Fatalf("record = %+v", got)
	}
}

func TestTargetPreflightBeforeSourcePassesIsRejected(t *testing.T) {
	repo := newFakeDeviceRepo(deviceRecord(handoff.StatusPreflighting))
	service := newDeviceService(repo)

	_, err := service.ReportPreflight(context.Background(), "dev-target", "ho-1", handoff.PreflightReport{
		Role: handoff.RoleTarget, Passed: true,
	})
	if !errors.Is(err, handoff.ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
}

func TestPreflightFailureMovesToFailedWithoutStopping(t *testing.T) {
	repo := newFakeDeviceRepo(deviceRecord(handoff.StatusRequested))
	service := newDeviceService(repo)

	got, err := service.ReportPreflight(context.Background(), "dev-source", "ho-1", handoff.PreflightReport{
		Role: handoff.RoleSource, Passed: false, Message: "源工作区有未提交修改",
	})
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if got.Status != handoff.StatusFailed || got.FailureCode != handoff.FailurePreflightFailed ||
		got.FailureMessage != "源工作区有未提交修改" || got.CutID != "" {
		t.Fatalf("record = %+v", got)
	}
}

func TestDeviceRoleMismatchIsRejected(t *testing.T) {
	repo := newFakeDeviceRepo(deviceRecord(handoff.StatusRequested))
	service := newDeviceService(repo)

	_, err := service.ReportPreflight(context.Background(), "dev-target", "ho-1", handoff.PreflightReport{
		Role: handoff.RoleSource, Passed: true,
	})
	if !errors.Is(err, handoff.ErrWrongDevice) {
		t.Fatalf("err = %v, want ErrWrongDevice", err)
	}
	_, err = service.ReportPreflight(context.Background(), "dev-other", "ho-1", handoff.PreflightReport{
		Role: handoff.RoleTarget, Passed: true,
	})
	if !errors.Is(err, handoff.ErrWrongDevice) {
		t.Fatalf("err = %v, want ErrWrongDevice", err)
	}
}

func TestRepeatedPreflightReportIsIdempotent(t *testing.T) {
	repo := newFakeDeviceRepo(deviceRecord(handoff.StatusRequested))
	service := newDeviceService(repo)
	report := handoff.PreflightReport{Role: handoff.RoleSource, Passed: true, RepoKey: "git:repo", Commit: "abc123"}

	first, err := service.ReportPreflight(context.Background(), "dev-source", "ho-1", report)
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	events := len(repo.events)
	second, err := service.ReportPreflight(context.Background(), "dev-source", "ho-1", report)
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if second.Status != first.Status || len(repo.events) != events {
		t.Fatalf("repeat changed state or wrote an event: %+v (%d events)", second, len(repo.events))
	}
}

func TestStopReportNeedsEvidenceAndCut(t *testing.T) {
	record := deviceRecord(handoff.StatusStopping)
	repo := newFakeDeviceRepo(record)
	service := newDeviceService(repo)

	_, err := service.ReportStop(context.Background(), "dev-source", "ho-1", handoff.StopReport{
		Role: handoff.RoleSource, Passed: true,
	})
	if !errors.Is(err, handoff.ErrInvalidRequest) {
		t.Fatalf("err = %v, want ErrInvalidRequest", err)
	}
	_, err = service.ReportStop(context.Background(), "dev-target", "ho-1", handoff.StopReport{
		Role: handoff.RoleSource, Passed: false, Message: "x",
	})
	if !errors.Is(err, handoff.ErrWrongDevice) {
		t.Fatalf("target stop err = %v, want ErrWrongDevice", err)
	}
}

func TestStopReportMovesToSummarizingAndIsIdempotent(t *testing.T) {
	record := deviceRecord(handoff.StatusStopping)
	repo := newFakeDeviceRepo(record)
	service := newDeviceService(repo)
	report := handoff.StopReport{
		Role:     handoff.RoleSource,
		Passed:   true,
		Evidence: handoff.StopEvidence{Supervisor: "windows-job", InputClosed: true, ActiveProcesses: 0, FinalHistoryHead: testHead},
		Cut:      handoff.SourceCut{CutID: "cut-1", SourceHead: testHead, SourceAdapterVersion: "claude-v1", SourceCopyID: "copy-1"},
	}

	got, err := service.ReportStop(context.Background(), "dev-source", "ho-1", report)
	if err != nil {
		t.Fatalf("stop: %v", err)
	}
	if got.Status != handoff.StatusSummarizing || got.CutID != "cut-1" ||
		got.SourceHead != testHead || got.SourceAdapterVersion != "claude-v1" || got.SourceCopyID != "copy-1" {
		t.Fatalf("record = %+v", got)
	}
	events := len(repo.events)
	repeat, err := service.ReportStop(context.Background(), "dev-source", "ho-1", report)
	if err != nil {
		t.Fatalf("repeat: %v", err)
	}
	if repeat.Status != handoff.StatusSummarizing || len(repo.events) != events {
		t.Fatalf("repeat = %+v (%d events)", repeat, len(repo.events))
	}
}

func TestFailedStopReportKeepsCutEmpty(t *testing.T) {
	record := deviceRecord(handoff.StatusStopping)
	repo := newFakeDeviceRepo(record)
	service := newDeviceService(repo)

	got, err := service.ReportStop(context.Background(), "dev-source", "ho-1", handoff.StopReport{
		Role: handoff.RoleSource, Passed: false, Message: "停止证明不完整",
	})
	if err != nil {
		t.Fatalf("stop: %v", err)
	}
	if got.Status != handoff.StatusFailed || got.FailureCode != handoff.FailureStopFailed ||
		got.CutID != "" || got.FailureMessage != "停止证明不完整" {
		t.Fatalf("record = %+v", got)
	}
}

func TestStopReportMismatchedHeadIsRejected(t *testing.T) {
	record := deviceRecord(handoff.StatusStopping)
	repo := newFakeDeviceRepo(record)
	service := newDeviceService(repo)

	_, err := service.ReportStop(context.Background(), "dev-source", "ho-1", handoff.StopReport{
		Role:     handoff.RoleSource,
		Passed:   true,
		Evidence: handoff.StopEvidence{Supervisor: "windows-job", InputClosed: true, ActiveProcesses: 0, FinalHistoryHead: testHead},
		Cut:      handoff.SourceCut{CutID: "cut-1", SourceHead: "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210", SourceAdapterVersion: "claude-v1"},
	})
	if !errors.Is(err, handoff.ErrInvalidRequest) {
		t.Fatalf("err = %v, want ErrInvalidRequest", err)
	}
}

func TestReportOnTerminalRecordIsConflict(t *testing.T) {
	record := deviceRecord(handoff.StatusSummaryReady)
	repo := newFakeDeviceRepo(record)
	service := newDeviceService(repo)

	_, err := service.ReportPreflight(context.Background(), "dev-source", "ho-1", handoff.PreflightReport{
		Role: handoff.RoleSource, Passed: true,
	})
	if !errors.Is(err, handoff.ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
}
